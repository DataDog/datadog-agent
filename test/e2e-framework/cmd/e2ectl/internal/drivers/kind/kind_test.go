// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package kind

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	kindconfig "github.com/DataDog/datadog-agent/test/e2e-framework/cmd/internal/envconfig/kind"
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

// recordingKind puts a fake kind CLI on PATH that logs every invocation, so
// the tests can assert exactly which clusters stop touched.
type recordingKind struct {
	binDir  string
	logPath string
}

func newRecordingKind(t *testing.T) recordingKind {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake kind CLI is a #!/bin/sh script; kind itself does not run on Windows hosts")
	}
	binDir := t.TempDir()
	logPath := filepath.Join(binDir, "kind-calls.log")
	rk := recordingKind{binDir: binDir, logPath: logPath}
	script := "#!/bin/sh\necho \"$@\" >> " + logPath + `
if [ "$1" = "create" ]; then
  KUBE=$(echo "$@" | sed 's/.*--kubeconfig \([^ ]*\).*/\1/')
  printf 'apiVersion: v1\nkind: Config\nclusters:\n- cluster:\n    server: https://127.0.0.1:6443\n  name: fake-kind\ncontexts:\n- context:\n    cluster: fake-kind\n    user: fake-kind\n  name: fake-kind\ncurrent-context: fake-kind\nusers:\n- name: fake-kind\n  user: {}\n' > "$KUBE"
fi
exit 0
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "kind"), []byte(script), 0o755))
	// Prepend, not replace: the script itself uses sed, which lives on the
	// normal PATH.
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return rk
}

func (rk recordingKind) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(rk.logPath)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	var calls []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line != "" {
			calls = append(calls, line)
		}
	}
	return calls
}

func newEnv(t *testing.T, store *envstore.Store, driverMeta []byte) envstore.Entry {
	t.Helper()
	cfg, err := config.Parse([]byte("schema: 1\nenvironment:\n  base: kind\n"))
	require.NoError(t, err)
	entry, err := store.Create("dev", cfg, envstore.Meta{Status: envstore.StatusError, DriverMeta: driverMeta})
	require.NoError(t, err)
	return entry
}

// A start that failed before its snapshot was written recovers with plain
// `stop`, deleting the cluster ONLY when e2ectl itself created it: a
// pre-existing cluster sharing the environment's name (the reason the create
// failed in the first place) must survive.
func TestStopWithoutSnapshotDeletesOnlyOwnedCluster(t *testing.T) {
	for _, tc := range []struct {
		name           string
		driverMeta     string
		expectDelete   bool
		expectGetCalls bool
	}{
		{name: "cluster e2ectl created", driverMeta: `{"kindClusterCreated":true}`, expectDelete: true},
		{name: "pre-existing cluster", driverMeta: ``, expectGetCalls: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rk := newRecordingKind(t)
			store, err := envstore.At(t.TempDir())
			require.NoError(t, err)
			meta := []byte(nil)
			if tc.driverMeta != "" {
				meta = []byte(tc.driverMeta)
			}
			entry := newEnv(t, store, meta)

			require.NoError(t, (&Driver{}).Stop(nil, entry, store))
			calls := rk.calls(t)
			if tc.expectDelete {
				require.Len(t, calls, 1, "stop deletes the cluster it owns")
				assert.Equal(t, "delete cluster --name dev", calls[0])
			} else {
				for _, call := range calls {
					assert.NotContains(t, call, "delete", "a pre-existing cluster is never deleted")
				}
				assert.Contains(t, calls, "get clusters", "the pre-existing-cluster note is honest: stop checked")
			}
			_, err = store.Get("dev")
			require.Error(t, err, "the failed entry is removed either way")
		})
	}
}

// kind.Stop derives the cluster to delete from the snapshot; when the
// deletion itself fails, the entry stays for a retry instead of silently
// forgetting a live cluster.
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

// Start records cluster ownership in the driver meta right after creating the
// cluster — before anything that can still fail — so a later stop on a
// half-created environment can distinguish its own cluster from a
// pre-existing one.
func TestStartRecordsClusterOwnership(t *testing.T) {
	rk := newRecordingKind(t)
	store, err := envstore.At(t.TempDir())
	require.NoError(t, err)
	cfg, err := config.Parse([]byte("schema: 1\nenvironment:\n  base: kind\n"))
	require.NoError(t, err)
	entry, err := store.Create("dev", cfg, envstore.Meta{})
	require.NoError(t, err)

	require.NoError(t, (&Driver{}).Start(kindconfig.Config{}, cfg, entry, store))
	stored, err := store.Get("dev")
	require.NoError(t, err)
	var bookkeeping clusterBookkeeping
	require.NoError(t, json.Unmarshal(stored.Meta.DriverMeta, &bookkeeping))
	assert.True(t, bookkeeping.KindClusterCreated,
		"ownership is recorded on disk right after creation, before anything that can still fail")
	// The snapshot is the currency: a successful start wrote it too.
	_, _, err = provisioner.ReadSnapshotFile(entry.SnapshotPath())
	require.NoError(t, err)
	assert.NotEmpty(t, rk.calls(t))
}
