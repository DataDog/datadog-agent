// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadCWSPolicies(t *testing.T) {
	dir := t.TempDir()
	write := func(name string) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(p, []byte("version: 1.0.0\n"), 0o600))
		return p
	}
	policies, err := readCWSPolicies([]string{write("a.policy")})
	require.NoError(t, err)
	assert.Contains(t, policies, "a.policy")

	_, err = readCWSPolicies([]string{write("a.yaml")})
	assert.Error(t, err, "system-probe ignores files not named *.policy")
	_, err = readCWSPolicies([]string{write("default.policy")})
	assert.Error(t, err, "it would hide the image's default policy")
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(sub, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "a.policy"), nil, 0o600))
	_, err = readCWSPolicies([]string{filepath.Join(dir, "a.policy"), filepath.Join(sub, "a.policy")})
	assert.Error(t, err, "two files would get the same name in the policies directory")
}

func TestCWSValuesMountEachPolicy(t *testing.T) {
	values := cwsValues(map[string][]byte{"b.policy": []byte("b"), "a.policy": []byte("a")})
	runtime := values["datadog"].(map[string]any)["securityAgent"].(map[string]any)["runtime"].(map[string]any)
	assert.Equal(t, true, runtime["enabled"])

	agents := values["agents"].(map[string]any)
	var mounts []string
	for _, m := range agents["volumeMounts"].([]any) {
		mount := m.(map[string]any)
		if mount["name"] == "cws-policies" {
			// One file each, so that the default policy of the image stays in the directory.
			assert.Equal(t, filepath.Base(mount["mountPath"].(string)), mount["subPath"])
			mounts = append(mounts, mount["mountPath"].(string))
		}
	}
	assert.Equal(t, []string{cwsPoliciesDir + "/a.policy", cwsPoliciesDir + "/b.policy"}, mounts)
	assert.NotEmpty(t, agents["podAnnotations"].(map[string]any)["staging-lite/cws-policies"])

	// Without policies, nothing is mounted in the policies directory and the pods keep their annotations.
	agents = cwsValues(nil)["agents"].(map[string]any)
	assert.NotContains(t, agents, "podAnnotations")
	assert.Len(t, agents["volumeMounts"], 1)
}

func TestPoliciesHashChangesWithContent(t *testing.T) {
	a := policiesHash(map[string][]byte{"a.policy": []byte("x")})
	assert.Equal(t, a, policiesHash(map[string][]byte{"a.policy": []byte("x")}))
	assert.NotEqual(t, a, policiesHash(map[string][]byte{"a.policy": []byte("y")}))
	assert.NotEqual(t, a, policiesHash(map[string][]byte{"b.policy": []byte("x")}))
}
