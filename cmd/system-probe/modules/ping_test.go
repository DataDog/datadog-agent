// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package modules

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pingcheck "github.com/DataDog/datadog-agent/pkg/networkdevice/pinger"
	"github.com/DataDog/datadog-agent/pkg/system-probe/api/module"
)

// servePing sends one ping request through the module's handler, with ping replaced by fake.
func servePing(ctx context.Context, t *testing.T, fake func(context.Context, *pingcheck.Config, string) (*pingcheck.Result, error)) *httptest.ResponseRecorder {
	previous := runPing
	runPing = fake
	t.Cleanup(func() { runPing = previous })

	mux := http.NewServeMux()
	require.NoError(t, (&pinger{}).Register(module.NewRouter("ping", mux)))
	req := httptest.NewRequest(http.MethodGet, "/ping/ping/192.0.2.1?count=1&interval=1000000&timeout=1000000000", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestPingReturnsQuietlyWhenTheClientIsGone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var pingCtx context.Context
	rec := servePing(ctx, t, func(ctx context.Context, _ *pingcheck.Config, _ string) (*pingcheck.Result, error) {
		pingCtx = ctx
		cancel()
		return nil, ctx.Err()
	})

	require.NotNil(t, pingCtx)
	assert.ErrorIs(t, pingCtx.Err(), context.Canceled, "the ping runs with the request's context")
	assert.Equal(t, http.StatusOK, rec.Code, "a cancelled ping writes no error status")
	assert.Empty(t, rec.Body.String())
}

func TestPingStillReportsAFailureWhenTheClientIsGone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	rec := servePing(ctx, t, func(context.Context, *pingcheck.Config, string) (*pingcheck.Result, error) {
		cancel()
		return nil, errors.New("socket: operation not permitted")
	})

	assert.Equal(t, http.StatusInternalServerError, rec.Code, "a real failure is not hidden by the cancellation")
}
