// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package nvsdm

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/gpu/safenvsdm"
)

// Discover runs pre-flight CA selection and NVSDM topology discovery, returning
// the discovered NVSwitches and their active links.
func Discover(lib safenvsdm.Lib, preflight PreFlightConfig) (*Topology, error) {
	if lib == nil {
		return nil, errors.New("nvsdm library is nil")
	}
	ca, err := FindManagementCA(preflight)
	if err != nil {
		return nil, err
	}
	return DiscoverWithCA(lib, ca.CAName, ca.Port)
}

// DiscoverWithCA runs NVSDM topology discovery starting from an explicit
// (srcCA, srcPort). srcCA must be non-empty.
func DiscoverWithCA(lib safenvsdm.Lib, srcCA string, srcPort int) (*Topology, error) {
	if lib == nil {
		return nil, errors.New("nvsdm library is nil")
	}
	if srcCA == "" {
		return nil, errors.New("srcCA must not be empty")
	}

	if err := lib.Initialize(); err != nil {
		return nil, fmt.Errorf("nvsdm initialize: %w", err)
	}
	defer func() { _ = lib.Finalize() }()

	if err := lib.DiscoverTopology(srcCA, srcPort); err != nil {
		return nil, fmt.Errorf("nvsdm discover topology on %s:%d: %w", srcCA, srcPort, err)
	}

	devices, err := lib.GetAllDevices()
	if err != nil {
		return nil, fmt.Errorf("nvsdm get all devices: %w", err)
	}

	topo := &Topology{
		CAName: srcCA,
		CAPort: srcPort,
	}

	for _, dev := range devices {
		devType, err := dev.GetType()
		if err != nil || devType != safenvsdm.DevTypeSwitch {
			continue
		}

		guid, err := dev.GetGUID()
		if err != nil {
			continue
		}

		sw := Switch{
			GUID: FormatGUID(guid),
		}

		var itemErrs []string

		if fw, err := dev.GetFirmwareVersion(); err == nil {
			sw.FirmwareVersion = fmt.Sprintf("%d.%d.%d", fw.Major, fw.Minor, fw.Patch)
		} else if !isIgnorableMetadataErr(err) {
			itemErrs = append(itemErrs, fmt.Sprintf("firmware version: %v", err))
		}

		if pci, err := dev.GetPCIInfo(); err == nil {
			sw.PCIBusID = fmt.Sprintf("%04x:%02x:%02x.%x", pci.Domain, pci.Bus, pci.Dev, pci.Func)
		} else if !isIgnorableMetadataErr(err) {
			itemErrs = append(itemErrs, fmt.Sprintf("pci info: %v", err))
		}

		ports, err := dev.GetPorts()
		if err != nil {
			itemErrs = append(itemErrs, fmt.Sprintf("get ports: %v", err))
		} else {
			links, portErrs := collectSwitchLinks(ports)
			sw.Links = links
			itemErrs = append(itemErrs, portErrs...)
		}

		if len(itemErrs) > 0 {
			sw.Error = strings.Join(itemErrs, "; ")
		}

		topo.Switches = append(topo.Switches, sw)
	}

	sort.Slice(topo.Switches, func(i, j int) bool {
		return topo.Switches[i].GUID < topo.Switches[j].GUID
	})

	return topo, nil
}

func collectSwitchLinks(ports []safenvsdm.Port) ([]Link, []string) {
	var links []Link
	var errs []string

	for _, port := range ports {
		portNum, err := port.GetNum()
		if err != nil {
			errs = append(errs, fmt.Sprintf("port num: %v", err))
			continue
		}
		if portNum == safenvsdm.ManagementPortNumber {
			continue
		}

		remote, err := port.GetRemote()
		if err != nil {
			errs = append(errs, fmt.Sprintf("port %d remote: %v", portNum, err))
			continue
		}
		if remote == nil {
			continue
		}

		remoteDev, err := remote.GetDevice()
		if err != nil {
			errs = append(errs, fmt.Sprintf("port %d remote device: %v", portNum, err))
			continue
		}

		remoteType := "unknown"
		if dt, err := remoteDev.GetType(); err == nil {
			switch dt {
			case safenvsdm.DevTypeGPU:
				remoteType = "gpu"
			case safenvsdm.DevTypeSwitch:
				remoteType = "switch"
			case safenvsdm.DevTypeCA, safenvsdm.DevTypeRouter, safenvsdm.DevTypeRNIC:
				remoteType = "other"
			}
		}

		var remoteGUID string
		if g, err := remoteDev.GetGUID(); err == nil {
			remoteGUID = FormatGUID(g)
		}

		remotePortNum, err := remote.GetNum()
		if err != nil {
			errs = append(errs, fmt.Sprintf("port %d remote port num: %v", portNum, err))
			continue
		}

		links = append(links, Link{
			LocalPort:        portNum,
			RemoteType:       remoteType,
			RemoteDeviceGUID: remoteGUID,
			RemotePort:       remotePortNum,
		})
	}

	sort.Slice(links, func(i, j int) bool {
		return links[i].LocalPort < links[j].LocalPort
	})
	return links, errs
}

func isIgnorableMetadataErr(err error) bool {
	if errors.Is(err, safenvsdm.ErrSymbolNotAvailable) {
		return true
	}
	var nErr *safenvsdm.NVSDMError
	if errors.As(err, &nErr) {
		return nErr.Code == safenvsdm.ErrorNotSupported
	}
	return false
}
