// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package gpu provides utilities for interacting with GPU resources.
package gpu

import (
	"regexp"
	"slices"
	"strings"
)

// ResourceGPU represents a GPU resource
type ResourceGPU string

// Resource name prefixes
const (
	// GpuNvidiaGeneric is the resource name for a generic NVIDIA GPU
	GpuNvidiaGeneric ResourceGPU = "nvidia.com/gpu"
	// GpuNvidiaGenericShared is the resource name a shared NVIDIA GPU is
	// advertised under when renameByDefault is set: "<resource>.shared".
	// The plugin rejects any other rename, so this is the only other name
	// a shared GPU is exposed under.
	GpuNvidiaGenericShared ResourceGPU = "nvidia.com/gpu.shared"
	// GpuNvidiaDRA is the driver name for NVIDIA GPUs allocated through Kubernetes Dynamic Resource Allocation
	GpuNvidiaDRA ResourceGPU = "gpu.nvidia.com"
	// GpuAMD is the resource name for an AMD GPU
	GpuAMD ResourceGPU = "amd.com/gpu"
	// GpuAMDDRA is the driver name for AMD GPUs allocated through Kubernetes Dynamic Resource Allocation
	GpuAMDDRA ResourceGPU = "gpu.amd.com"
	// GpuIntelXe is the resource name for an Intel Xe GPU
	GpuIntelXe ResourceGPU = "gpu.intel.com/xe"
	// GpuInteli915 is the resource name for an Intel i915 GPU
	GpuInteli915 ResourceGPU = "gpu.intel.com/i915"
	// GpuNvidiaMigPrefix is the prefix for NVIDIA MIG GPU resources
	GpuNvidiaMigPrefix ResourceGPU = "nvidia.com/mig"
)

// longToShortGPUName maps a GPU resource to a simplified name
var longToShortGPUName = map[ResourceGPU]string{
	GpuNvidiaGeneric: "nvidia",
	GpuNvidiaDRA:     "nvidia",
	GpuAMD:           "amd",
	GpuAMDDRA:        "amd",
	GpuIntelXe:       "intel",
	GpuInteli915:     "intel",
}

// this regex matches device names from NVML and extracts the GPU type. For example, from "nvidia_a100-80gb" it will extract "a100". The groups are as follows:
// 1. The optional prefix "nvidia" or "tesla" (T4 GPUs are named "tesla_t4" despite being NVIDIA GPUs)
// 2. The optional prefix "geforce_" which we ignore
// 3. The optional prefix "rtx_pro_" or "rtx_", which we use it as it's part of the GPU type
// 4. The GPU type, which is the next alphanumeric part of the device name. Anything behind it (such as the memory size or whether it's PCI or SXM) is ignored.
var gpuTypeRegex = regexp.MustCompile(`^(?:nvidia|tesla)_(?:geforce_)?(rtx_pro_|rtx_)?([a-z\d]+)`)

// this regex matches normalized AMD Instinct device names and extracts the GPU type. For example, from "amd_instinct_mi350x_vf" it will extract "mi350x".
// The "VF" and "HF" suffixes, and the second model of names such as "AMD Instinct MI250X / MI250", are ignored:
// the first model of the name is the type.
var amdGPUTypeRegex = regexp.MustCompile(`^amd_(?:radeon_)?instinct_([a-z]+\d+[a-z]*)`)
var gpuNameSeparatorRegex = regexp.MustCompile(`[^a-z\d]+`)

var gpuTypeVariants = map[string]string{
	"a10g": "a10",
	"l40s": "l40",
}

// ExtractSimpleGPUName returns a simplified GPU name.
// If the resource is not recognized, the second return value is false.
func ExtractSimpleGPUName(gpuName ResourceGPU) (string, bool) {
	val, ok := longToShortGPUName[gpuName]
	if ok {
		return val, true
	}

	// More complex cases (eg. nvidia.com/mig-3g.20gb => nvidia)
	switch {
	case strings.HasPrefix(string(gpuName), string(GpuNvidiaMigPrefix)):
		return "nvidia", true
	}

	// Not a GPU resource (or not recognized)
	return "", false
}

// CountedGPUKubernetesResources are the device plugin resources whose count
// is a number of GPUs: whole GPUs, or GPU replicas for nvidia.com/gpu.shared
// (time-sliced or MPS GPUs renamed by the NVIDIA device plugin). MIG slices and
// DRA drivers are not counted resources. Node GPU capacity and pod GPU
// requests are both computed from this list, per resource, so they always use
// the same resources. nvidia.com/gpu.shared counts replicas, not GPUs:
// consumers must keep it apart (the gpu_topology check reports such nodes as
// unsupported) and never add it to the GPU capacity.
var CountedGPUKubernetesResources = []ResourceGPU{
	GpuNvidiaGeneric,
	GpuNvidiaGenericShared,
	GpuAMD,
	GpuInteli915,
	GpuIntelXe,
}

