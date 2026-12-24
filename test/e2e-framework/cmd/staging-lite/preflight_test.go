// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"flag"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAgentHoldsKey(t *testing.T) {
	listed := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOne work\nssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABAQTwo e2e-agent-sandbox\n"
	assert.True(t, agentHoldsKey(listed, "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABAQTwo another-comment\n"))
	// Another key of the same type, the agent's comment, or no key at all don't match.
	assert.False(t, agentHoldsKey(listed, "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABAQThree e2e-agent-sandbox"))
	assert.False(t, agentHoldsKey(listed, "ssh-ed25519"))
	assert.False(t, agentHoldsKey("", "ssh-rsa AAAAB3NzaC1yc2EAAAADAQABAAABAQTwo"))
}

// A failed dddev setup must leave the environment as it was: a marked environment needs the dddev key in
// every command, so a stale mark kept failing even `up` without --dddev.
func TestSetupDDDevFailureLeavesNoMark(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no dd-auth
	c := commonFlags{name: "test", stateDir: t.TempDir()}
	require.Error(t, setupDDDev(c))
	_, err := os.Stat(c.dddevMarker())
	assert.True(t, os.IsNotExist(err), "the environment must not be marked as forwarding to dddev")
}

func TestCheckName(t *testing.T) {
	for _, ok := range []string{"staging-lite", "my-sbx", "a", "sbx2"} {
		assert.NoError(t, checkName(ok), ok)
	}
	// Pulumi would turn these into the stack of another environment, e.g. my_sbx and My-Sbx into my-sbx.
	for _, bad := range []string{"my_sbx", "My-Sbx", "-sbx", "sbx-", "", "a.b"} {
		assert.Error(t, checkName(bad), bad)
	}
}

func TestEveryCommandHasAHelp(t *testing.T) {
	for _, c := range commands() {
		assert.NotEmpty(t, c.summary, c.name)
		// -h only prints the usage, before the command does anything.
		assert.ErrorIs(t, c.run([]string{"-h"}), flag.ErrHelp, c.name)
	}
}

func TestLegacyNameOfAnExistingEnvironment(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("STAGING_LITE_STATE_DIR", dir)
	parse := func(name string) error {
		var c commonFlags
		fs := newFlagSet("down")
		c.register(fs)
		return fs.Parse([]string{"--name", name})
	}
	require.Error(t, parse("my_sbx"))
	require.NoError(t, os.WriteFile(dir+"/my_sbx.json", []byte("{}"), 0o600))
	require.NoError(t, parse("my_sbx"))
}

func TestCheckLocalDockerAvailable(t *testing.T) {
	dir := t.TempDir()
	name := "docker"
	if os.PathSeparator == '\\' {
		name += ".exe"
	}
	require.NoError(t, os.WriteFile(dir+"/"+name, []byte("test fixture"), 0o700))
	t.Setenv("PATH", dir)
	assert.NoError(t, checkLocalDocker())
}
