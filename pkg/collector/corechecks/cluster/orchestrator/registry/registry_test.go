// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package registry

import (
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// TestResourceEntries fails when an entry breaks an assumption of the collectors or of the collector bundle, which
// would otherwise skip or misread the entry without an error.
func TestResourceEntries(t *testing.T) {
	// addedWith maps each built-in collector to the collector that brings it, if any.
	addedWith := make(map[string]string)
	for _, r := range Resources() {
		if !r.IsCustomResource() {
			addedWith[r.Resource] = r.AddedWith
		}
	}

	var errs []string
	for _, r := range Resources() {
		name := r.Group + "/" + r.Resource
		if r.AddedWith != "" {
			// The collector bundle only adds the collectors that come with a selected one, not with another companion.
			if base, found := addedWith[r.AddedWith]; !found {
				errs = append(errs, fmt.Sprintf("%s comes with %s, which is not a built-in collector", name, r.AddedWith))
			} else if base != "" {
				errs = append(errs, fmt.Sprintf("%s comes with %s, which itself comes with %s", name, r.AddedWith, base))
			}
		}
		// GVR returns the watched resource whatever the version.
		if r.Watch.GVR != nil && len(r.Versions) > 1 {
			errs = append(errs, fmt.Sprintf("%s watches %s for each of its versions %v", name, r.Watch.GVR, r.Versions))
		}
		// The collector ignores the informer of an entry that has an event source.
		if r.Watch.Informer != nil && r.Watch.EventSource != nil {
			errs = append(errs, name+" has both an informer and an event source")
		}
	}
	if diff := cmp.Diff([]string(nil), errs); diff != "" {
		t.Errorf("invalid entries (-want +got):\n%s", diff)
	}
}
