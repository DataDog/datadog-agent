// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package software

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Software types for macOS
const (
	// softwareTypeApp represents applications from /Applications
	softwareTypeApp = "app"
	// softwareTypeSystemApp represents Apple system applications from /System/Applications
	softwareTypeSystemApp = "system_app"
	// softwareTypePkg represents software installed via PKG installer
	softwareTypePkg = "pkg"
	// softwareTypeMAS represents applications from the Mac App Store
	softwareTypeMAS = "mas"
	// softwareTypeKext represents kernel extensions
	softwareTypeKext = "kext"
	// softwareTypeSysExt represents system extensions (modern replacement for kexts)
	softwareTypeSysExt = "sysext"
	// softwareTypeHomebrew represents software installed via Homebrew package manager
	softwareTypeHomebrew = "homebrew"
)

// Install source values for macOS applications
// These indicate how an application was installed on the system
const (
	// installSourcePkg indicates the app was installed via a .pkg installer package
	installSourcePkg = "pkg"
	// installSourceMAS indicates the app was installed from the Mac App Store
	installSourceMAS = "mas"
	// installSourceManual indicates the app was installed manually (drag-and-drop, etc.)
	installSourceManual = "manual"
)

// plutilConvertTimeout is the max time allowed for plutil to convert a binary plist to XML.
const plutilConvertTimeout = 10 * time.Second

// defaultCollectors returns the default collectors for production use on macOS
// These collectors focus on system-level software relevant to IT professionals:
// - Applications (.app bundles)
// - PKG installer receipts
// - Kernel extensions (kexts)
// - System extensions
// - Homebrew packages
// - MacPorts packages
// - The running operating system
// - Apps and executables under the configured additional paths, if any
func defaultCollectors(opts Options) []Collector {
	collectors := []Collector{
		&applicationsCollector{},
		&pkgReceiptsCollector{},
		&kernelExtensionsCollector{},
		&systemExtensionsCollector{},
		&homebrewCollector{},
		&macPortsCollector{},
		&osCollector{},
	}
	if len(opts.AdditionalPaths) > 0 {
		collectors = append(collectors, newAdditionalPathsCollector(opts.AdditionalPaths))
	}
	return collectors
}

// parsePlistToMap parses plist XML data into a map
func parsePlistToMap(data []byte) (map[string]string, error) {
	// Simple plist parser that extracts key-string pairs from top-level dict only
	result := make(map[string]string)

	decoder := xml.NewDecoder(bytes.NewReader(data))
	var currentKey string
	var dictLevel int // Track nesting level to handle nested dicts in arrays

	for {
		token, err := decoder.Token()
		if err != nil {
			break
		}

		switch t := token.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "dict":
				dictLevel++
			case "key":
				// Only capture keys at the top-level dict (level 1)
				if dictLevel == 1 {
					var key string
					if err := decoder.DecodeElement(&key, &t); err == nil {
						currentKey = key
					}
				}
			case "string":
				// Only capture string values at the top-level dict
				if dictLevel == 1 && currentKey != "" {
					var value string
					if err := decoder.DecodeElement(&value, &t); err == nil {
						result[currentKey] = value
					}
					currentKey = ""
				}
			case "date":
				// Only capture date values at the top-level dict
				if dictLevel == 1 && currentKey != "" {
					var value string
					if err := decoder.DecodeElement(&value, &t); err == nil {
						result[currentKey] = value
					}
					currentKey = ""
				}
			default:
				// Skip other value types and reset current key (only at top level)
				if dictLevel == 1 && currentKey != "" {
					currentKey = ""
				}
			}
		case xml.EndElement:
			if t.Name.Local == "dict" {
				dictLevel--
				if dictLevel == 0 {
					// Finished parsing the top-level dict
					return result, nil
				}
			}
		}
	}

	return result, nil
}

// readPlistFile reads a plist file and returns its contents as a map
// It handles both XML and binary plist formats
func readPlistFile(path string) (map[string]string, error) {
	return readPlistFileContext(context.Background(), path)
}

