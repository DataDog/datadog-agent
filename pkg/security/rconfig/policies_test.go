// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package rconfig

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/config/remote/client"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
)

func TestLoadPoliciesSkipsUnparsablePolicy(t *testing.T) {
	c, err := client.NewClient(nil, client.WithoutTufVerification())
	require.NoError(t, err)

	validPolicy := []byte(`
version: 1.2.3
rules:
  - id: foo
    expression: open.file.path == "/etc/foo"
`)

	r := &RCPolicyProvider{
		client: c,
		lastDefaults: map[string]state.RawConfig{
			"datadog/2/CWS_DD/bad/config":  {Config: []byte("rules: {id: foo"), Metadata: state.Metadata{ID: "bad"}},
			"datadog/2/CWS_DD/good/config": {Config: validPolicy, Metadata: state.Metadata{ID: "good"}},
		},
	}

	policies, errs := r.LoadPolicies(nil, nil)

	assert.Error(t, errs.ErrorOrNil())
	require.Len(t, policies, 1)
	require.NotNil(t, policies[0])
	assert.Equal(t, "good", policies[0].Info.Name)
}
