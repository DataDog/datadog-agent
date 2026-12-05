// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package kubernetesresourceparsers

import (
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	gpuutil "github.com/DataDog/datadog-agent/pkg/util/gpu"
)

// The helpers below compute the GPU request and the required GPU model of a
// pod, for the scheduling goodput of the Cluster Agent. The parsers use them on
// the pod templates of Kueue Workloads, and the job_scheduler_goodput check on
// the pods of KAI PodGroups, so that both count GPUs the same way.

// GPUResourceNames are the extended resources counted as whole GPUs. MIG
// profiles and other partitions are not counted.
var GPUResourceNames = []string{string(gpuutil.GpuNvidiaGeneric), string(gpuutil.GpuAMD)}

// IsGPUResource tells whether a resource name is counted as GPUs.
func IsGPUResource(name string) bool {
	return slices.Contains(GPUResourceNames, name)
}

// ContainerGPUs is the GPU request of a container.
type ContainerGPUs struct {
	GPUs float64
	// Sidecar is true for an init container with restartPolicy Always, which
	// keeps running next to the app containers and the later init containers.
	Sidecar bool
}

// PodGPUs returns the GPU request of a pod as the kube-scheduler computes it:
// the largest of its containers with their sidecars, and of each init
// container with the sidecars started before it.
func PodGPUs(containers, initContainers []ContainerGPUs) float64 {
	var running float64
	for _, container := range containers {
		running += container.GPUs
	}
	var initPeak, sidecars float64
	for _, container := range initContainers {
		if container.Sidecar {
			sidecars += container.GPUs
		} else {
			initPeak = max(initPeak, sidecars+container.GPUs)
		}
	}
	return max(running+sidecars, initPeak)
}

// GPUModel returns the GPU model that a pod explicitly requires, or "". It
// comes from its node selector, or else from its required node affinity:
// termModels holds, for each node selector term, the values its first In
// expression on gpuutil.GFDProductLabel allows (nil when it has none). A pod that does
// not constrain the model, or that allows several, has none: it is not guessed.
func GPUModel(nodeSelector map[string]string, termModels [][]string) string {
	if label, found := nodeSelector[gpuutil.GFDProductLabel]; found {
		return gpuutil.GPUTypeFromGFDLabel(label)
	}
	// Terms are alternatives, so each one must require the same single model.
	models := make([]string, 0, len(termModels))
	for _, values := range termModels {
		normalized := make([]string, 0, len(values))
		for _, value := range values {
			normalized = append(normalized, gpuutil.GPUTypeFromGFDLabel(value))
		}
		models = append(models, singleValue(normalized))
	}
	return singleValue(models)
}

// singleValue returns the only value of a list, or "" when it is empty, has
// an unknown ("") value, or has different values.
func singleValue(values []string) string {
	if len(values) == 0 {
		return ""
	}
	for _, value := range values {
		if value == "" || value != values[0] {
			return ""
		}
	}
	return values[0]
}

// parseGPUQuantity parses a GPU quantity, as a Kubernetes quantity.
func parseGPUQuantity(value string) (float64, error) {
	quantity, err := resource.ParseQuantity(value)
	if err != nil {
		return 0, err
	}
	if quantity.Sign() < 0 {
		return 0, fmt.Errorf("negative quantity %s", value)
	}
	return quantity.AsApproximateFloat64(), nil
}

// templateGPUs returns the GPU request and the required GPU model of an
// unstructured pod spec, reading only the fields they depend on.
func templateGPUs(spec map[string]interface{}) (float64, string, error) {
	containers, err := unstructuredContainerGPUs(spec, "containers")
	if err != nil {
		return 0, "", err
	}
	initContainers, err := unstructuredContainerGPUs(spec, "initContainers")
	if err != nil {
		return 0, "", err
	}
	nodeSelector, _, _ := unstructured.NestedStringMap(spec, "nodeSelector")

	var termModels [][]string
	terms := nestedSliceNoCopy(spec, "affinity", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
	for _, rawTerm := range terms {
		term, _ := rawTerm.(map[string]interface{})
		var models []string
		expressions := nestedSliceNoCopy(term, "matchExpressions")
		for _, rawExpression := range expressions {
			expression, _ := rawExpression.(map[string]interface{})
			if stringField(expression, "key") == gpuutil.GFDProductLabel && stringField(expression, "operator") == "In" {
				models, _, _ = unstructured.NestedStringSlice(expression, "values")
				break
			}
		}
		termModels = append(termModels, models)
	}
	// The typed pods of the job_scheduler_goodput check go through the same
	// PodGPUs and GPUModel, so both paths count GPUs the same way.
	return PodGPUs(containers, initContainers), GPUModel(nodeSelector, termModels), nil
}

func unstructuredContainerGPUs(spec map[string]interface{}, field string) ([]ContainerGPUs, error) {
	items := nestedSliceNoCopy(spec, field)
	gpus := make([]ContainerGPUs, 0, len(items))
	for _, item := range items {
		container, _ := item.(map[string]interface{})
		requests := nestedMapNoCopy(container, "resources", "requests")
		limits := nestedMapNoCopy(container, "resources", "limits")
		var total float64
		for _, name := range GPUResourceNames {
			// Kubernetes defaults the request of an extended resource to its
			// limit, and requires them to match.
			value, found := requests[name]
			if !found {
				value, found = limits[name]
			}
			if !found {
				continue
			}
			quantity, err := parseGPUQuantity(fmt.Sprint(value))
			if err != nil {
				return nil, fmt.Errorf("%s of container %q: %w", name, stringField(container, "name"), err)
			}
			total += quantity
		}
		gpus = append(gpus, ContainerGPUs{GPUs: total, Sidecar: stringField(container, "restartPolicy") == "Always"})
	}
	return gpus, nil
}

// nestedMapNoCopy and nestedSliceNoCopy read a field without the deep copy of
// unstructured.NestedMap and NestedSlice, since the parsers run on every
// update of the reflectors and only read the values.
func nestedMapNoCopy(obj map[string]interface{}, fields ...string) map[string]interface{} {
	value, _, _ := unstructured.NestedFieldNoCopy(obj, fields...)
	m, _ := value.(map[string]interface{})
	return m
}

func nestedSliceNoCopy(obj map[string]interface{}, fields ...string) []interface{} {
	value, _, _ := unstructured.NestedFieldNoCopy(obj, fields...)
	s, _ := value.([]interface{})
	return s
}
