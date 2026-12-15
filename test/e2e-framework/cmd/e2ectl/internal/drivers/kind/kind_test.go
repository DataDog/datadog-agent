// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package kind

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/envstore"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteKindConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "kind-config.yaml")
	require.NoError(t, writeKindConfig(path, 3))

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	body := string(data)
	assert.Equal(t, 1, strings.Count(body, "role: control-plane"))
	assert.Equal(t, 3, strings.Count(body, "role: worker"))
}

// kind.Stop derives the cluster to delete from the snapshot; when the
// deletion itself fails (no kind on PATH here), the entry stays for a retry
// instead of silently forgetting a live cluster.
func TestStopKeepsEntryWhenDeletionFails(t *testing.T) {
	store, err := envstore.At(t.TempDir())
	require.NoError(t, err)
	cfg, err := config.Parse([]byte("schema: 1\nenvironment:\n  base: kind\n"))
	require.NoError(t, err)
	entry, err := store.Create("dev", cfg, envstore.Meta{Status: envstore.StatusReady})
	require.NoError(t, err)

	// A snapshot naming a cluster: stop must delete THAT cluster.
	require.NoError(t, provisioner.WriteSnapshotFile(entry.SnapshotPath(), provisioner.RawResources{
		"kubernetesCluster": []byte(`{"clusterName":"renamed-cluster","kubeConfig":"apiVersion: v1\n"}`),
	}, map[string]any{"source": "e2ectl-kind"}))

	t.Setenv("PATH", "")
	err = (&Driver{}).Stop(cfg, entry, store)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "deleting kind cluster")

	if _, err := store.Get("dev"); err != nil {
		t.Fatal("the entry must stay after a failed delete, so the operator can retry")
	}
}
