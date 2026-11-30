// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package msi

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows/registry"
)

// verifySingleAgentRegistration rejects a successful MSI command that leaves
// another Agent advertised, installed, related, or listed in Uninstall. Service
// registration is intentionally not part of this MSI inventory invariant.
func verifySingleAgentRegistration(fipsMode bool, expectedCode string) error {
	name, upgrade := AgentProductName(fipsMode), agentUpgradeCode
	if fipsMode {
		upgrade = fipsAgentUpgradeCode
	}
	// Verification 1: the requested ProductCode is the sole current-flavor
	// MSI product and Windows Installer reports it installed.
	products, err := FindMsiProductCodesByName(name)
	if err != nil {
		return err
	}
	if len(products) != 1 {
		return fmt.Errorf("expected one installed %s MSI, found %d", name, len(products))
	}
	code := products[0].Code
	if !strings.EqualFold(code, expectedCode) {
		return fmt.Errorf("requested Agent MSI %s did not become the sole installed product (found %s)", expectedCode, code)
	}
	installed, err := isMsiProductInstalled(code)
	if err != nil {
		return fmt.Errorf("query new Agent MSI %s: %w", code, err)
	}
	if !installed {
		return fmt.Errorf("new Agent MSI %s is not installed", code)
	}
	// Verification 2: its machine Installer product and LocalSystem UserData
	// registrations carry the expected Agent name.
	packed, err := packMSIGUID(code)
	if err != nil {
		return err
	}
	product := agentRegistryTarget{path: classesProductsPath + `\` + packed, identityKey: "ProductName", identityValue: name, view: registry.WOW64_64KEY}
	if err := product.verify(); err != nil {
		return fmt.Errorf("verify new Agent product registration: %w", err)
	}
	properties, err := registry.OpenKey(registry.LOCAL_MACHINE, installerUserDataPath+`\S-1-5-18\Products\`+packed+`\InstallProperties`, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return fmt.Errorf("verify new Agent product data: %w", err)
	}
	productName, _, readErr := properties.GetStringValue("DisplayName")
	_ = properties.Close()
	if readErr != nil || productName != name {
		return fmt.Errorf("unexpected new Agent product data name %q: %w", productName, readErr)
	}
	// Verification 3: the upgrade relationship and Uninstall entries refer
	// only to the requested ProductCode.
	related, err := relatedAgentProducts(upgrade)
	if err != nil {
		return err
	}
	if len(related) != 1 || !strings.EqualFold(related[0], code) {
		return fmt.Errorf("%s still has unexpected related products: %v", name, related)
	}
	uninstall, err := findUninstallRegistryProductCodes(registry.LOCAL_MACHINE, uninstallRegistryPath, name, registry.WOW64_64KEY, registry.WOW64_32KEY)
	if err != nil {
		return err
	}
	if len(uninstall) != 1 || !strings.EqualFold(uninstall[0].Code, code) {
		return fmt.Errorf("%s has unexpected Uninstall entries: %v", name, uninstallCodes(uninstall))
	}
	// Verification 4: no opposite-flavor registration.
	other, otherUpgrade := AgentProductName(!fipsMode), agentUpgradeCode
	if !fipsMode {
		otherUpgrade = fipsAgentUpgradeCode
	}
	otherRelated, err := relatedAgentProducts(otherUpgrade)
	if err != nil {
		return err
	}
	if len(otherRelated) != 0 {
		return fmt.Errorf("opposite-flavor related MSI products remain: %v", otherRelated)
	}
	otherProducts, err := FindMsiProductCodesByName(other)
	if err != nil && !errors.Is(err, errProductNotFound) {
		return err
	}
	if len(otherProducts) != 0 {
		return fmt.Errorf("opposite-flavor MSI products remain: %v", otherProducts)
	}
	otherARP, err := findUninstallRegistryProductCodes(registry.LOCAL_MACHINE, uninstallRegistryPath, other, registry.WOW64_64KEY, registry.WOW64_32KEY)
	if err != nil && !errors.Is(err, errProductNotFound) {
		return err
	}
	if len(otherARP) != 0 {
		return fmt.Errorf("opposite-flavor Uninstall entries remain: %v", uninstallCodes(otherARP))
	}
	return nil
}

func uninstallCodes(products []*Product) []string {
	codes := make([]string, 0, len(products))
	for _, product := range products {
		codes = append(codes, product.Code)
	}
	return codes
}

// These are real, separate MSI runs on the lab VM, not synthetic log strings.
// The two-related-product run proves nested REMOVE=ALL and mixed actions;
// the one-related-product run reproduces the ticket's failed removal (1603).
// A log with just an "Unknown property" warning is insufficient.
func TestMSIRepairLogComparisonLab(t *testing.T) {
	multiPath := os.Getenv("DD_TEST_MSI_MULTI_LOG")
	failurePath := os.Getenv("DD_TEST_MSI_FAILURE_LOG")
	afterPath := os.Getenv("DD_TEST_MSI_AFTER_LOG")
	if multiPath == "" || failurePath == "" || afterPath == "" {
		t.Skip("requires before/after verbose MSI logs from a snapshotted VM")
	}
	multi := readMSILabLog(t, multiPath)
	failure := readMSILabLog(t, failurePath)
	after := readMSILabLog(t, afterPath)
	// Two distinct related codes in the *same install*, not a pair of MSI runs.
	require.Regexp(t, regexp.MustCompile(`(?m)Property\(S\): WIX_UPGRADE_DETECTED = \{[0-9A-F-]+\};\{[0-9A-F-]+\}`), multi)
	start := strings.Index(multi, "RemoveExistingProducts.")
	end := strings.LastIndex(multi, "RemoveExistingProducts. Return value")
	require.Greater(t, end, start)
	nested := multi[start:end]
	require.Contains(t, nested, "REMOVE = ALL")
	require.Contains(t, nested, "UnpublishFeatures.")
	require.Contains(t, nested, "InstallServices.")
	require.Contains(t, failure, "REMOVE = ALL")
	require.Contains(t, failure, "embedded3.COMPRESSED doesn't exist")
	require.Contains(t, failure, "RemoveExistingProducts. Return value 3")
	require.Contains(t, failure, "MainEngineThread is returning 1603")
	require.NotContains(t, after, "Property(S): WIX_UPGRADE_DETECTED = {")
	require.NotContains(t, after, "REMOVE = ALL")
	require.Contains(t, after, "MainEngineThread is returning 0")
	service, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\datadogagent`, registry.QUERY_VALUE)
	require.NoError(t, err, "the after-install Agent service must be registered")
	require.NoError(t, service.Close())
}

