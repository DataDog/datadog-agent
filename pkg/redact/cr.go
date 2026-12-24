// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package redact

import (
	"encoding/json"
	"io"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ScrubCRManifest scrubs sensitive information from a Custom Resource Manifest
func ScrubCRManifest(r *unstructured.Unstructured, scrubber *DataScrubber) {
	if r.GroupVersionKind().GroupKind().String() == "DatadogGenericResource.datadoghq.com" {
		scrubDatadogGenericResourceJSONSpec(r, scrubber)
	}
	// Custom resources can store configuration outside spec, such as Kong's config.
	// Metadata is processed separately. Preserve resource identity fields.
	fields := make(map[string]interface{}, len(r.Object))
	for key, value := range r.Object {
		switch key {
		case "apiVersion", "kind", "metadata":
			continue
		default:
			fields[key] = value
		}
	}
	scrubMap(fields, scrubber, false)
	for key, value := range fields {
		r.Object[key] = value
	}
}

// scrubDatadogGenericResourceJSONSpec applies normal CR scrubbing to the JSON
// encoded inside jsonSpec, retaining its string type and numeric precision.
func scrubDatadogGenericResourceJSONSpec(r *unstructured.Unstructured, scrubber *DataScrubber) {
	spec, ok := r.Object["spec"].(map[string]interface{})
	if !ok {
		return
	}
	raw, ok := spec["jsonSpec"].(string)
	if !ok {
		return
	}

	// Retain only a single JSON object, the one shape the Operator accepts. Any other input is opaque: a JSON
	// string, for example, can hold another encoded document.
	spec["jsonSpec"] = redactedSecret
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var value interface{}
	if err := decoder.Decode(&value); err != nil {
		return
	}
	if err := decoder.Decode(new(interface{})); err != io.EOF {
		return
	}
	document, ok := value.(map[string]interface{})
	if !ok {
		return
	}
	if resourceType, _ := spec["type"].(string); strings.HasPrefix(resourceType, "synthetics_") {
		scrubSyntheticsTest(document)
	}
	scrubMap(document, scrubber, false)
	var encoded strings.Builder
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(document); err != nil {
		return
	}
	spec["jsonSpec"] = strings.TrimSuffix(encoded.String(), "\n")
}

// scrubSyntheticsTest redacts every string and number in the config and steps of a Synthetics test. They
// hold the credentials of the tested endpoint in headers, auth, certificates, proxies, variables, typed text
// and assertion targets, whose keys the sensitive words do not match. The keys match without case, as the
// Operator decodes them.
func scrubSyntheticsTest(test map[string]interface{}) {
	for key, item := range test {
		if strings.EqualFold(key, "config") || strings.EqualFold(key, "steps") {
			test[key] = redactStringsAndNumbers(item)
		}
	}
}

func redactStringsAndNumbers(value interface{}) interface{} {
	switch v := value.(type) {
	case string, json.Number:
		return redactedSecret
	case map[string]interface{}:
		for key, item := range v {
			v[key] = redactStringsAndNumbers(item)
		}
	case []interface{}:
		for i, item := range v {
			v[i] = redactStringsAndNumbers(item)
		}
	}
	return value
}

// ScrubUnstructured scrubs the metadata and content of an unstructured object.
func ScrubUnstructured(r *unstructured.Unstructured, scrubber *DataScrubber) {
	scrubUnstructuredMetadata(r, scrubber)
	scrubUnstructuredPodSpec(r, scrubber)
	ScrubCRManifest(r, scrubber)
}

// ScrubManifest scrubs the manifest of any resource. Every field is scrubbed, except in the kinds known to hold
// credentials only in their metadata and pod templates, where that would redact references like secretName.
func ScrubManifest(r *unstructured.Unstructured, scrubber *DataScrubber) {
	switch r.GroupVersionKind().GroupKind().String() {
	case "ConfigMap", "LimitRange", "Namespace", "Node", "PersistentVolume", "PersistentVolumeClaim", "Pod", "Service", "ServiceAccount",
		"DaemonSet.apps", "Deployment.apps", "ReplicaSet.apps", "StatefulSet.apps",
		"CronJob.batch", "Job.batch",
		"HorizontalPodAutoscaler.autoscaling", "VerticalPodAutoscaler.autoscaling.k8s.io",
		"ClusterRole.rbac.authorization.k8s.io", "ClusterRoleBinding.rbac.authorization.k8s.io",
		"Role.rbac.authorization.k8s.io", "RoleBinding.rbac.authorization.k8s.io",
		"MutatingWebhookConfiguration.admissionregistration.k8s.io", "ValidatingWebhookConfiguration.admissionregistration.k8s.io",
		"CustomResourceDefinition.apiextensions.k8s.io",
		"EndpointSlice.discovery.k8s.io",
		"Ingress.networking.k8s.io", "NetworkPolicy.networking.k8s.io",
		"PodDisruptionBudget.policy",
		"StorageClass.storage.k8s.io":
		scrubUnstructuredMetadata(r, scrubber)
		scrubUnstructuredPodSpec(r, scrubber)
	default:
		ScrubUnstructured(r, scrubber)
	}
}

func scrubUnstructuredMetadata(r *unstructured.Unstructured, scrubber *DataScrubber) {
	if annotations := r.GetAnnotations(); len(annotations) > 0 {
		RemoveSensitiveAnnotationsAndLabels(annotations, nil)
		scrubAnnotations(annotations, scrubber)
		r.SetAnnotations(annotations)
	}
	if labels := r.GetLabels(); len(labels) > 0 {
		RemoveSensitiveAnnotationsAndLabels(nil, labels)
		r.SetLabels(labels)
	}
}

func scrubUnstructuredPodSpec(r *unstructured.Unstructured, scrubber *DataScrubber) {
	var path []string
	switch r.GroupVersionKind().GroupKind().String() {
	case "Pod":
		// Pods and pod templates share the metadata/spec layout.
	case "PodTemplate":
		path = []string{"template"}
	case "ReplicationController", "Deployment.apps", "DaemonSet.apps", "StatefulSet.apps", "ReplicaSet.apps", "Job.batch",
		"Deployment.extensions", "DaemonSet.extensions", "ReplicaSet.extensions":
		path = []string{"spec", "template"}
	case "CronJob.batch":
		jobTemplate, _, err := unstructured.NestedFieldNoCopy(r.Object, "spec", "jobTemplate")
		if jobTemplateMap, ok := jobTemplate.(map[string]interface{}); err == nil && ok {
			scrubUnstructuredMetadata(&unstructured.Unstructured{Object: jobTemplateMap}, scrubber)
		}
		path = []string{"spec", "jobTemplate", "spec", "template"}
	default:
		return
	}

	template := r.Object
	parent, key := r.Object, "spec"
	for _, field := range path {
		nested, ok := template[field].(map[string]interface{})
		if !ok {
			return
		}
		parent, key, template = template, field, nested
	}
	if err := scrubPodTemplateMap(template, scrubber); err != nil {
		// Do not retain credentials if a recognized pod spec cannot be decoded.
		parent[key] = redactedSecret
	}
}

func scrubValue(v interface{}, scrubber *DataScrubber) {
	switch val := v.(type) {
	case map[string]interface{}:
		scrubMap(val, scrubber, false)
	case []interface{}:
		scrubSlice(val, scrubber, false)
	}
}

// scrubMap recursively scrubs sensitive values in a map
func scrubMap(m map[string]interface{}, scrubber *DataScrubber, parentSensitive bool) {
	scrubEmbeddedContainers(m, scrubber)

	for k, v := range m {
		lowerK := strings.ToLower(k)
		isSensitiveKey := scrubber.ContainsSensitiveWord(lowerK)
		shouldRedact := parentSensitive || isSensitiveKey

		if shouldRedact {
			if _, ok := v.(string); ok {
				m[k] = redactedSecret
				continue
			}
		}

		if k == "env" {
			switch env := v.(type) {
			case []interface{}:
				scrubEnv(env, scrubber, shouldRedact)
			case map[string]interface{}:
				scrubEnvMap(env, scrubber, shouldRedact)
			}
			continue
		}

		switch val := v.(type) {
		case map[string]interface{}:
			scrubMap(val, scrubber, shouldRedact)
		case []interface{}:
			scrubSlice(val, scrubber, shouldRedact)
		}
	}
}

// Custom resources may embed container lists at arbitrary depths, without a
// recognized workload kind. Scrub commands and probes before generic traversal
// masks sensitive flags and loses their association with the following value.
func scrubEmbeddedContainers(m map[string]interface{}, scrubber *DataScrubber) {
	for _, field := range []string{"containers", "initContainers", "ephemeralContainers"} {
		containers, found := m[field].([]interface{})
		if !found {
			continue
		}
		// Limit typed decoding to the container list so unrelated custom-resource
		// fields cannot prevent scrubbing. The helper preserves unknown fields.
		spec := map[string]interface{}{field: containers}
		if err := scrubPodTemplateMap(map[string]interface{}{"spec": spec}, scrubber); err != nil {
			m[field] = redactedSecret
			continue
		}
		m[field] = spec[field]
	}
}

// scrubSlice recursively scrubs sensitive values in a slice
func scrubSlice(a []interface{}, scrubber *DataScrubber, parentSensitive bool) {
	for i, item := range a {
		switch item := item.(type) {
		case string:
			if scrubber.ContainsSensitiveWord(item) || parentSensitive {
				a[i] = redactedSecret
			}
		case map[string]interface{}:
			scrubMap(item, scrubber, parentSensitive)
		case []interface{}:
			scrubSlice(item, scrubber, parentSensitive)
		}
	}
}

// scrubEnv scrubs sensitive values in an env slice
func scrubEnv(env []interface{}, scrubber *DataScrubber, parentSensitive bool) {
	for _, item := range env {
		if item, ok := item.(map[string]interface{}); ok {
			if name, ok := item["name"].(string); ok {
				if _, ok := item["value"].(string); ok {
					if isSensitiveEnvVarName(name, scrubber) || parentSensitive {
						item["value"] = redactedSecret
					}
				}
			}
		}
	}
}

// scrubEnvMap scrubs sensitive values from map-form environment variables.
func scrubEnvMap(env map[string]interface{}, scrubber *DataScrubber, parentSensitive bool) {
	for name, value := range env {
		if _, ok := value.(string); ok && (isSensitiveEnvVarName(name, scrubber) || parentSensitive) {
			env[name] = redactedSecret
		}
	}
}

func isSensitiveEnvVarName(name string, scrubber *DataScrubber) bool {
	lowerName := strings.ToLower(name)
	return scrubber.ContainsSensitiveWord(name) || lowerName == "token" || strings.HasSuffix(lowerName, "_token")
}
