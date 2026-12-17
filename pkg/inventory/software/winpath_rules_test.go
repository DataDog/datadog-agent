// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package software

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/assert"
)

func peStub(machine uint16) []byte {
	b := make([]byte, 0x100)
	b[0], b[1] = 'M', 'Z'
	binary.LittleEndian.PutUint32(b[peLfanewOffset:], 0x80)
	copy(b[0x80:], []byte{'P', 'E', 0, 0})
	binary.LittleEndian.PutUint16(b[0x84:], machine)
	return b
}

func TestParsePEExecutable(t *testing.T) {
	is64, ok := parsePEExecutable(bytes.NewReader(peStub(pe.IMAGE_FILE_MACHINE_AMD64)))
	assert.True(t, ok)
	assert.True(t, is64)

	is64, ok = parsePEExecutable(bytes.NewReader(peStub(pe.IMAGE_FILE_MACHINE_I386)))
	assert.True(t, ok)
	assert.False(t, is64)

	noSignature := peStub(pe.IMAGE_FILE_MACHINE_AMD64)
	noSignature[0x80] = 'X'
	_, ok = parsePEExecutable(bytes.NewReader(noSignature))
	assert.False(t, ok, "MZ without a PE signature, such as a DOS program")

	badOffset := peStub(pe.IMAGE_FILE_MACHINE_AMD64)
	binary.LittleEndian.PutUint32(badOffset[peLfanewOffset:], 0x7fffffff)
	_, ok = parsePEExecutable(bytes.NewReader(badOffset))
	assert.False(t, ok)

	_, ok = parsePEExecutable(bytes.NewReader([]byte("@echo off\r\necho renamed batch file\r\n")))
	assert.False(t, ok, "a script renamed to .exe")
}

func TestIsAppxPackagePath(t *testing.T) {
	assert.True(t, isAppxPackagePath(windowsDirKey(`C:\Program Files\WindowsApps\Microsoft.WindowsTerminal_1.25.3131.0_x64__8wekyb3d8bbwe\wt.exe`)))
	assert.True(t, isAppxPackagePath(windowsDirKey(`D:\WindowsApps\SpotifyAB.SpotifyMusic_1.313.2972.0_x64__zpdnekdrzrea0\Spotify.exe`)))
	assert.False(t, isAppxPackagePath(windowsDirKey(`C:\Users\alice\AppData\Local\Microsoft\WindowsApps\winget.exe`)), "per-user aliases, not packages")
	assert.False(t, isAppxPackagePath(windowsDirKey(`C:\Program Files\WindowsAppsTool\tool.exe`)))
}

func TestIsSetupCachePath(t *testing.T) {
	assert.True(t, isSetupCachePath(windowsDirKey(`C:\Program Files (x86)\InstallShield Installation Information\{A7BC3D90-C470-410D-99C9-36A13DA5AD26}\setup.exe`)))
	assert.True(t, isSetupCachePath(windowsDirKey(`C:\ProgramData\Package Cache\{0a2b7a8c-1234}\VC_redist.x64.exe`)))
	assert.True(t, isSetupCachePath(windowsDirKey(`C:\Windows\Installer\{90160000-008C-0000-1000-0000000FF1CE}\misc.exe`)))
	assert.False(t, isSetupCachePath(windowsDirKey(`C:\Program Files\Vendor\Installer\setup.exe`)))
}

