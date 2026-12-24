// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package orchestrator

import (
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// TestStats checks that the collectors set the resources, that the runs set their last statistics, and that the
// resources that the collectors no longer list are forgotten.
func TestStats(t *testing.T) {
	t.Cleanup(func() { RecordCollectors(nil) })

	RecordCollectors(map[string]error{
		"deployments.apps":                nil,
		"configmaps":                      nil,
		"roles.rbac.authorization.k8s.io": errors.New("forbidden"),
	})
	RecordRun("deployments.apps", 3, 3)
	RecordRun("deployments.apps", 3, 1)
	RecordRun("configmaps", 2, 0)
	RecordCollectors(map[string]error{
		"deployments.apps":                nil,
		"roles.rbac.authorization.k8s.io": errors.New("forbidden"),
	})
	RecordRun("configmaps", 5, 5)

	want := []ResourceStats{
		{Resource: "deployments.apps", LastRun: &RunStats{CacheHits: 2, CacheMiss: 1}},
		{Resource: "roles.rbac.authorization.k8s.io", SkippedReason: "forbidden"},
	}
	if diff := cmp.Diff(want, Stats()); diff != "" {
		t.Errorf("stats mismatch (-want +got):\n%s", diff)
	}
}
