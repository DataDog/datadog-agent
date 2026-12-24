// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package provisioners

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components"
)

func TestStaticStackProvisionerFromJSON(t *testing.T) {
	type environment struct {
		Present *components.JSONImporter
		Missing *components.JSONImporter
	}
	data := []byte(`{"present":{"value":"private"},"_profile":"test"}`)
	p := NewStaticStackProvisionerFromJSON[environment]("", data)
	// The descriptor is independent of the caller's buffer.
	clear(data)
	env := environment{Present: &components.JSONImporter{}, Missing: &components.JSONImporter{}}
	resources, err := p.ProvisionEnv(context.Background(), "test", io.Discard, &env)
	require.NoError(t, err)
	assert.Equal(t, "static-stack", p.ID())
	require.NotNil(t, env.Present)
	assert.Equal(t, "present", env.Present.Key())
	assert.Nil(t, env.Missing)
	require.Len(t, resources, 1)
	assert.JSONEq(t, `{"value":"private"}`, string(resources["present"]))
}

func TestStaticStackProvisionerFromJSONRejectsInvalidData(t *testing.T) {
	for _, data := range [][]byte{nil, {}, []byte(`{"broken":`), []byte(`[]`)} {
		p := NewStaticStackProvisionerFromJSON[struct{}]("memory", data)
		_, err := p.ProvisionEnv(context.Background(), "test", io.Discard, &struct{}{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "in-memory descriptor")
	}
}
