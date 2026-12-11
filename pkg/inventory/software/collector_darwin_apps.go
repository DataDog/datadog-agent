// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package software

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// applicationsCollector collects software from /Applications directory
type applicationsCollector struct{}

// userAppDir represents a user's Applications directory with associated metadata
type userAppDir struct {
	path     string // Full path to the Applications directory
	username string // Username (empty for system-wide /Applications)
}

// getLocalUsers returns a list of local user home directories by scanning /Users/
// It filters out system directories like Shared, Guest, and hidden directories.
func getLocalUsers() ([]string, []*Warning) {
	var users []string
	var warnings []*Warning

	entries, err := os.ReadDir("/Users")
	if err != nil {
		warnings = append(warnings, warnf("failed to read /Users directory: %v", err))
		return users, warnings
	}

	for _, entry := range entries {
		if !entry.IsDir() || !isLocalUserDirName(entry.Name()) {
			continue
		}

		userPath := filepath.Join("/Users", entry.Name())
		users = append(users, userPath)
	}

	return users, warnings
}

// isLocalUserDirName reports whether a directory directly under /Users is a real
// user home directory rather than a hidden or shared system directory.
func isLocalUserDirName(name string) bool {
	return name != "" && !strings.HasPrefix(name, ".") && name != "Shared" && name != "Guest"
}

// appPkgLookup holds info needed for PKG install source lookup
type appPkgLookup struct {
	entry   *Entry
	appPath string
}

// populatePkgInfoFromIndex looks up PKG install source for each app using
// the BOM-derived reverse index, avoiding per-app subprocess spawning.
func populatePkgInfoFromIndex(items []appPkgLookup) {
	if len(items) == 0 {
		return
	}

	idx := getGlobalAppToPkgIndex()
	for i := range items {
		if pkgID := idx.lookupPkgForApp(items[i].appPath); pkgID != "" {
			items[i].entry.InstallSource = installSourcePkg
			items[i].entry.PkgID = pkgID
		}
	}
}

// Collect scans the /Applications directory recursively for installed applications.
// This includes apps in subdirectories like /Applications/SentinelOne/SentinelOne Extensions.app
// It also scans ~/Applications for all local users on the system.
func (c *applicationsCollector) Collect() ([]*Entry, []*Warning, error) {

	var entries []*Entry
	var warnings []*Warning
	var itemsForPublisher []entryWithPath
	var itemsForPkgLookup []appPkgLookup

	// Build list of application directories to scan
	appDirs := []userAppDir{
		{path: "/Applications", username: ""},                  // System-wide applications
		{path: "/System/Applications", username: ""},           // Apple system applications
		{path: "/System/Applications/Utilities", username: ""}, // Apple system utilities
	}

	// Get all local users and add their ~/Applications directories
	localUsers, userWarnings := getLocalUsers()
	warnings = append(warnings, userWarnings...)

	for _, userHome := range localUsers {
		username := filepath.Base(userHome)
		userAppsPath := filepath.Join(userHome, "Applications")

		// Check if the user's Applications directory exists and is accessible
		if info, err := os.Stat(userAppsPath); err == nil && info.IsDir() {
			appDirs = append(appDirs, userAppDir{path: userAppsPath, username: username})
		}
		// If directory doesn't exist or can't be accessed, silently skip
		// (most users won't have ~/Applications)
	}

	for _, appDir := range appDirs {
		// Capture username for this directory (used in closure below)
		currentUsername := appDir.username

		// Use WalkDir for recursive scanning to find .app bundles in subdirectories
		// e.g., /Applications/SentinelOne/SentinelOne Extensions.app
		err := filepath.WalkDir(appDir.path, func(appPath string, d fs.DirEntry, err error) error {
			if err != nil {
				// Skip directories we can't access
				return nil
			}

			// Only process .app bundles (directories ending in .app)
			if !d.IsDir() || !strings.HasSuffix(d.Name(), ".app") {
				return nil
			}

			entry, plistData, warning := buildAppBundleEntry(context.Background(), appPath, currentUsername)
			if warning != nil {
				warnings = append(warnings, warning)
			}
			if entry != nil {
				entries = append(entries, entry)
				itemsForPublisher = append(itemsForPublisher, entryWithPath{entry: entry, path: appPath, plistData: plistData})

				// Queue for parallel pkgutil lookup if needed
				if appNeedsPkgLookup(entry) {
					itemsForPkgLookup = append(itemsForPkgLookup, appPkgLookup{entry: entry, appPath: appPath})
				}
			}

			// Skip descending into the .app bundle (it's a bundle, not a folder to scan)
			return fs.SkipDir
		})

		if err != nil {
			warnings = append(warnings, warnf("failed to scan directory %s: %v", appDir.path, err))
		}
	}

	// Populate PKG install source from BOM-derived reverse index (zero subprocesses)
	populatePkgInfoFromIndex(itemsForPkgLookup)

	// Populate publisher info in parallel using Info.plist extraction
	populatePublishersParallel(itemsForPublisher)

	return entries, warnings, nil
}

