// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

// Package synthetic registers committed synthetic GPU platform bundles for platformtest.
package synthetic

import (
	"fmt"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	pt "github.com/DataDog/datadog-agent/pkg/gpu/topology/platformtest"
)

func ok[T any](v T) pt.ReturnValue[T] {
	return pt.ReturnValue[T]{Value: v, Return: int(nvml.SUCCESS)}
}

func errVal[T any](ret nvml.Return) pt.ReturnValue[T] {
	var zero T
	return pt.ReturnValue[T]{Value: zero, Return: int(ret)}
}

func fullP2P(numGPUs, self int, caps map[nvml.GpuP2PCapsIndex]pt.ReturnValue[int]) []pt.RawP2PPeer {
	var peers []pt.RawP2PPeer
	for j := 0; j < numGPUs; j++ {
		if j == self {
			continue
		}
		c := make(map[int]pt.ReturnValue[int], len(caps))
		for k, v := range caps {
			c[int(k)] = v
		}
		peers = append(peers, pt.RawP2PPeer{PeerIndex: j, Caps: c})
	}
	return peers
}

func nvlinkFieldValues(linkCount, c2cCount int) []pt.RawFieldValue {
	return []pt.RawFieldValue{
		{
			FieldID:    nvml.FI_DEV_NVLINK_LINK_COUNT,
			ValueType:  uint32(nvml.VALUE_TYPE_UNSIGNED_LONG_LONG),
			NvmlReturn: uint32(nvml.SUCCESS),
			Value:      pt.EncodeUint64LE(uint64(linkCount)),
		},
		{
			FieldID:    nvml.FI_DEV_C2C_LINK_COUNT,
			ValueType:  uint32(nvml.VALUE_TYPE_UNSIGNED_LONG_LONG),
			NvmlReturn: uint32(nvml.SUCCESS),
			Value:      pt.EncodeUint64LE(uint64(c2cCount)),
		},
	}
}

func addPCIDevice(sys *pt.SysfsBundle, rootComplex, path string, numaNode int, attrs map[string]string) {
	if sys.PCISymlinks == nil {
		sys.PCISymlinks = make(map[string]string)
	}
	if sys.PCIFiles == nil {
		sys.PCIFiles = make(map[string]map[string]string)
	}
	// Extract leaf BDF from path (e.g. "0000:89:00.0/0000:8a:00.0/0000:8d:00.0")
	bdf := path
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			bdf = path[i+1:]
			break
		}
	}
	sys.PCISymlinks[bdf] = fmt.Sprintf("../../../devices/%s/%s", rootComplex, path)
	m := make(map[string]string, len(attrs)+1)
	m["numa_node"] = fmt.Sprintf("%d\n", numaNode)
	for k, v := range attrs {
		m[k] = v
	}
	sys.PCIFiles[bdf] = m
}

func addEFADevice(sys *pt.SysfsBundle, name, pciBDF, portGUID string) {
	if sys.IBFiles == nil {
		sys.IBFiles = make(map[string]string)
	}
	if sys.IBSymlinks == nil {
		sys.IBSymlinks = make(map[string]string)
	}
	sys.IBSymlinks[name+"/device"] = "../../../" + pciBDF
	// Observed on AWS p4d/p5: EFA devices report all-zero node_guid, no LID, link_layer "Unknown".
	sys.IBFiles[name+"/node_guid"] = "0000:0000:0000:0000\n"
	sys.IBFiles[name+"/node_type"] = "1: CA\n"
	sys.IBFiles[name+"/ports/1/state"] = "4: ACTIVE\n"
	sys.IBFiles[name+"/ports/1/link_layer"] = "Unknown\n"
	sys.IBFiles[name+"/ports/1/gids/0"] = portGUID + "\n"
}

func addMlx5Device(sys *pt.SysfsBundle, name, pciBDF, nodeGUID, sysImageGUID, hcaType, linkLayer, lid, smLID string) {
	if sys.IBFiles == nil {
		sys.IBFiles = make(map[string]string)
	}
	if sys.IBSymlinks == nil {
		sys.IBSymlinks = make(map[string]string)
	}
	sys.IBSymlinks[name+"/device"] = "../../../" + pciBDF
	sys.IBFiles[name+"/node_guid"] = nodeGUID + "\n"
	sys.IBFiles[name+"/sys_image_guid"] = sysImageGUID + "\n"
	sys.IBFiles[name+"/hca_type"] = hcaType + "\n"
	sys.IBFiles[name+"/node_type"] = "1: CA\n"
	sys.IBFiles[name+"/ports/1/state"] = "4: ACTIVE\n"
	sys.IBFiles[name+"/ports/1/link_layer"] = linkLayer + "\n"
	if lid != "" {
		sys.IBFiles[name+"/ports/1/lid"] = lid + "\n"
	}
	if smLID != "" {
		sys.IBFiles[name+"/ports/1/sm_lid"] = smLID + "\n"
	}
}
