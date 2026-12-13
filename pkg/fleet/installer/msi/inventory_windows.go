// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package msi

import (
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unsafe"

	"github.com/DataDog/datadog-agent/pkg/util/winutil"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// AgentMSIRegistration is safe for diagnostic logs and telemetry: it contains
// product identities (including name/version) and registration facts, never
// raw U/P/G/A value dumps, source paths, usernames, passwords or MSI args.
type AgentMSIRegistration struct {
	Code                string   `json:"product_code"`
	Name                string   `json:"product_name,omitempty"`
	Version             string   `json:"product_version,omitempty"`
	MSIState            string   `json:"msi_state"`
	InProductInventory  bool     `json:"in_msi_inventory"`
	UpgradeRelated      bool     `json:"upgrade_related"`
	UninstallViews      []string `json:"uninstall_views,omitempty"`
	ClassesProduct      bool     `json:"classes_product"`
	UpgradeMapping      bool     `json:"upgrade_mapping"`           // HKLM\SOFTWARE\Classes\Installer
	InstallerMapping    bool     `json:"installer_upgrade_mapping"` // HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Installer
	UserData            string   `json:"user_data"`
	ComponentClients    *int     `json:"component_clients,omitempty"`
	ComponentScanStatus string   `json:"component_scan_status,omitempty"`
}

type AgentMSIInventory struct {
	ProductName string                 `json:"product_name"`
	Products    []AgentMSIRegistration `json:"products"`
}

// InspectAgentMSIInventory builds a read-only diagnostic inventory for the
// requested Agent flavor.
//
// Discover candidate ProductCodes from MSI inventory, name-bearing registry
// entries, and the flavor's UpgradeCode mappings. For each code, record its
// MSI state, product identity, and registration evidence in a form safe for
// telemetry. A mapping-only code is a candidate, not proof of its product name.
//
// Use this inventory to investigate installation failures and unusual
// registration states, not to decide what registry entries to remove.
func InspectAgentMSIInventory(fipsMode bool) (AgentMSIInventory, error) {
	name, upgrade := AgentProductName(fipsMode), agentUpgradeCode
	if fipsMode {
		upgrade = fipsAgentUpgradeCode
	}
	result := AgentMSIInventory{ProductName: name, Products: []AgentMSIRegistration{}}

	// Step 1: Collect candidate codes in one map. Canonicalizing GUIDs here
	// deduplicates codes found through several sources and lets each source
	// mark the facts it actually observed.
	byCode := make(map[string]*AgentMSIRegistration)
	add := func(code string) (*AgentMSIRegistration, error) {
		guid, err := windows.GUIDFromString(code)
		if err != nil {
			return nil, fmt.Errorf("invalid %s MSI product code %q: %w", name, code, err)
		}
		canonical := guid.String()
		if entry := byCode[canonical]; entry != nil {
			return entry, nil
		}
		entry := &AgentMSIRegistration{Code: canonical, UserData: "absent"}
		byCode[canonical] = entry
		return entry, nil
	}
	// Step 2: Discover products by exact Agent name in MSI's inventory.
	products, err := FindMsiProductCodesByName(name)
	if err != nil && !errors.Is(err, errProductNotFound) {
		return result, fmt.Errorf("enumerate %s MSI products: %w", name, err)
	}
	for _, product := range products {
		entry, err := add(product.Code)
		if err != nil {
			return result, err
		}
		entry.InProductInventory = true
		entry.Name = name
	}
	// Step 3: Include products in this flavor's MSI upgrade family, even when
	// they are not returned by the name-based MSI enumeration.
	related, err := relatedAgentProducts(upgrade)
	if err != nil {
		return result, fmt.Errorf("enumerate related %s products: %w", name, err)
	}
	for _, code := range related {
		entry, err := add(code)
		if err != nil {
			return result, err
		}
		entry.UpgradeRelated = true
	}
	// Step 4: Include exact-name Uninstall entries from both registry views.
	// Ignore non-GUID entries: they cannot identify an MSI ProductCode.
	for _, view := range []struct {
		flag uint32
		name string
	}{{registry.WOW64_64KEY, "64-bit"}, {registry.WOW64_32KEY, "32-bit"}} {
		arp, err := findUninstallRegistryProductCodes(registry.LOCAL_MACHINE, uninstallRegistryPath, name, view.flag)
		if err != nil && !errors.Is(err, errProductNotFound) {
			return result, fmt.Errorf("inspect %s Uninstall %s view: %w", name, view.name, err)
		}
		for _, product := range arp {
			if _, err := windows.GUIDFromString(product.Code); err != nil {
				continue // Non-MSI ARP entries are not removable MSI identities.
			}
			entry, err := add(product.Code)
			if err != nil {
				return result, err
			}
			entry.UninstallViews = append(entry.UninstallViews, view.name)
			if entry.Name == "" {
				entry.Name = name // The name is from ARP; MSI may disagree.
			}
			if entry.Version == "" {
				entry.Version = product.Version // MSI version takes precedence below.
			}
		}
	}
	// Step 5: Include registration-only codes: Agent-named Installer\Products
	// or Installer\UserData entries, and codes mapped to this flavor's
	// UpgradeCode. These can be absent from MSI and Uninstall enumeration.
	named, err := agentNamedRegistrationCodes(name)
	if err != nil {
		return result, fmt.Errorf("discover %s product registration: %w", name, err)
	}
	for code := range named {
		entry, err := add(code)
		if err != nil {
			return result, err
		}
		if entry.Name == "" {
			entry.Name = name
		}
	}
	// A mapping alone identifies a candidate, not its product name.
	mappings, err := agentUpgradeMappings(upgrade)
	if err != nil {
		return result, err
	}
	for code := range mappings {
		if _, err := add(code); err != nil {
			return result, err
		}
	}
	// Step 6: Sort for stable telemetry, then fill out each candidate's
	// current MSI state, identity, registry presence, and component count.
	codes := make([]string, 0, len(byCode))
	for code := range byCode {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	for _, code := range codes {
		entry := byCode[code]
		// MSI state is a point-in-time fact, not proof of component ownership.
		entry.MSIState, err = rawAgentMSIState(code)
		if err != nil {
			return result, fmt.Errorf("query MSI state %s: %w", code, err)
		}
		codeUTF16 := windows.StringToUTF16(code)
		if productName, err := winutil.GetMsiProductInfo("ProductName", codeUTF16); err == nil {
			entry.Name = productName // MSI identity takes precedence over ARP.
		}
		if version, err := winutil.GetMsiProductInfo("VersionString", codeUTF16); err == nil {
			entry.Version = version
		}
		// Inspect the exact registration locations for this code. Installer's
		// product name can override a name inferred from MSI or Uninstall.
		snapshot, err := inspectAgentRegistration(code, upgrade)
		if err != nil {
			return result, err
		}
		for _, mapping := range snapshot.upgradeMappings {
			if strings.HasPrefix(mapping.path, installerUpgradesPath+`\`) {
				entry.InstallerMapping = true
			} else {
				entry.UpgradeMapping = true
			}
		}
		for _, arp := range snapshot.uninstallEntries {
			view := "64-bit"
			if arp.target.view == registry.WOW64_32KEY {
				view = "32-bit"
			}
			if !containsView(entry.UninstallViews, view) {
				entry.UninstallViews = append(entry.UninstallViews, view)
			}
		}
		if snapshot.classesProduct != nil {
			entry.ClassesProduct = true
			if snapshot.classesProduct.name != "" {
				entry.Name = snapshot.classesProduct.name // Installer product name takes precedence over Uninstall.
			}
		}
		for _, userDataProduct := range snapshot.userDataEntries {
			if userDataProduct.target.populatedUserData {
				entry.UserData = "nonempty"
				break
			}
			entry.UserData = "empty"
		}
		packed, err := packMSIGUID(code)
		if err != nil {
			return result, err
		}
		// A component scan failure is diagnostic, not a failure of the whole
		// inventory; the other registration facts remain useful.
		clients, err := agentComponentClientCount(packed)
		if err != nil {
			entry.ComponentScanStatus = "unavailable"
		} else {
			entry.ComponentClients = &clients
		}
		result.Products = append(result.Products, *entry)
	}
	return result, nil
}

func containsView(views []string, view string) bool {
	for _, existing := range views {
		if existing == view {
			return true
		}
	}
	return false
}

func rawAgentMSIState(code string) (string, error) {
	ptr, err := windows.UTF16PtrFromString(code)
	if err != nil {
		return "", err
	}
	ret, _, _ := windows.NewLazySystemDLL("msi.dll").NewProc("MsiQueryProductStateW").Call(uintptr(unsafe.Pointer(ptr)))
	switch int32(ret) {
	case 5:
		return "installed (5)", nil
	case 1:
		return "advertised (1)", nil
	case 2:
		return "absent (2)", nil
	case -1:
		return "unknown (-1)", nil
	default:
		return fmt.Sprintf("unexpected (%d)", int32(ret)), nil
	}
}

// Count only LocalSystem (S-1-5-18) component clients: the Agent is installed
// machine-wide. A positive count does not prove files or services are present.
func agentComponentClientCount(packed string) (int, error) {
	count := 0
	seen := make(map[string]bool)
	const componentsPath = installerUserDataPath + `\S-1-5-18\Components`
	for _, view := range []uint32{registry.WOW64_64KEY, registry.WOW64_32KEY} {
		root, err := registry.OpenKey(registry.LOCAL_MACHINE, componentsPath, registry.ENUMERATE_SUB_KEYS|view)
		if errors.Is(err, registry.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		components, err := root.ReadSubKeyNames(0)
		_ = root.Close()
		if err != nil {
			return 0, err
		}
		for _, component := range components {
			key, err := registry.OpenKey(registry.LOCAL_MACHINE, componentsPath+`\`+component, registry.QUERY_VALUE|view)
			if err != nil {
				return 0, err
			}
			values, err := key.ReadValueNames(0)
			_ = key.Close()
			if err != nil {
				return 0, err
			}
			for _, client := range values {
				if strings.EqualFold(client, packed) && !seen[component] {
					seen[component] = true // Do not double-count an unredirected WOW64 key.
					count++
				}
			}
		}
	}
	return count, nil
}

// agentRegistrationSnapshot holds read-only registration evidence for one
// MSI ProductCode. Exact registry paths and SIDs are for cleanup only; never
// serialize this snapshot into telemetry.
type agentRegistrationSnapshot struct {
	classesProduct   *namedRegistrationKey  // HKLM\SOFTWARE\Classes\Installer\Products\<compressed ProductCode>
	uninstallEntries []namedRegistrationKey // HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\<ProductCode>, both views
	userDataEntries  []namedRegistrationKey // HKLM\SOFTWARE\Microsoft\Windows\CurrentVersion\Installer\UserData\<SID>\Products\<compressed ProductCode>
	upgradeMappings  []agentRegistryTarget  // ProductCode values in the two machine-wide Installer\UpgradeCodes locations
	features         *agentRegistryTarget   // Classes\Installer\Features\<packed ProductCode>
}

type namedRegistrationKey struct {
	target agentRegistryTarget
	name   string // empty means no name at this location, not a conflicting name
}

// inspectAgentRegistration checks the exact product, Uninstall, UserData,
// Features, and UpgradeCode mapping locations for one known ProductCode.
// Use this read-only snapshot for diagnostics and cleanup planning.
//
// The snapshot records exact registry targets and any available product names;
// it does not establish that the code belongs to the Agent or decide what may
// be removed. In particular, an UpgradeCode mapping has no product name and
// cannot by itself justify removing product or Uninstall entries. The snapshot
// contains registry paths and must not be serialized into telemetry.
func inspectAgentRegistration(code, upgrade string) (agentRegistrationSnapshot, error) {
	var result agentRegistrationSnapshot

	// Step 1: Convert both GUIDs to the compressed form used by Installer
	// registry keys. Uninstall uses the ordinary ProductCode instead.
	packedProductCode, err := packMSIGUID(code)
	if err != nil {
		return result, err
	}
	packedUpgrade, err := packMSIGUID(upgrade)
	if err != nil {
		return result, err
	}
	// Step 2: Check the machine-wide Installer product key and read its name
	// if present. A missing name is recorded, not treated as a mismatch here.
	classesProduct := agentRegistryTarget{path: classesProductsPath + `\` + packedProductCode, identityKey: "ProductName", view: registry.WOW64_64KEY, allowMissingName: true}
	if exists, err := targetExists(classesProduct); err != nil {
		return result, err
	} else if exists {
		name, err := agentRegistrationName(classesProduct)
		if err != nil {
			return result, fmt.Errorf("read product registration at %s: %w", classesProduct.path, err)
		}
		result.classesProduct = &namedRegistrationKey{target: classesProduct, name: name}
	}
	// Step 3: In each registry view, check the ProductCode's Uninstall key
	// and the machine-wide Installer UserData product key under LocalSystem.
	for _, view := range []uint32{registry.WOW64_64KEY, registry.WOW64_32KEY} {
		uninstallEntry := agentRegistryTarget{path: uninstallRegistryPath + `\` + code, identityKey: "DisplayName", view: view, allowMissingName: true}
		if exists, err := targetExists(uninstallEntry); err != nil {
			return result, err
		} else if exists {
			name, err := agentRegistrationName(uninstallEntry)
			if err != nil {
				return result, fmt.Errorf("read Uninstall registration at %s: %w", uninstallEntry.path, err)
			}
			result.uninstallEntries = append(result.uninstallEntries, namedRegistrationKey{target: uninstallEntry, name: name})
		}
		userDataProduct := agentRegistryTarget{path: installerUserDataPath + `\S-1-5-18\Products\` + packedProductCode, view: view}
		if exists, err := targetExists(userDataProduct); err != nil {
			return result, err
		} else if exists {
			name, err := agentUserDataName(userDataProduct.path, view)
			if err != nil {
				return result, err
			}
			key, err := registry.OpenKey(registry.LOCAL_MACHINE, userDataProduct.path, registry.QUERY_VALUE|registry.ENUMERATE_SUB_KEYS|view)
			if err != nil {
				return result, err
			}
			// Cleanup distinguishes an empty product key from one with
			// values or subkeys; record that without reading their contents.
			values, valueErr := key.ReadValueNames(0)
			subkeys, subErr := key.ReadSubKeyNames(0)
			_ = key.Close()
			if err := errors.Join(valueErr, subErr); err != nil {
				return result, err
			}
			userDataProduct.emptyUserData = len(values) == 0 && len(subkeys) == 0
			userDataProduct.populatedUserData = !userDataProduct.emptyUserData
			result.userDataEntries = append(result.userDataEntries, namedRegistrationKey{target: userDataProduct, name: name})
		}
	}
	// Step 4: Product-specific Features and component references are keyed by
	// the compressed ProductCode. Never nominate other clients of a component.
	features := agentRegistryTarget{path: classesFeaturesPath + `\` + packedProductCode, view: registry.WOW64_64KEY, featureKey: true}
	if exists, err := targetExists(features); err != nil {
		return result, err
	} else if exists {
		result.features = &features
	}
	// Component references are scanned only after all product codes have been planned.
	// Step 5: Inspect both independent machine-wide UpgradeCode mappings.
	// A mapping alone does not establish the product's name.
	for _, root := range []string{classesUpgradesPath, installerUpgradesPath} {
		mapping := agentRegistryTarget{path: root + `\` + packedUpgrade, value: packedProductCode, view: registry.WOW64_64KEY}
		if exists, err := targetExists(mapping); err != nil {
			return result, err
		} else if exists {
			result.upgradeMappings = append(result.upgradeMappings, mapping)
		}
	}
	return result, nil
}

const (
	classesFeaturesPath       = `SOFTWARE\Classes\Installer\Features`
	localSystemComponentsPath = installerUserDataPath + `\S-1-5-18\Components`
)

// registryValueBytes retains the exact type and bytes for targeted recovery.
// Neither component paths nor client data enter telemetry.
func registryValueBytes(key registry.Key, name string) ([]byte, uint32, error) {
	n, _, err := key.GetValue(name, nil)
	if err != nil && !errors.Is(err, windows.ERROR_MORE_DATA) && !errors.Is(err, registry.ErrShortBuffer) {
		return nil, 0, err
	}
	for {
		buf := make([]byte, n)
		read, actualKind, err := key.GetValue(name, buf)
		if errors.Is(err, windows.ERROR_MORE_DATA) || errors.Is(err, registry.ErrShortBuffer) {
			n = read
			continue
		}
		return buf[:read], actualKind, err
	}
}

func agentComponentTargets(packed string) ([]agentRegistryTarget, error) {
	// The machine-wide Components tree is not redirected, so scan it once.
	root, err := registry.OpenKey(registry.LOCAL_MACHINE, localSystemComponentsPath, registry.ENUMERATE_SUB_KEYS|registry.WOW64_64KEY)
	if errors.Is(err, registry.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	components, err := root.ReadSubKeyNames(0)
	_ = root.Close()
	if err != nil {
		return nil, err
	}
	var targets []agentRegistryTarget
	for _, component := range components {
		path := localSystemComponentsPath + `\` + component
		key, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE|registry.ENUMERATE_SUB_KEYS|registry.WOW64_64KEY)
		if err != nil {
			return nil, err
		}
		values, valueErr := key.ReadValueNames(0)
		children, childErr := key.ReadSubKeyNames(0)
		if err := errors.Join(valueErr, childErr); err != nil {
			_ = key.Close()
			return nil, err
		}
		for _, value := range values {
			if !strings.EqualFold(value, packed) {
				continue
			}
			data, kind, err := registryValueBytes(key, value)
			if err != nil {
				_ = key.Close()
				return nil, err
			}
			targets = append(targets, agentRegistryTarget{path: path, value: value, view: registry.WOW64_64KEY, componentClient: true, valueData: data, valueKind: kind})
		}
		for _, child := range children {
			if !strings.EqualFold(child, packed) {
				continue
			}
			targets = append(targets, agentRegistryTarget{path: path + `\` + child, view: registry.WOW64_64KEY, componentProduct: true})
		}
		_ = key.Close()
	}
	return targets, nil
}

func relatedAgentProducts(upgradeCode string) ([]string, error) {
	upgrade, err := windows.UTF16PtrFromString(upgradeCode)
	if err != nil {
		return nil, err
	}
	proc := windows.NewLazySystemDLL("msi.dll").NewProc("MsiEnumRelatedProductsW")
	var codes []string
	for index := uint32(0); ; index++ {
		var product [39]uint16
		ret, _, _ := proc.Call(uintptr(unsafe.Pointer(upgrade)), 0, uintptr(index), uintptr(unsafe.Pointer(&product[0])))
		switch windows.Errno(ret) {
		case windows.ERROR_NO_MORE_ITEMS:
			return codes, nil
		case windows.ERROR_SUCCESS:
			codes = append(codes, windows.UTF16ToString(product[:]))
		default:
			return nil, windows.Errno(ret)
		}
	}
}

// packMSIGUID is the Windows Installer compressed-GUID registry representation.
func packMSIGUID(code string) (string, error) {
	guid, err := windows.GUIDFromString(code)
	if err != nil {
		return "", err
	}
	hex := strings.ReplaceAll(strings.Trim(guid.String(), "{}"), "-", "")
	var packed strings.Builder
	for _, group := range []string{hex[:8], hex[8:12], hex[12:16]} {
		for i := len(group) - 1; i >= 0; i-- {
			packed.WriteByte(group[i])
		}
	}
	for i := 16; i < len(hex); i += 2 {
		packed.WriteByte(hex[i+1])
		packed.WriteByte(hex[i])
	}
	return packed.String(), nil
}

// agentUpgradeMappings unions ProductCode values from the two independent
// machine-wide Installer\UpgradeCodes locations. A mapping without a
// name-bearing entry authorizes removal only of its own verified value.
func agentUpgradeMappings(upgrade string) (map[string]bool, error) {
	packedUpgrade, err := packMSIGUID(upgrade)
	if err != nil {
		return nil, err
	}
	codes := make(map[string]bool)
	for _, root := range []string{classesUpgradesPath, installerUpgradesPath} {
		path := root + `\` + packedUpgrade
		key, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE|registry.WOW64_64KEY)
		if errors.Is(err, registry.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		values, readErr := key.ReadValueNames(0)
		_ = key.Close()
		if readErr != nil {
			return nil, readErr
		}
		for _, value := range values {
			if len(value) != 32 {
				continue // Not a compressed product code.
			}
			code, err := unpackMSIGUID(value)
			if err != nil {
				return nil, fmt.Errorf("invalid product mapping %q at %s: %w", value, path, err)
			}
			codes[code] = true
		}
	}
	return codes, nil
}

// agentNamedRegistrationCodes finds MSI ProductCodes that can be attributed
// to the requested Agent flavor by an exact product name.
//
// It checks MSI inventory and name-bearing Uninstall, Installer\Products, and
// Installer\UserData entries. The result is a deduplicated set of ProductCodes
// for inventory and cleanup planning; finding a code does not mean its MSI is
// installed or that its registration is safe to remove.
//
// UpgradeCode mapping registry keys do not contain the product name, so a
// mapping alone cannot establish that a code belongs to this Agent flavor.
// Those mappings are discovered and assessed separately.
func agentNamedRegistrationCodes(name string) (map[string]bool, error) {
	codes := make(map[string]bool)
	add := func(code string) error {
		guid, err := windows.GUIDFromString(code)
		if err != nil {
			return fmt.Errorf("invalid %s product code %q: %w", name, code, err)
		}
		codes[guid.String()] = true
		return nil
	}
	// Source 1: MSI inventory supplies readable Agent product names.
	products, err := FindMsiProductCodesByName(name)
	if err != nil && !errors.Is(err, errProductNotFound) {
		return nil, err
	}
	for _, product := range products {
		if err := add(product.Code); err != nil {
			return nil, err
		}
	}
	// Source 2: machine Uninstall entries in both registry views.
	uninstall, err := findUninstallRegistryProductCodes(registry.LOCAL_MACHINE, uninstallRegistryPath, name, registry.WOW64_64KEY, registry.WOW64_32KEY)
	if err != nil && !errors.Is(err, errProductNotFound) {
		return nil, err
	}
	for _, product := range uninstall {
		if _, err := windows.GUIDFromString(product.Code); err == nil {
			if err := add(product.Code); err != nil {
				return nil, err
			}
		}
	}
	// Source 3: Installer\Products keys with an exact ProductName.
	root, err := registry.OpenKey(registry.LOCAL_MACHINE, classesProductsPath, registry.ENUMERATE_SUB_KEYS|registry.WOW64_64KEY)
	if err != nil && !errors.Is(err, registry.ErrNotExist) {
		return nil, err
	}
	if err == nil {
		keys, readErr := root.ReadSubKeyNames(0)
		_ = root.Close()
		if readErr != nil {
			return nil, readErr
		}
		for _, packed := range keys {
			key, err := registry.OpenKey(registry.LOCAL_MACHINE, classesProductsPath+`\`+packed, registry.QUERY_VALUE|registry.WOW64_64KEY)
			if err != nil {
				return nil, err
			}
			productName, _, readErr := key.GetStringValue("ProductName")
			_ = key.Close()
			if errors.Is(readErr, registry.ErrNotExist) {
				continue
			}
			if readErr != nil {
				return nil, readErr
			}
			if productName == name {
				code, err := unpackMSIGUID(packed)
				if err != nil {
					return nil, err
				}
				codes[code] = true
			}
		}
	}
	// Source 4: Machine-wide Installer\UserData\S-1-5-18\Products keys
	// with an exact InstallProperties\DisplayName. Empty or unnamed keys
	// cannot nominate codes.
	for _, view := range []uint32{registry.WOW64_64KEY, registry.WOW64_32KEY} {
		rootPath := installerUserDataPath + `\S-1-5-18\Products`
		root, err := registry.OpenKey(registry.LOCAL_MACHINE, rootPath, registry.ENUMERATE_SUB_KEYS|view)
		if errors.Is(err, registry.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		packedCodes, err := root.ReadSubKeyNames(0)
		_ = root.Close()
		if err != nil {
			return nil, err
		}
		for _, packed := range packedCodes {
			productName, err := agentUserDataName(rootPath+`\`+packed, view)
			if err != nil {
				return nil, err
			}
			if productName == name {
				code, err := unpackMSIGUID(packed)
				if err != nil {
					return nil, err
				}
				codes[code] = true
			}
		}
	}
	return codes, nil
}

func agentUserDataName(path string, view uint32) (string, error) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, path+`\InstallProperties`, registry.QUERY_VALUE|view)
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer key.Close()
	name, _, err := key.GetStringValue("DisplayName")
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	return name, err
}

func verifyAgentUserDataName(path string, view uint32, name string) error {
	found, err := agentUserDataName(path, view)
	if err != nil {
		return err
	}
	if found != "" && found != name {
		return fmt.Errorf("conflicting Agent product data name %q at %s", found, path)
	}
	return nil
}

func unpackMSIGUID(packed string) (string, error) {
	if len(packed) != 32 {
		return "", fmt.Errorf("invalid packed MSI product code %q", packed)
	}
	if _, err := hex.DecodeString(packed); err != nil {
		return "", fmt.Errorf("invalid packed MSI product code %q: %w", packed, err)
	}
	reverse := func(s string) string {
		var b strings.Builder
		for i := len(s) - 1; i >= 0; i-- {
			b.WriteByte(s[i])
		}
		return b.String()
	}
	var tail strings.Builder
	for i := 16; i < 32; i += 2 {
		tail.WriteByte(packed[i+1])
		tail.WriteByte(packed[i])
	}
	hexCode := reverse(packed[:8]) + reverse(packed[8:12]) + reverse(packed[12:16]) + tail.String()
	guid, err := windows.GUIDFromString(fmt.Sprintf("{%s-%s-%s-%s-%s}", hexCode[:8], hexCode[8:12], hexCode[12:16], hexCode[16:20], hexCode[20:]))
	if err != nil {
		return "", err
	}
	return guid.String(), nil
}

func sortedAgentCodes(codes map[string]bool) []string {
	ordered := make([]string, 0, len(codes))
	for code := range codes {
		ordered = append(ordered, code)
	}
	sort.Strings(ordered)
	return ordered
}

func agentRegistrationName(t agentRegistryTarget) (string, error) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, t.path, registry.QUERY_VALUE|t.view)
	if err != nil {
		return "", err
	}
	defer key.Close()
	name, _, err := key.GetStringValue(t.identityKey)
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	return name, err
}

func targetExists(t agentRegistryTarget) (bool, error) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, t.path, registry.QUERY_VALUE|t.view)
	if errors.Is(err, registry.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer key.Close()
	if t.value != "" {
		values, err := key.ReadValueNames(0)
		if err != nil {
			return false, err
		}
		for _, value := range values {
			if strings.EqualFold(value, t.value) {
				return true, nil
			}
		}
		return false, nil
	}
	return true, nil
}
