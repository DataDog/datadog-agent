// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package discovery

import (
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// WatchCRDs makes the next [Discovery.Update] refresh the resources when a CRD of the API groups changes what the API
// server serves. The initial list counts too: CRDs installed before the check leads are only reported there.
func (d *Discovery) WatchCRDs(informer cache.SharedIndexInformer, groups map[string]struct{}) {
	onEvent := func(oldObj, newObj interface{}) {
		if crdChanged(groups, oldObj, newObj) {
			d.stale.Store(true)
		}
	}
	_, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj interface{}) { onEvent(nil, obj) },
		UpdateFunc: onEvent,
		DeleteFunc: func(obj interface{}) {
			if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tombstone.Obj
			}
			onEvent(obj, nil)
		},
	})
	if err != nil {
		log.Warnf("Failed to watch the CRD changes, custom resources added or removed later will not be followed until the check restarts: %s", err)
	}
}

// crdChanged reports whether a CRD of a selected group changes the versions that the API discovery serves: it is
// established, deleted, or serves other versions. A CRD is only in the discovery once established.
func crdChanged(groups map[string]struct{}, oldObj, newObj interface{}) bool {
	oldGroup, oldVersions := servedVersions(oldObj)
	newGroup, newVersions := servedVersions(newObj)
	_, oldSelected := groups[oldGroup]
	_, newSelected := groups[newGroup]
	if !oldSelected && !newSelected {
		return false
	}
	return !slices.Equal(oldVersions, newVersions)
}

// servedVersions returns the group of a CRD and its sorted served versions, which are empty until it is established.
func servedVersions(obj interface{}) (group string, served []string) {
	crd, ok := obj.(*unstructured.Unstructured)
	if !ok || crd == nil {
		return "", nil
	}
	group, _, _ = unstructured.NestedString(crd.Object, "spec", "group")
	if !isEstablished(crd) {
		return group, nil
	}
	versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	for _, v := range versions {
		if version, ok := v.(map[string]interface{}); ok && version["served"] == true {
			if name, ok := version["name"].(string); ok {
				served = append(served, name)
			}
		}
	}
	slices.Sort(served)
	return group, served
}

func isEstablished(crd *unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(crd.Object, "status", "conditions")
	return slices.ContainsFunc(conditions, func(c interface{}) bool {
		condition, ok := c.(map[string]interface{})
		return ok && condition["type"] == "Established" && condition["status"] == "True"
	})
}
