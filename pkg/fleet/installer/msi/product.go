// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package msi

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/DataDog/datadog-agent/pkg/util/winutil"
)

var errProductNotFound = errors.New("no products found")

const uninstallRegistryPath = `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`

// CheckAgentFlavor rejects an installer when the opposite Agent flavor is installed.
func CheckAgentFlavor(fipsMode bool) error {
	return checkAgentFlavor(fipsMode, findAgentUninstallProducts, FindMsiProductCodesByName, isMsiProductInstalled)
}

func checkAgentFlavor(fipsMode bool, findUninstall func(string) ([]*Product, error), findMSI func(string) ([]Product, error), isInstalled func(string) (bool, error)) error {
	oppositeName := AgentProductName(!fipsMode)
	codes, err := findInstalledAgentCodes(oppositeName, 1, findUninstall, findMSI, isInstalled)
	if err != nil {
		return fmt.Errorf("could not check installed Agent flavor: %w", err)
	}
	if len(codes) != 0 {
		return agentFlavorMismatchError(fipsMode, oppositeName)
	}
	return nil
}

func findAgentUninstallProducts(name string) ([]*Product, error) {
	return findUninstallRegistryProductCodes(registry.LOCAL_MACHINE, uninstallRegistryPath, name, registry.WOW64_64KEY, registry.WOW64_32KEY)
}

func agentFlavorMismatchError(fipsMode bool, installedProduct string) error {
	matchingInstaller := "FIPS"
	if fipsMode {
		matchingInstaller = "standard"
	}
	return fmt.Errorf("cannot install %s while %s is installed; use the %s installer to manage the existing Agent", AgentProductName(fipsMode), installedProduct, matchingInstaller)
}

// isMsiProductInstalled queries the candidate product code directly, without scanning unrelated MSI products.
func isMsiProductInstalled(code string) (bool, error) {
	guid, err := windows.GUIDFromString(code)
	if err != nil {
		// Non-MSI uninstall entries can have arbitrary key names.
		return false, nil
	}
	code = guid.String()
	codePtr, err := windows.UTF16PtrFromString(code)
	if err != nil {
		return false, err
	}
	state, _, _ := windows.NewLazySystemDLL("msi.dll").NewProc("MsiQueryProductStateW").Call(uintptr(unsafe.Pointer(codePtr)))
	switch int32(state) {
	case 5: // INSTALLSTATE_DEFAULT: installed
		return true, nil
	case -1, 1, 2: // UNKNOWN, ADVERTISED or ABSENT: not installed
		return false, nil
	default:
		return false, fmt.Errorf("query MSI product %s: unexpected state %d", code, int32(state))
	}
}

// InstalledAgentProductCodes returns all installed ProductCodes of the requested
// Agent flavor. It does not choose which code to uninstall if several are installed.
func InstalledAgentProductCodes(fipsMode bool) ([]string, error) {
	return findInstalledAgentCodes(AgentProductName(fipsMode), 0, findAgentUninstallProducts, FindMsiProductCodesByName, isMsiProductInstalled)
}

// findInstalledAgentCodes checks exact-name Uninstall entries first, then MSI
// products. A missing Uninstall entry is fine; other Uninstall errors are fatal.
// MSI enumeration errors do not discard matches found before the error.
// limit=1 lets the flavor guard stop as soon as it finds an installed product;
// limit=0 returns all installed codes for removal.
func findInstalledAgentCodes(name string, limit int, findUninstall func(string) ([]*Product, error), findMSI func(string) ([]Product, error), isInstalled func(string) (bool, error)) ([]string, error) {
	uninstall, err := findUninstall(name)
	if err != nil && !errors.Is(err, errProductNotFound) {
		return nil, fmt.Errorf("enumerate %s Uninstall entries: %w", name, err)
	}
	msiProducts, _ := findMSI(name)

	codes := make([]string, 0, len(uninstall)+len(msiProducts))
	for _, product := range uninstall {
		codes = append(codes, product.Code)
	}
	for _, product := range msiProducts {
		codes = append(codes, product.Code)
	}

	seen := make(map[string]bool)
	var installedCodes []string
	for _, code := range codes {
		guid, err := windows.GUIDFromString(code)
		if err != nil {
			continue // An Uninstall key need not be an MSI ProductCode.
		}
		code = guid.String()
		if seen[code] {
			continue
		}
		seen[code] = true
		installed, err := isInstalled(code)
		if err != nil {
			return nil, fmt.Errorf("query MSI product %s: %w", code, err)
		}
		if installed {
			installedCodes = append(installedCodes, code)
			if limit > 0 && len(installedCodes) >= limit {
				break
			}
		}
	}
	return installedCodes, nil
}

