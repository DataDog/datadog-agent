// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package software

// Rules for Windows paths and PE files used by the additional paths scan.

import (
	"debug/pe"
	"encoding/binary"
	"io"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	peLfanewOffset      = 0x3c    // offset of e_lfanew in the DOS header
	peMaxLfanew         = 1 << 20 // larger offsets are not real PE files
	maxScatteredMsiDirs = 20      // a product whose files span more minimal directories has no single home
)

// parsePEExecutable reports whether r starts with an MZ header that points at a PE
// signature, and whether the machine type is 64-bit.
//
// Only the headers are read: pe.NewFile also loads the section table, the COFF
// symbols and the string table, which is too much for a walk over thousands of
// files.
func parsePEExecutable(r io.ReaderAt) (is64Bit bool, ok bool) {
	var dos [64]byte
	if _, err := r.ReadAt(dos[:], 0); err != nil {
		return false, false
	}
	if dos[0] != 'M' || dos[1] != 'Z' {
		return false, false
	}
	lfanew := binary.LittleEndian.Uint32(dos[peLfanewOffset : peLfanewOffset+4])
	if lfanew < 64 || lfanew > peMaxLfanew {
		return false, false
	}
	var signature [4]byte
	if _, err := r.ReadAt(signature[:], int64(lfanew)); err != nil || signature != [4]byte{'P', 'E', 0, 0} {
		return false, false
	}
	var header pe.FileHeader
	if err := binary.Read(io.NewSectionReader(r, int64(lfanew)+4, 20), binary.LittleEndian, &header); err != nil {
		return false, false
	}
	switch header.Machine {
	case pe.IMAGE_FILE_MACHINE_AMD64, pe.IMAGE_FILE_MACHINE_ARM64, pe.IMAGE_FILE_MACHINE_IA64:
		return true, true
	}
	return false, true
}

