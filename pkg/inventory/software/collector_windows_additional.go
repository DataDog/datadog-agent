// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package software

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/DataDog/datadog-agent/pkg/util/winutil"
)

const installerUserData = `SOFTWARE\Microsoft\Windows\CurrentVersion\Installer\UserData`

func newPlatformPathScanner(existing []Entry, deadline time.Time) pathScanner {
	profiles, _, _ := getUserProfilesFromRegistry()
	return newWindowsPathScanner(existing, profiles, deadline)
}

func newWindowsPathScanner(existing []Entry, profiles []UserProfile, deadline time.Time) *windowsPathScanner {
	s := &windowsPathScanner{
		existing:     existing,
		deadline:     deadline,
		profileSIDs:  make(map[string]string),
		profilePaths: make(map[string]string),
	}
	for _, p := range profiles {
		// ProfileImagePath is a REG_EXPAND_SZ value, such as %SystemDrive%\Users\alice.
		path := p.ProfilePath
		if expanded, err := registry.ExpandString(path); err == nil {
			path = expanded
		}
		s.profileSIDs[windowsDirKey(path)] = p.SID
		s.profilePaths[p.SID] = path
	}
	for _, e := range existing {
		if key := windowsDirKey(s.expand(e.InstallPath, e.UserSID)); isSpecificWindowsDir(key) {
			s.installDirs = append(s.installDirs, key)
		}
	}
	return s
}

// windowsPathScanner applies the Windows rules: only .exe files with a PE header
// are reported, reparse points are never followed, and an executable that belongs to
// a product the uninstall registry already lists is skipped.
type windowsPathScanner struct {
	existing []Entry
	deadline time.Time
	// installDirs holds the specific InstallLocation directories of existing entries.
	installDirs []string

	productOnce sync.Once
	// productDirs holds the directories of DisplayIcon and uninstaller executables.
	productDirs []string

	msiOnce sync.Once
	msiDirs []string

	profileSIDs  map[string]string // profile directory key -> SID
	profilePaths map[string]string // SID -> profile directory
}

// expand expands the environment variables of a REG_EXPAND_SZ value from the hive
// of the user with this SID, or from HKLM when sid is empty. system-probe runs as
// LocalSystem, whose own profile variables point at the system profile.
func (s *windowsPathScanner) expand(value, sid string) string {
	if !strings.Contains(value, "%") {
		return value
	}
	value = expandProfileVariables(value, s.profilePaths[sid])
	if expanded, err := registry.ExpandString(value); err == nil {
		return expanded
	}
	return value
}

func (s *windowsPathScanner) isBundle(string) bool {
	return false
}

func (s *windowsPathScanner) bundleEntry(string) (*Entry, *Warning) {
	return nil, nil
}

func (s *windowsPathScanner) candidate(path string, _ fs.FileInfo) bool {
	return strings.EqualFold(filepath.Ext(path), ".exe")
}

func (s *windowsPathScanner) executableEntry(path string, info fs.FileInfo) *Entry {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	is64Bit, ok := parsePEExecutable(f)
	_ = f.Close()
	if !ok {
		return nil
	}
	return &Entry{
		DisplayName: filepath.Base(path),
		ProductCode: strings.ToLower(path),
		InstallDate: info.ModTime().UTC().Format(time.RFC3339),
		Source:      softwareTypeDesktop,
		Status:      "installed",
		Is64Bit:     is64Bit,
		InstallPath: path,
		UserSID:     s.userSID(path),
	}
}

func (s *windowsPathScanner) ownedByPath(resolvedPath string, _ bool) bool {
	key := windowsDirKey(resolvedPath)
	if underAnyDir(key, s.installDirs) || isAppxPackagePath(key) || isSetupCachePath(key) {
		return true
	}
	s.productOnce.Do(s.loadProductDirs)
	return underAnyDir(key, s.productDirs)
}

// owned checks the file owner, then the MSI components, which are only read when
// an executable is not claimed otherwise.
func (s *windowsPathScanner) owned(resolvedPath string) bool {
	if ownedByTrustedInstaller(resolvedPath, windows.GetNamedSecurityInfo) {
		return true
	}
	s.msiOnce.Do(s.loadMsiDirs)
	return underAnyDir(windowsDirKey(resolvedPath), s.msiDirs)
}

func (s *windowsPathScanner) key(path string) string {
	return strings.ToLower(path)
}

func (s *windowsPathScanner) followFileLinks() bool {
	return false
}

// descend always allows the walk: junctions and mount points are reparse points,
// which the walk already skips, so it cannot cross onto another volume.
func (s *windowsPathScanner) descend(_, _ fs.FileInfo) bool {
	return true
}

func (s *windowsPathScanner) accessWarning(path string, err error) *Warning {
	return warnf("additional path %s: %v", path, err)
}

func (s *windowsPathScanner) close() {}

// finish reads the version resource of the reported executables only, until
// deadline.
func (s *windowsPathScanner) finish(entries []*Entry, deadline time.Time) int {
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	for i, e := range entries {
		path := e.InstallPath
		info, ok := readBefore(ctx.Done(), &metadataReadInFlight, func() *winutil.FileVersionInfo {
			info, err := winutil.GetFileVersionInfoStrings(path)
			if err != nil {
				return nil
			}
			return &info
		})
		if !ok {
			return len(entries) - i
		}
		if info == nil {
			continue
		}
		e.Version = strings.TrimSpace(info.FileVersion)
		if e.Version == "" {
			e.Version = info.FileVersionNumeric
		}
		e.Publisher = strings.TrimSpace(info.CompanyName)
	}
	return 0
}

