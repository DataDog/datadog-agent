// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package provisioners

import (
	"context"
	"io"
	"os"
	"path/filepath"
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

func TestStaticStackProvisionerSources(t *testing.T) {
	type environment struct {
		Renamed *components.JSONImporter `import:"present"`
		Missing *components.JSONImporter
	}
	descriptor := []byte(`{"present":{"value":"first"},"_profile":"test"}`)
	descriptorPath := filepath.Join(t.TempDir(), "descriptor.json")
	require.NoError(t, os.WriteFile(descriptorPath, descriptor, 0o600))
	file := NewStaticStackProvisioner[environment]("file", descriptorPath)
	memory := NewStaticStackProvisionerFromJSON[environment]("memory", descriptor)
	require.NoError(t, os.WriteFile(descriptorPath, []byte(`{"present":{"value":"updated"}}`), 0o600))
	for _, tc := range []struct {
		name        string
		provisioner TypedProvisioner[environment]
		want        string
	}{
		{"file", file, "updated"},
		{"memory", memory, "first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := environment{Missing: &components.JSONImporter{}}
			resources, err := tc.provisioner.ProvisionEnv(context.Background(), "test", io.Discard, &env)
			require.NoError(t, err)
			require.Len(t, resources, 1)
			assert.JSONEq(t, `{"value":"`+tc.want+`"}`, string(resources["present"]))
			require.NotNil(t, env.Renamed)
			assert.Equal(t, "present", env.Renamed.Key())
			assert.Nil(t, env.Missing)
			assert.Equal(t, tc.name, tc.provisioner.ID())
			require.NoError(t, tc.provisioner.Destroy(context.Background(), "test", io.Discard))
		})
	}
	// The in-memory provisioner remains usable after the source file is removed.
	require.NoError(t, os.Remove(descriptorPath))
	_, err := memory.ProvisionEnv(context.Background(), "test", io.Discard, &environment{})
	require.NoError(t, err)
	_, err = file.ProvisionEnv(context.Background(), "test", io.Discard, &environment{})
	require.Error(t, err)
	assert.ErrorIs(t, err, os.ErrNotExist)
}
