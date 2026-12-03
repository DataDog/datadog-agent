// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/utils/ptr"
)

func TestRejectsARolloutThatCouldStallTooLong(t *testing.T) {
	for name, tc := range map[string]struct {
		seconds  *int32
		rejected string
	}{
		"API default": {nil, ""},
		"half hour":   {ptr.To(int32(1800)), ""},
		"hour":        {ptr.To(int32(3600)), "rejected: progressDeadlineSeconds is 3600, above 1800"},
		"disabled":    {ptr.To(int32(math.MaxInt32)), "rejected: progressDeadlineSeconds disables the progress deadline"},
	} {
		t.Run(name, func(t *testing.T) {
			d := testDeployment("web")
			d.Spec.ProgressDeadlineSeconds = tc.seconds
			h := newHarness(t, d)
			setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
			h.reconcile()
			if tc.rejected == "" {
				assert.Equal(t, []string{"app"}, h.marks("web")["hp-caps"])
				return
			}
			assert.Empty(t, h.marks("web"))
			assert.Contains(t, h.c.status[statusKey{"hp-caps", "shop/web"}], tc.rejected)
		})
	}
}