// trustedInstallerSID is NT SERVICE\TrustedInstaller, the owner Windows servicing
// gives to the files of Windows components such as Defender or Media Player.
var trustedInstallerSID, _ = windows.StringToSid("S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464")

// ownedByTrustedInstaller reports whether the file is part of Windows, which the OS
// collector already reports. Installers of other software do not set this owner.
func ownedByTrustedInstaller(
	path string,
	getSecurityInfo func(string, windows.SE_OBJECT_TYPE, windows.SECURITY_INFORMATION) (*windows.SECURITY_DESCRIPTOR, error),
) bool {
	if trustedInstallerSID == nil {
		return false
	}
	sd, err := getSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	return err == nil && owner != nil && owner.Equals(trustedInstallerSID)
}

func (s *windowsPathScanner) userSID(path string) string {
	return windowsProfileSID(path, s.profileSIDs)
}

// expired reports whether the scan deadline has passed. A zero deadline never
// passes.
func (s *windowsPathScanner) expired() bool {
	return !s.deadline.IsZero() && time.Now().After(s.deadline)
}

// loadProductDirs keeps the specific, existing directories of the DisplayIcon and
// uninstaller files that the registry collector read for the existing entries.
// As with MSI components, matching the directory also covers helpers and updaters
// not named in the registry. A custom shared directory can hide unrelated tools
// even after isSpecificWindowsDir excludes known shared roots.
func (s *windowsPathScanner) loadProductDirs() {
	seen := make(map[string]struct{})
	for _, e := range s.existing {
		for _, file := range e.uninstallFiles {
			file = s.expand(file, e.UserSID)
			// A bare name such as MsiExec.exe, which every MSI product uses, names no directory.
			if !filepath.IsAbs(file) {
				continue
			}
			key := windowsDirKey(filepath.Dir(file))
			if _, ok := seen[key]; ok || !isSpecificWindowsDir(key) {
				continue
			}
			seen[key] = struct{}{}
			if s.expired() {
				return
			}
			if info, err := os.Stat(key); err == nil && info.IsDir() {
				s.productDirs = append(s.productDirs, key)
			}
		}
	}
}

// msiProducts returns the packed product codes of the existing desktop entries.
// Products with an InstallLocation are included: an MSI product can also place
// files outside it.
func (s *windowsPathScanner) msiProducts() map[string]struct{} {
	wanted := make(map[string]struct{})
	for _, e := range s.existing {
		if e.Source != softwareTypeDesktop {
			continue
		}
		if packed := packMsiGUID(e.ProductCode); packed != "" {
			wanted[packed] = struct{}{}
		}
	}
	return wanted
}

// loadMsiDirs resolves, for each MSI product, the directories that hold its
// component files, and keeps the specific, existing minimal ones. It keeps none if
// the scan deadline passes during the read: the walk stops there anyway.
func (s *windowsPathScanner) loadMsiDirs() {
	wanted := s.msiProducts()
	if len(wanted) == 0 {
		return
	}
	base, err := registry.OpenKey(registry.LOCAL_MACHINE, installerUserData, registry.READ|registry.WOW64_64KEY)
	if err != nil {
		return
	}
	defer func() { _ = base.Close() }()
	if s.expired() {
		return
	}
	sids, err := base.ReadSubKeyNames(wantAll)
	if err != nil {
		return
	}

	dirsByProduct := make(map[string]map[string]struct{})
	for _, sid := range sids {
		components, err := registry.OpenKey(base, sid+`\Components`, registry.READ|registry.WOW64_64KEY)
		if err != nil {
			continue
		}
		// The listing is a bulk read: about 110,000 keys for the system SID.
		if s.expired() {
			_ = components.Close()
			return
		}
		names, err := components.ReadSubKeyNames(wantAll)
		if err != nil {
			_ = components.Close()
			continue
		}
		for i, name := range names {
			if i%1024 == 0 && s.expired() {
				_ = components.Close()
				return
			}
			component, err := registry.OpenKey(components, name, registry.READ|registry.WOW64_64KEY)
			if err != nil {
				continue
			}
			products, err := component.ReadValueNames(wantAll)
			if err == nil {
				for _, packed := range products {
					if _, ok := wanted[packed]; !ok {
						continue
					}
					file, _, err := component.GetStringValue(packed)
					if err != nil || len(file) < 3 || file[1] != ':' || file[2] != '\\' {
						continue
					}
					// Broad folders are dropped before the reduction to minimal
					// folders: folder components such as C:\Program Files\ would
					// otherwise absorb the product's own folder.
					dir := windowsDirKey(filepath.Dir(file))
					if !isSpecificWindowsDir(dir) {
						continue
					}
					if dirsByProduct[packed] == nil {
						dirsByProduct[packed] = make(map[string]struct{})
					}
					dirsByProduct[packed][dir] = struct{}{}
				}
			}
			_ = component.Close()
		}
		_ = components.Close()
	}

	seen := make(map[string]struct{})
	for _, dirs := range dirsByProduct {
		minimal := minimalWindowsDirs(dirs)
		if len(minimal) > maxScatteredMsiDirs {
			continue
		}
		for _, dir := range minimal {
			if s.expired() {
				s.msiDirs = nil
				return
			}
			if _, ok := seen[dir]; ok {
				continue
			}
			seen[dir] = struct{}{}
			if info, err := os.Stat(dir); err == nil && info.IsDir() {
				s.msiDirs = append(s.msiDirs, dir)
			}
		}
	}
}

func underAnyDir(key string, dirs []string) bool {
	for _, dir := range dirs {
		if isUnderDir(key, dir) {
			return true
		}
	}
	return false
}