// windowsDirKey normalizes a Windows path for comparison: unquoted, cleaned, lower
// case, backslash separated, no trailing backslash. Uninstall keys hold values
// such as `"C:\Program Files\Vendor"` or `C:\Vendor\\1.0`.
func windowsDirKey(path string) string {
	path = strings.Trim(strings.TrimSpace(path), `"`)
	if path != "" {
		path = filepath.Clean(path)
	}
	return strings.ToLower(strings.TrimRight(path, `\`))
}

var (
	reDriveKey      = regexp.MustCompile(`^[a-z]:(\\|$)`)
	reWindowsDir    = regexp.MustCompile(`^[a-z]:\\windows(\\|$)`)
	reInstallerDir  = regexp.MustCompile(`\\package cache(\\|$)|\\installer\\\{|\\temp(\\|$)`)
	reBroadDirs     = regexp.MustCompile(`^[a-z]:$|^[a-z]:\\(program files|program files \(x86\)|programdata|users)$|^[a-z]:\\program files( \(x86\))?\\common files$|^[a-z]:\\users\\[^\\]+$|^[a-z]:\\users\\[^\\]+\\appdata(\\(local|roaming|locallow)(\\programs)?)?$`)
	reIconIndex     = regexp.MustCompile(`,\s*-?\d+$`)
	reCommandTarget = regexp.MustCompile(`(?i)^(.*?\.(?:exe|com|bat|cmd))(?:\s|$)`)
	reAppxStore     = regexp.MustCompile(`^[a-z]:\\(program files\\)?windowsapps\\`)
	reSetupCache    = regexp.MustCompile(`\\(package cache|installshield installation information)\\|\\installer\\\{`)
	reEnvVariable   = regexp.MustCompile(`%[^%\\]+%`)
)

// isAppxPackagePath reports whether a path key (see windowsDirKey) is inside the
// AppX package store, where MSIX and Microsoft Store packages are installed. The
// Store collector reports its main packages; it leaves out frameworks on purpose.
func isAppxPackagePath(key string) bool {
	return reAppxStore.MatchString(key)
}

// isSetupCachePath reports whether a path key is inside a cache where installers
// keep a copy of the setup program of an installed product.
func isSetupCachePath(key string) bool {
	return reSetupCache.MatchString(key)
}

// isSpecificWindowsDir reports whether a directory key (see windowsDirKey) can mean
// "this product lives here": a local drive path that is not a shared root, a
// system directory or an installer cache. It does not check that it exists.
func isSpecificWindowsDir(key string) bool {
	if !reDriveKey.MatchString(key) {
		return false
	}
	return !reWindowsDir.MatchString(key) && !reInstallerDir.MatchString(key) && !reBroadDirs.MatchString(key)
}

// iconFilePath strips quotes and the icon index from a DisplayIcon value such as
// `"C:\x\app.exe",0`. Environment variables are left as they are.
func iconFilePath(value string) string {
	value = strings.TrimSpace(value)
	value = reIconIndex.ReplaceAllString(value, "")
	return strings.TrimSpace(strings.Trim(strings.TrimSpace(value), `"`))
}

// commandExecutable returns the program of a command line such as
// `"C:\x y\unins000.exe" /S` or `C:\x\Update.exe --uninstall`, or "".
func commandExecutable(command string) string {
	command = strings.TrimSpace(command)
	if command == "" {
		return ""
	}
	if strings.HasPrefix(command, `"`) {
		if end := strings.Index(command[1:], `"`); end > 0 {
			return strings.TrimSpace(command[1 : end+1])
		}
		return strings.TrimSpace(strings.Trim(command, `"`))
	}
	if m := reCommandTarget.FindStringSubmatch(command); m != nil {
		return strings.TrimSpace(m[1])
	}
	return ""
}

// packMsiGUID turns a product code such as {AC76BA86-7AD7-1033-7B44-AC0F074E4100}
// into the name Windows Installer uses under Installer\UserData\<sid>\Components.
// It returns "" when the input is not a GUID.
func packMsiGUID(guid string) string {
	g := strings.ToUpper(strings.ReplaceAll(strings.Trim(guid, "{}"), "-", ""))
	if len(g) != 32 || strings.Trim(g, "0123456789ABCDEF") != "" {
		return ""
	}
	var b strings.Builder
	b.Grow(32)
	for _, part := range []string{g[0:8], g[8:12], g[12:16]} {
		for i := len(part) - 1; i >= 0; i-- {
			b.WriteByte(part[i])
		}
	}
	for i := 16; i < 32; i += 2 {
		b.WriteByte(g[i+1])
		b.WriteByte(g[i])
	}
	return b.String()
}

// minimalWindowsDirs returns the directory keys in set that have no proper ancestor
// in set.
func minimalWindowsDirs(set map[string]struct{}) []string {
	var out []string
	for dir := range set {
		covered := false
		for i := strings.LastIndex(dir, `\`); i > 2; i = strings.LastIndex(dir[:i], `\`) {
			if _, ok := set[dir[:i]]; ok {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, dir)
		}
	}
	return out
}

// expandProfileVariables replaces the variables that name a user's own folders
// (%USERPROFILE%, %APPDATA%, %LOCALAPPDATA%, %HOMEDRIVE%, %HOMEPATH%) with that
// user's folders under profilePath, assuming they are not redirected. Other
// variables are left for the system environment.
func expandProfileVariables(value, profilePath string) string {
	if profilePath == "" {
		return value
	}
	profilePath = strings.TrimRight(profilePath, `\`)
	homeDrive, homePath := profilePath, ""
	if len(profilePath) >= 2 && profilePath[1] == ':' {
		homeDrive, homePath = profilePath[:2], profilePath[2:]
	}
	folders := map[string]string{
		"userprofile":  profilePath,
		"appdata":      profilePath + `\AppData\Roaming`,
		"localappdata": profilePath + `\AppData\Local`,
		"homedrive":    homeDrive,
		"homepath":     homePath,
	}
	return reEnvVariable.ReplaceAllStringFunc(value, func(v string) string {
		if folder, ok := folders[strings.ToLower(strings.Trim(v, "%"))]; ok {
			return folder
		}
		return v
	})
}

// windowsProfileSID returns the SID of the profile whose directory contains path,
// preferring the deepest match. Keys of profiles are directory keys.
func windowsProfileSID(path string, profiles map[string]string) string {
	key := windowsDirKey(path)
	best, sid := "", ""
	for dir, s := range profiles {
		if len(dir) > len(best) && isUnderDir(key, dir) && key != dir {
			best, sid = dir, s
		}
	}
	return sid
}