// ReadMSIProductCode reads the identity of a validated Agent MSI without installing it.
func ReadMSIProductCode(filename string) (string, error) {
	code, err := readMSIProperty(filename, "ProductCode")
	if err != nil {
		return "", err
	}
	guid, err := windows.GUIDFromString(code)
	if err != nil {
		return "", fmt.Errorf("invalid MSI ProductCode %q: %w", code, err)
	}
	return guid.String(), nil
}

// AgentMSIProductVersion returns the installed product's MSI version, not its ARP version.
func AgentMSIProductVersion(code string) (string, error) {
	return winutil.GetMsiProductInfo("VersionString", windows.StringToUTF16(code))
}

// readMSIProductName reads ProductName without installing the package.
func readMSIProductName(filename string) (string, error) {
	return readMSIProperty(filename, "ProductName")
}

func readMSIProperty(filename, property string) (string, error) {
	filenamePtr, err := windows.UTF16PtrFromString(filename)
	if err != nil {
		return "", err
	}
	// MSI handles must be closed on the thread that created them.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	dll := windows.NewLazySystemDLL("msi.dll")
	closeHandle := dll.NewProc("MsiCloseHandle")
	var database, view, record uint32
	ret, _, _ := dll.NewProc("MsiOpenDatabaseW").Call(
		uintptr(unsafe.Pointer(filenamePtr)), 0, uintptr(unsafe.Pointer(&database)), // MSIDBOPEN_READONLY
	)
	if ret != 0 {
		return "", fmt.Errorf("open MSI database: %w", windows.Errno(ret))
	}
	defer func() { _, _, _ = closeHandle.Call(uintptr(database)) }()

	// Only fixed, internal property names reach
	// this query; do not accept untrusted SQL fragments here.
	query := windows.StringToUTF16Ptr(fmt.Sprintf("SELECT `Value` FROM `Property` WHERE `Property` = '%s'", property))
	ret, _, _ = dll.NewProc("MsiDatabaseOpenViewW").Call(uintptr(database), uintptr(unsafe.Pointer(query)), uintptr(unsafe.Pointer(&view)))
	if ret != 0 {
		return "", fmt.Errorf("open MSI product query: %w", windows.Errno(ret))
	}
	defer func() { _, _, _ = closeHandle.Call(uintptr(view)) }()
	ret, _, _ = dll.NewProc("MsiViewExecute").Call(uintptr(view), 0)
	if ret != 0 {
		return "", fmt.Errorf("execute MSI product query: %w", windows.Errno(ret))
	}
	ret, _, _ = dll.NewProc("MsiViewFetch").Call(uintptr(view), uintptr(unsafe.Pointer(&record)))
	if ret != 0 {
		return "", fmt.Errorf("fetch MSI product: %w", windows.Errno(ret))
	}
	defer func() { _, _, _ = closeHandle.Call(uintptr(record)) }()

	var product [256]uint16
	size := uint32(len(product))
	ret, _, _ = dll.NewProc("MsiRecordGetStringW").Call(uintptr(record), 1, uintptr(unsafe.Pointer(&product[0])), uintptr(unsafe.Pointer(&size)))
	if ret != 0 {
		return "", fmt.Errorf("read MSI %s: %w", property, windows.Errno(ret))
	}
	return windows.UTF16ToString(product[:]), nil
}

// Product represents software found in the uninstall registry or Windows Installer.
type Product struct {
	// Code is the software product code
	Code string
	// Version is the registry DisplayVersion when discovered through Uninstall.
	Version string
	// UninstallString is the string that can be executed to uninstall the software. May be empty.
	UninstallString string
	// Features is a list of features installed by the product.
	Features []string
}

// FindProductCodeFromUninstallRegistry finds the first product with the specified display name in the uninstall registry.
func FindProductCodeFromUninstallRegistry(productName string) (*Product, error) {
	products, err := FindUninstallRegistryProductCodes(productName)
	if err != nil {
		return nil, err
	}
	return products[0], nil
}

// FindUninstallRegistryProductCodes looks for the productName in the machine uninstall registry.
func FindUninstallRegistryProductCodes(productName string) ([]*Product, error) {
	return findUninstallRegistryProductCodes(registry.LOCAL_MACHINE, uninstallRegistryPath, productName, 0)
}

// findUninstallRegistryProductCodes searches the requested registry views. A missing optional
// 32-bit uninstall location does not hide results from the 64-bit view.
func findUninstallRegistryProductCodes(root registry.Key, rootPath, productName string, views ...uint32) ([]*Product, error) {
	var products []*Product
	for _, view := range views {
		reg, err := registry.OpenKey(root, rootPath, registry.ENUMERATE_SUB_KEYS|view)
		if view == registry.WOW64_32KEY && errors.Is(err, registry.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		keys, err := reg.ReadSubKeyNames(0)
		_ = reg.Close()
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			product, err := processKey(root, rootPath, key, productName, view)
			if err == nil && product != nil {
				products = append(products, product)
			}
		}
	}
	if len(products) == 0 {
		return nil, fmt.Errorf("%w with name: %s", errProductNotFound, productName)
	}
	return products, nil
}

