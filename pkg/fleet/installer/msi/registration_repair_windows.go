// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package msi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/telemetry"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/winutil"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	// Only these two MSI upgrade families are eligible. The Datadog Installer is separate.
	agentUpgradeCode      = "{0C50421B-AEFB-4F15-A809-7AF256D608A5}"
	fipsAgentUpgradeCode  = "{DE421174-9615-4FE9-B8A8-2B3F123BDC4F}"
	classesProductsPath   = `SOFTWARE\Classes\Installer\Products`
	classesUpgradesPath   = `SOFTWARE\Classes\Installer\UpgradeCodes`
	installerUpgradesPath = `SOFTWARE\Microsoft\Windows\CurrentVersion\Installer\UpgradeCodes`
	installerUserDataPath = `SOFTWARE\Microsoft\Windows\CurrentVersion\Installer\UserData`
)

// RegistrationRepairResult contains counts of detected/removed registry entries
// for reconciliation.
// BackupPaths point to retained product-scoped recovery files;
// they must not be sent as telemetry tags.
type RegistrationRepairResult struct {
	Detected    int
	Repaired    int
	BackupPaths []string
	// Phase is a fixed diagnostic label; it contains no registry contents.
	Phase string
}

// CleanAgentRegistration removes leftover MSI registration for the requested
// Agent flavor so stale entries do not interfere with a subsequent install.
// Currently callers run it only after /x succeeds (or no /x is needed).
// We do not use registry cleanup after a failed /x, though Microsoft's
// troubleshooter does; that could be a future recovery path.
//
// Discover Agent-named codes and upgrade mappings, validate the planned entries
// before changing anything, then save and read back a product-scoped recovery
// artifact before removing each product's exact entries. Retain the artifact
// and restore script for manual recovery.
//
// This cleanup does not remove Agent services or files, even when MSI components reference them.
// Microsoft's troubleshooter uses component paths to back up and delete unshared files;
// a future recovery path could consider that here.
func CleanAgentRegistration(ctx context.Context, fipsMode bool) (result RegistrationRepairResult, err error) {
	result = RegistrationRepairResult{Phase: "inventory"}
	name, upgrade := AgentProductName(fipsMode), agentUpgradeCode
	if fipsMode {
		upgrade = fipsAgentUpgradeCode
	}
	var refusedCode string
	var entryFailed bool
	versions := make(map[string]string)
	defer func() {
		// Entry failures already emit their own span.
		if err != nil && !entryFailed {
			recordAgentCleanupBoundaryFailure(ctx, name, result.Phase, refusedCode, versions[refusedCode], err)
		}
	}()

	// Step 1: Discover codes with an Agent name and codes in its upgrade family.
	namedCodes, err := agentNamedRegistrationCodes(name)
	if err != nil {
		return result, err
	}
	mappings, err := agentUpgradeMappings(upgrade)
	if err != nil {
		return result, err
	}
	if len(namedCodes) == 0 && len(mappings) == 0 {
		result.Phase = "no_candidate"
		return result, nil
	}
	// Step 2: Plan and validate *all* named product entries before any deletion.
	// An upgrade-mapping-only code may remove its mapping, not P/A/UserData.
	targets, code, err := planAgentRegistrationCleanup(ctx, name, upgrade, namedCodes, mappings, versions)
	if err != nil {
		refusedCode = code
		return result, err
	}
	result.Detected = len(targets)
	byCode := make(map[string][]agentRegistryTarget)
	for _, entry := range targets {
		byCode[entry.code] = append(byCode[entry.code], entry.target)
	}

	// Step 3: For each Agent-attributed product, discover exact component
	// references. Remove those first so a failed or interrupted cleanup still
	// leaves a name-bearing product registration or upgrade mapping that a retry
	// can use to rediscover the remaining components. Back up the whole product
	// (components and registration) before deleting any of its entries.
	for _, code := range sortedAgentCodes(namedCodes) {
		packed, packErr := packMSIGUID(code)
		if packErr != nil {
			refusedCode = code
			return result, packErr
		}
		components, scanErr := agentComponentTargets(packed)
		if scanErr != nil {
			refusedCode = code
			return result, scanErr
		}
		byCode[code] = append(components, byCode[code]...)
		result.Detected += len(components)
	}
	codes := make(map[string]bool, len(byCode))
	for code := range byCode {
		codes[code] = true
	}
	for _, code := range sortedAgentCodes(codes) {
		result.Phase = "backup"
		checked, filename, backupErr := writeRegistrationBackup(code, byCode[code])
		if filename != "" {
			result.BackupPaths = append(result.BackupPaths, filename)
		}
		if backupErr != nil {
			refusedCode = code
			return result, fmt.Errorf("back up Agent MSI registration for %s: %w", code, backupErr)
		}
		for i, target := range byCode[code] {
			if err := cleanAgentRegistrationEntry(ctx, code, name, versions[code], checked.Entries[i], target, filename, &result); err != nil {
				entryFailed = true
				return result, err
			}
		}
	}
	result.Phase = "completed"
	return result, nil
}

