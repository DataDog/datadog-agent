// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build docker

package flare

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTrimCommand(t *testing.T) {
	for in, out := range map[string]string{
		"/pause":                 "/pause",
		"nginx -g 'daemon off;'": "nginx …",
		"/entrypoint.sh datadog-cluster-agent start": "/entrypoint.sh …",
		"/coredns -conf /etc/coredns/Corefile":       "/coredns …",
		"/my/very/long/command":                      "/my/very/long/command",
		"/my/very/very/very/very/very/long/command":  "/my/very/very/very/very/very/…",
	} {
		t.Run(in, func(t *testing.T) {
			assert.Equal(t, out, trimCommand(in))
		})
	}
}

func TestResolveImageIDs(t *testing.T) {
	const id = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	inspect := []byte("{\n\t\"Image\": \"" + id + "\",\n\t\"Config\": {\n\t\t\"Image\": \"datadog/agent:7\"\n\t}\n}")

	resolved := resolveImageIDs(inspect, func(ref string) (string, error) {
		assert.Equal(t, id, ref)
		return "datadog/agent:7.60.0", nil
	})
	var co struct {
		Image  string
		Config struct{ Image string }
	}
	require.NoError(t, json.Unmarshal(resolved, &co), "%s", resolved)
	assert.Equal(t, "datadog/agent:7.60.0", co.Image)
	assert.Equal(t, "datadog/agent:7", co.Config.Image)

	unresolved := resolveImageIDs(inspect, func(string) (string, error) {
		return "", errors.New("no such image")
	})
	assert.Equal(t, string(inspect), string(unresolved))
}