// IsProductInstalled returns true if the given productName is installed
func IsProductInstalled(productName string) bool {
	product, err := FindProductCodeFromUninstallRegistry(productName)
	if err != nil {
		return false
	}
	return product != nil
}

// RemoveProduct runs one msiexec /x against the caller-selected product.
//
// It avoids using an MSI from the stable/experiment package path: that file
// may not match the installed version, which can cause uninstall failures
// or unexpected behavior.
//
// Pass WithProductCode(code) when the installed ProductCode is known.
// WithProductName(name) selects the first exact-name Uninstall entry.
//
// TODO: WithProductName may select a ghost Uninstall entry rather than the
// installed product. Resolve the installed ProductCode before removal.
func RemoveProduct(ctx context.Context, target MsiexecOption, opts ...MsiexecOption) error {
	options := append([]MsiexecOption{Uninstall(), target}, opts...)
	cmd, err := Cmd(options...)
	if err != nil {
		return fmt.Errorf("failed to remove product: %w", err)
	}
	err = cmd.Run(ctx)
	if err != nil {
		err = fmt.Errorf("failed to remove product: %w", err)
		if msiErr, ok := errors.AsType[*MsiexecError](err); ok {
			err = fmt.Errorf("%w\n%s", err, msiErr.ProcessedLog)
		}
		return err
	}
	return nil
}

func processKey(root registry.Key, rootPath, key, name string, view uint32) (*Product, error) {
	subkey, err := registry.OpenKey(root, rootPath+"\\"+key, registry.QUERY_VALUE|view)
	if err != nil {
		return nil, err
	}
	defer subkey.Close()

	displayName, _, err := subkey.GetStringValue("DisplayName")
	if err == nil && displayName == name {
		product := &Product{}
		product.UninstallString, _, _ = subkey.GetStringValue("UninstallString")
		product.Version, _, _ = subkey.GetStringValue("DisplayVersion")
		product.Code = key
		return product, nil
	}

	return nil, nil
}

// FindMsiProductCodesByName enumerates Windows Installer products and matches their ProductName.
// An unreadable product name is skipped so other products can still be found.
func FindMsiProductCodesByName(productName string) ([]Product, error) {
	return findMsiProductCodesByName(productName, winutil.EnumerateMsiProducts, winutil.GetMsiProductInfo)
}

func findMsiProductCodesByName(productName string, enumerate func(uint32, func([]uint16, uint32, string) error) error, getProductInfo func(string, []uint16) (string, error)) ([]Product, error) {
	var products []Product

	err := enumerate(winutil.MSIINSTALLCONTEXT_MACHINE, func(productCode []uint16, _ uint32, _ string) error {
		displayName, err := getProductInfo("ProductName", productCode)
		if err != nil {
			return nil // One unreadable product must not hide later matches.
		}
		if displayName == productName {
			features, err := GetProductFeatures(productCode)
			if err != nil {
				features = append(features, fmt.Sprintf("error getting features: %v", err))
			}
			product := Product{
				Code:     windows.UTF16ToString(productCode[:]),
				Features: features,
			}
			products = append(products, product)
		}
		return nil
	})
	if err != nil {
		return products, err // Keep matches found before enumeration failed.
	}

	if len(products) == 0 {
		return nil, errProductNotFound
	}

	return products, nil
}

// GetProductFeatures enumberates all features for a given product code and returns them as a list of strings.
func GetProductFeatures(productCode []uint16) ([]string, error) {
	var features []string
	var index uint32
	bufferSize := uint32(windows.MAX_PATH)

	for {
		featureBuf := make([]uint16, bufferSize)
		parentBuf := make([]uint16, bufferSize)

		ret := winutil.MsiEnumFeatures(&productCode[0], index, &featureBuf[0], &parentBuf[0])

		if errors.Is(ret, windows.ERROR_NO_MORE_ITEMS) {
			break
		}
		if errors.Is(ret, windows.ERROR_MORE_DATA) {
			bufferSize++
			continue
		}
		if !errors.Is(ret, windows.ERROR_SUCCESS) {
			return nil, fmt.Errorf("error enumerating features: %w", ret)
		}

		// Just use UTF16ToString which will find the null terminator automatically
		// This ignores the potentially corrupted bufLen value
		feature := windows.UTF16ToString(featureBuf)
		if feature != "" { // Only add non-empty features
			features = append(features, feature)
		}
		index++
	}

	return features, nil
}
