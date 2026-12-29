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
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func TestAdditionalPathsGlobJunctions(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(root, "local", "bin", "local.bin"))
	writeFile(t, filepath.Join(other, "bin", "outside.bin"))
	require.NoError(t, os.Mkdir(filepath.Join(root, "user"), 0o755))
	for link, target := range map[string]string{
		filepath.Join(root, "linked"):      other,
		filepath.Join(root, "user", "bin"): filepath.Join(other, "bin"),
	} {
		out, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", link, target).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
	for _, pattern := range []string{`*`, `*\bin`, `*\*`} {
		entries, warnings := collectWith(t, &fakeScanner{}, PathSpec{Path: filepath.Join(root, pattern), MaxDepth: 2})
		assert.Empty(t, warnings)
		assert.Equal(t, []string{"local.bin"}, entryNames(entries), pattern)
	}
}

func TestMountUnmountHive(t *testing.T) {
	// Test mountHive with non-existent path
	err := mountHive("nonexistent/path/NTUSER.DAT")
	assert.Error(t, err)

	// Test unmountHive when no hive is mounted
	err = unmountHive()
	assert.Error(t, err)
}

func deleteRegistryKeyRecursive(t *testing.T, root registry.Key, path string) error {
	// Open the key
	key, err := registry.OpenKey(root, path, registry.ALL_ACCESS)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("failed to open key: %v", err)
	}
	defer func() { _ = key.Close() }()

	// List subkeys
	subkeys, err := key.ReadSubKeyNames(-1)
	if err != nil {
		return fmt.Errorf("failed to list subkeys: %v", err)
	}

	// Delete each subkey
	for _, subkey := range subkeys {
		fullPath := path + "\\" + subkey
		err = deleteRegistryKeyRecursive(t, root, fullPath)
		if err != nil {
			return err
		}
	}

	// Close the key before trying to delete it
	_ = key.Close()

	// Delete the key itself
	err = registry.DeleteKey(root, path)
	if err != nil {
		return fmt.Errorf("failed to delete key: %v", err)
	}

	return nil
}

func TestUnicodeCollectFromKey(t *testing.T) {
	// Create a test key in HKCU (safer than HKLM which requires admin rights)
	testRoot := "SOFTWARE\\DatadogTest\\WinSoftware"
	reg := registry.CURRENT_USER

	// Clean up any leftover test keys recursively
	err := deleteRegistryKeyRecursive(t, reg, testRoot)
	if err != nil {
		t.Logf("Initial cleanup error: %v", err)
	}

	// Ensure cleanup after test
	defer func() {
		err := deleteRegistryKeyRecursive(t, reg, testRoot)
		if err != nil {
			t.Logf("Final cleanup error: %v", err)
		}
	}()

	// Create test keys
	key, _, err := registry.CreateKey(reg, testRoot, registry.ALL_ACCESS)
	if err != nil {
		t.Fatalf("Failed to create test registry key: %v", err)
	}

	// Test data with Unicode characters
	testData := []struct {
		subKey          string
		displayName     string
		version         string
		publisher       string
		installLocation string
	}{
		{
			subKey:          "{DEEFE46F-60F2-430B-AE0A-15A76E57B767}",
			displayName:     "Contrôle d'intégrité du PC Windows",
			version:         "3.9.2402.14001",
			publisher:       "Microsoft Corporation",
			installLocation: `C:\Program Files\Windows PC Health Check`,
		},
		{
			subKey:          "{TEST-UNICODE-2}",
			displayName:     "プログラムと機能", // "Programs and Features" in Japanese
			version:         "1.0.0",
			publisher:       "テスト発行者", // "Test Publisher" in Japanese
			installLocation: `C:\Program Files\プログラム`,
		},
		{
			subKey:      "{TEST-UNICODE-3}",
			displayName: "Інсталятор Windows", // "Windows Installer" in Ukrainian
			version:     "2.0.0",
			publisher:   "тестовий видавець", // "Test Publisher" in Ukrainian
		},
	}

	// Create test subkeys with Unicode data
	var subKeys []registry.Key
	for _, td := range testData {
		subKey, _, err := registry.CreateKey(key, td.subKey, registry.ALL_ACCESS)
		if err != nil {
			t.Fatalf("Failed to create test subkey: %v", err)
		}
		subKeys = append(subKeys, subKey)

		err = subKey.SetStringValue("DisplayName", td.displayName)
		if err != nil {
			t.Fatalf("Failed to set DisplayName: %v", err)
		}

		err = subKey.SetStringValue("DisplayVersion", td.version)
		if err != nil {
			t.Fatalf("Failed to set DisplayVersion: %v", err)
		}

		err = subKey.SetStringValue("Publisher", td.publisher)
		if err != nil {
			t.Fatalf("Failed to set Publisher: %v", err)
		}

		if td.installLocation != "" {
			err = subKey.SetStringValue("InstallLocation", td.installLocation)
			if err != nil {
				t.Fatalf("Failed to set InstallLocation: %v", err)
			}
		}
	}

	// Close all keys before testing
	for _, sk := range subKeys {
		_ = sk.Close()
	}
	_ = key.Close()

	entries, warnings := collectFromKey(reg, testRoot, registry.WOW64_64KEY)

	// Verify results
	assert.Empty(t, warnings, "Should not have warnings for valid registry data")
	assert.Len(t, entries, len(testData), "Should collect all test entries")

	// Verify each entry was collected correctly
	entryMap := make(map[string]*Entry)
	for _, entry := range entries {
		entryMap[entry.DisplayName] = entry
	}

	for _, td := range testData {
		entry, exists := entryMap[td.displayName]
		require.True(t, exists, "Entry for %s should exist", td.displayName)
		assert.Equal(t, td.displayName, entry.DisplayName, "DisplayName should match")
		assert.Equal(t, trimVersion(td.version), entry.Version, "Version should be trimmed")
		assert.Equal(t, "desktop", entry.Source, "Source should be registry")
		assert.True(t, entry.Is64Bit, "Should be marked as 64-bit for WOW64_64KEY")
		assert.Equal(t, td.publisher, entry.Publisher, "Publisher should match")
		assert.Equal(t, td.subKey, entry.ProductCode, "ProductCode should be subkey name")
		assert.Equal(t, td.installLocation, entry.InstallPath, "InstallPath should come from the InstallLocation registry value")
	}
}

