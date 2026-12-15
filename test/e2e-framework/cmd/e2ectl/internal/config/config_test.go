// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseMinimal(t *testing.T) {
	f, err := Parse([]byte("schema: 1\nenvironment:\n  base: kind\n"))
	require.NoError(t, err)
	assert.Equal(t, 1, f.Schema)
	assert.Equal(t, "kind", f.Environment.Base)
	assert.Empty(t, f.Environment.Section, "a base without a section is valid; the driver decides if it is optional")
}

func TestParseFull(t *testing.T) {
	f, err := Parse([]byte(`schema: 1
environment:
  base: ec2-host
  ec2-host:
    os: ubuntu-24.04
    arch: arm64
`))
	require.NoError(t, err)
	assert.Equal(t, "ec2-host", f.Environment.Base)
	assert.Equal(t, "os: ubuntu-24.04\narch: arm64\n", string(f.Environment.Section))
}

func TestParseErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		data    string
		wantErr []string
	}{
		{name: "missing schema", data: "environment:\n  base: kind\n", wantErr: []string{"schema: must be 1"}},
		{name: "wrong schema", data: "schema: 2\nenvironment:\n  base: kind\n", wantErr: []string{"schema: must be 1"}},
		{name: "missing base", data: "schema: 1\nenvironment:\n  fakeintake: true\n", wantErr: []string{"environment.base: missing"}},
		{name: "agent deferred", data: "schema: 1\nagent:\n  version: 7.69.0\nenvironment:\n  base: kind\n", wantErr: []string{"agent: not supported", "#55936"}},
		{name: "workloads deferred", data: "schema: 1\nworkloads: []\nenvironment:\n  base: kind\n", wantErr: []string{"workloads: not supported"}},
		{name: "fakeintake deferred", data: "schema: 1\nenvironment:\n  base: kind\n  fakeintake: true\n", wantErr: []string{"environment.fakeintake: not supported", "#55936"}},
		{name: "unknown top-level", data: "schema: 1\nnonsense: true\nenvironment:\n  base: kind\n", wantErr: []string{"nonsense: unknown top-level field"}},
		{name: "section for other base", data: "schema: 1\nenvironment:\n  base: kind\n  ec2-host:\n    os: ubuntu-22.04\n", wantErr: []string{"environment.ec2-host: not supported for base \"kind\""}},
		{name: "two sections", data: "schema: 1\nenvironment:\n  base: kind\n  kind: {}\n  ec2-host: {}\n", wantErr: []string{"a second driver section"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.data))
			require.Error(t, err)
			for _, want := range tc.wantErr {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

func TestParseAccumulatesErrors(t *testing.T) {
	_, err := Parse([]byte("schema: 2\nagent: {}\nnonsense: 1\nenvironment:\n  fakeintake: true\n"))
	require.Error(t, err)
	for _, want := range []string{"schema: must be 1", "agent:", "nonsense:", "environment.base: missing"} {
		assert.Contains(t, err.Error(), want, "every error is reported in one pass")
	}
}

func TestParseInvalidYAML(t *testing.T) {
	_, err := Parse([]byte("environment: ["))
	require.Error(t, err)
}

// yaml later-wins would silently ignore the first block; the operator sees
// the file say one thing while the effective config says another.
func TestParseRejectsDuplicateKeys(t *testing.T) {
	_, err := Parse([]byte("schema: 1\nenvironment:\n  base: kind\nschema: 2\n"))
	require.ErrorContains(t, err, "duplicate top-level field")

	_, err = Parse([]byte("schema: 1\nenvironment:\n  base: kind\n  fakeintake: true\n  fakeintake: false\n"))
	require.ErrorContains(t, err, "environment.fakeintake: duplicate field")
}

func TestLoadForTeardown(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`schema: 1
environment:
  base: ec2-host
  fakeintake: false
  ec2-host:
    os: ubuntu-22.04
    arch: arm64
`), 0o600))

	// A stored config whose envelope no longer validates must still be
	// destroyable: teardown only needs the base and the section.
	future := filepath.Join(dir, "future.yaml")
	require.NoError(t, os.WriteFile(future, []byte(`schema: 2
agent:
  version: 7.99.0
unknownfuture: true
environment:
  base: ec2-host
  ec2-host:
    os: ubuntu-22.04
`), 0o600))

	for _, p := range []string{path, future} {
		f, err := LoadForTeardown(p)
		require.NoError(t, err, p)
		assert.Equal(t, "ec2-host", f.Environment.Base, p)
		assert.Contains(t, string(f.Environment.Section), "os: ubuntu-22.04", p)
		assert.Empty(t, f.Source(), "nothing re-stores a teardown config")
	}

	// No environment mapping at all is an honest error.
	empty := filepath.Join(dir, "empty.yaml")
	require.NoError(t, os.WriteFile(empty, []byte("schema: 1\n"), 0o600))
	_, err := LoadForTeardown(empty)
	require.ErrorContains(t, err, "no environment section")
}

func TestSourceRoundTrip(t *testing.T) {
	data := []byte("schema: 1\nenvironment:\n  base: kind\n")
	f, err := Parse(data)
	require.NoError(t, err)
	assert.Equal(t, data, f.Source())
}
