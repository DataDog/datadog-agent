// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package profile

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

const testProfile = `
metrics:
  - path: /openconfig/interfaces/interface/state/counters/in-octets
    metric: snmp.ifHCInOctets
    type: monotonic_count
    tags:
      interface: name
`

func TestEmbeddedProviderGet(t *testing.T) {
	confd := t.TempDir()
	configmock.New(t).SetInTest("confd_path", confd)
	dir := filepath.Join(confd, "gnmi.d", "profiles")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "test.yaml"), []byte(testProfile), 0o644))

	profile, err := NewEmbeddedProvider().Get("test")
	require.NoError(t, err)
	assert.Equal(t, "test", profile.Name)
	require.Len(t, profile.Metrics, 1)
	assert.Equal(t, "snmp.ifHCInOctets", profile.Metrics[0].Metric)
}

func TestEmbeddedProviderGetUnknown(t *testing.T) {
	configmock.New(t).SetInTest("confd_path", t.TempDir())

	_, err := NewEmbeddedProvider().Get("missing")
	require.Error(t, err)
}