// IsCountedGPUKubernetesResource returns true if the resource name is one of
// CountedGPUKubernetesResources.
func IsCountedGPUKubernetesResource(resourceName string) bool {
	return slices.Contains(CountedGPUKubernetesResources, ResourceGPU(resourceName))
}

// IsNvidiaKubernetesResource returns true if the resource name is a Kubernetes resource
// for an NVIDIA GPU: a generic GPU, a shared GPU as the device plugin renames
// it by default, a MIG GPU, or the DRA driver. The MIG prefix also covers the
// ".shared" rename of a time-sliced MIG resource.
func IsNvidiaKubernetesResource(resourceName string) bool {
	return strings.HasPrefix(resourceName, string(GpuNvidiaMigPrefix)) ||
		resourceName == string(GpuNvidiaGeneric) ||
		resourceName == string(GpuNvidiaGenericShared) ||
		resourceName == string(GpuNvidiaDRA)
}

// ExtractGPUType returns the normalized GPU model type from a device name.
func ExtractGPUType(deviceName string) string {
	if deviceName == "" {
		return ""
	}

	// Normalize case/whitespace and remove leading/trailing noise so regex matching is stable.
	normalizedName := strings.ToLower(strings.TrimSpace(deviceName))
	// Collapse any non-alphanumeric separators (spaces, dashes, quotes, punctuation) into underscores.
	normalizedName = gpuNameSeparatorRegex.ReplaceAllString(normalizedName, "_")
	// Trim underscores added by leading/trailing separators.
	normalizedName = strings.Trim(normalizedName, "_")

	// Extract the optional RTX prefix and the GPU model token.
	matches := gpuTypeRegex.FindStringSubmatch(normalizedName)
	if len(matches) == 0 {
		// AMD Instinct accelerators, e.g. "AMD Instinct MI350X VF" => mi350x.
		if amdMatches := amdGPUTypeRegex.FindStringSubmatch(normalizedName); len(amdMatches) > 0 {
			return amdMatches[1]
		}
		return ""
	}

	// Combine optional RTX prefix with the model token (e.g., rtx_3090).
	gpuType := matches[1] + matches[2]
	if normalizedType, found := gpuTypeVariants[gpuType]; found {
		return normalizedType
	}
	return gpuType
}

// NormalizeGPUDeviceName normalizes a GPU device name by converting it to lowercase and replacing spaces with underscores.
func NormalizeGPUDeviceName(device string) string {
	return strings.ToLower(strings.ReplaceAll(device, " ", "_"))
}

var replacementsWithDashes = []struct {
	regex       *regexp.Regexp
	replacement string
}{
	{regex: regexp.MustCompile(`([AL]\d+) (\d+Q)`), replacement: "$1-$2"},
	{regex: regexp.MustCompile(`A100 SXM4 (\d+)GB`), replacement: "A100-SXM4-${1}GB"},
	{regex: regexp.MustCompile(`V100 (\d+)GB`), replacement: "V100-${1}GB"},
}

// GPUResourceNames are the extended resources counted as whole GPUs, such as
// in the GPU requests of the scheduling goodput. MIG profiles and other
// partitions are not counted.
var GPUResourceNames = []string{string(GpuNvidiaGeneric), string(GpuAMD)}

// IsGPUResource tells whether a resource name is counted as GPUs (see
// GPUResourceNames).
func IsGPUResource(name string) bool {
	return slices.Contains(GPUResourceNames, name)
}

// GFDProductLabel is the node label in which GPU Feature Discovery sets the GPU
// model, such as NVIDIA-A100-SXM4-80GB. Pods can require it in their node
// selector or affinity, and Kueue ResourceFlavors can set it in their node labels.
const GFDProductLabel = "nvidia.com/gpu.product"

// GPUTypeFromGFDLabel returns the GPU type of a GFDProductLabel value, such as
// a100 for NVIDIA-A100-SXM4-80GB, as the gpu_type tag of the GPU metrics.
func GPUTypeFromGFDLabel(label string) string {
	return ExtractGPUType(GFDLabelToGPUDeviceName(label))
}

// GFDLabelToGPUDeviceName converts a GPU Feature Discovery label to a GPU Device name as generated by NVML
func GFDLabelToGPUDeviceName(label string) string {
	// GFD takes NVML device names and converts them to label-safe values with dashes instead of spaces.
	// We need to revert that back to spaces for the GPU Device name, because NormalizeGPUDeviceName replaces spaces with underscores.

	// Do a generic replacement of all dashes by spaces. Most of the time, NVML returns
	// components separated by spaces, not dashes. So this covers most cases.
	label = strings.ReplaceAll(label, "-", " ")

	// However, we know that some strings are always separated by dashes. So we replace them back manually
	for _, replacement := range replacementsWithDashes {
		label = replacement.regex.ReplaceAllString(label, replacement.replacement)
	}

	return label
}