func TestFIPSMSIRepairLogComparisonLab(t *testing.T) {
	beforePath := os.Getenv("DD_TEST_FIPS_MSI_BEFORE_LOG")
	afterPath := os.Getenv("DD_TEST_FIPS_MSI_AFTER_LOG")
	if beforePath == "" || afterPath == "" {
		t.Skip("requires before/after FIPS MSI logs from a snapshotted VM")
	}
	before := readMSILabLog(t, beforePath)
	after := readMSILabLog(t, afterPath)
	require.Contains(t, before, "Product: Datadog FIPS Agent -- Installation failed")
	require.Contains(t, before, "REMOVE = ALL")
	require.Contains(t, before, "RemoveExistingProducts. Return value 3")
	require.Contains(t, before, "MainEngineThread is returning 1603")
	require.NotContains(t, after, "Property(S): WIX_UPGRADE_DETECTED = {")
	require.NotContains(t, after, "REMOVE = ALL")
	require.Contains(t, after, "MainEngineThread is returning 0")
	service, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\datadogagent`, registry.QUERY_VALUE)
	require.NoError(t, err)
	require.NoError(t, service.Close())
}

func readMSILabLog(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	if len(data) >= 2 && data[0] == 0xff && data[1] == 0xfe {
		require.Zero(t, (len(data)-2)%2)
		units := make([]uint16, (len(data)-2)/2)
		for i := range units {
			units[i] = binary.LittleEndian.Uint16(data[2+i*2:])
		}
		return string(utf16.Decode(units))
	}
	return string(data)
}

// Run only on the lab VM after its saved synthetic registrations have been
// removed and the signed FIPS 7.86 MSI is the sole Agent in MSI and ARP.
func TestVerifySingleAgentRegistrationLab(t *testing.T) {
	if os.Getenv("DD_TEST_MSI_CLEAN_VM") != "1" {
		t.Skip("requires the dedicated VM with only FIPS 7.86 installed")
	}
	require.NoError(t, verifySingleAgentRegistration(true, "{BA59B6E3-5CB0-40F8-8F1F-5A31CF7CC012}"))
	require.Error(t, verifySingleAgentRegistration(true, "{5FB6A849-C515-4C16-A32A-553CD5C106E1}"))
	require.Error(t, verifySingleAgentRegistration(false, "{BA59B6E3-5CB0-40F8-8F1F-5A31CF7CC012}"))
}

// This opt-in VM test validates product-scoped backup and removal of the
// synthetic old code without cleaning the genuinely installed new Agent.
// It must not call CleanAgentRegistration for the FIPS flavor here: that
// standalone function would also clean the installed new FIPS product.
// The synthetic old registration must be absent beforehand; an interrupted
// run is recovered from the host snapshot.
func TestCleanOldRegistrationWithLiveNewAgentLab(t *testing.T) {
	if os.Getenv("DD_TEST_MSI_RECONCILE_LAB") != "1" {
		t.Skip("requires a disposable snapshotted VM with only FIPS 7.86 installed")
	}
	code := "{5FB6A849-C515-4C16-A32A-553CD5C106E1}"
	packed, err := packMSIGUID(code)
	require.NoError(t, err)
	p := classesProductsPath + `\` + packed
	a := uninstallRegistryPath + `\` + code
	for _, target := range []agentRegistryTarget{{path: p, view: registry.WOW64_64KEY}, {path: a, view: registry.WOW64_32KEY}} {
		exists, err := targetExists(target)
		require.NoError(t, err)
		require.False(t, exists, "do not overwrite an existing registration")
	}
	upgrade, err := packMSIGUID(fipsAgentUpgradeCode)
	require.NoError(t, err)
	g := agentRegistryTarget{path: classesUpgradesPath + `\` + upgrade, value: packed, view: registry.WOW64_64KEY}
	gInstaller := agentRegistryTarget{path: installerUpgradesPath + `\` + upgrade, value: packed, view: registry.WOW64_64KEY}
	for _, target := range []agentRegistryTarget{g, gInstaller} {
		exists, err := targetExists(target)
		require.NoError(t, err)
		require.False(t, exists)
	}
	require.NoError(t, verifySingleAgentRegistration(true, "{BA59B6E3-5CB0-40F8-8F1F-5A31CF7CC012}"))
	product, _, err := registry.CreateKey(registry.LOCAL_MACHINE, p, registry.SET_VALUE|registry.WOW64_64KEY)
	require.NoError(t, err)
	require.NoError(t, product.SetStringValue("ProductName", "Datadog FIPS Agent"))
	require.NoError(t, product.Close())
	arp, _, err := registry.CreateKey(registry.LOCAL_MACHINE, a, registry.SET_VALUE|registry.WOW64_32KEY)
	require.NoError(t, err)
	require.NoError(t, arp.SetStringValue("DisplayName", "Datadog FIPS Agent"))
	require.NoError(t, arp.Close())
	mapping, err := registry.OpenKey(registry.LOCAL_MACHINE, g.path, registry.SET_VALUE|registry.WOW64_64KEY)
	require.NoError(t, err)
	require.NoError(t, mapping.SetStringValue(g.value, ""))
	require.NoError(t, mapping.Close())
	installerMapping, _, err := registry.CreateKey(registry.LOCAL_MACHINE, gInstaller.path, registry.SET_VALUE|registry.WOW64_64KEY)
	require.NoError(t, err)
	require.NoError(t, installerMapping.SetStringValue(gInstaller.value, ""))
	require.NoError(t, installerMapping.Close())
	require.Error(t, verifySingleAgentRegistration(true, "{BA59B6E3-5CB0-40F8-8F1F-5A31CF7CC012}"), "a successful MSI with old related products must not count as clean")
	snapshot, err := inspectAgentRegistration(code, fipsAgentUpgradeCode)
	require.NoError(t, err)
	targets, err := agentRegistrationTargetsFromSnapshot(code, "Datadog FIPS Agent", snapshot)
	require.NoError(t, err)
	require.Len(t, targets, 4)
	checked, backup, err := writeRegistrationBackup(code, targets)
	require.NoError(t, err)
	require.FileExists(t, backup)
	for i, target := range targets {
		require.NoError(t, removeBackedUpEntry(context.Background(), checked.Entries[i], target))
		require.NoError(t, target.absent())
	}
	require.NoError(t, verifySingleAgentRegistration(true, "{BA59B6E3-5CB0-40F8-8F1F-5A31CF7CC012}"))
}

// On the lab VM a live FIPS Agent remains untouched while the public cleaner
// removes an independently staged, non-installed standard Agent registration.
// The empty standard upgrade-code key left by this test has no product values.
func TestCleanAgentRegistrationLab(t *testing.T) {
	if os.Getenv("DD_TEST_MSI_CLEAN_STANDARD_LAB") != "1" {
		t.Skip("requires a disposable snapshotted VM with only FIPS 7.86 installed")
	}
	code := "{5071E877-08D6-4B59-8A3E-E9E87B451111}"
	packed, err := packMSIGUID(code)
	require.NoError(t, err)
	up, err := packMSIGUID(agentUpgradeCode)
	require.NoError(t, err)
	p := classesProductsPath + `\` + packed
	a := uninstallRegistryPath + `\` + code
	u := agentRegistryTarget{path: installerUserDataPath + `\S-1-5-18\Products\` + packed, view: registry.WOW64_64KEY, emptyUserData: true}
	g := agentRegistryTarget{path: classesUpgradesPath + `\` + up, value: packed, view: registry.WOW64_64KEY}
	gInstaller := agentRegistryTarget{path: installerUpgradesPath + `\` + up, value: packed, view: registry.WOW64_64KEY}
	for _, target := range []agentRegistryTarget{{path: p, view: registry.WOW64_64KEY}, {path: a, view: registry.WOW64_64KEY}, u, g, gInstaller} {
		exists, err := targetExists(target)
		require.NoError(t, err)
		require.False(t, exists, "do not overwrite existing MSI registration")
	}
	require.NoError(t, verifySingleAgentRegistration(true, "{BA59B6E3-5CB0-40F8-8F1F-5A31CF7CC012}"))
	product, _, err := registry.CreateKey(registry.LOCAL_MACHINE, p, registry.SET_VALUE|registry.WOW64_64KEY)
	require.NoError(t, err)
	require.NoError(t, product.SetStringValue("ProductName", "Datadog Agent"))
	require.NoError(t, product.Close())
	arp, _, err := registry.CreateKey(registry.LOCAL_MACHINE, a, registry.SET_VALUE|registry.WOW64_64KEY)
	require.NoError(t, err)
	require.NoError(t, arp.SetStringValue("DisplayName", "Datadog Agent"))
	require.NoError(t, arp.SetStringValue("DisplayVersion", "7.85.0.0"))
	require.NoError(t, arp.Close())
	mapping, _, err := registry.CreateKey(registry.LOCAL_MACHINE, g.path, registry.SET_VALUE|registry.WOW64_64KEY)
	require.NoError(t, err)
	require.NoError(t, mapping.SetStringValue(g.value, ""))
	require.NoError(t, mapping.Close())
	installerMapping, _, err := registry.CreateKey(registry.LOCAL_MACHINE, gInstaller.path, registry.SET_VALUE|registry.WOW64_64KEY)
	require.NoError(t, err)
	require.NoError(t, installerMapping.SetStringValue(gInstaller.value, ""))
	require.NoError(t, installerMapping.Close())
	require.Error(t, verifySingleAgentRegistration(true, "{BA59B6E3-5CB0-40F8-8F1F-5A31CF7CC012}"), "opposite-flavor ghost is not a clean Agent inventory")
	emptyData, _, err := registry.CreateKey(registry.LOCAL_MACHINE, u.path, registry.QUERY_VALUE|registry.SET_VALUE|registry.WOW64_64KEY)
	require.NoError(t, err)
	// The populated UserData product tree is attributed by the Installer
	// product and Uninstall names. This test later exercises empty UserData.
	require.NoError(t, emptyData.SetStringValue("SyntheticProbe", "1"))
	inventory, err := InspectAgentMSIInventory(false)
	require.NoError(t, err)
	require.Len(t, inventory.Products, 1)
	require.Equal(t, code, inventory.Products[0].Code)
	require.Equal(t, "Datadog Agent", inventory.Products[0].Name)
	require.Equal(t, "7.85.0.0", inventory.Products[0].Version) // ARP fallback when MSI version is unreadable.
	require.Equal(t, "advertised (1)", inventory.Products[0].MSIState)
	require.Equal(t, "nonempty", inventory.Products[0].UserData)
	require.Equal(t, []string{"64-bit"}, inventory.Products[0].UninstallViews)
	require.NotNil(t, inventory.Products[0].ComponentClients)
	require.Zero(t, *inventory.Products[0].ComponentClients)
	snapshot, err := inspectAgentRegistration(code, agentUpgradeCode)
	require.NoError(t, err)
	fullTargets, err := agentRegistrationTargetsFromSnapshot(code, "Datadog Agent", snapshot)
	require.NoError(t, err)
	require.Len(t, fullTargets, 5)
	require.Equal(t, "user_data", agentRegistryTargetKind(fullTargets[1]))
	for _, target := range []agentRegistryTarget{{path: p, identityKey: "ProductName", identityValue: "Datadog Agent", view: registry.WOW64_64KEY}, {path: a, identityKey: "DisplayName", identityValue: "Datadog Agent", view: registry.WOW64_64KEY}, g, gInstaller} {
		require.NoError(t, target.verify())
	}
	marker := agentRegistryTarget{path: u.path, identityKey: "SyntheticProbe", identityValue: "1", view: registry.WOW64_64KEY}
	_, backup, err := writeRegistrationBackup(code, []agentRegistryTarget{marker})
	require.NoError(t, err)
	require.FileExists(t, backup)
	require.NoError(t, emptyData.DeleteValue("SyntheticProbe"))
	require.NoError(t, emptyData.Close())
	require.NoError(t, u.verify())
	snapshot, err = inspectAgentRegistration(code, agentUpgradeCode)
	require.NoError(t, err)
	oldTargets, err := agentRegistrationTargetsFromSnapshot(code, "Datadog Agent", snapshot)
	require.NoError(t, err)
	// If even the first entry cannot be backed up, not one entry may be
	// removed and the installation must not proceed.
	oldDir := paths.DatadogInstallerData
	badDir := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(badDir, nil, 0600))
	paths.DatadogInstallerData = badDir
	blocked, backupErr := CleanAgentRegistration(context.Background(), false)
	paths.DatadogInstallerData = oldDir
	require.Error(t, backupErr)
	require.Equal(t, "backup", blocked.Phase)
	require.Zero(t, blocked.Repaired)
	for _, target := range oldTargets {
		require.NoError(t, target.verify())
	}
	result, err := CleanAgentRegistration(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, 5, result.Detected)
	require.Equal(t, 5, result.Repaired)
	require.Len(t, result.BackupPaths, 1)
	require.FileExists(t, result.BackupPaths[0])
	for _, target := range oldTargets {
		require.NoError(t, target.absent())
	}
	require.NoError(t, verifySingleAgentRegistration(true, "{BA59B6E3-5CB0-40F8-8F1F-5A31CF7CC012}"))
	// Recover from the retained product-scoped backup, including each mapping
	// value without overwriting its shared upgrade-code key.
	script := filepath.Join(filepath.Dir(result.BackupPaths[0]), "restore.ps1")
	output, err := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", script).CombinedOutput()
	require.NoError(t, err, "%s", output)
	for _, target := range oldTargets {
		require.NoError(t, target.verify())
	}
	// A repeat cleanup must work after recovery and retain a NEW backup.
	again, err := CleanAgentRegistration(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, 5, again.Repaired)
	for _, target := range oldTargets {
		require.NoError(t, target.absent())
	}
	require.NoError(t, verifySingleAgentRegistration(true, "{BA59B6E3-5CB0-40F8-8F1F-5A31CF7CC012}"))
}

// A populated Installer UserData-only registration is invisible to name-based MSI enumeration,
// but its InstallProperties DisplayName can independently identify the Agent.
// Run only on a snapshotted VM with the synthetic GUID confirmed unused.
func TestCleanUserDataOnlyLab(t *testing.T) {
	if os.Getenv("DD_TEST_MSI_U_ONLY_LAB") != "1" {
		t.Skip("requires a disposable snapshotted MSI repair VM")
	}
	code := "{5071E877-08D6-4B59-8A3E-E9E87B451111}"
	packed, err := packMSIGUID(code)
	require.NoError(t, err)
	u := agentRegistryTarget{path: installerUserDataPath + `\S-1-5-18\Products\` + packed, view: registry.WOW64_64KEY, populatedUserData: true, identityValue: "Datadog Agent"}
	present, err := targetExists(u)
	require.NoError(t, err)
	state, err := rawAgentMSIState(code)
	require.NoError(t, err)
	require.NotEqual(t, "installed (5)", state)
	if present {
		// An interrupted lab run may have left our exact synthetic fixture.
		// Never overwrite a product-data key that lacks its marker.
		properties, err := registry.OpenKey(registry.LOCAL_MACHINE, u.path+`\InstallProperties`, registry.QUERY_VALUE|registry.WOW64_64KEY)
		require.NoError(t, err)
		name, _, nameErr := properties.GetStringValue("DisplayName")
		marker, _, markerErr := properties.GetStringValue("SyntheticProbe")
		require.NoError(t, properties.Close())
		require.NoError(t, nameErr)
		require.NoError(t, markerErr)
		require.Equal(t, "Datadog Agent", name)
		require.Equal(t, "1", marker)
	} else {
		properties, _, err := registry.CreateKey(registry.LOCAL_MACHINE, u.path+`\InstallProperties`, registry.SET_VALUE|registry.WOW64_64KEY)
		require.NoError(t, err)
		require.NoError(t, properties.SetStringValue("DisplayName", "Datadog Agent"))
		require.NoError(t, properties.SetStringValue("SyntheticProbe", "1"))
		require.NoError(t, properties.Close())
	}
	codes, err := agentNamedRegistrationCodes("Datadog Agent")
	require.NoError(t, err)
	require.True(t, codes[code])
	state, err = rawAgentMSIState(code)
	require.NoError(t, err)
	require.NotEqual(t, "installed (5)", state, "a U-only fixture must not be treated as an installed MSI")
	result, err := CleanAgentRegistration(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, 1, result.Repaired)
	require.Len(t, result.BackupPaths, 1)
	require.FileExists(t, result.BackupPaths[0])
	require.NoError(t, u.absent())
	script := filepath.Join(filepath.Dir(result.BackupPaths[0]), "restore.ps1")
	output, err := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", script).CombinedOutput()
	require.NoError(t, err, "%s", output)
	require.NoError(t, u.verify())
	again, err := CleanAgentRegistration(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, 1, again.Repaired)
	require.NoError(t, u.absent())
}

// An upgrade-code mapping without a name-bearing product registration is
// eligible for removal only when its code has no Installer product, Uninstall,
// or UserData registration. Never delete the shared key.
func TestCleanUpgradeMappingOnlyLab(t *testing.T) {
	if os.Getenv("DD_TEST_MSI_G_ONLY_LAB") != "1" {
		t.Skip("requires a disposable snapshotted MSI repair VM")
	}
	code := "{5071E877-08D6-4B59-8A3E-E9E87B451111}"
	packed, err := packMSIGUID(code)
	require.NoError(t, err)
	upgrade, err := packMSIGUID(agentUpgradeCode)
	require.NoError(t, err)
	g := agentRegistryTarget{path: classesUpgradesPath + `\` + upgrade, value: packed, view: registry.WOW64_64KEY}
	gInstaller := agentRegistryTarget{path: installerUpgradesPath + `\` + upgrade, value: packed, view: registry.WOW64_64KEY}
	codes, err := agentNamedRegistrationCodes("Datadog Agent")
	require.NoError(t, err)
	require.False(t, codes[code], "fixture must not have name-bearing registration")
	for _, target := range []agentRegistryTarget{g, gInstaller} {
		present, err := targetExists(target)
		require.NoError(t, err)
		require.False(t, present, "do not overwrite a real upgrade mapping")
		key, _, err := registry.CreateKey(registry.LOCAL_MACHINE, target.path, registry.SET_VALUE|registry.WOW64_64KEY)
		require.NoError(t, err)
		require.NoError(t, key.SetStringValue(target.value, ""))
		require.NoError(t, key.Close())
	}
	snapshot, err := inspectAgentRegistration(code, agentUpgradeCode)
	require.NoError(t, err)
	targets, err := orphanedUpgradeMappingTargetsFromSnapshot(code, snapshot)
	require.NoError(t, err)
	require.Equal(t, []agentRegistryTarget{g, gInstaller}, targets)
	result, err := CleanAgentRegistration(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, 2, result.Repaired)
	require.Len(t, result.BackupPaths, 1)
	for _, target := range targets {
		require.NoError(t, target.absent())
	}
	script := filepath.Join(filepath.Dir(result.BackupPaths[0]), "restore.ps1")
	output, err := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", script).CombinedOutput()
	require.NoError(t, err, "%s", output)
	for _, target := range targets {
		require.NoError(t, target.verify())
	}
	again, err := CleanAgentRegistration(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, 2, again.Repaired)
	for _, target := range targets {
		require.NoError(t, target.absent())
	}
}

// Recover a synthetic A64 ghost if the separate full restore/re-clean lab
// test is interrupted. Never remove it without the cleaner's fresh backup.
func TestCleanStrandedStandardGhostLab(t *testing.T) {
	if os.Getenv("DD_TEST_MSI_STRANDED_GHOST_LAB") != "1" {
		t.Skip("requires the explicitly staged disposable VM")
	}
	code := "{5071E877-08D6-4B59-8A3E-E9E87B451111}"
	target := agentRegistryTarget{path: uninstallRegistryPath + `\` + code, view: registry.WOW64_64KEY}
	exists, err := targetExists(target)
	require.NoError(t, err)
	require.True(t, exists, "only run when the synthetic ghost is present")
	result, err := CleanAgentRegistration(context.Background(), false)
	require.NoError(t, err)
	require.Equal(t, 1, result.Repaired)
	require.Len(t, result.BackupPaths, 1)
	require.NoError(t, target.absent())
	require.NoError(t, verifySingleAgentRegistration(true, "{BA59B6E3-5CB0-40F8-8F1F-5A31CF7CC012}"))
}

// TestMeasureAgentComponentCleanupLab times the actual registry traversal and
// product-scoped cleanup on a disposable, snapshotted Windows VM. It stages
// only synthetic MSI identity and component keys; it does not uninstall an MSI.
func TestMeasureAgentComponentCleanupLab(t *testing.T) {
	if os.Getenv("DD_TEST_MSI_COMPONENT_TIMING_LAB") != "1" {
		t.Skip("requires a disposable snapshotted Windows MSI lab VM")
	}
	count := 32
	if requested := os.Getenv("DD_TEST_MSI_COMPONENT_TIMING_COUNT"); requested != "" {
		parsed, err := strconv.Atoi(requested)
		require.NoError(t, err)
		require.GreaterOrEqual(t, parsed, 1)
		require.LessOrEqual(t, parsed, 702)
		count = parsed
	}
	const code = "{5071E877-08D6-4B59-8A3E-E9E87B452222}"
	packed, err := packMSIGUID(code)
	require.NoError(t, err)
	named, err := agentNamedRegistrationCodes("Datadog Agent")
	require.NoError(t, err)
	require.Empty(t, named, "do not run cleanup with any other standard Agent registration")
	mappings, err := agentUpgradeMappings(agentUpgradeCode)
	require.NoError(t, err)
	require.Empty(t, mappings)
	productPath := classesProductsPath + `\` + packed
	featuresPath := classesFeaturesPath + `\` + packed
	var components []string
	for i := 0; i < count; i++ {
		componentGUID := fmt.Sprintf("{C15A0022-0100-4300-8000-%012X}", i)
		component, err := packMSIGUID(componentGUID)
		require.NoError(t, err)
		components = append(components, localSystemComponentsPath+`\`+component)
	}
	for _, path := range append(append([]string{productPath, featuresPath}, components...), components[0]+`\`+packed) {
		exists, err := targetExists(agentRegistryTarget{path: path, view: registry.WOW64_64KEY})
		require.NoError(t, err)
		require.False(t, exists, "do not modify an existing registration at %s", path)
	}
	product, _, err := registry.CreateKey(registry.LOCAL_MACHINE, productPath, registry.SET_VALUE|registry.WOW64_64KEY)
	require.NoError(t, err)
	require.NoError(t, product.SetStringValue("ProductName", "Datadog Agent"))
	require.NoError(t, product.Close())
	features, _, err := registry.CreateKey(registry.LOCAL_MACHINE, featuresPath, registry.SET_VALUE|registry.WOW64_64KEY)
	require.NoError(t, err)
	require.NoError(t, features.SetStringValue("SyntheticFeature", "1"))
	require.NoError(t, features.Close())
	for i, path := range components {
		component, _, err := registry.CreateKey(registry.LOCAL_MACHINE, path, registry.SET_VALUE|registry.WOW64_64KEY)
		require.NoError(t, err)
		require.NoError(t, component.SetStringValue(packed, "synthetic-client"))
		if i == 0 {
			// Keep another client's value and a product-specific metadata child.
			require.NoError(t, component.SetStringValue("UNRELATED_TEST_CLIENT", "keep"))
		}
		require.NoError(t, component.Close())
	}
	metadata, _, err := registry.CreateKey(registry.LOCAL_MACHINE, components[0]+`\`+packed, registry.SET_VALUE|registry.WOW64_64KEY)
	require.NoError(t, err)
	require.NoError(t, metadata.SetStringValue("ProductVersion", "7.85.0.0"))
	require.NoError(t, metadata.Close())

	inventoryStart := time.Now()
	_, err = inspectAgentRegistration(code, agentUpgradeCode)
	require.NoError(t, err)
	inventoryDuration := time.Since(inventoryStart)
	componentsFound, err := agentComponentTargets(packed)
	require.NoError(t, err)
	require.Len(t, componentsFound, count+1)
	t.Logf("inventory: %s for %d staged component subkeys; component search found %d entries", inventoryDuration, count, len(componentsFound))
	if os.Getenv("DD_TEST_MSI_COMPONENT_CHANGED_LAB") == "1" {
		// Prove a change after the persisted backup cannot be silently deleted.
		original, filename, err := writeRegistrationBackup(code, componentsFound[:1])
		require.NoError(t, err)
		require.FileExists(t, filename)
		changed, err := registry.OpenKey(registry.LOCAL_MACHINE, componentsFound[0].path, registry.SET_VALUE|registry.WOW64_64KEY)
		require.NoError(t, err)
		require.NoError(t, changed.SetStringValue(packed, "changed-after-backup"))
		require.NoError(t, changed.Close())
		require.Error(t, removeBackedUpEntry(context.Background(), original.Entries[0], componentsFound[0]))
		unchanged, err := registry.OpenKey(registry.LOCAL_MACHINE, componentsFound[0].path, registry.QUERY_VALUE|registry.WOW64_64KEY)
		require.NoError(t, err)
		value, _, err := unchanged.GetStringValue(packed)
		require.NoError(t, err)
		require.Equal(t, "changed-after-backup", value)
		require.NoError(t, unchanged.Close())
	}
	cleanupStart := time.Now()
	result, err := CleanAgentRegistration(context.Background(), false)
	cleanupDuration := time.Since(cleanupStart)
	t.Logf("cleanup: %s, %d entries repaired, %d verified backups", cleanupDuration, result.Repaired, len(result.BackupPaths))
	require.NoError(t, err)
	require.Equal(t, count+3, result.Repaired) // P, Features, clients and metadata child.
	require.Len(t, result.BackupPaths, 1)
	for _, path := range components[1:] {
		exists, err := targetExists(agentRegistryTarget{path: path, view: registry.WOW64_64KEY})
		require.NoError(t, err)
		require.False(t, exists, "empty component key should be pruned")
	}
	shared, err := registry.OpenKey(registry.LOCAL_MACHINE, components[0], registry.QUERY_VALUE|registry.WOW64_64KEY)
	require.NoError(t, err)
	value, _, err := shared.GetStringValue("UNRELATED_TEST_CLIENT")
	require.NoError(t, err)
	require.Equal(t, "keep", value)
	_, _, err = shared.GetStringValue(packed)
	require.ErrorIs(t, err, registry.ErrNotExist)
	require.NoError(t, shared.Close())
	metadataExists, err := targetExists(agentRegistryTarget{path: components[0] + `\` + packed, view: registry.WOW64_64KEY})
	require.NoError(t, err)
	require.False(t, metadataExists)
	// The remaining key and value were created by this test, not MSI.
	shared, err = registry.OpenKey(registry.LOCAL_MACHINE, components[0], registry.SET_VALUE|registry.WOW64_64KEY)
	require.NoError(t, err)
	require.NoError(t, shared.DeleteValue("UNRELATED_TEST_CLIENT"))
	require.NoError(t, shared.Close())
	require.NoError(t, pruneComponentKey(components[0]))
	if os.Getenv("DD_TEST_MSI_COMPONENT_RESTORE_LAB") == "1" {
		// Test the actual shipped recovery command against the deleted entries,
		// then clean them again so the VM remains in its original state.
		script := filepath.Join(filepath.Dir(result.BackupPaths[0]), "restore.ps1")
		output, err := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", script).CombinedOutput()
		require.NoError(t, err, "%s", output)
		output, err = exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", script).CombinedOutput()
		require.NoError(t, err, "recovery should also be safe to repeat: %s", output)
		for _, path := range append([]string{productPath, featuresPath}, components...) {
			exists, err := targetExists(agentRegistryTarget{path: path, view: registry.WOW64_64KEY})
			require.NoError(t, err)
			require.True(t, exists, "recovery did not recreate %s", path)
		}
		changed, err := registry.OpenKey(registry.LOCAL_MACHINE, components[0], registry.SET_VALUE|registry.QUERY_VALUE|registry.WOW64_64KEY)
		require.NoError(t, err)
		require.NoError(t, changed.SetStringValue(packed, "changed-after-recovery"))
		require.NoError(t, changed.Close())
		output, err = exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", script).CombinedOutput()
		require.Error(t, err, "recovery must refuse to overwrite changed data: %s", output)
		changed, err = registry.OpenKey(registry.LOCAL_MACHINE, components[0], registry.QUERY_VALUE|registry.WOW64_64KEY)
		require.NoError(t, err)
		value, _, err := changed.GetStringValue(packed)
		require.NoError(t, err)
		require.Equal(t, "changed-after-recovery", value)
		require.NoError(t, changed.Close())
		again, err := CleanAgentRegistration(context.Background(), false)
		require.NoError(t, err)
		require.Equal(t, count+3, again.Repaired)
	}
}

// Read the signed MSI database without changing the running installation.
func TestReadMSIProductCodeLab(t *testing.T) {
	if os.Getenv("DD_TEST_MSI_READ_CODE_LAB") != "1" {
		t.Skip("requires the signed FIPS 7.85 fixture on the VM")
	}
	code, err := readMSIProperty(`C:\msi-repair-lab\datadog-fips-agent-7.85.0.msi`, "ProductCode")
	require.NoError(t, err)
	require.Equal(t, "{5FB6A849-C515-4C16-A32A-553CD5C106E1}", code)
}

func TestRegistrationTargetsUseSnapshot(t *testing.T) {
	code := "{6FD3BC04-9BEC-488B-B9C9-7426B52F00D2}"
	snapshot := agentRegistrationSnapshot{
		classesProduct:   &namedRegistrationKey{target: agentRegistryTarget{path: "classes-product", identityKey: "ProductName", allowMissingName: true}, name: "Datadog Agent"},
		uninstallEntries: []namedRegistrationKey{{target: agentRegistryTarget{path: "uninstall-entry", identityKey: "DisplayName", allowMissingName: true}}},
		userDataEntries:  []namedRegistrationKey{{target: agentRegistryTarget{path: "user-data-product", populatedUserData: true}}},
	}
	targets, err := agentRegistrationTargetsFromSnapshot(code, "Datadog Agent", snapshot)
	require.NoError(t, err)
	require.Len(t, targets, 3)
	require.Equal(t, []string{"uninstall-entry", "user-data-product", "classes-product"}, []string{targets[0].path, targets[1].path, targets[2].path})
	require.Equal(t, "Datadog Agent", targets[0].identityValue)
	require.Equal(t, "Datadog Agent", targets[1].identityValue)
	snapshot.userDataEntries[0].name = "Another Product"
	_, err = agentRegistrationTargetsFromSnapshot(code, "Datadog Agent", snapshot)
	require.ErrorContains(t, err, "conflicting product data name")
}

func TestAgentRegistryTargetPaths(t *testing.T) {
	path := uninstallRegistryPath + `\{5FB6A849-C515-4C16-A32A-553CD5C106E1}`
	base := agentRegistryTarget{path: path, view: registry.WOW64_64KEY}
	require.Equal(t, path, base.physicalPath())
	base.view = registry.WOW64_32KEY
	require.Equal(t, `SOFTWARE\Wow6432Node\Microsoft\Windows\CurrentVersion\Uninstall\{5FB6A849-C515-4C16-A32A-553CD5C106E1}`, base.physicalPath())
}

func TestPackMSIGUID(t *testing.T) {
	for _, tc := range []struct {
		guid, packed string
	}{
		{"{5071E877-08D6-4B59-8A3E-E9E87B451111}", "778E17056D8095B4A8E39E8EB7541111"},
		{agentUpgradeCode, "B12405C0BFEA51F48A90A72F656D805A"},
		{fipsAgentUpgradeCode, "471124ED51699EF48B8AB2F321B3CDF4"},
		{"{BA59B6E3-5CB0-40F8-8F1F-5A31CF7CC012}", "3E6B95AB0BC58F04F8F1A513FCC70C21"},
		{"{3E25F591-0DB8-4C2B-A18E-2788C56253FF}", "195F52E38BD0B2C41AE872885C2635FF"},
	} {
		got, err := packMSIGUID(tc.guid)
		require.NoError(t, err)
		require.Equal(t, tc.packed, got)
	}
	_, err := packMSIGUID("not a product code")
	require.Error(t, err)
	for _, code := range []string{"{5071E877-08D6-4B59-8A3E-E9E87B451111}", agentUpgradeCode, fipsAgentUpgradeCode} {
		packed, err := packMSIGUID(code)
		require.NoError(t, err)
		decoded, err := unpackMSIGUID(packed)
		require.NoError(t, err)
		require.Equal(t, code, decoded)
	}
	_, err = unpackMSIGUID("not-a-compressed-product-code")
	require.Error(t, err)
}

func (t agentRegistryTarget) absent() error {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, t.path, registry.QUERY_VALUE|t.view)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer key.Close()
	if t.value != "" {
		values, err := key.ReadValueNames(0)
		if err != nil {
			return err
		}
		for _, value := range values {
			if strings.EqualFold(value, t.value) {
				return fmt.Errorf("Agent upgrade mapping still present: %s", t.value)
			}
		}
		return nil
	}
	return fmt.Errorf("Agent registration still present: %s", t.path)
}