func TestWindowsDirKey(t *testing.T) {
	assert.Equal(t, `c:\program files (x86)\google\cloud sdk`, windowsDirKey(`"C:\Program Files (x86)\Google\Cloud SDK"`))
	assert.Equal(t, `c:\program files (x86)\lenovo\vantageservice\5.1.2610.82`, windowsDirKey(`C:\Program Files (x86)\Lenovo\VantageService\\5.1.2610.82`))
	assert.Equal(t, `c:\tools\vendor`, windowsDirKey(`C:/Tools/Vendor/.\`))
	assert.Equal(t, `c:`, windowsDirKey(`C:\`))
	assert.Equal(t, ``, windowsDirKey(` `))
}

func TestIsSpecificWindowsDir(t *testing.T) {
	specific := []string{
		`C:\Users\alice\AppData\Local\Programs\Tabby`,
		`C:\msys64`,
		`C:\Program Files\Docker\Docker`,
		`D:\tools\windiff`,
	}
	for _, dir := range specific {
		assert.True(t, isSpecificWindowsDir(windowsDirKey(dir)), dir)
	}

	notSpecific := []string{
		``,
		`C:\`,
		`C:\Program Files`,
		`C:\Program Files (x86)\`,
		`C:\Program Files\Common Files`,
		`C:\ProgramData`,
		`C:\Users`,
		`C:\Users\alice`,
		`C:\Users\alice\AppData`,
		`C:\Users\alice\AppData\Local`,
		`C:\Users\alice\AppData\Local\Programs`,
		`C:\Users\alice\AppData\Roaming`,
		`C:\Windows\System32`,
		`C:\ProgramData\Package Cache\{1234}`,
		`C:\Windows\Installer\{ABCD}`,
		`C:\Users\alice\AppData\Local\Temp\setup`,
		`\\server\share\tools`,
	}
	for _, dir := range notSpecific {
		assert.False(t, isSpecificWindowsDir(windowsDirKey(dir)), dir)
	}
}

func TestIconFilePath(t *testing.T) {
	assert.Equal(t, `C:\x\app.exe`, iconFilePath(`"C:\x\app.exe",0`))
	assert.Equal(t, `C:\x\app.exe`, iconFilePath(`C:\x\app.exe,-100`))
	assert.Equal(t, `C:\x y\app.ico`, iconFilePath(`  "C:\x y\app.ico"  `))
	assert.Equal(t, ``, iconFilePath(``))
}

func TestCommandExecutable(t *testing.T) {
	assert.Equal(t, `C:\x y\unins000.exe`, commandExecutable(`"C:\x y\unins000.exe" /S`))
	assert.Equal(t, `C:\x\Update.exe`, commandExecutable(`C:\x\Update.exe --uninstall -s`))
	assert.Equal(t, `C:\Windows\System32\MsiExec.exe`, commandExecutable(`C:\Windows\System32\MsiExec.exe /X{1234}`))
	assert.Equal(t, `C:\x\uninstall.cmd`, commandExecutable(`C:\x\uninstall.cmd`))
	assert.Equal(t, ``, commandExecutable(`rundll32 something`))
	assert.Equal(t, ``, commandExecutable(``))
	assert.Equal(t, `%LocalAppData%\x y\Update.exe`, commandExecutable(`%LocalAppData%\x y\Update.exe --uninstall`), "unexpanded")
}

func TestExpandProfileVariables(t *testing.T) {
	const profile = `C:\Users\alice`
	assert.Equal(t, `C:\Users\alice\AppData\Local\Programs\x\x.exe`, expandProfileVariables(`%LocalAppData%\Programs\x\x.exe`, profile))
	assert.Equal(t, `C:\Users\alice\AppData\Roaming\x`, expandProfileVariables(`%APPDATA%\x`, profile+`\`))
	assert.Equal(t, `C:\Users\alice\x`, expandProfileVariables(`%USERPROFILE%\x`, profile))
	assert.Equal(t, `C:\Users\alice\x`, expandProfileVariables(`%HOMEDRIVE%%HOMEPATH%\x`, profile))
	assert.Equal(t, `%ProgramFiles%\x`, expandProfileVariables(`%ProgramFiles%\x`, profile), "left for the system")
	assert.Equal(t, `%LocalAppData%\x`, expandProfileVariables(`%LocalAppData%\x`, ""), "no profile")
}

func TestPackMsiGUID(t *testing.T) {
	assert.Equal(t, "68AB67CA7DA73301B744CAF070E41400", packMsiGUID("{AC76BA86-7AD7-1033-7B44-AC0F074E4100}"))
	assert.Equal(t, "", packMsiGUID("Tabby 1.0.234"))
	assert.Equal(t, "", packMsiGUID(""))
}

func TestMinimalWindowsDirs(t *testing.T) {
	set := map[string]struct{}{
		`c:\a\b`:     {},
		`c:\a\b\c`:   {},
		`c:\a\b\d\e`: {},
		`c:\z`:       {},
		`c:\a-x`:     {},
	}
	assert.ElementsMatch(t, []string{`c:\a-x`, `c:\a\b`, `c:\z`}, minimalWindowsDirs(set))
}

func TestWindowsProfileSID(t *testing.T) {
	profiles := map[string]string{
		windowsDirKey(`C:\Users\Hongshi Guo`): "S-1-5-21-1-1001",
		windowsDirKey(`C:\Users\bob`):         "S-1-5-21-1-1002",
	}
	assert.Equal(t, "S-1-5-21-1-1001", windowsProfileSID(`C:\Users\Hongshi Guo\go\bin\gopls.exe`, profiles))
	assert.Equal(t, "S-1-5-21-1-1002", windowsProfileSID(`c:\users\BOB\AppData\Local\Programs\Tabby\Tabby.exe`, profiles))
	assert.Equal(t, "", windowsProfileSID(`C:\Users\Public\tools\x.exe`, profiles))
	assert.Equal(t, "", windowsProfileSID(`C:\Users\bobby\x.exe`, profiles))
	assert.Equal(t, "", windowsProfileSID(`C:\tools\x.exe`, profiles))
}
