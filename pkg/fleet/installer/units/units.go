// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package units defines the service units stored by the per-platform registries
// (linuxunits, darwinunits, windowsunits) and how their files are read, written and removed.
//
// A registry only stores units: which unit is started, enabled or gated is decided by its callers.
// Each platform only imports its own registry, so a binary embeds the files of its platform only.
package units

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// PackageType is the type of package.
type PackageType string

const (
	// PackageTypeOCI is the type for OCI packages.
	PackageTypeOCI PackageType = "oci"
	// PackageTypeDEB is the type for DEB packages.
	PackageTypeDEB PackageType = "deb"
	// PackageTypeRPM is the type for RPM packages.
	PackageTypeRPM PackageType = "rpm"
	// PackageTypeMSI is the type for MSI packages.
	PackageTypeMSI PackageType = "msi"
	// PackageTypeDMG is the type for the macOS .dmg (and the .pkg it ships).
	PackageTypeDMG PackageType = "dmg"
)

// Manager is the service manager a unit belongs to.
type Manager string

// Service managers.
const (
	Systemd  Manager = "systemd"
	Procmgr  Manager = "procmgr"
	Upstart  Manager = "upstart"
	Sysvinit Manager = "sysvinit"
	Launchd  Manager = "launchd"
	SCM      Manager = "scm"
)

// Placeholders of the Windows processes.d entries, replaced by the roots only known at install time.
const (
	InstallRootPlaceholder = "__INSTALL_ROOT__"
	EtcRootPlaceholder     = "__ETC_ROOT__"
	PackageRootPlaceholder = "__PACKAGE_ROOT__"
)

// Unit is a registry entry.
type Unit struct {
	// files holds the rendered unit. It is nil when the installer does not write the unit itself
	// (scripts shipped by the OS package, services created by the MSI...).
	files   fs.FS
	manager Manager
	name    string
	// variant distinguishes two contents installed under the same manager and name.
	variant string
}

// New returns a unit whose rendered files are read from files.
func New(files fs.FS, manager Manager, name, variant string) Unit {
	return Unit{files: files, manager: manager, name: name, variant: variant}
}

// ServiceName returns the installed name of the stable or experiment unit.
func (u Unit) ServiceName(exp bool) string {
	if !exp {
		return u.name
	}
	if u.manager != Systemd && u.manager != Procmgr {
		return u.name + "-exp"
	}
	ext := path.Ext(u.name)
	return strings.TrimSuffix(u.name, ext) + "-exp" + ext
}

// Content returns the unit file installed for pkg.
func (u Unit) Content(pkg PackageType, exp bool) ([]byte, error) {
	if u.files == nil {
		return nil, fmt.Errorf("%s is not written by the installer", u.name)
	}
	content, err := fs.ReadFile(u.files, u.embeddedPath(pkg, exp))
	if err != nil || u.manager != Procmgr {
		return content, err
	}
	return resolvePlaceholders(content, paths.DatadogProgramFilesDir, paths.DatadogDataDir, resolvedPackageRoot(exp)), nil
}

// Write atomically writes the unit file installed for pkg.
func (u Unit) Write(pkg PackageType, exp bool) error {
	content, err := u.Content(pkg, exp)
	if err != nil {
		return err
	}
	dest, err := u.Path(pkg, exp)
	if err != nil {
		return err
	}
	return writeFile(dest, content, u.manager == Launchd)
}

// Remove removes the unit file installed for pkg. A missing file is not an error, and a symlinked
// directory is never followed.
func (u Unit) Remove(pkg PackageType, exp bool) error {
	dest, err := u.Path(pkg, exp)
	if err != nil {
		return err
	}
	return removeFile(dest)
}

// Fields returns the units held by the fields of the given registry tables, in declaration order.
func Fields(tables ...any) []Unit {
	var all []Unit
	for _, table := range tables {
		v := reflect.ValueOf(table)
		for i := range v.NumField() {
			all = append(all, v.Field(i).Interface().(Unit))
		}
	}
	return all
}

func (u Unit) embeddedPath(pkg PackageType, exp bool) string {
	switch u.manager {
	case Procmgr:
		return path.Join("gen", "pm", "processes.d", u.name)
	case Launchd:
		return path.Join("gen", "launchd", u.ServiceName(exp)+".plist")
	default:
		return path.Join("gen", "sd", systemdFlavor(pkg), u.variant, u.ServiceName(exp))
	}
}

