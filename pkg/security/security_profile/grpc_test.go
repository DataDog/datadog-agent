// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package securityprofile

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/proto/api"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/storage"
)

func TestGenerateTranscodingWithoutImageTags(t *testing.T) {
	m := &Manager{
		config: &config.Config{
			RuntimeSecurity: &config.RuntimeSecurityConfig{ActivityDumpEnabled: true},
		},
	}

	p := profile.New()
	p.Metadata.Name = "no-image-tags"
	p.Metadata.ContainerID = "0123456789abcdef"
	data, err := p.Encode(config.Protobuf)
	require.NoError(t, err)

	inputFile := filepath.Join(t.TempDir(), "no-image-tags.protobuf")
	require.NoError(t, os.WriteFile(inputFile, data.Bytes(), 0600))

	msg, err := m.GenerateTranscoding(&api.TranscodingRequestParams{ActivityDumpFile: inputFile})
	require.ErrorIs(t, err, storage.ErrUnresolvedWorkloadSelector)
	assert.NotEmpty(t, msg.GetError())
	assert.Empty(t, msg.GetStorage())
}