// recordAgentCleanupBoundaryFailure covers discovery and backup failures.
// Entry-specific failures are reported by cleanAgentRegistrationEntry.
func recordAgentCleanupBoundaryFailure(ctx context.Context, name, phase, code, version string, cause error) {
	span, _ := telemetry.StartSpanFromContext(ctx, "agent_msi_registration_cleanup")
	span.SetTag("product_name", name)
	span.SetTag("phase", phase)
	if code != "" {
		span.SetTag("product_code", code)
		if version != "" {
			span.SetTag("product_version", version)
		}
	}
	span.SetTag("outcome", "preflight_failed")
	var winErr windows.Errno
	if errors.As(cause, &winErr) {
		span.SetTag("win32_error_code", uint32(winErr))
	}
	// The error may contain backup paths or UserData SIDs: keep those local.
	span.Finish(fmt.Errorf("Agent MSI cleanup failed during %s", phase))
}

type agentCleanupEntry struct {
	code   string
	target agentRegistryTarget
}

// planAgentRegistrationCleanup builds a deletion plan without changing the registry:
//  1. For each ProductCode, read its Installer product key, Uninstall entries
//     (both views), LocalSystem UserData product keys, Features, component
//     references, and upgrade mappings.
//  2. If an Agent name identified the code, reject conflicting names; plan
//     its existing per-product registration and exact component references.
//  3. If only the Agent UpgradeCode identified the code, plan only its verified
//     mapping values; skip that code if it cannot safely be attributed.
//  4. Return no targets on any other error. Backup/removal starts only after
//     every code has passed these checks.
func planAgentRegistrationCleanup(ctx context.Context, name, upgrade string, namedCodes, mappings map[string]bool, versions map[string]string) ([]agentCleanupEntry, string, error) {
	codes := make(map[string]bool, len(namedCodes)+len(mappings))
	for code := range namedCodes {
		codes[code] = true
	}
	for code := range mappings {
		codes[code] = true
	}
	var targets []agentCleanupEntry
	for _, code := range sortedAgentCodes(codes) {
		// Read all registry locations for this ProductCode once. None of the
		// planned entries are removed until every candidate passes preflight.
		snapshot, err := inspectAgentRegistration(code, upgrade)
		if err != nil {
			return nil, code, err
		}
		var entries []agentRegistryTarget
		if mappings[code] && !namedCodes[code] {
			// An UpgradeCode-only discovery may remove its verified mapping
			// values, never product data or an Uninstall entry.
			var reason string
			entries, reason = orphanedUpgradeMappingTargetsFromSnapshot(snapshot)
			if reason != "" {
				log.Warnf("Skipping unattributed Agent MSI registration %s: %s", code, reason)
				span, _ := telemetry.StartSpanFromContext(ctx, "agent_msi_registration_cleanup")
				span.SetTag("product_name", name)
				span.SetTag("product_code", code)
				span.SetTag("phase", "inventory")
				span.SetTag("outcome", "skipped")
				span.SetTag("reason", reason)
				span.Finish(nil)
				continue
			}
		} else {
			if version, infoErr := winutil.GetMsiProductInfo("VersionString", windows.StringToUTF16(code)); infoErr == nil && version != "" {
				versions[code] = version // MSI version takes precedence over ARP.
			}
			entries, err = agentRegistrationTargetsFromSnapshot(code, name, snapshot)
			if err != nil {
				return nil, code, err
			}
		}
		for _, entry := range entries {
			targets = append(targets, agentCleanupEntry{code: code, target: entry})
		}
	}
	return targets, "", nil
}