// bundleVersion returns the version in an Info.plist: CFBundleShortVersionString,
// falling back to CFBundleVersion.
func bundleVersion(plistData map[string]string) string {
	if version := plistData["CFBundleShortVersionString"]; version != "" {
		return version
	}
	return plistData["CFBundleVersion"]
}

// buildAppBundleEntry builds the entry for one .app bundle from its Info.plist.
// It returns a nil entry when the directory is not a valid bundle. Publisher and
// PKG install source are filled in later, in bulk, by the caller.
func buildAppBundleEntry(ctx context.Context, appPath, username string) (*Entry, map[string]string, *Warning) {
	infoPlistPath := filepath.Join(appPath, "Contents", "Info.plist")

	// Check if Info.plist exists (valid app bundle)
	if _, err := os.Stat(infoPlistPath); os.IsNotExist(err) {
		return nil, nil, nil
	}

	plistData, err := readPlistFileContext(ctx, infoPlistPath)
	if err != nil {
		return nil, nil, warnf("failed to read Info.plist for %s: %v", filepath.Base(appPath), err)
	}

	// Get display name (prefer CFBundleDisplayName, fall back to CFBundleName)
	displayName := plistData["CFBundleDisplayName"]
	if displayName == "" {
		displayName = plistData["CFBundleName"]
	}
	if displayName == "" {
		// Use the app bundle name without .app extension
		displayName = strings.TrimSuffix(filepath.Base(appPath), ".app")
	}

	version := bundleVersion(plistData)

	// Get install date from file modification time
	var installDate string
	if info, err := os.Stat(appPath); err == nil {
		installDate = info.ModTime().UTC().Format(time.RFC3339)
	}

	// Determine the software type and installation source
	// Priority: 1) System app, 2) Mac App Store, 3) PKG installer, 4) Manual (drag-and-drop)
	source := softwareTypeApp
	installSource := installSourceManual

	// Check if this is an Apple system app (from /System/Applications)
	if strings.HasPrefix(appPath, "/System/Applications/") {
		source = softwareTypeSystemApp
		installSource = "" // System apps are pre-installed, no install source
	} else {
		// Check if this is a Mac App Store app by looking for _MASReceipt folder
		// MAS apps store their receipt inside the bundle, not in /var/db/receipts
		masReceiptPath := filepath.Join(appPath, "Contents", "_MASReceipt", "receipt")
		if _, err := os.Stat(masReceiptPath); err == nil {
			source = softwareTypeMAS
			installSource = installSourceMAS
		}
	}

	// Check bundle integrity
	status := statusInstalled
	brokenReason := checkAppBundleIntegrity(appPath, plistData)
	if brokenReason != "" {
		status = statusBroken
	}

	return &Entry{
		DisplayName:   displayName,
		Version:       version,
		InstallDate:   installDate,
		Source:        source,
		ProductCode:   plistData["CFBundleIdentifier"],
		Status:        status,
		BrokenReason:  brokenReason,
		Is64Bit:       runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64",
		InstallSource: installSource,
		InstallPath:   appPath,
		UserSID:       username, // Set username for per-user apps (empty for system-wide)
	}, plistData, nil
}

// appNeedsPkgLookup reports whether the PKG receipt index can tell how the app was
// installed. Apple system apps are pre-installed.
func appNeedsPkgLookup(e *Entry) bool {
	return e.Source != softwareTypeSystemApp
}
