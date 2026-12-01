// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"fmt"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// ReturnValue pairs a raw NVML value with the exact nvml.Return code.
type ReturnValue[T any] struct {
	Value  T   `json:"value"`
	Return int `json:"return"`
}

// RawPciInfo captures nvml.PciInfo fields verbatim without formatting.
type RawPciInfo struct {
	BusIdLegacy    [16]int8 `json:"bus_id_legacy"`
	Domain         uint32   `json:"domain"`
	Bus            uint32   `json:"bus"`
	Device         uint32   `json:"device"`
	PciDeviceId    uint32   `json:"pci_device_id"`
	PciSubSystemId uint32   `json:"pci_sub_system_id"`
	BusId          [32]int8 `json:"bus_id"`
}

func toRawPciInfo(p nvml.PciInfo) RawPciInfo {
	return RawPciInfo{
		BusIdLegacy:    p.BusIdLegacy,
		Domain:         p.Domain,
		Bus:            p.Bus,
		Device:         p.Device,
		PciDeviceId:    p.PciDeviceId,
		PciSubSystemId: p.PciSubSystemId,
		BusId:          p.BusId,
	}
}

// RawComputeCapability records major/minor CUDA compute capability.
type RawComputeCapability struct {
	Major int `json:"major"`
	Minor int `json:"minor"`
}

// RawMigMode records current and pending MIG mode.
type RawMigMode struct {
	Current int `json:"current"`
	Pending int `json:"pending"`
}

// RawPlatformInfo records nvml.PlatformInfo fields verbatim.
type RawPlatformInfo struct {
	Version             uint32    `json:"version"`
	IbGuid              [16]uint8 `json:"ib_guid"`
	ChassisSerialNumber [16]uint8 `json:"chassis_serial_number"`
	SlotNumber          uint8     `json:"slot_number"`
	TrayIndex           uint8     `json:"tray_index"`
	HostId              uint8     `json:"host_id"`
	PeerType            uint8     `json:"peer_type"`
	ModuleId            uint8     `json:"module_id"`
}

// RawGpuFabricInfo records nvml.GpuFabricInfo_v3 fields verbatim.
type RawGpuFabricInfo struct {
	ClusterUuid   [16]uint8 `json:"cluster_uuid"`
	Status        uint32    `json:"status"`
	CliqueId      uint32    `json:"clique_id"`
	State         uint8     `json:"state"`
	HealthMask    uint32    `json:"health_mask"`
	HealthSummary uint8     `json:"health_summary"`
}

// RawFieldValue records a single NVML field query result.
type RawFieldValue struct {
	FieldID    uint32  `json:"field_id"`
	ScopeID    uint32  `json:"scope_id,omitempty"`
	ValueType  uint32  `json:"value_type"`
	NvmlReturn uint32  `json:"nvml_return"`
	Value      [8]byte `json:"value"`
}

// RawNVLinkPort records all per-link NVML query results and return codes.
type RawNVLinkPort struct {
	Link             int                     `json:"link"`
	State            ReturnValue[int]        `json:"state"`
	Version          ReturnValue[uint32]     `json:"version"`
	RemoteDeviceType ReturnValue[int]        `json:"remote_device_type"`
	RemotePCI        ReturnValue[RawPciInfo] `json:"remote_pci"`
}

// RawP2PPeer records pairwise P2P capabilities towards a peer device index.
type RawP2PPeer struct {
	PeerIndex int                      `json:"peer_index"`
	Caps      map[int]ReturnValue[int] `json:"caps"` // GpuP2PCapsIndex -> {status, return}
}

// RawMIGDevice records basic identity of a MIG child device.
type RawMIGDevice struct {
	Index int                 `json:"index"`
	UUID  ReturnValue[string] `json:"uuid"`
	Name  ReturnValue[string] `json:"name"`
}