// maxPlistFileSize bounds a plist file read, and the XML that plutil writes for a
// binary plist, which repeats a shared value at every use. Real Info.plist files
// stay below 2 MB.
const maxPlistFileSize = 16 << 20

var (
	errNotRegularFile = errors.New("not a regular file")
	errPlistTooLarge  = fmt.Errorf("converted plist larger than %d bytes", maxPlistFileSize)
)

// readPlistFileContext is readPlistFile with plutil stopped when ctx is done.
func readPlistFileContext(ctx context.Context, path string) (map[string]string, error) {
	f, info, err := openRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info.Size() > maxPlistFileSize {
		return nil, &fs.PathError{Op: "read", Path: path, Err: fmt.Errorf("larger than %d bytes", maxPlistFileSize)}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPlistFileSize))
	if err != nil {
		return nil, err
	}
	return parsePlistDataContext(ctx, data)
}

// openRegularFile opens path for reading, and fails unless the opened file is a
// regular file. The open never blocks: a plain open of a named pipe waits for a
// writer.
func openRegularFile(path string) (*os.File, fs.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = &fs.PathError{Op: "open", Path: path, Err: errNotRegularFile}
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// parsePlistData parses XML or binary plist data into a map.
func parsePlistData(data []byte) (map[string]string, error) {
	return parsePlistDataContext(context.Background(), data)
}

// parsePlistDataContext is parsePlistData with plutil stopped when ctx is done.
func parsePlistDataContext(ctx context.Context, data []byte) (map[string]string, error) {
	// Check if it's a binary plist (starts with "bplist")
	if bytes.HasPrefix(data, []byte("bplist")) {
		// Convert binary plist to XML using plutil
		ctx, cancel := context.WithTimeout(ctx, plutilConvertTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "plutil", "-convert", "xml1", "-o", "-", "-")
		cmd.Stdin = bytes.NewReader(data)
		output := &limitedBuffer{max: maxPlistFileSize}
		cmd.Stdout = output
		if err := cmd.Run(); err != nil {
			if output.full {
				return nil, errPlistTooLarge
			}
			return nil, err
		}
		data = output.buf.Bytes()
	}

	return parsePlistToMap(data)
}

// limitedBuffer holds up to max bytes and fails the write that would exceed it.
// When it fails, os/exec closes the pipe, so the command stops at its next write.
// It must not implement io.ReaderFrom, which io.Copy would use instead of Write.
type limitedBuffer struct {
	buf  bytes.Buffer
	max  int
	full bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.max {
		b.full = true
		return 0, errPlistTooLarge
	}
	return b.buf.Write(p)
}

// Status constants for broken state detection
const (
	statusInstalled = "installed"
	statusBroken    = "broken"
)

// checkAppBundleIntegrity verifies that an app bundle has its required executable.
// Returns an empty string if the bundle is OK, or a reason string if it's broken.
func checkAppBundleIntegrity(appPath string, plistData map[string]string) string {
	// Get the executable name from Info.plist
	executableName := plistData["CFBundleExecutable"]
	if executableName == "" {
		// If no executable specified, the bundle is incomplete
		return "Info.plist missing CFBundleExecutable"
	}

	// Check if the executable exists
	executablePath := filepath.Join(appPath, "Contents", "MacOS", executableName)
	if _, err := os.Stat(executablePath); os.IsNotExist(err) {
		return "executable not found: Contents/MacOS/" + executableName
	}

	return "" // Bundle is OK
}

// checkKextBundleIntegrity verifies that a kext bundle has its required executable.
// Returns an empty string if the bundle is OK, or a reason string if it's broken.
func checkKextBundleIntegrity(kextPath string, plistData map[string]string) string {
	// Get the executable name from Info.plist
	executableName := plistData["CFBundleExecutable"]
	if executableName == "" {
		// Codeless kext - provides I/O Kit personality only, no binary expected.
		// These exist to tell the system how to handle specific hardware using built-in drivers.
		return ""
	}

	// Has a declared executable - verify it actually exists
	// Missing binary could indicate installation failure, malware cleanup, or corruption
	executablePath := filepath.Join(kextPath, "Contents", "MacOS", executableName)
	if _, err := os.Stat(executablePath); os.IsNotExist(err) {
		return "executable not found: Contents/MacOS/" + executableName
	}

	return "" // Bundle is OK
}

// companySuffixes contains common company name suffixes used to identify corporate entities
// Note: "Company" is intentionally excluded as it's too generic and causes false matches
// (e.g., "is a Datadog company" would match incorrectly)
var companySuffixes = []string{
	"Inc.", "Inc", "LLC", "L.L.C.", "Ltd", "Ltd.", "Limited",
	"GmbH", "Corp", "Corp.", "Corporation", "Co.",
	"S.A.", "S.A", "AG", "PLC", "Pty", "B.V.", "BV",
	"S.r.l.", "S.R.L.", "SRL", "ApS", "A/S",
}

// Pre-compiled regex patterns for extractCompanyFromCopyright
var (
	yearPattern       = regexp.MustCompile(`^\d{4}(-\d{4})?\s+`)
	digitsOnlyPattern = regexp.MustCompile(`^\d+$`)
	// companySuffixPatterns are pre-compiled patterns for each company suffix
	companySuffixPatterns []*regexp.Regexp
)

func init() {
	for _, suffix := range companySuffixes {
		pattern := regexp.MustCompile(`(?i)([A-Za-z][A-Za-z0-9\s,\-\.&']+\s*` + regexp.QuoteMeta(suffix) + `)`)
		companySuffixPatterns = append(companySuffixPatterns, pattern)
	}
}

// looksLikeCompanyName checks if a name appears to be a company rather than an individual
func looksLikeCompanyName(name string) bool {
	upperName := strings.ToUpper(name)
	for _, suffix := range companySuffixes {
		if strings.Contains(upperName, strings.ToUpper(suffix)) {
			return true
		}
	}
	return false
}

// extractCompanyFromCopyright attempts to extract a company name from NSHumanReadableCopyright
// Examples:
//   - "© 2023 CoScreen GmbH. All rights reserved." → "CoScreen GmbH"
//   - "Copyright 2024 Datadog, Inc." → "Datadog, Inc."
//   - "Copyright © 2025 CoScreen. CoScreen is a Datadog company." → "CoScreen"
func extractCompanyFromCopyright(copyright string) string {
	if copyright == "" {
		return ""
	}

	// Remove common copyright prefixes and symbols
	cleaned := copyright
	cleaned = strings.ReplaceAll(cleaned, "©", "")
	cleaned = strings.ReplaceAll(cleaned, "(C)", "")
	cleaned = strings.ReplaceAll(cleaned, "(c)", "")
	cleaned = strings.ReplaceAll(cleaned, "Copyright", "")
	cleaned = strings.ReplaceAll(cleaned, "copyright", "")
	cleaned = strings.TrimSpace(cleaned)

	// Remove leading year or year range (e.g., "2023 CoScreen" or "2019-2025 Munki" → company name)
	cleaned = yearPattern.ReplaceAllString(cleaned, "")

	// Try to find a company name by looking for company suffixes
	// Pattern: look for text ending with a company suffix
	for _, pattern := range companySuffixPatterns {
		matches := pattern.FindStringSubmatch(cleaned)
		if len(matches) >= 2 {
			result := strings.TrimSpace(matches[1])
			if result != "" {
				return result
			}
		}
	}

	// If no company suffix found, extract the first name/word before common delimiters
	// This handles cases like "CoScreen. CoScreen is a Datadog company." → "CoScreen"
	// Common delimiters: period followed by space, comma, "All rights", "is a", etc.
	delimiters := []string{". ", ", a ", " is a ", " - ", " All rights", " all rights"}
	for _, delim := range delimiters {
		if idx := strings.Index(cleaned, delim); idx > 0 {
			result := strings.TrimSpace(cleaned[:idx])
			// Ensure we got something meaningful (at least 2 chars, not just a year)
			if len(result) >= 2 && !digitsOnlyPattern.MatchString(result) {
				return result
			}
		}
	}

	// Last resort: take everything before "All rights reserved" or similar
	lowerCleaned := strings.ToLower(cleaned)
	if idx := strings.Index(lowerCleaned, "all rights"); idx > 0 {
		result := strings.TrimSpace(cleaned[:idx])
		// Remove trailing punctuation
		result = strings.TrimRight(result, ".,;:")
		if len(result) >= 2 {
			return result
		}
	}

	return ""
}

// extractPublisherFromBundleID attempts to extract publisher from bundle ID
// Examples:
//   - "com.microsoft.Word" → "Microsoft"
//   - "com.adobe.Photoshop" → "Adobe"
//   - "com.apple.Safari" → "Apple"
func extractPublisherFromBundleID(bundleID string) string {
	// Split by dots and take the second component (company name)
	parts := strings.Split(bundleID, ".")
	if len(parts) >= 2 {
		company := parts[1]
		// Capitalize first letter
		if len(company) > 0 {
			return strings.ToUpper(company[:1]) + company[1:]
		}
	}
	return ""
}

// getPublisherFromPlistData extracts publisher from a pre-parsed plist map (no I/O).
// Priority order:
// 1. NSHumanReadableCopyright (extract company name)
// 2. CFBundleIdentifier (extract from reverse DNS, e.g., com.microsoft.* → "Microsoft")
// 3. CFBundleName (fallback, may contain company name)
func getPublisherFromPlistData(plistData map[string]string) string {
	// Priority 1: NSHumanReadableCopyright
	if copyright, ok := plistData["NSHumanReadableCopyright"]; ok && copyright != "" {
		if publisher := extractCompanyFromCopyright(copyright); publisher != "" {
			return publisher
		}
	}

	// Priority 2: Extract from CFBundleIdentifier (reverse DNS)
	// e.g., "com.microsoft.Word" → "Microsoft"
	if bundleID, ok := plistData["CFBundleIdentifier"]; ok && bundleID != "" {
		if publisher := extractPublisherFromBundleID(bundleID); publisher != "" {
			return publisher
		}
	}

	// Priority 3: Try CFBundleName (may contain company name)
	// This is less reliable but can help for some apps
	if bundleName, ok := plistData["CFBundleName"]; ok && bundleName != "" {
		// Only use if it looks like a company name
		if looksLikeCompanyName(bundleName) {
			return bundleName
		}
	}

	return ""
}

// getPublisherFromInfoPlist extracts publisher from Info.plist at the given bundle path.
// It reads the plist from disk and delegates to getPublisherFromPlistData.
func getPublisherFromInfoPlist(bundlePath string) string {
	infoPlistPath := filepath.Join(bundlePath, "Contents", "Info.plist")
	plistData, err := readPlistFile(infoPlistPath)
	if err != nil {
		return ""
	}
	return getPublisherFromPlistData(plistData)
}

// entryWithPath pairs an Entry with its bundle path for parallel processing.
// When plistData is non-nil, the worker uses it to compute publisher without reading the file.
type entryWithPath struct {
	entry     *Entry
	path      string
	plistData map[string]string // optional: already-read plist; nil means read from path
}

// populatePublishersParallel gets publisher info for multiple entries in parallel
// Uses a worker pool to limit concurrent operations
func populatePublishersParallel(items []entryWithPath) {
	const maxWorkers = 10 // Limit concurrent operations

	if len(items) == 0 {
		return
	}

	// Create buffered channel with capacity = number of items
	jobs := make(chan *entryWithPath, len(items))
	// Queue items into the channel
	for i := range items {
		jobs <- &items[i]
	}
	close(jobs)

	var wg sync.WaitGroup
	workerCount := maxWorkers
	if len(items) < maxWorkers {
		workerCount = len(items)
	}
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobs {
				if item.plistData != nil {
					item.entry.Publisher = getPublisherFromPlistData(item.plistData)
				} else {
					item.entry.Publisher = getPublisherFromInfoPlist(item.path)
				}
			}
		}()
	}

	wg.Wait()
}