// cleanAgentRegistrationEntry records each actionable entry in a searchable
// cleanup span with separate kind and product identity tags. Backup paths and
// UserData SIDs stay in local recovery logs.
func cleanAgentRegistrationEntry(ctx context.Context, code, name, version string, saved registrationBackupEntry, target agentRegistryTarget, backup string, result *RegistrationRepairResult) (err error) {
	kind := agentRegistryTargetKind(target)
	span, ctx := telemetry.StartSpanFromContext(ctx, "agent_msi_registration_cleanup")
	span.SetTag("entry_kind", kind)
	span.SetTag("product_code", code)
	span.SetTag("product_name", name)
	if version != "" {
		span.SetTag("product_version", version)
	}
	defer func() {
		span.SetTag("phase", result.Phase)
		if err != nil {
			if result.Phase == "removal" {
				span.SetTag("outcome", "removal_unconfirmed") // A failed registry command may have partially changed state.
			} else {
				span.SetTag("outcome", "not_removed")
			}
			var winErr windows.Errno
			if errors.As(err, &winErr) {
				span.SetTag("win32_error_code", uint32(winErr))
			}
			span.Finish(fmt.Errorf("Agent MSI %s cleanup failed during %s", kind, result.Phase))
		} else {
			span.SetTag("outcome", "verified_removed")
			span.Finish(nil)
		}
	}()

	result.Phase = "removal"
	if err = removeBackedUpEntry(ctx, saved, target); err != nil {
		return fmt.Errorf("remove %s (backup: %s): %w", target.path, backup, err)
	}
	result.Repaired++
	return nil
}

// orphanedUpgradeMappingTargetsFromSnapshot accepts only ProductCode mapping
// values with no product, Uninstall, UserData or Features registration. A refusal
// skips this code without preventing cleanup of other codes or the next install.
func orphanedUpgradeMappingTargetsFromSnapshot(snapshot agentRegistrationSnapshot) ([]agentRegistryTarget, string) {
	if len(snapshot.upgradeMappings) == 0 {
		return nil, "no_upgrade_mapping"
	}
	if snapshot.classesProduct != nil || len(snapshot.uninstallEntries) != 0 || len(snapshot.userDataEntries) != 0 || snapshot.features != nil {
		return nil, "unattributed_product_registration"
	}
	for _, mapping := range snapshot.upgradeMappings {
		if err := mapping.verify(); err != nil {
			return nil, "unverified_upgrade_mapping"
		}
	}
	return snapshot.upgradeMappings, ""
}