// RawNVMLDevice records all raw NVML facts for one physical GPU.
type RawNVMLDevice struct {
	Index              int                               `json:"index"`
	HandleReturn       int                               `json:"handle_return"`
	UUID               ReturnValue[string]               `json:"uuid"`
	Name               ReturnValue[string]               `json:"name"`
	Architecture       ReturnValue[uint32]               `json:"architecture"`
	ComputeCapability  ReturnValue[RawComputeCapability] `json:"compute_capability"`
	PciInfo            ReturnValue[RawPciInfo]           `json:"pci_info"`
	VirtualizationMode ReturnValue[int]                  `json:"virtualization_mode"`
	MigMode            ReturnValue[RawMigMode]           `json:"mig_mode"`
	ModuleId           ReturnValue[int]                  `json:"module_id"`
	NumaNodeId         ReturnValue[int]                  `json:"numa_node_id"`
	PlatformInfo       ReturnValue[RawPlatformInfo]      `json:"platform_info"`
	GpuFabricInfoV3    ReturnValue[RawGpuFabricInfo]     `json:"gpu_fabric_info_v3"`
	FieldValues        []RawFieldValue                   `json:"field_values,omitempty"`
	ScopedFieldValues  []RawFieldValue                   `json:"scoped_field_values,omitempty"`
	NVLinks            []RawNVLinkPort                   `json:"nvlinks,omitempty"`
	P2P                []RawP2PPeer                      `json:"p2p,omitempty"`
	MIGDevices         []RawMIGDevice                    `json:"mig_devices,omitempty"`
}

// RawNVMLCapture is the top-level raw NVML recording.
type RawNVMLCapture struct {
	InitReturn    int                 `json:"init_return"`
	DriverVersion ReturnValue[string] `json:"driver_version"`
	NVMLVersion   ReturnValue[string] `json:"nvml_version"`
	DeviceCount   ReturnValue[int]    `json:"device_count"`
	Devices       []RawNVMLDevice     `json:"devices,omitempty"`
}

var nvmlCallsList = []string{
	"nvml.Init()",
	"nvml.SystemGetDriverVersion()",
	"nvml.SystemGetNVMLVersion()",
	"nvml.DeviceGetCount()",
	"device.GetHandleByIndex(i)",
	"device.GetUUID()",
	"device.GetName()",
	"device.GetArchitecture()",
	"device.GetCudaComputeCapability()",
	"device.GetPciInfo()",
	"device.GetVirtualizationMode()",
	"device.GetMigMode()",
	"device.GetModuleId()",
	"device.GetNumaNodeId()",
	"device.GetPlatformInfo()",
	"device.GetGpuFabricInfoV()",
	"device.GetFieldValues(FI_DEV_NVLINK_LINK_COUNT, FI_DEV_C2C_LINK_COUNT, FI_DEV_NVSWITCH_CONNECTED_LINK_COUNT, FI_DEV_NVLINK_GET_SPEED, FI_DEV_NVLINK_SPEED_MBPS_COMMON)",
	"device.GetFieldValues(FI_DEV_NVLINK_REMOTE_NVLINK_ID, scope=0..maxLinks-1)",
	"device.GetNvLinkState(link)",
	"device.GetNvLinkVersion(link)",
	"device.GetNvLinkRemoteDeviceType(link)",
	"device.GetNvLinkRemotePciInfo(link)",
	"device.GetP2PStatus(peer, READ|WRITE|ATOMICS|NVLINK|PCI)",
	"device.GetMaxMigDeviceCount() / GetMigDeviceHandleByIndex(j) / GetUUID() / GetName()",
}

