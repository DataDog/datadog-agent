// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package software

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Registry value names from Windows Registry
const (
	// displayName is the friendly name of the software
	displayName = "DisplayName"
	// displayVersion is the version string of the software
	displayVersion  = "DisplayVersion"
	installLocation = "InstallLocation"
	versionField    = "Version"
	// displayIcon, uninstallString and quietUninstallString name files of the
	// product; they are not sent but feed Entry.uninstallFiles.
	displayIcon          = "DisplayIcon"
	uninstallString      = "UninstallString"
	quietUninstallString = "QuietUninstallString"
)

// Registry-specific property names
var registryPropertiesToFetch = []string{
	displayName,
	publisher,
	displayVersion,
	installLocation,
	versionMajor,
	versionMinor,
	installDate,
	versionField,
	displayIcon,
	uninstallString,
	quietUninstallString,
}

// ProfileList registry constants
const (
	profileListKey        = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList`
	profileImagePathValue = "ProfileImagePath"
)

// Helper value to indicate we want all entries from the registry
const wantAll = -1

// RegistryCollector implements Collector for Windows Registry
type registryCollector struct{}

// Collect returns a list of product codes to software entries from HKLM registry (both 64-bit and 32-bit views)
// Warnings are returned for any issues encountered during collection but didn't prevent the collection of other entries.
// Errors are returned for critical failures that prevent the collector from functioning properly.
func (rc *registryCollector) Collect() ([]*Entry, []*Warning, error) {
	var results []*Entry
	var warnings []*Warning

	// For HKLM, 32-bit software is in Wow6432Node
	hklmPaths := []struct {
		root   registry.Key
		subkey string
		view   uint32
	}{
		{registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`, registry.WOW64_64KEY},
		{registry.LOCAL_MACHINE, `SOFTWARE\Wow6432Node\Microsoft\Windows\CurrentVersion\Uninstall`, registry.WOW64_32KEY},
	}

	// For HKCU/HKU, there's no Wow6432Node - use the same path with different views
	hkuPaths := []struct {
		subkey string
		view   uint32
	}{
		{`SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`, registry.WOW64_64KEY},
		{`SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`, registry.WOW64_32KEY},
	}

	// 1. Global (HKLM)
	for _, p := range hklmPaths {
		entries, warns := collectFromKey(p.root, p.subkey, p.view)
		warnings = append(warnings, warns...)
		results = append(results, entries...)
	}

	// 2. All loaded user hives (HKU)
	hku, err := registry.OpenKey(registry.USERS, "", registry.READ)
	var loadedUserSids []string
	if err == nil {
		// We intentionally ignore the Close error here as it's unlikely to fail
		// and there's not much we can do about it in a defer
		defer func() { _ = hku.Close() }()
		loadedUserSids, _ = hku.ReadSubKeyNames(wantAll)
		for _, sid := range loadedUserSids {
			// Only collect user hives for regular users, not system accounts
			if !strings.HasPrefix(sid, "S-1-5-21-") {
				continue
			}
			for _, p := range hkuPaths {
				entries, warns := collectFromKey(registry.USERS, sid+`\`+p.subkey, p.view)
				warnings = append(warnings, warns...)
				for _, entry := range entries {
					entry.UserSID = sid
					results = append(results, entry)
				}
			}
		}
	} else {
		// If we can't open HKU, log a warning but continue with the rest of the collection
		warnings = append(warnings, warnf("failed to open HKU key: %v", err))
	}

	// 3. All unmounted user hives (discovered via ProfileList registry)
	userProfiles, profileWarns, err := getUserProfilesFromRegistry()
	if err != nil {
		return results, warnings, err
	}
	warnings = append(warnings, profileWarns...)

	for _, profile := range userProfiles {
		// Skip if this profile is already loaded in HKU
		if slices.Contains(loadedUserSids, profile.SID) {
			continue
		}

		// Try to mount and collect from the user's NTUSER.DAT
		ntuser := filepath.Join(profile.ProfilePath, "NTUSER.DAT")
		if _, err = os.Stat(ntuser); err == nil {
			if err = mountHive(ntuser); err == nil {
				for _, p := range hkuPaths {
					entries, warns := collectFromKey(registry.USERS, `temp\`+p.subkey, p.view)
					warnings = append(warnings, warns...)
					for _, entry := range entries {
						entry.UserSID = profile.SID
						results = append(results, entry)
					}
				}
				err = unmountHive()
				if err != nil {
					return nil, warnings, err
				}
			} else {
				warnings = append(warnings, warnf("failed to mount hive for profile %s: %v", profile.SID, err))
			}
		}
	}

	return results, warnings, nil
}

// UserProfile represents a user profile entry from the ProfileList registry
type UserProfile struct {
	SID         string
	ProfilePath string
}

// getUserProfilesFromRegistry reads user profiles from HKLM\SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList
func getUserProfilesFromRegistry() ([]UserProfile, []*Warning, error) {
	var profiles []UserProfile
	var warnings []*Warning

	profileList, err := registry.OpenKey(registry.LOCAL_MACHINE, profileListKey, registry.READ)
	if err != nil {
		return profiles, warnings, fmt.Errorf("failed to open ProfileList list: %v", err)
	}
	defer func() { _ = profileList.Close() }()

	sidKeys, err := profileList.ReadSubKeyNames(wantAll)
	if err != nil {
		return profiles, warnings, fmt.Errorf("failed to read ProfileList subkeys: %v", err)
	}

	for _, sid := range sidKeys {
		// Only process regular user accounts (S-1-5-21-*), skip system accounts
		if !strings.HasPrefix(sid, "S-1-5-21-") {
			continue
		}

		sidKey, err := registry.OpenKey(profileList, sid, registry.READ)
		if err != nil {
			warnings = append(warnings, warnf("failed to open profile key for SID %s: %v", sid, err))
			continue
		}

		profilePath, _, err := sidKey.GetStringValue(profileImagePathValue)
		_ = sidKey.Close()

		if err != nil {
			warnings = append(warnings, warnf("failed to read ProfileImagePath for SID %s: %v", sid, err))
			continue
		}

		if profilePath != "" {
			profiles = append(profiles, UserProfile{
				SID:         sid,
				ProfilePath: profilePath,
			})
		}
	}

	return profiles, warnings, nil
}

func getKeyLastWriteTime(key registry.Key) (string, error) {
	var ft syscall.Filetime
	err := syscall.RegQueryInfoKey(
		syscall.Handle(key),
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
		&ft,
	)
	if err != nil {
		return "", err
	}
	// Convert FILETIME to time.Time
	return time.Unix(0, ft.Nanoseconds()).UTC().Format(time.RFC3339Nano), nil
}

// Helper to collect from a given root key and subkey
func collectFromKey(root registry.Key, subkey string, view uint32) ([]*Entry, []*Warning) {
	var results []*Entry
	var warnings []*Warning

	key, err := registry.OpenKey(root, subkey, registry.READ|view)
	if err != nil {
		warnings = append(warnings, warnf("failed to open registry key %s: %v", subkey, err))
		return nil, warnings
	}
	defer func() { _ = key.Close() }()
	subkeys, err := key.ReadSubKeyNames(wantAll)
	if err != nil {
		warnings = append(warnings, warnf("failed to read subkeys from %s: %v", subkey, err))
		return nil, warnings
	}
	for _, skey := range subkeys {
		sk, err := registry.OpenKey(key, skey, registry.READ|view)
		if err != nil {
			warnings = append(warnings, warnf("failed to open subkey %s: %v", skey, err))
			continue
		}
		properties := make(map[string]string)
		for _, field := range registryPropertiesToFetch {
			val, _, err := sk.GetStringValue(field)
			if err == nil && val != "" {
				properties[field] = val
			}
		}
		if name, ok := properties[displayName]; ok && name != "" {
			// Use the subkey name as the product code
			properties[msiProductCode] = skey
			// Format the timestamp to something the backend will understand
			date, err := convertTimestamp(properties[installDate])
			if err != nil {
				// Windows will pull the registry key creation date when no InstallDate is present
				// If err, date will be blank ""
				date, _ = getKeyLastWriteTime(sk)
			}
			entry := &Entry{
				DisplayName: name,
				Version:     trimVersion(properties[displayVersion]),
				InstallDate: date,
				Source:      softwareTypeDesktop,
				Publisher:   properties[publisher],
				ProductCode: properties[msiProductCode],
				Status:      "installed",
				Is64Bit:     view == registry.WOW64_64KEY,
				InstallPath: properties[installLocation],

				uninstallFiles: uninstallKeyFiles(properties),
			}
			results = append(results, entry)
		}
		// We intentionally ignore Close errors as:
		// 1. The key was successfully read (if we got this far)
		// 2. Even if Close fails, Windows will clean up the handle when the process exits
		// 3. A Close error wouldn't invalidate the data we've already read
		_ = sk.Close()
	}
	return results, warnings
}

// uninstallKeyFiles returns the files named by the DisplayIcon value and by both
// uninstall commands of an uninstall key, as stored: GetStringValue does not
// expand REG_EXPAND_SZ values, and a per-user value must be expanded for its user,
// which the additional paths scan does.
func uninstallKeyFiles(properties map[string]string) []string {
	var files []string
	for _, file := range []string{
		iconFilePath(properties[displayIcon]),
		commandExecutable(properties[uninstallString]),
		commandExecutable(properties[quietUninstallString]),
	} {
		if file != "" {
			files = append(files, file)
		}
	}
	return files
}

// Mounts a user's NTUSER.DAT hive under HKU\temp, returns error if unsuccessful
func mountHive(hivePath string) error {
	ret := regLoadKey(hivePath)
	if !errors.Is(ret, windows.ERROR_SUCCESS) {
		return fmt.Errorf("failed to load registry hive %s: %w", hivePath, ret)
	}
	return nil
}

// Unmounts HKU\temp
func unmountHive() error {
	ret := regUnloadKey()
	if !errors.Is(ret, windows.ERROR_SUCCESS) {
		return fmt.Errorf("failed to unload HKU\\temp: %w", ret)
	}
	return nil
}