func agentRegistryTargetKind(target agentRegistryTarget) string {
	if target.componentClient {
		return "component_client"
	}
	if target.componentProduct {
		return "component_product"
	}
	if target.featureKey {
		return "classes_features"
	}
	if target.value != "" {
		if strings.HasPrefix(target.path, installerUpgradesPath+`\`) {
			return "installer_upgrade_mapping"
		}
		return "upgrade_mapping"
	}
	if target.emptyUserData {
		return "empty_user_data"
	}
	if target.populatedUserData {
		return "user_data"
	}
	if strings.HasPrefix(target.path, uninstallRegistryPath+`\`) {
		if target.view == registry.WOW64_32KEY {
			return "uninstall_32"
		}
		return "uninstall_64"
	}
	return "classes_product"
}

type agentRegistryTarget struct {
	path, value, identityKey, identityValue       string
	view                                          uint32
	componentClient, componentProduct, featureKey bool
	valueData                                     []byte
	valueKind                                     uint32
	emptyUserData                                 bool // empty Installer UserData product key
	populatedUserData                             bool // populated Installer UserData product tree
	allowMissingName                              bool // product/Uninstall key can be named elsewhere
}

func (t agentRegistryTarget) verify() error {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, t.path, registry.QUERY_VALUE|registry.ENUMERATE_SUB_KEYS|t.view)
	if err != nil {
		return err
	}
	defer key.Close()
	if t.componentClient {
		return verifyComponentClient(key, t)
	}
	if t.componentProduct {
		return verifyComponentProductKey(key)
	}
	if t.featureKey {
		return nil
	} // The packed ProductCode identifies this whole key.
	if t.value != "" {
		value, kind, err := key.GetStringValue(t.value)
		if err != nil || kind != registry.SZ || value != "" {
			return fmt.Errorf("upgrade mapping %s changed: %w", t.value, err)
		}
		return nil
	}
	if t.populatedUserData {
		return verifyAgentUserDataName(t.path, t.view, t.identityValue)
	}
	if t.emptyUserData {
		values, err := key.ReadValueNames(0)
		if err != nil {
			return err
		}
		subkeys, err := key.ReadSubKeyNames(0)
		if err != nil {
			return err
		}
		if len(values) != 0 || len(subkeys) != 0 {
			return fmt.Errorf("product data at %s is not empty; refusing deletion", t.path)
		}
		return nil
	}
	value, _, err := key.GetStringValue(t.identityKey)
	if errors.Is(err, registry.ErrNotExist) && t.allowMissingName {
		return nil
	}
	if err != nil || value != t.identityValue {
		return fmt.Errorf("Agent registration identity changed at %s: %w", t.path, err)
	}
	return nil
}

func agentRegistrationTargetsFromSnapshot(code, name string, snapshot agentRegistrationSnapshot) ([]agentRegistryTarget, error) {
	// Preflight 1: one name-bearing location must identify the Agent; any
	// explicitly conflicting name at another location is a refusal. Collect
	// Uninstall and UserData targets, but do not remove anything yet.
	var targets []agentRegistryTarget
	owned := false
	checkName := func(source, found string) error {
		if found != "" && found != name {
			return fmt.Errorf("conflicting %s name %q for %s (expected %s)", source, found, code, name)
		}
		if found == name {
			owned = true
		}
		return nil
	}
	if snapshot.classesProduct != nil {
		if err := checkName("product registration", snapshot.classesProduct.name); err != nil {
			return nil, err
		}
	}
	for _, entry := range snapshot.uninstallEntries {
		if err := checkName("Uninstall registration", entry.name); err != nil {
			return nil, err
		}
		target := entry.target
		target.identityValue = name
		targets = append(targets, target)
	}
	for _, entry := range snapshot.userDataEntries {
		if err := checkName("product data", entry.name); err != nil {
			return nil, err
		}
		target := entry.target
		target.identityValue = name
		targets = append(targets, target)
	}
	if productName, infoErr := winutil.GetMsiProductInfo("ProductName", windows.StringToUTF16(code)); infoErr == nil {
		if err := checkName("MSI product", productName); err != nil {
			return nil, err
		}
	}
	if !owned {
		return nil, fmt.Errorf("cannot establish %s ownership of MSI code %s", name, code)
	}
	// Preflight 2: include exact product-specific Features.
	if snapshot.features != nil {
		targets = append(targets, *snapshot.features)
	}
	// Preflight 3: include the individual upgrade mapping, then the product
	// key last so its name remains available until the other entries are gone.
	for _, mapping := range snapshot.upgradeMappings {
		if err := mapping.verify(); err != nil {
			return nil, err
		}
		targets = append(targets, mapping)
	}
	if snapshot.classesProduct != nil {
		target := snapshot.classesProduct.target
		target.identityValue = name
		targets = append(targets, target) // Preserve the name-bearing anchor until last.
	}
	return targets, nil
}

func (t agentRegistryTarget) physicalPath() string {
	if t.view == registry.WOW64_32KEY {
		return strings.Replace(t.path, `SOFTWARE\`, `SOFTWARE\Wow6432Node\`, 1)
	}
	return t.path
}

// A recovery artifact contains only the planned product's values and subtrees,
// not an entire shared Components or UpgradeCodes key. Byte slices are base64
// in JSON; registry types are retained verbatim. Paths are physical HKLM paths.
// This explicit operation manifest is why we use JSON rather than a .reg file:
// .reg cannot distinguish deleting a whole key from deleting one shared value.
type registrationValue struct {
	Name string `json:"name"`
	Type uint32 `json:"type"`
	Data []byte `json:"data"`
}
type registrationKey struct {
	Values   []registrationValue        `json:"values"`
	Children map[string]registrationKey `json:"children"`
}
type registrationBackupEntry struct {
	Path       string             `json:"path"`
	Value      *string            `json:"value,omitempty"` // nil means delete the entire subtree
	SavedValue *registrationValue `json:"saved_value,omitempty"`
	Tree       *registrationKey   `json:"tree,omitempty"`
}
type registrationBackup struct {
	ProductCode string                    `json:"product_code"`
	Entries     []registrationBackupEntry `json:"entries"`
}

func readRegistrationValue(key registry.Key, name string) (registrationValue, error) {
	data, kind, err := registryValueBytes(key, name)
	return registrationValue{Name: name, Type: kind, Data: data}, err
}

func readRegistrationKey(path string) (registrationKey, error) {
	var result registrationKey
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE|registry.ENUMERATE_SUB_KEYS|registry.WOW64_64KEY)
	if err != nil {
		return result, err
	}
	values, valueErr := key.ReadValueNames(0)
	children, childErr := key.ReadSubKeyNames(0)
	if err := errors.Join(valueErr, childErr); err != nil {
		_ = key.Close()
		return result, err
	}
	for _, name := range values {
		value, err := readRegistrationValue(key, name)
		if err != nil {
			_ = key.Close()
			return result, err
		}
		result.Values = append(result.Values, value)
	}
	_ = key.Close()
	for _, child := range children {
		nested, err := readRegistrationKey(path + `\` + child)
		if err != nil {
			return result, err
		}
		if result.Children == nil {
			result.Children = make(map[string]registrationKey)
		}
		result.Children[child] = nested
	}
	return result, nil
}

func readBackupEntry(target agentRegistryTarget) (registrationBackupEntry, error) {
	entry := registrationBackupEntry{Path: target.physicalPath()}
	if target.value != "" {
		name := target.value
		entry.Value = &name
		key, err := registry.OpenKey(registry.LOCAL_MACHINE, entry.Path, registry.QUERY_VALUE|registry.WOW64_64KEY)
		if err != nil {
			return entry, err
		}
		value, err := readRegistrationValue(key, name)
		_ = key.Close()
		if err != nil {
			return entry, err
		}
		entry.SavedValue = &value
	} else {
		tree, err := readRegistrationKey(entry.Path)
		if err != nil {
			return entry, err
		}
		entry.Tree = &tree
	}
	return entry, nil
}

func (entry registrationBackupEntry) liveMatches() error {
	var current registrationBackupEntry
	var err error
	if entry.Value != nil {
		current, err = readBackupEntry(agentRegistryTarget{path: entry.Path, value: *entry.Value, view: registry.WOW64_64KEY})
	} else {
		current, err = readBackupEntry(agentRegistryTarget{path: entry.Path, view: registry.WOW64_64KEY})
	}
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(entry, current) {
		return fmt.Errorf("registry entry changed since backup at %s", entry.Path)
	}
	return nil
}

// writeRegistrationBackup writes one product-specific artifact, syncs it, and
// independently reads it back before any entry for that product is removed.
func writeRegistrationBackup(code string, targets []agentRegistryTarget) (registrationBackup, string, error) {
	backup := registrationBackup{ProductCode: code}
	for _, target := range targets {
		if err := target.verify(); err != nil {
			return backup, "", err
		}
		entry, err := readBackupEntry(target)
		if err != nil {
			return backup, "", err
		}
		backup.Entries = append(backup.Entries, entry)
	}
	if err := paths.EnsureInstallerDataDir(); err != nil {
		return backup, "", err
	}
	root := filepath.Join(paths.DatadogInstallerData, "msi-registry-backups")
	if err := paths.SecureCreateDirectory(root, "O:BAG:BAD:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"); err != nil {
		return backup, "", err
	}
	dir, err := os.MkdirTemp(root, "agent-registration-")
	if err != nil {
		return backup, "", err
	}
	// A new directory inherits the protected backup root ACL.
	filename := filepath.Join(dir, "registration.json")
	encoded, err := json.MarshalIndent(backup, "", "  ")
	if err != nil {
		return backup, "", err
	}
	file, err := os.OpenFile(filename, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return backup, "", err
	}
	_, writeErr := file.Write(encoded)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return backup, filename, err
	}
	// Retain a recovery command alongside the data before deleting anything.
	script, err := os.OpenFile(filepath.Join(dir, "restore.ps1"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return backup, filename, err
	}
	_, scriptErr := script.WriteString(registrationRestoreScript)
	if scriptErr == nil {
		scriptErr = script.Sync()
	}
	if err := errors.Join(scriptErr, script.Close()); err != nil {
		return backup, filename, err
	}
	contents, err := os.ReadFile(filename)
	if err != nil {
		return backup, filename, err
	}
	var checked registrationBackup
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&checked); err != nil {
		return backup, filename, err
	}
	if !reflect.DeepEqual(backup, checked) {
		return backup, filename, errors.New("registry backup readback differs from captured entries")
	}
	if len(checked.Entries) != len(targets) || checked.ProductCode != code {
		return backup, filename, errors.New("registry backup identity changed")
	}
	for i, target := range targets {
		entry := checked.Entries[i]
		if !strings.EqualFold(entry.Path, target.physicalPath()) || (entry.Value == nil) != (target.value == "") || (entry.Value != nil && !strings.EqualFold(*entry.Value, target.value)) {
			return backup, filename, fmt.Errorf("registry backup target %d differs from planned target", i)
		}
	}
	return checked, filename, nil
}

// removeBackedUpEntry uses the persisted, decoded backup as the deletion plan.
// It refuses a live change, deletes just that value or subtree, and prunes a
// component key only after it has no other product's values or children.
func removeBackedUpEntry(ctx context.Context, entry registrationBackupEntry, target agentRegistryTarget) error {
	if err := entry.liveMatches(); err != nil {
		return err
	}
	if entry.Value != nil {
		key, err := registry.OpenKey(registry.LOCAL_MACHINE, entry.Path, registry.SET_VALUE|registry.WOW64_64KEY)
		if err != nil {
			return err
		}
		err = key.DeleteValue(*entry.Value)
		_ = key.Close()
		if err != nil {
			return err
		}
		if target.componentClient {
			return pruneComponentKey(entry.Path)
		}
		return nil
	}
	if err := deleteRegistrationTree(ctx, entry.Path); err != nil {
		return err
	}
	if target.componentProduct {
		return pruneComponentKey(entry.Path[:strings.LastIndex(entry.Path, `\`)])
	}
	return nil
}

// DeleteKey does not recursively remove subkeys. Walk only the subtree named
// in the verified product backup, using the explicit physical registry path.
func deleteRegistrationTree(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.ENUMERATE_SUB_KEYS|registry.WOW64_64KEY)
	if err != nil {
		return err
	}
	children, readErr := key.ReadSubKeyNames(0)
	_ = key.Close()
	if readErr != nil {
		return readErr
	}
	for _, child := range children {
		if err := deleteRegistrationTree(ctx, path+`\`+child); err != nil {
			return err
		}
	}
	return registry.DeleteKey(registry.LOCAL_MACHINE, path)
}

// Recover only missing entries. Existing values are never overwritten; a
// changed live product must be investigated instead of importing a shared hive.
// The script is retained on disk; it is not executed during Fleet rollback.
const registrationRestoreScript = `# Run elevated: powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\restore.ps1
# Restore is selective and idempotent; it refuses conflicting existing values.
param([string]$Backup = (Join-Path $PSScriptRoot 'registration.json'))
$ErrorActionPreference = 'Stop'
Add-Type @'
using System;
using System.Runtime.InteropServices;
public static class RawRegistryValue {
    [DllImport("advapi32.dll", CharSet=CharSet.Unicode, SetLastError=true)]
    public static extern int RegSetValueEx(IntPtr key, string name, int reserved, uint type, byte[] data, int size);
    [DllImport("advapi32.dll", CharSet=CharSet.Unicode, SetLastError=true)]
    public static extern int RegQueryValueEx(IntPtr key, string name, IntPtr reserved, out uint type, byte[] data, ref uint size);
}
'@
$backupData = Get-Content -LiteralPath $Backup -Encoding UTF8 -Raw | ConvertFrom-Json
function Restore-Key($path, $tree) {
    $key = [Microsoft.Win32.Registry]::LocalMachine.CreateSubKey($path)
    if ($null -eq $key) { throw "Cannot create $path" }
    try {
        foreach ($value in $tree.values) { Restore-Value $key $value }
        if ($null -ne $tree.children) {
            foreach ($property in $tree.children.PSObject.Properties) {
                Restore-Key ($path + '\' + $property.Name) $property.Value
            }
        }
    } finally { $key.Close() }
}
function Restore-Value($key, $value) {
    [byte[]]$bytes = if ($null -eq $value.data) { @() } else { [Convert]::FromBase64String([string]$value.data) }
    $handle = $key.Handle.DangerousGetHandle()
    if ($key.GetValueNames() -contains $value.name) {
        [uint32]$kind = 0
        [uint32]$length = 0
        $status = [RawRegistryValue]::RegQueryValueEx($handle, $value.name, [IntPtr]::Zero, [ref]$kind, [byte[]]$null, [ref]$length)
        if ($status -ne 0) { throw "Cannot read existing value: $($key.Name)\$($value.name) ($status)" }
        [byte[]]$current = New-Object byte[] ([int]$length)
        $status = [RawRegistryValue]::RegQueryValueEx($handle, $value.name, [IntPtr]::Zero, [ref]$kind, $current, [ref]$length)
        if ($status -ne 0) { throw "Cannot read existing value: $($key.Name)\$($value.name) ($status)" }
        if ($kind -eq [uint32]$value.type -and [Convert]::ToBase64String($current) -ceq [Convert]::ToBase64String($bytes)) { return }
        throw "Conflicting existing value: $($key.Name)\$($value.name)"
    }
    $status = [RawRegistryValue]::RegSetValueEx($handle, $value.name, 0, [uint32]$value.type, $bytes, $bytes.Length)
    if ($status -ne 0) { throw "RegSetValueEx failed ($status): $($key.Name)\$($value.name)" }
}
foreach ($entry in $backupData.entries) {
    if ($null -ne $entry.value) {
        $key = [Microsoft.Win32.Registry]::LocalMachine.CreateSubKey($entry.path)
        if ($null -eq $key) { throw "Cannot create $($entry.path)" }
        try { Restore-Value $key $entry.saved_value } finally { $key.Close() }
    } else { Restore-Key $entry.path $entry.tree }
}
`

func verifyComponentProductKey(key registry.Key) error {
	values, err := key.ReadValueNames(0)
	if err != nil {
		return err
	}
	for _, value := range values {
		if strings.EqualFold(value, "ProductVersion") {
			return nil
		}
	}
	return errors.New("component product metadata lacks ProductVersion")
}

func verifyComponentClient(key registry.Key, target agentRegistryTarget) error {
	data, kind, err := registryValueBytes(key, target.value)
	if err != nil {
		return err
	}
	if kind != target.valueKind || !bytes.Equal(data, target.valueData) {
		return fmt.Errorf("component client value changed at %s", target.path)
	}
	return nil
}

// pruneComponentKey removes only a now-empty component key. It never removes
// another product's client value or metadata child.
func pruneComponentKey(path string) error {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE|registry.ENUMERATE_SUB_KEYS|registry.WOW64_64KEY)
	if errors.Is(err, registry.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	values, valueErr := key.ReadValueNames(0)
	children, childErr := key.ReadSubKeyNames(0)
	_ = key.Close()
	if err := errors.Join(valueErr, childErr); err != nil {
		return err
	}
	if len(values) != 0 || len(children) != 0 {
		return nil
	}
	return registry.DeleteKey(registry.LOCAL_MACHINE, path)
}
