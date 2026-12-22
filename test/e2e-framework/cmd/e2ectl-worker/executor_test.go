// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"testing"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/remote"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/standalone"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// exportedHostEnv mimics the component fields of environments.Host with the
// plain output type, so the roundtrip never initializes an SSH client.
type exportedHostEnv struct {
	RemoteHost *remote.HostOutput
}

// hostExporter simulates the real Pulumi exporter: it names resources
// independently of the environment fields (the export-name key), and binds
// the allocated field with SetKey. It never calls AWS.
type hostExporter struct{}

func (hostExporter) ID() string                                       { return "test-host-exporter" }
func (hostExporter) Destroy(context.Context, string, io.Writer) error { return nil }
func (hostExporter) ProvisionEnv(_ context.Context, _ string, _ io.Writer, env *exportedHostEnv) (provisioner.RawResources, error) {
	env.RemoteHost.SetKey("dd-Host-aws-vm")
	return provisioner.RawResources{
		"dd-Host-aws-vm": []byte(`{"address":"example.invalid","port":22,"username":"ubuntu"}`),
	}, nil
}

// The snapshot is the load-bearing mechanism of the design (see #55936): a
// provision writes it under the canonical key, and a later command
// re-attaches the same environment from it without any Pulumi interaction.
func TestExecutorSnapshotCanBeAttached(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot.json")
	ctx := standalone.NewContext(dir)
	exec := fromTyped[exportedHostEnv](hostExporter{}, nil)
	if err := exec.Provision(ctx, "test-stack", path); err != nil {
		t.Fatal(err)
	}

	// The snapshot stores the resource under its canonical key, not the
	// export name the Pulumi program chose.
	resources, meta, err := provisioner.ReadSnapshotFile(path)
	require.NoError(t, err)
	assert.Contains(t, resources, "remoteHost")
	assert.NotContains(t, resources, "dd-Host-aws-vm")
	assert.Equal(t, "e2ectl-worker", jsonAny(t, meta["_source"]))
	assert.Equal(t, "test-stack", jsonAny(t, meta["_stack"]))

	// Re-attach: the same environment comes back from the snapshot.
	attached, err := standalone.Provision[exportedHostEnv](
		ctx, "attach-stack",
		provisioners.NewStaticStackProvisioner[exportedHostEnv]("", path))
	require.NoError(t, err)
	require.NotNil(t, attached.RemoteHost)
	assert.Equal(t, "example.invalid", attached.RemoteHost.Address)
	assert.Equal(t, 22, attached.RemoteHost.Port)
	assert.Equal(t, "ubuntu", attached.RemoteHost.Username)
}

// A bound component whose resource is missing must fail loudly, never write a
// silently empty snapshot.
func TestExecutorRejectsMissingBoundResource(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snapshot.json")
	ctx := standalone.NewContext(dir)

	exec := fromTyped[exportedHostEnv](brokenExporter{}, nil)
	err := exec.Provision(ctx, "test-stack", path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not export")
}

// brokenExporter binds the host to a key it never exports.
type brokenExporter struct{}

func (brokenExporter) ID() string                                       { return "test-broken-exporter" }
func (brokenExporter) Destroy(context.Context, string, io.Writer) error { return nil }
func (brokenExporter) ProvisionEnv(_ context.Context, _ string, _ io.Writer, env *exportedHostEnv) (provisioner.RawResources, error) {
	env.RemoteHost.SetKey("dd-Host-never-exported")
	return provisioner.RawResources{}, nil
}

func jsonAny(t *testing.T, raw json.RawMessage) any {
	t.Helper()
	var v any
	require.NoError(t, json.Unmarshal(raw, &v))
	return v
}