func TestTrimVersion(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"1.2.3", "1.2.3"},
		{"01.02.03", "1.2.3"},
		{"1.0.0.0", "1.0.0.0"},
		{"01.00.00.00", "1.0.0.0"},
		{"16.0.12345.67890", "16.0.12345.67890"},
		// Some entries return empty strings - we consider them as "0"
		{"", "0"},
		{"1", "1"},
		{"01", "1"},
		{"1.2", "1.2"},
		{"01.02", "1.2"},
	}

	for _, tt := range tests {
		t.Run("input_"+tt.input, func(t *testing.T) {
			result := trimVersion(tt.input)
			assert.Equal(t, tt.expected, result, "trimVersion(%q) should return %q", tt.input, tt.expected)
		})
	}
}

func TestUninstallKeyFiles(t *testing.T) {
	assert.Equal(t, []string{`%LocalAppData%\Vendor\app.exe`, `%LocalAppData%\Vendor\unins000.exe`}, uninstallKeyFiles(map[string]string{
		displayIcon:     `"%LocalAppData%\Vendor\app.exe",0`,
		uninstallString: `"%LocalAppData%\Vendor\unins000.exe" /S`,
	}), "values are kept as stored")
	assert.Equal(t, []string{`MsiExec.exe`, `C:\Tool\uninstall.exe`}, uninstallKeyFiles(map[string]string{
		uninstallString:      `MsiExec.exe /X{AC76BA86-7AD7-1033-7B44-AC0F074E4100}`,
		quietUninstallString: `C:\Tool\uninstall.exe --quiet`,
	}), "both commands are read")
	assert.Empty(t, uninstallKeyFiles(map[string]string{}))
}

func TestWindowsPathScannerExpandsForUser(t *testing.T) {
	t.Setenv("DD_TEST_VENDOR_DIR", `C:\Vendor Tools`)
	const sid = "S-1-5-21-1-2-3-1001"
	s := newWindowsPathScanner([]Entry{
		{Source: softwareTypeDesktop, DisplayName: "User app", UserSID: sid, InstallPath: `%LocalAppData%\Programs\UserApp`},
	}, []UserProfile{{SID: sid, ProfilePath: `C:\Users\alice`}}, time.Time{})

	assert.Equal(t, []string{`c:\users\alice\appdata\local\programs\userapp`}, s.installDirs)
	assert.Equal(t, `C:\Users\alice\AppData\Roaming\x.exe`, s.expand(`%APPDATA%\x.exe`, sid))
	assert.Equal(t, `C:\Vendor Tools\x.exe`, s.expand(`%DD_TEST_VENDOR_DIR%\x.exe`, sid), "other variables come from the system")
	assert.Equal(t, `C:\Vendor Tools\x.exe`, s.expand(`%DD_TEST_VENDOR_DIR%\x.exe`, ""))

	t.Setenv("DD_TEST_PROFILES", `C:\Users`)
	s = newWindowsPathScanner(nil, []UserProfile{{SID: sid, ProfilePath: `%DD_TEST_PROFILES%\bob`}}, time.Time{})
	assert.Equal(t, sid, s.userSID(`C:\Users\bob\go\bin\gopls.exe`), "ProfileImagePath is expanded")
	assert.Equal(t, `C:\Users\bob\AppData\Local\x.exe`, s.expand(`%LocalAppData%\x.exe`, sid))
}

