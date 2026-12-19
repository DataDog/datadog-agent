// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package driver

import (
	"testing"

	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/envstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegistry(t *testing.T) {
	assert.Equal(t, []string{"ec2-host", "kind"}, IDs())
	for _, id := range IDs() {
		d, err := Get(id)
		require.NoError(t, err)
		assert.Equal(t, id, d.ID())
		assert.NotEmpty(t, d.Description())
	}
	_, err := Get("nope")
	require.ErrorContains(t, err, "not supported")
	assert.Contains(t, err.Error(), "kind", "the error lists the registered bases")
}

// fakeDriver implements Implementation[struct{}] for the Prepare contract.
type fakeDriver struct{}

func (fakeDriver) ID() string          { return "fake" }
func (fakeDriver) Description() string { return "fake base" }
func (fakeDriver) Decode(section []byte, path string) (struct{}, error) {
	var zero struct{}
	if string(section) == "bad: yes\n" {
		return zero, assert.AnError
	}
	return zero, nil
}
func (fakeDriver) Start(struct{}, *config.File, envstore.Entry, *envstore.Store) error { return nil }
func (fakeDriver) Stop(*config.File, envstore.Entry, *envstore.Store) error            { return nil }

func TestPrepareRejectsWrongBaseAndBadSection(t *testing.T) {
	d := Define(fakeDriver{})

	f, err := config.Parse([]byte("schema: 1\nenvironment:\n  base: other\n"))
	require.NoError(t, err)
	_, err = d.Prepare(f)
	require.ErrorContains(t, err, `cannot prepare base "other"`)

	f, err = config.Parse([]byte("schema: 1\nenvironment:\n  base: fake\n  fake:\n    bad: yes\n"))
	require.NoError(t, err)
	_, err = d.Prepare(f)
	require.Error(t, err, "a section the driver's decode rejects fails prepare")

	f, err = config.Parse([]byte("schema: 1\nenvironment:\n  base: fake\n"))
	require.NoError(t, err)
	prepared, err := d.Prepare(f)
	require.NoError(t, err)
	require.NotNil(t, prepared.Start)
	assert.Equal(t, "fake", prepared.Config.Environment.Base)
}
