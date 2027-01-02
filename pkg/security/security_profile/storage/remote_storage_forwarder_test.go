// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package storage

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
)

type recordingDumpHandler struct {
	calls     int
	imageName string
	imageTag  string
}

func (h *recordingDumpHandler) HandleActivityDump(imageName string, imageTag string, _ []byte, _ []byte) error {
	h.calls++
	h.imageName = imageName
	h.imageTag = imageTag
	return nil
}

func TestRemoteStorageForwarderPersistImageTag(t *testing.T) {
	request := config.StorageRequest{
		Type:   config.RemoteStorage,
		Format: config.Protobuf,
	}

	t.Run("with-image-tags", func(t *testing.T) {
		handler := &recordingDumpHandler{}
		storage, err := NewActivityDumpRemoteStorageForwarder(handler)
		require.NoError(t, err)

		p := newProfileWithSelector("with-image-tags", "image", "tag").profile
		b, err := p.Encode(request.Format)
		require.NoError(t, err)
		dump := profile.ImageTagDump{ImageTag: "tag", Data: b}
		require.NoError(t, storage.PersistImageTag(request, p, dump))

		assert.Equal(t, 1, handler.calls)
		assert.Equal(t, "image", handler.imageName)
		assert.Equal(t, "tag", handler.imageTag)
	})

	t.Run("without-image-tags", func(t *testing.T) {
		handler := &recordingDumpHandler{}
		storage, err := NewActivityDumpRemoteStorageForwarder(handler)
		require.NoError(t, err)

		p := profile.New()
		p.Metadata.Name = "no-image-tags"
		p.Metadata.ContainerID = "0123456789abcdef"
		require.Nil(t, p.GetWorkloadSelector())

		b, err := p.Encode(request.Format)
		require.NoError(t, err)
		dump := profile.ImageTagDump{ImageTag: "tag", Data: b}
		require.NotPanics(t, func() { err = storage.PersistImageTag(request, p, dump) })
		require.ErrorIs(t, err, ErrUnresolvedWorkloadSelector)

		assert.Zero(t, handler.calls)
	})

	t.Run("without-handler", func(t *testing.T) {
		storage, err := NewActivityDumpRemoteStorageForwarder(nil)
		require.NoError(t, err)

		p := newProfileWithSelector("without-handler", "image", "tag").profile
		b, err := p.Encode(request.Format)
		require.NoError(t, err)
		dump := profile.ImageTagDump{ImageTag: "tag", Data: b}
		require.ErrorIs(t, storage.PersistImageTag(request, p, dump), ErrNoActivityDumpHandler)
	})
}