func TestWindowsFinishStopsAtDeadline(t *testing.T) {
	s := newWindowsPathScanner(nil, nil, time.Time{})
	cmd := filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")

	late := &Entry{InstallPath: cmd}
	assert.Equal(t, 1, s.finish([]*Entry{late}, time.Now().Add(-time.Second)))
	assert.Empty(t, late.Version)

	onTime := &Entry{InstallPath: cmd}
	assert.Equal(t, 0, s.finish([]*Entry{onTime}, time.Now().Add(time.Minute)))
	assert.NotEmpty(t, onTime.Version)
}

func TestOwnedByTrustedInstaller(t *testing.T) {
	// System files can have different owners across Windows build images.
	sd, err := windows.SecurityDescriptorFromString("O:S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464")
	require.NoError(t, err)
	lookup := func(string, windows.SE_OBJECT_TYPE, windows.SECURITY_INFORMATION) (*windows.SECURITY_DESCRIPTOR, error) {
		return sd, nil
	}
	assert.True(t, ownedByTrustedInstaller("component.exe", lookup))

	own := filepath.Join(t.TempDir(), "tool.exe")
	require.NoError(t, os.WriteFile(own, []byte("MZ"), 0o755))
	assert.False(t, ownedByTrustedInstaller(own, windows.GetNamedSecurityInfo))
	assert.False(t, ownedByTrustedInstaller(filepath.Join(t.TempDir(), "missing.exe"), windows.GetNamedSecurityInfo))
}

func TestWindowsPathScannerUsesExistingEntries(t *testing.T) {
	// t.TempDir() lives under a Temp directory, which is never a product directory.
	productDir, err := os.MkdirTemp(".", "vendor")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(productDir) })
	productDir, err = filepath.Abs(productDir)
	require.NoError(t, err)
	if !isSpecificWindowsDir(windowsDirKey(productDir)) {
		t.Skipf("working directory %s is not a specific directory", productDir)
	}

	const productCode = "{AC76BA86-7AD7-1033-7B44-AC0F074E4100}"
	t.Setenv("DD_TEST_PRODUCT_DIR", productDir)
	s := newWindowsPathScanner([]Entry{
		{Source: softwareTypeDesktop, DisplayName: "Vendor", uninstallFiles: []string{`%DD_TEST_PRODUCT_DIR%\unins000.exe`}},
		{Source: softwareTypeDesktop, DisplayName: "MSI product", ProductCode: productCode, uninstallFiles: []string{`MsiExec.exe`}},
		{Source: softwareTypeDesktop, DisplayName: "Located", ProductCode: "{11111111-2222-3333-4444-555555555555}", InstallPath: `"C:\Located"`},
		{Source: softwareTypeDesktop, DisplayName: "Broad", ProductCode: "{33333333-4444-5555-6666-777777777777}", InstallPath: `C:\Program Files\`},
		{Source: softwareTypeDriver, DisplayName: "Vendor Filter Driver", ProductCode: "{22222222-3333-4444-5555-666666666666}"},
	}, nil, time.Time{})

	assert.Equal(t, []string{`c:\located`}, s.installDirs)
	s.loadProductDirs()
	assert.Equal(t, []string{windowsDirKey(productDir)}, s.productDirs)
	s.productDirs = nil
	s.deadline = time.Now().Add(-time.Second)
	s.loadProductDirs()
	assert.Empty(t, s.productDirs, "no directory is checked after the scan deadline")
	assert.Equal(t, map[string]struct{}{
		packMsiGUID(productCode):                              {},
		packMsiGUID("{11111111-2222-3333-4444-555555555555}"): {},
		packMsiGUID("{33333333-4444-5555-6666-777777777777}"): {},
	}, s.msiProducts(), "with or without an InstallLocation; drivers are not MSI products")
}
