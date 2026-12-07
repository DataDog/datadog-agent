// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

type moduleStatusBody struct {
	io.Reader
	closed bool
}

func (b *moduleStatusBody) Close() error {
	b.closed = true
	return nil
}

func TestModuleIsLoaded(t *testing.T) {
	for _, tc := range []struct {
		name       string
		body       string
		statusCode int
		want       bool
		wantErr    bool
	}{
		{name: "loaded", body: `{"loaded_modules":["ping","dynamic_instrumentation"]}`, want: true},
		{name: "not loaded", body: `{"loaded_modules":["ping"]}`},
		{name: "no modules", body: `{"loaded_modules":[]}`},
		{name: "failed module stats are not loaded status", body: `{"loaded_modules":["ping"],"dynamic_instrumentation":{"Error":"initialization failed"}}`},
		{name: "old system-probe", body: `{"dynamic_instrumentation":{}}`, wantErr: true},
		{name: "null registry", body: `{"loaded_modules":null}`, wantErr: true},
		{name: "invalid registry", body: `{"loaded_modules":true}`, wantErr: true},
		{name: "invalid JSON", body: `{`, wantErr: true},
		{name: "HTTP error", statusCode: http.StatusServiceUnavailable, body: `{"loaded_modules":["dynamic_instrumentation"]}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &moduleStatusBody{Reader: strings.NewReader(tc.body)}
			requests := 0
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				require.Equal(t, http.MethodGet, req.Method)
				require.Equal(t, "/debug/stats", req.URL.Path)
				status := tc.statusCode
				if status == 0 {
					status = http.StatusOK
				}
				return &http.Response{StatusCode: status, Body: body}, nil
			})}
			loaded, err := ModuleIsLoaded(context.Background(), client, types.DynamicInstrumentationModule)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, loaded)
			require.Equal(t, 1, requests, "must not wait for startup or retry unavailable status")
			require.True(t, body.closed)
		})
	}
}

func TestModuleIsLoadedHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return nil, req.Context().Err()
	})}
	loaded, err := ModuleIsLoaded(ctx, client, types.DynamicInstrumentationModule)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, loaded)
}

func TestModuleIsLoadedReadFailure(t *testing.T) {
	readErr := errors.New("failed reading stats")
	body := &moduleStatusBody{Reader: iotest.ErrReader(readErr)}
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
	})}
	loaded, err := ModuleIsLoaded(context.Background(), client, types.DynamicInstrumentationModule)
	require.ErrorIs(t, err, readErr)
	require.False(t, loaded)
	require.True(t, body.closed)
}
