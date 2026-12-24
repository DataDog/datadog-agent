// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDenseNodeOOMWorkerNode(t *testing.T) {
	p, err := lookupProfile(profileDenseNodeOOM)
	require.NoError(t, err)
	worker := p.kindWorkerNode()
	require.NotNil(t, worker)
	// The workloads select the worker by this label.
	require.Len(t, worker.Labels, 1)
	assert.Equal(t, "staging-lite/profile=dense-node-oom", worker.Labels[0].Key+"="+worker.Labels[0].Value)
	// No memory reservation: the kernel must weigh the requests against the node's whole memory, as the
	// kubelet does when it sets oom_score_adj.
	assert.Empty(t, worker.KubeletExtraArgs)
}

func TestNoProfile(t *testing.T) {
	for _, name := range []string{"", profileNone} {
		p, err := lookupProfile(name)
		require.NoError(t, err)
		assert.Nil(t, p)
		assert.Nil(t, p.kindWorkerNode())
		dda, err := p.datadogAgent()
		require.NoError(t, err)
		assert.Nil(t, dda)
	}
	_, err := lookupProfile("gizmo")
	assert.Error(t, err)
}

func TestDenseNodeOOMDatadogAgent(t *testing.T) {
	p, err := lookupProfile(profileDenseNodeOOM)
	require.NoError(t, err)
	dda, err := p.datadogAgent()
	require.NoError(t, err)
	spec := dda["spec"].(map[string]any)
	features := spec["features"].(map[string]any)
	for _, f := range []string{"npm", "cws", "cspm", "oomKill", "tcpQueueLength", "ebpfCheck", "dataPlane"} {
		assert.Equal(t, true, features[f].(map[string]any)["enabled"], f)
	}
	// The OOM killer prefers the process furthest above its memory request: the system-probe container
	// requests a few dozen MiB under a limit of GiBs, as on the nodes the profile is modeled on.
	sp := spec["override"].(map[string]any)["nodeAgent"].(map[string]any)["containers"].(map[string]any)["system-probe"].(map[string]any)["resources"].(map[string]any)
	assert.Equal(t, "58Mi", sp["requests"].(map[string]any)["memory"])
	assert.Equal(t, "2000Mi", sp["limits"].(map[string]any)["memory"])
}

func TestApplyProfile(t *testing.T) {
	t.Setenv("PULUMI_CONFIG_PASSPHRASE", stateTestPassphrase)
	dir := t.TempDir()
	t.Setenv("STAGING_LITE_STATE_DIR", dir)
	d := deployFlags{commonFlags: commonFlags{name: "sbx", stateDir: dir}, installer: installerHelm}
	// Without a profile, nothing changes.
	require.NoError(t, d.applyProfile(false))
	assert.Equal(t, installerHelm, d.installer)
	assert.Nil(t, d.profileDatadogAgent)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "sbx.json"), []byte(`{"_profile": "dense-node-oom"}`), 0o600))
	name, err := savedProfile(d.commonFlags)
	require.NoError(t, err)
	assert.Equal(t, "dense-node-oom", name)
	// The default installer becomes the Operator.
	require.NoError(t, d.applyProfile(false))
	assert.Equal(t, installerOperator, d.installer)
	assert.NotNil(t, d.profileDatadogAgent)
	// An explicit Helm is refused.
	d.installer = installerHelm
	assert.Error(t, d.applyProfile(true))
}

func TestApplyProfileRejectsWrongStatePassphrase(t *testing.T) {
	t.Setenv("PULUMI_CONFIG_PASSPHRASE", stateTestPassphrase)
	c := commonFlags{name: "test", stateDir: t.TempDir()}
	require.NoError(t, c.writeState([]byte(`{"_profile":"dense-node-oom"}`)))
	t.Setenv("PULUMI_CONFIG_PASSPHRASE", "wrong-test-passphrase")
	d := deployFlags{commonFlags: c, installer: installerHelm}
	require.Error(t, d.applyProfile(false))
	assert.Equal(t, installerHelm, d.installer, "failed decryption must not change the selected installer")
	_, err := savedProfile(c)
	assert.Error(t, err)
}

func TestWorkloadRejectsWrongStatePassphrase(t *testing.T) {
	t.Setenv("PULUMI_CONFIG_PASSPHRASE", stateTestPassphrase)
	c := commonFlags{name: "test", stateDir: t.TempDir()}
	require.NoError(t, c.writeState([]byte(`{"_profile":"dense-node-oom"}`)))
	t.Setenv("PULUMI_CONFIG_PASSPHRASE", "wrong-test-passphrase")
	_, err := workloadUp(context.Background(), nil, c, workload{Name: "test", Profile: profileDenseNodeOOM})
	require.ErrorContains(t, err, "cannot decrypt")
}
