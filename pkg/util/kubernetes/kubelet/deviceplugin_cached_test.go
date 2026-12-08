// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build test && kubelet

package kubelet

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	devicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

type closeRaceMockDevicePluginClient struct {
	closed  bool
	devices []*devicepluginv1beta1.Device
}

func (m *closeRaceMockDevicePluginClient) Close() {
	m.closed = true
}

func (m *closeRaceMockDevicePluginClient) Refresh(_ context.Context) error {
	if m.closed {
		return errors.New("client closed")
	}
	return nil
}

func (m *closeRaceMockDevicePluginClient) ListDevices(_ context.Context) ([]*devicepluginv1beta1.Device, error) {
	if m.closed {
		return nil, errors.New("client closed")
	}
	return m.devices, nil
}

func TestCachedDevicePluginClient_CloseConcurrent(t *testing.T) {
	mockClient := &closeRaceMockDevicePluginClient{
		devices: []*devicepluginv1beta1.Device{{ID: "device1", Health: devicepluginv1beta1.Healthy}},
	}

	cachedClient, err := NewCachedDevicePluginClient(mockClient, 0)
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for range 100 {
			_ = cachedClient.Refresh(t.Context())
		}
	}()
	go func() {
		defer wg.Done()
		for range 100 {
			_, _ = cachedClient.ListDevices(t.Context())
		}
	}()
	go func() {
		defer wg.Done()
		for range 100 {
			cachedClient.Close()
		}
	}()
	wg.Wait()
}
