// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package connectcmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/envstore"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
)

// setTestHome points the OS home resolution at a private directory on every
// platform: os.UserHomeDir reads $HOME on unix but %USERPROFILE% on Windows.
func setTestHome(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

// newEnvWithSnapshot creates a store entry for base and writes the given
// snapshot resources and metadata, the way a successful start does.
func newEnvWithSnapshot(t *testing.T, base string, resources provisioner.RawResources, meta map[string]any) envstore.Entry {
	t.Helper()
	store, err := envstore.At(t.TempDir())
	require.NoError(t, err)
	cfg, err := config.Parse([]byte("schema: 1\nenvironment:\n  base: " + base + "\n"))
	require.NoError(t, err)
	entry, err := store.Create("dev", cfg, envstore.Meta{Status: envstore.StatusReady})
	require.NoError(t, err)
	if resources != nil || meta != nil {
		require.NoError(t, provisioner.WriteSnapshotFile(entry.SnapshotPath(), resources, meta))
	}
	return entry
}

func hostSnapshot(keyPath string) (provisioner.RawResources, map[string]any) {
	resources := provisioner.RawResources{
		"remoteHost": []byte(`{"address":"vm.example.com","port":2222,"username":"ubuntu"}`),
	}
	meta := map[string]any{}
	if keyPath != "" {
		meta["sshPrivateKeyPath"] = keyPath
	}
	return resources, meta
}

func TestRenameKubeContext(t *testing.T) {
	cfg, err := renameKubeContext(kubeconfigYAML(t), "dev")
	require.NoError(t, err)
	require.Len(t, cfg.Contexts, 1)
	assert.Contains(t, cfg.Contexts, "dev")
	assert.NotContains(t, cfg.Contexts, "kind-kind")
	assert.Equal(t, "dev", cfg.CurrentContext)
}

func TestRenameKubeContextRejectsMultiContext(t *testing.T) {
	base := api.NewConfig()
	base.Contexts["a"] = &api.Context{}
	base.Contexts["b"] = &api.Context{}
	data, err := clientcmd.Write(*base)
	require.NoError(t, err)
	_, err = renameKubeContext(string(data), "dev")
	require.ErrorContains(t, err, "single-context")
}

func TestConnectClusterMergesKubeconfig(t *testing.T) {
	home := t.TempDir()
	setTestHome(t, home)
	t.Setenv("KUBECONFIG", filepath.Join(home, "kubeconfig"))

	entry := newEnvWithSnapshot(t, "kind", provisioner.RawResources{
		"kubernetesCluster": []byte(`{"clusterName":"dev","kubeConfig":` + jsonEscaped(t, kubeconfigYAML(t)) + `}`),
	}, nil)
	require.NoError(t, connectCluster(entry, false))

	// The env dir holds the renamed-context kubeconfig.
	renamed, err := clientcmd.LoadFromFile(entry.KubeconfigPath())
	require.NoError(t, err)
	assert.Equal(t, "dev", renamed.CurrentContext)

	// The destination kubeconfig gained the context without losing existing
	// entries or changing the current context.
	existing := api.NewConfig()
	existing.Contexts["other"] = &api.Context{Cluster: "other-cluster"}
	existing.CurrentContext = "other"
	existing.Clusters["other-cluster"] = &api.Cluster{}
	require.NoError(t, os.WriteFile(filepath.Join(home, "kubeconfig"), mustClientcmdBytes(t, existing), 0o600))

	entry2 := newEnvWithSnapshot(t, "kind", provisioner.RawResources{
		"kubernetesCluster": []byte(`{"clusterName":"dev2","kubeConfig":` + jsonEscaped(t, kubeconfigYAML(t)) + `}`),
	}, nil)
	require.NoError(t, connectCluster(entry2, false))

	merged, err := clientcmd.LoadFromFile(filepath.Join(home, "kubeconfig"))
	require.NoError(t, err)
	assert.Contains(t, merged.Contexts, "dev")
	assert.Contains(t, merged.Contexts, "other", "unrelated entries are kept")
	assert.Equal(t, "other", merged.CurrentContext, "the current context is not changed")
}

// A same-named entry that differs from the environment's must be an error,
// not a silent overwrite; a same-named identical one (re-connect) is fine.
func TestConnectClusterRefusesCollidingEntries(t *testing.T) {
	home := t.TempDir()
	setTestHome(t, home)
	kubecfg := filepath.Join(home, "kubeconfig")
	t.Setenv("KUBECONFIG", kubecfg)

	existing := api.NewConfig()
	existing.Contexts["dev"] = &api.Context{Cluster: "prod-cluster", AuthInfo: "prod-user"}
	existing.Clusters["prod-cluster"] = &api.Cluster{Server: "https://prod:6443"}
	existing.AuthInfos["prod-user"] = &api.AuthInfo{}
	existing.CurrentContext = "dev"
	require.NoError(t, os.WriteFile(kubecfg, mustClientcmdBytes(t, existing), 0o600))

	entry := newEnvWithSnapshot(t, "kind", provisioner.RawResources{
		"kubernetesCluster": []byte(`{"clusterName":"dev","kubeConfig":` + jsonEscaped(t, kubeconfigYAML(t)) + `}`),
	}, nil)
	err := connectCluster(entry, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "differs from this environment's")

	// The kubeconfig is untouched — the collision aborted before any write.
	after, loadErr := clientcmd.LoadFromFile(kubecfg)
	require.NoError(t, loadErr)
	assert.Equal(t, "https://prod:6443", after.Clusters["prod-cluster"].Server)
	assert.NotContains(t, after.Contexts, "kind-kind")
}

func TestReadHost(t *testing.T) {
	resources, meta := hostSnapshot("/home/user/.ssh/e2e")
	entry := newEnvWithSnapshot(t, "ec2-host", resources, meta)

	host, keyPath, err := readHost(entry)
	require.NoError(t, err)
	assert.Equal(t, hostResource{Address: "vm.example.com", Port: 2222, Username: "ubuntu"}, host)
	assert.Equal(t, "/home/user/.ssh/e2e", keyPath)

	// No recorded key path: empty, not an error.
	resources, meta = hostSnapshot("")
	entry = newEnvWithSnapshot(t, "ec2-host", resources, meta)
	_, keyPath, err = readHost(entry)
	require.NoError(t, err)
	assert.Empty(t, keyPath)
}

func TestUpsertSSHBlock(t *testing.T) {
	host := hostResource{Address: "vm.example.com", Port: 22, Username: "ubuntu"}

	// Appends when absent, keeping existing content.
	content, err := upsertSSHBlock("Host other\n    HostName elsewhere\n", "dev", sshHostBlock("dev", host, "/keys/e2e"))
	require.NoError(t, err)
	assert.Contains(t, content, "Host other")
	assert.Contains(t, content, "# e2ectl:dev begin")
	assert.Contains(t, content, "HostName vm.example.com")

	// Replaces only its own block, in place.
	replaced, err := upsertSSHBlock(content, "dev", sshHostBlock("dev", hostResource{Address: "new.example.com", Port: 22, Username: "ubuntu"}, "/keys/e2e"))
	require.NoError(t, err)
	assert.Contains(t, replaced, "Host other")
	assert.Contains(t, replaced, "HostName new.example.com")
	assert.NotContains(t, replaced, "vm.example.com")
	assert.Equal(t, 1, strings.Count(replaced, "# e2ectl:dev begin"))

	// A begin marker without its end is reported, not guessed around.
	broken := "# e2ectl:dev begin\nHost dev\n"
	_, err = upsertSSHBlock(broken, "dev", sshHostBlock("dev", host, "/keys/e2e"))
	require.ErrorContains(t, err, "no end marker")
}

func TestEnsureSSHInclude(t *testing.T) {
	home := t.TempDir()
	setTestHome(t, home)

	updated, added := ensureSSHInclude("")
	assert.True(t, added)
	assert.Contains(t, updated, sshIncludeLine)

	updated, added = ensureSSHInclude("Host x\n")
	assert.True(t, added)
	assert.Contains(t, updated, sshIncludeLine+"\n\nHost x", "the include is inserted in global scope, before the first Host section")
	assert.True(t, strings.HasPrefix(updated, sshIncludeLine), "the include is inserted in global scope, before the first Host section")

	_, added = ensureSSHInclude("Include ~/.ssh/config.d/*\n")
	assert.False(t, added, "an existing include of the managed directory is not duplicated")

	// A narrower include does NOT cover the managed file.
	updated, added = ensureSSHInclude("Include ~/.ssh/config.d/work/*\n")
	assert.True(t, added, "an include of a subdirectory does not cover the managed file")
	assert.Contains(t, updated, sshIncludeLine)

	// An absolute-path include of the same directory counts.
	_, added = ensureSSHInclude(fmt.Sprintf("Include %s\n", filepath.Join(home, ".ssh", "config.d")))
	assert.False(t, added, "an absolute include of the managed directory counts")

	// An Include inside a Host section does not cover other hosts, so it does
	// not count — and the new one is inserted before the section.
	updated, added = ensureSSHInclude("Host github.com\n    Include ~/.ssh/config.d/*\n")
	assert.True(t, added, "an include inside a Host section is not global scope")
	assert.True(t, strings.HasPrefix(updated, sshIncludeLine), "the new include lands before the section")

	// The same, with a Match section and a comment header first.
	updated, added = ensureSSHInclude("# my config\nMatch host *.internal\n    Include ~/.ssh/config.d/*\n")
	assert.True(t, added)
	assert.Equal(t, "# my config\n"+sshIncludeLine+"\n\nMatch host *.internal\n    Include ~/.ssh/config.d/*\n", updated)
}

func TestWriteSSHConfig(t *testing.T) {
	home := t.TempDir()
	setTestHome(t, home)

	host := hostResource{Address: "vm.example.com", Port: 22, Username: "ubuntu"}
	require.NoError(t, writeSSHConfig("dev", host, "/keys/e2e", false))

	managed := filepath.Join(home, ".ssh", "config.d", sshManagedFile)
	data, err := os.ReadFile(managed)
	require.NoError(t, err)
	content := string(data)
	assert.Contains(t, content, "Host dev")
	assert.Contains(t, content, "IdentityFile /keys/e2e")

	mainConfig, err := os.ReadFile(filepath.Join(home, ".ssh", "config"))
	require.NoError(t, err)
	assert.Contains(t, string(mainConfig), sshIncludeLine, "the main config includes the managed directory")

	// Re-running connect replaces the entry in place instead of duplicating it.
	require.NoError(t, writeSSHConfig("dev", hostResource{Address: "new.example.com", Port: 22, Username: "ubuntu"}, "/keys/e2e", false))
	data, err = os.ReadFile(managed)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(data), "# e2ectl:dev begin"))
}

func jsonEscaped(t *testing.T, s string) string {
	t.Helper()
	data, err := json.Marshal(s)
	require.NoError(t, err)
	return string(data)
}

func mustClientcmdBytes(t *testing.T, cfg *api.Config) []byte {
	t.Helper()
	data, err := clientcmd.Write(*cfg)
	require.NoError(t, err)
	return data
}

func kubeconfigYAML(t *testing.T) string {
	t.Helper()
	cfg := api.NewConfig()
	cfg.Clusters["kind-kind"] = &api.Cluster{Server: "https://127.0.0.1:6443"}
	cfg.AuthInfos["kind-kind"] = &api.AuthInfo{}
	cfg.Contexts["kind-kind"] = &api.Context{Cluster: "kind-kind", AuthInfo: "kind-kind"}
	cfg.CurrentContext = "kind-kind"
	return string(mustClientcmdBytes(t, cfg))
}