func captureNVML(maxLinks int) (RawNVMLCapture, error) {
	var out RawNVMLCapture
	ret := nvml.Init()
	out.InitReturn = int(ret)
	if ret != nvml.SUCCESS {
		return out, fmt.Errorf("nvml.Init() failed with %v (%d)", nvml.ErrorString(ret), ret)
	}
	defer nvml.Shutdown()

	drv, drvRet := nvml.SystemGetDriverVersion()
	out.DriverVersion = ReturnValue[string]{Value: drv, Return: int(drvRet)}

	nvmlVer, nvmlRet := nvml.SystemGetNVMLVersion()
	out.NVMLVersion = ReturnValue[string]{Value: nvmlVer, Return: int(nvmlRet)}

	count, cntRet := nvml.DeviceGetCount()
	out.DeviceCount = ReturnValue[int]{Value: count, Return: int(cntRet)}
	if cntRet != nvml.SUCCESS {
		return out, nil
	}

	handles := make([]nvml.Device, count)
	for i := 0; i < count; i++ {
		h, hRet := nvml.DeviceGetHandleByIndex(i)
		if hRet == nvml.SUCCESS {
			handles[i] = h
		}
		dev := RawNVMLDevice{
			Index:        i,
			HandleReturn: int(hRet),
		}
		if hRet != nvml.SUCCESS {
			out.Devices = append(out.Devices, dev)
			continue
		}

		uuid, r := h.GetUUID()
		dev.UUID = ReturnValue[string]{Value: uuid, Return: int(r)}

		name, r := h.GetName()
		dev.Name = ReturnValue[string]{Value: name, Return: int(r)}

		arch, r := h.GetArchitecture()
		dev.Architecture = ReturnValue[uint32]{Value: uint32(arch), Return: int(r)}

		maj, min, r := h.GetCudaComputeCapability()
		dev.ComputeCapability = ReturnValue[RawComputeCapability]{
			Value:  RawComputeCapability{Major: maj, Minor: min},
			Return: int(r),
		}

		pci, r := h.GetPciInfo()
		dev.PciInfo = ReturnValue[RawPciInfo]{Value: toRawPciInfo(pci), Return: int(r)}

		vmode, r := h.GetVirtualizationMode()
		dev.VirtualizationMode = ReturnValue[int]{Value: int(vmode), Return: int(r)}

		curMig, pendMig, r := h.GetMigMode()
		dev.MigMode = ReturnValue[RawMigMode]{
			Value:  RawMigMode{Current: curMig, Pending: pendMig},
			Return: int(r),
		}

		modID, r := h.GetModuleId()
		dev.ModuleId = ReturnValue[int]{Value: modID, Return: int(r)}

		numa, r := h.GetNumaNodeId()
		dev.NumaNodeId = ReturnValue[int]{Value: numa, Return: int(r)}

		pinfo, r := h.GetPlatformInfo()
		dev.PlatformInfo = ReturnValue[RawPlatformInfo]{
			Value: RawPlatformInfo{
				Version:             pinfo.Version,
				IbGuid:              pinfo.IbGuid,
				ChassisSerialNumber: pinfo.ChassisSerialNumber,
				SlotNumber:          pinfo.SlotNumber,
				TrayIndex:           pinfo.TrayIndex,
				HostId:              pinfo.HostId,
				PeerType:            pinfo.PeerType,
				ModuleId:            pinfo.ModuleId,
			},
			Return: int(r),
		}

		fabV3, fabRet := h.GetGpuFabricInfoV().V3()
		dev.GpuFabricInfoV3 = ReturnValue[RawGpuFabricInfo]{
			Value: RawGpuFabricInfo{
				ClusterUuid:   fabV3.ClusterUuid,
				Status:        fabV3.Status,
				CliqueId:      fabV3.CliqueId,
				State:         fabV3.State,
				HealthMask:    fabV3.HealthMask,
				HealthSummary: fabV3.HealthSummary,
			},
			Return: int(fabRet),
		}

		fieldIDs := []uint32{
			nvml.FI_DEV_NVLINK_LINK_COUNT,
			nvml.FI_DEV_C2C_LINK_COUNT,
			nvml.FI_DEV_NVSWITCH_CONNECTED_LINK_COUNT,
			nvml.FI_DEV_NVLINK_GET_SPEED,
			nvml.FI_DEV_NVLINK_SPEED_MBPS_COMMON,
		}
		fvs := make([]nvml.FieldValue, len(fieldIDs))
		for idx, fid := range fieldIDs {
			fvs[idx] = nvml.FieldValue{FieldId: fid}
		}
		if fvRet := h.GetFieldValues(fvs); fvRet == nvml.SUCCESS {
			for _, fv := range fvs {
				dev.FieldValues = append(dev.FieldValues, RawFieldValue{
					FieldID:    fv.FieldId,
					ScopeID:    fv.ScopeId,
					ValueType:  fv.ValueType,
					NvmlReturn: fv.NvmlReturn,
					Value:      fv.Value,
				})
			}
		}

		// Scoped field 146: FI_DEV_NVLINK_REMOTE_NVLINK_ID
		scopedFVs := make([]nvml.FieldValue, maxLinks)
		for link := 0; link < maxLinks; link++ {
			scopedFVs[link] = nvml.FieldValue{
				FieldId: nvml.FI_DEV_NVLINK_REMOTE_NVLINK_ID,
				ScopeId: uint32(link),
			}
		}
		if sfvRet := h.GetFieldValues(scopedFVs); sfvRet == nvml.SUCCESS {
			for _, fv := range scopedFVs {
				dev.ScopedFieldValues = append(dev.ScopedFieldValues, RawFieldValue{
					FieldID:    fv.FieldId,
					ScopeID:    fv.ScopeId,
					ValueType:  fv.ValueType,
					NvmlReturn: fv.NvmlReturn,
					Value:      fv.Value,
				})
			}
		}

		for link := 0; link < maxLinks; link++ {
			state, sRet := h.GetNvLinkState(link)
			if sRet == nvml.ERROR_INVALID_ARGUMENT {
				break
			}
			ver, vRet := h.GetNvLinkVersion(link)
			rtype, rtRet := h.GetNvLinkRemoteDeviceType(link)
			rpci, rpRet := h.GetNvLinkRemotePciInfo(link)

			dev.NVLinks = append(dev.NVLinks, RawNVLinkPort{
				Link:             link,
				State:            ReturnValue[int]{Value: int(state), Return: int(sRet)},
				Version:          ReturnValue[uint32]{Value: ver, Return: int(vRet)},
				RemoteDeviceType: ReturnValue[int]{Value: int(rtype), Return: int(rtRet)},
				RemotePCI:        ReturnValue[RawPciInfo]{Value: toRawPciInfo(rpci), Return: int(rpRet)},
			})
		}

		if curMig == nvml.DEVICE_MIG_ENABLE {
			if maxMig, mRet := h.GetMaxMigDeviceCount(); mRet == nvml.SUCCESS {
				for j := 0; j < maxMig; j++ {
					mh, mhRet := h.GetMigDeviceHandleByIndex(j)
					if mhRet != nvml.SUCCESS {
						continue
					}
					muuid, muRet := mh.GetUUID()
					mname, mnRet := mh.GetName()
					dev.MIGDevices = append(dev.MIGDevices, RawMIGDevice{
						Index: j,
						UUID:  ReturnValue[string]{Value: muuid, Return: int(muRet)},
						Name:  ReturnValue[string]{Value: mname, Return: int(mnRet)},
					})
				}
			}
		}

		out.Devices = append(out.Devices, dev)
	}

	// Second pass for pairwise P2P once all handles are collected.
	p2pIndices := []nvml.GpuP2PCapsIndex{
		nvml.P2P_CAPS_INDEX_READ,
		nvml.P2P_CAPS_INDEX_WRITE,
		nvml.P2P_CAPS_INDEX_ATOMICS,
		nvml.P2P_CAPS_INDEX_NVLINK,
		nvml.P2P_CAPS_INDEX_PCI,
	}
	for i := 0; i < count; i++ {
		if handles[i] == nil {
			continue
		}
		for j := 0; j < count; j++ {
			if i == j || handles[j] == nil {
				continue
			}
			peer := RawP2PPeer{
				PeerIndex: j,
				Caps:      make(map[int]ReturnValue[int], len(p2pIndices)),
			}
			for _, capIdx := range p2pIndices {
				st, stRet := handles[i].GetP2PStatus(handles[j], capIdx)
				peer.Caps[int(capIdx)] = ReturnValue[int]{Value: int(st), Return: int(stRet)}
			}
			out.Devices[i].P2P = append(out.Devices[i].P2P, peer)
		}
	}

	return out, nil
}