// systemdFlavor selects the rendering matching the package paths and the host capabilities.
func systemdFlavor(pkg PackageType) string {
	flavor := "deb"
	if pkg == PackageTypeOCI {
		flavor = "oci"
	}
	if !ambientCapabilitiesSupported() {
		flavor += "nc"
	}
	return flavor
}

func ambientCapabilitiesSupported() bool {
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		log.Errorf("failed to check if ambient capabilities are supported: %v", err)
		return true
	}
	return strings.Contains(string(status), "CapAmb:")
}

// Path returns where the unit file is installed for pkg.
func (u Unit) Path(pkg PackageType, exp bool) (string, error) {
	switch u.manager {
	case Systemd:
		switch pkg {
		case PackageTypeOCI:
			return filepath.Join("/etc/systemd/system", u.ServiceName(exp)), nil
		case PackageTypeDEB:
			return filepath.Join("/lib/systemd/system", u.ServiceName(exp)), nil
		case PackageTypeRPM:
			return filepath.Join("/usr/lib/systemd/system", u.ServiceName(exp)), nil
		}
	case Procmgr:
		if root := packageRoot(pkg, exp); root != "" {
			return filepath.Join(root, "processes.d", u.name), nil
		}
	case Launchd:
		return filepath.Join("/Library/LaunchDaemons", u.ServiceName(exp)+".plist"), nil
	}
	return "", fmt.Errorf("%s has no %s location for %s packages", u.name, u.manager, pkg)
}

// packageRoot is the directory the Agent package is installed in.
func packageRoot(pkg PackageType, exp bool) string {
	switch pkg {
	case PackageTypeOCI:
		return ociPackageRoot(exp)
	case PackageTypeDEB, PackageTypeRPM:
		return "/opt/datadog-agent"
	case PackageTypeDMG:
		return filepath.Dir(paths.AgentConfigDir)
	case PackageTypeMSI:
		return paths.DatadogProgramFilesDir
	}
	return ""
}

func ociPackageRoot(exp bool) string {
	if exp {
		return filepath.Join(paths.PackagesPath, "datadog-agent", "experiment")
	}
	return filepath.Join(paths.PackagesPath, "datadog-agent", "stable")
}

// resolvedPackageRoot resolves the stable or experiment link, so a processes.d entry keeps naming
// the version it was written for.
func resolvedPackageRoot(exp bool) string {
	root := ociPackageRoot(exp)
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		return resolved
	}
	return root
}

func resolvePlaceholders(content []byte, installRoot, etcRoot, packageRoot string) []byte {
	return []byte(strings.NewReplacer(
		InstallRootPlaceholder, yamlSingleQuoted(installRoot),
		EtcRootPlaceholder, yamlSingleQuoted(etcRoot),
		PackageRootPlaceholder, yamlSingleQuoted(packageRoot),
	).Replace(string(content)))
}

// yamlSingleQuoted escapes a root for the single-quoted YAML scalars holding the placeholders.
func yamlSingleQuoted(root string) string {
	return strings.ReplaceAll(filepath.ToSlash(filepath.Clean(root)), "'", "''")
}

// writeFile atomically writes dest. rootOwned asserts root:wheel ownership, which launchd expects
// of a LaunchDaemon; failing to set it is only a warning, as it is when running unprivileged.
func writeFile(dest string, content []byte, rootOwned bool) error {
	dir, name := filepath.Split(dest)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create %s: %w", dir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	// The temporary name ends with neither .yaml nor a unit suffix, so no manager loads it.
	tmp := "." + name + ".tmp"
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return fmt.Errorf("failed to create %s: %w", filepath.Join(dir, tmp), err)
	}
	_, err = f.Write(content)
	if err == nil {
		err = f.Chmod(0644)
	}
	if err == nil && rootOwned {
		if chownErr := f.Chown(0, 0); chownErr != nil {
			log.Warnf("could not set root:wheel ownership on %s: %v", dest, chownErr)
		}
	}
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		err = root.Rename(tmp, name)
	}
	if err != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("failed to write %s: %w", dest, err)
	}
	return nil
}

func removeFile(dest string) error {
	root, err := openRealDir(filepath.Dir(dest))
	if root == nil {
		return err
	}
	defer root.Close()
	if err := root.Remove(filepath.Base(dest)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("failed to remove %s: %w", dest, err)
	}
	return nil
}

func openRealDir(dir string) (*os.Root, error) {
	fi, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return nil, nil
	}
	return os.OpenRoot(dir)
}
