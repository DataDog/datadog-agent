// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package packages

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/symlink"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Throwaway experiment: a versioned macOS layout.
//
// The build bakes /opt/datadog-packages/datadog-agent/<version> into the binaries, and the .pkg lays
// its payload down in /opt/datadog-packages/tmp/datadog-agent-<version>. The pkg postinstall runs
// the staged installer with stagedTreeEnv set, and the post-install registers the staged tree as
// the stable package before the usual set-up. An OCI install registers the tree itself (a layer
// with the tree), or carries the notarized .pkg (a layer with only the .pkg), which is installed
// with the macOS installer and registers itself the same way.

// stagedTreeEnv names the staged payload the pkg postinstall hands to the post-install.
const stagedTreeEnv = "DD_DMG_STAGED_TREE"

// postInstallOCI sets up an Agent installed from an OCI package.
func postInstallOCI(ctx HookContext) error {
	stable := filepath.Join(packagesRoot, ctx.Package, "stable")
	pkgs, err := filepath.Glob(filepath.Join(stable, "*.pkg"))
	if err != nil {
		return err
	}
	if len(pkgs) == 1 {
		out, err := hostCommand(ctx, "/usr/sbin/installer", "-pkg", pkgs[0], "-target", "/")
		if err != nil {
			return fmt.Errorf("failed to install %s: %w: %s", pkgs[0], err, out)
		}
		return nil
	}
	if err := useVersionedTree(ctx, defaultDmgLayout, stable); err != nil {
		return err
	}
	return postInstallDMG(ctx)
}

// registerStagedTree moves the payload the pkg staged into the package repository and makes it
// the stable package.
func registerStagedTree(ctx HookContext, layout dmgLayout, staged string) error {
	version := strings.TrimPrefix(filepath.Base(staged), ctx.Package+"-")
	root := filepath.Join(packagesRoot, ctx.Package)
	target := filepath.Join(root, version)
	if err := os.MkdirAll(root, 0755); err != nil {
		return err
	}
	switch onlyPkgs, err := holdsOnlyPkgs(target); {
	case os.IsNotExist(err):
		if err := os.Rename(staged, target); err != nil {
			return fmt.Errorf("failed to move %s to %s: %w", staged, target, err)
		}
	case err != nil:
		return err
	case onlyPkgs:
		// An OCI package carrying the .pkg: the tree goes next to it.
		entries, err := os.ReadDir(staged)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			dst := filepath.Join(target, entry.Name())
			if err := os.RemoveAll(dst); err != nil {
				return err
			}
			if err := os.Rename(filepath.Join(staged, entry.Name()), dst); err != nil {
				return fmt.Errorf("failed to move %s to %s: %w", entry.Name(), target, err)
			}
		}
		_ = os.Remove(staged)
	default:
		// The same version installed again.
		if err := os.RemoveAll(target); err != nil {
			return err
		}
		if err := os.Rename(staged, target); err != nil {
			return fmt.Errorf("failed to move %s to %s: %w", staged, target, err)
		}
	}
	stableLink := filepath.Join(root, "stable")
	if err := symlink.Set(stableLink, target); err != nil {
		return err
	}
	if err := symlink.Set(filepath.Join(root, "experiment"), stableLink); err != nil {
		return err
	}
	removeOtherVersions(root, "stable", "experiment", version)
	removeOtherVersions(filepath.Join(packagesRoot, "run", ctx.Package))
	return useVersionedTree(ctx, layout, stableLink)
}

// holdsOnlyPkgs reports whether dir holds nothing but .pkg files.
func holdsOnlyPkgs(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".pkg" {
			return false, nil
		}
	}
	return len(entries) > 0, nil
}

// removeOtherVersions removes every entry of dir but the ones named in keep.
func removeOtherVersions(dir string, keep ...string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Warnf("could not list %s: %v", dir, err)
		return
	}
	for _, entry := range entries {
		if slices.Contains(keep, entry.Name()) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			log.Warnf("could not remove %s: %v", entry.Name(), err)
		}
	}
}

// useVersionedTree points the install root's bin and embedded at the stable package, seeds the
// configuration directory from it, and copies the application to /Applications.
func useVersionedTree(ctx HookContext, layout dmgLayout, stable string) error {
	for _, name := range []string{"bin", "embedded"} {
		path := filepath.Join(layout.installDir, name)
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink == 0 {
			if err := os.RemoveAll(path); err != nil {
				return err
			}
		}
		if err := symlink.Set(path, filepath.Join(stable, name)); err != nil {
			return fmt.Errorf("failed to link %s: %w", path, err)
		}
	}
	if err := copyTree(filepath.Join(stable, "etc"), layout.confDir(), false); err != nil {
		log.Warnf("could not seed %s: %v", layout.confDir(), err)
	}
	src := filepath.Join(stable, layout.appName())
	if _, err := os.Stat(src); err != nil {
		// macOS Installer relocates the bundle to an existing copy with the same identifier.
		log.Warnf("no application in %s, leaving %s as it is: %v", stable, layout.applicationsDir, err)
		return nil
	}
	stopGUI(ctx, layout)
	app := filepath.Join(layout.applicationsDir, layout.appName())
	if err := os.RemoveAll(app); err != nil {
		return err
	}
	if out, err := hostCommand(ctx, "/usr/bin/ditto", src, app); err != nil {
		return fmt.Errorf("failed to copy the application: %w: %s", err, out)
	}
	return nil
}
