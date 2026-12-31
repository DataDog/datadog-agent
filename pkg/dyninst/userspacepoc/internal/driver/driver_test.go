// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux && bpf

package driver

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/binfo"
)

// TestProbeableControlPackage checks that the control package is refused
// wherever a module puts it, and that other packages are not.
func TestProbeableControlPackage(t *testing.T) {
	for _, tc := range []struct {
		name string
		ok   bool
	}{
		{"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/goload.(*Runtime).stopped", false},
		{"go.etcd.io/etcd/server/v3/dynpoc/goload.callC", false},
		{"goload.Start", false},
		{"github.com/x/goload.v2/goload.(*T[go.shape.*uint8]).M", false},
		{"github.com/x/notgoload.F", true},
		{"github.com/x/goload/sub.F", true},
		{"main.F[go.shape.*github.com/y/goload.T]", true},
		{"main.main", true},
	} {
		err := probeable(&binfo.Func{Name: tc.name})
		require.Equal(t, tc.ok, err == nil, "%s: %v", tc.name, err)
	}
}
