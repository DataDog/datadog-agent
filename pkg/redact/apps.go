// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package redact

import (
	"bytes"
	"encoding/json"
	"reflect"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ScrubDeployment scrubs a deployment.
func ScrubDeployment(d *appsv1.Deployment, scrubber *DataScrubber) {
	ScrubObjectMeta(&d.ObjectMeta, scrubber)
	ScrubPodTemplateSpec(&d.Spec.Template, scrubber)
}

// ScrubDaemonSet scrubs a daemon set.
func ScrubDaemonSet(d *appsv1.DaemonSet, scrubber *DataScrubber) {
	ScrubObjectMeta(&d.ObjectMeta, scrubber)
	ScrubPodTemplateSpec(&d.Spec.Template, scrubber)
}

// ScrubStatefulSet scrubs a stateful set.
func ScrubStatefulSet(s *appsv1.StatefulSet, scrubber *DataScrubber) {
	ScrubObjectMeta(&s.ObjectMeta, scrubber)
	ScrubPodTemplateSpec(&s.Spec.Template, scrubber)
}

// ScrubReplicaSet scrubs a replica set.
func ScrubReplicaSet(r *appsv1.ReplicaSet, scrubber *DataScrubber) {
	ScrubObjectMeta(&r.ObjectMeta, scrubber)
	ScrubPodTemplateSpec(&r.Spec.Template, scrubber)
}

// ScrubControllerRevision scrubs a controller revision.
func ScrubControllerRevision(r *appsv1.ControllerRevision, scrubber *DataScrubber) {
	ScrubObjectMeta(&r.ObjectMeta, scrubber)
	if len(r.Data.Raw) == 0 && r.Data.Object == nil {
		return
	}
	// RawExtension can hold a decoded object instead of (or alongside) Raw.
	// Keep a single scrubbed representation so Object cannot retain credentials.
	dataExtension := r.Data
	r.Data = runtime.RawExtension{Raw: []byte(`"` + redactedSecret + `"`)}
	raw := dataExtension.Raw
	if len(raw) == 0 {
		var err error
		raw, err = json.Marshal(dataExtension.Object)
		if err != nil {
			return
		}
	}
	if !json.Valid(raw) {
		return
	}
	var data interface{}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&data); err != nil {
		return
	}
	if object, ok := data.(map[string]interface{}); ok {
		if spec, ok := object["spec"].(map[string]interface{}); ok {
			if template, ok := spec["template"].(map[string]interface{}); ok {
				if err := scrubRevisionPodTemplate(template, scrubber); err != nil {
					return
				}
			}
		}
	}
	scrubValue(data, scrubber)
	if raw, err := json.Marshal(data); err == nil {
		r.Data.Raw = raw
	}
}

func scrubRevisionPodTemplate(template map[string]interface{}, scrubber *DataScrubber) error {
	raw, err := json.Marshal(template)
	if err != nil {
		return err
	}
	var podTemplate v1.PodTemplateSpec
	if err := json.Unmarshal(raw, &podTemplate); err != nil {
		return err
	}
	before, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&podTemplate)
	if err != nil {
		return err
	}
	ScrubPodTemplateSpec(&podTemplate, scrubber)
	after, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&podTemplate)
	if err != nil {
		return err
	}
	// Apply only the scrubber's changes. Replacing the template with its typed
	// representation would discard unknown fields and normalize other values.
	applyRevisionScrubChanges(template, before, after)
	return nil
}

func applyRevisionScrubChanges(original, before, after interface{}) interface{} {
	if reflect.DeepEqual(before, after) {
		return original
	}
	switch old := before.(type) {
	case map[string]interface{}:
		updated, updatedOK := after.(map[string]interface{})
		target, targetOK := original.(map[string]interface{})
		if updatedOK && targetOK {
			for key, value := range updated {
				if reflect.DeepEqual(old[key], value) {
					continue
				}
				target[key] = applyRevisionScrubChanges(target[key], old[key], value)
			}
			for key := range old {
				if _, exists := updated[key]; !exists {
					delete(target, key)
				}
			}
			return target
		}
	case []interface{}:
		updated, updatedOK := after.([]interface{})
		target, targetOK := original.([]interface{})
		if updatedOK && targetOK && len(old) == len(updated) && len(old) == len(target) {
			for i := range updated {
				target[i] = applyRevisionScrubChanges(target[i], old[i], updated[i])
			}
			return target
		}
	}
	return after
}
