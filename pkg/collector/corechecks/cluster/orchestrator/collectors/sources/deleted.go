// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package sources

import (
	"fmt"
	"reflect"

	"k8s.io/client-go/tools/cache"
)

// DeletedResource returns the object of a deletion event of an event source: the object itself, or the last state of
// an object whose deletion the informer missed. It fails when there is no object.
func DeletedResource(obj interface{}) (interface{}, error) {
	resource := obj
	if deletedState, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		resource = deletedState.Obj
	}

	if resource == nil || (reflect.ValueOf(resource).Kind() == reflect.Pointer && reflect.ValueOf(resource).IsNil()) {
		return nil, fmt.Errorf("object is nil, skipping, got type: %T", obj)
	}

	return resource, nil
}
