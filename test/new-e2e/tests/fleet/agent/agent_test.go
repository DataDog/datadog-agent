// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agent

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNormalizeNativePackageVersion(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version string
		debian  bool
		want    string
	}{
		{name: "debian epoch", version: "1:7.86.3-2\n", debian: true, want: "7.86.3-2"},
		{name: "debian no epoch", version: "7.86.3-2\n", debian: true, want: "7.86.3-2"},
		{name: "rpm revision", version: "7.86.3-2\n", want: "7.86.3-2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, normalizeNativePackageVersion(tc.version, tc.debian))
		})
	}
}
