// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build docker && trivy && containerd

package docker

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	cutil "github.com/DataDog/datadog-agent/pkg/util/containerd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContainerdSocketCandidates(t *testing.T) {
	assert.Equal(t, []string{
		"/host/run/containerd/containerd.sock",
		"/host/var/run/containerd/containerd.sock",
		"/run/containerd/containerd.sock",
	}, containerdSocketCandidates("/run/containerd/containerd.sock", "/host"))
	assert.Equal(t, []string{
		"/host/root/var/lib/docker/containerd.sock",
		"/var/lib/docker/containerd.sock",
	}, containerdSocketCandidates("/var/lib/docker/containerd.sock", "/host/root"))
	assert.Equal(t, []string{"/run/containerd/containerd.sock"}, containerdSocketCandidates("/run/containerd/containerd.sock", ""))
}

func TestFindSocket(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "containerd.sock")
	l, err := net.Listen("unix", socket)
	require.NoError(t, err)
	defer l.Close()
	file := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o644))

	got, err := findSocket([]string{filepath.Join(dir, "missing"), file, socket})
	require.NoError(t, err)
	assert.Equal(t, socket, got)

	_, err = findSocket([]string{filepath.Join(dir, "missing"), file})
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.ErrorContains(t, err, file+" is not a socket")
}

// fakeContainerd stands for a containerd client that the test never calls.
type fakeContainerd struct {
	cutil.ContainerdItf
}

func TestContainerdStoreGet(t *testing.T) {
	errDial := errors.New("dial failed")
	var calls int
	result := errDial
	s := containerdStore{lookup: func(context.Context) (cutil.ContainerdItf, string, error) {
		calls++
		if result != nil {
			return nil, "", result
		}
		return fakeContainerd{}, "moby", nil
	}}

	_, _, err := s.get(t.Context())
	assert.ErrorIs(t, err, errDial)
	_, _, err = s.get(t.Context())
	assert.ErrorIs(t, err, errDial)
	assert.Equal(t, 1, calls, "a failed lookup stands for storeRetryDelay")

	s.retryAt = time.Time{}
	result = nil
	cl, ns, err := s.get(t.Context())
	require.NoError(t, err)
	assert.NotNil(t, cl)
	assert.Equal(t, "moby", ns)
	_, _, err = s.get(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, calls, "a client stands")

	calls = 0
	none := containerdStore{lookup: func(context.Context) (cutil.ContainerdItf, string, error) {
		calls++
		return nil, "", errNoContainerdStore
	}}
	_, _, err = none.get(t.Context())
	assert.ErrorIs(t, err, errNoContainerdStore)
	_, _, err = none.get(t.Context())
	assert.ErrorIs(t, err, errNoContainerdStore)
	assert.Equal(t, 1, calls, "a daemon with a graph driver stands")
}
