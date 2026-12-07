// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package privateactionrunnerimpl

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/cenkalti/backoff/v7"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/common"
	delegatedauthmock "github.com/DataDog/datadog-agent/comp/core/delegatedauth/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	parconfig "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/opms"
)

func TestStopRetryingRegistration(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		permanent bool
	}{
		{"throttled", &opms.HTTPError{StatusCode: http.StatusTooManyRequests}, false},
		{"request timeout", &opms.HTTPError{StatusCode: http.StatusRequestTimeout}, false},
		{"server error", &opms.HTTPError{StatusCode: http.StatusBadGateway}, false},
		{"network error", errors.New("connection refused"), false},
		{"bad request", &opms.HTTPError{StatusCode: http.StatusBadRequest}, true},
		{"not found", &opms.HTTPError{StatusCode: http.StatusNotFound}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := stopRetryingRegistration(tc.err)
			assert.Equal(t, tc.permanent, errors.Is(err, backoff.ErrPermanent))
			assert.ErrorIs(t, err, tc.err)
		})
	}
}

// registrationServer records the paths of registration requests and answers the
// workload-token route with workloadStatus.
func registrationServer(t *testing.T, workloadStatus int) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if r.Header.Get("Authorization") != "" {
			w.WriteHeader(workloadStatus)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), paths...)
	}
}

func newRegistrationRunner(t *testing.T, srv *httptest.Server, wifOrg string, auth *delegatedauthmock.Mock) (*PrivateActionRunner, *parconfig.Config, *runnerkey.Key) {
	t.Helper()
	identityKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	key, err := runnerkey.Generate()
	require.NoError(t, err)
	coreCfg := coreconfig.NewMockWithOverrides(t, map[string]interface{}{"delegated_auth.org_uuid": wifOrg})
	runner := &PrivateActionRunner{coreConfig: coreCfg, logger: logmock.New(t)}
	if auth != nil {
		runner.delegatedAuth = auth
	}
	cfg := &parconfig.Config{APIBaseURL: srv.URL, OpmsRequestTimeout: 5000, OrgId: 1, RunnerId: "runner", PrivateKey: identityKey}
	return runner, cfg, key
}

func TestRegisterEncryptionKeyOnceWithWIF(t *testing.T) {
	srv, paths := registrationServer(t, http.StatusNoContent)
	var request common.WorkloadTokenRequest
	auth := &delegatedauthmock.Mock{GetWorkloadTokenFunc: func(_ context.Context, key string, r common.WorkloadTokenRequest) (string, error) {
		assert.Equal(t, "api_key", key)
		request = r
		return "workload-token", nil
	}}
	runner, cfg, key := newRegistrationRunner(t, srv, "test-org", auth)

	require.NoError(t, runner.registerEncryptionKeyOnce(context.Background(), cfg, key))

	assert.Equal(t, []string{"/api/unstable/on-prem-management-service/runner/encryption-key/workload_token"}, paths())
	assert.Equal(t, []string{"par_enrollment"}, request.Grants)
	thumbprint, err := identityKeyThumbprint(cfg)
	require.NoError(t, err)
	assert.Equal(t, thumbprint, request.JWKThumbprint, "the token is bound to the identity key")
}

func TestRegisterEncryptionKeyOnceFallsBackWhereWIFRouteIsMissing(t *testing.T) {
	srv, paths := registrationServer(t, http.StatusNotFound)
	auth := &delegatedauthmock.Mock{GetWorkloadTokenFunc: func(context.Context, string, common.WorkloadTokenRequest) (string, error) {
		return "workload-token", nil
	}}
	runner, cfg, key := newRegistrationRunner(t, srv, "test-org", auth)

	require.NoError(t, runner.registerEncryptionKeyOnce(context.Background(), cfg, key))

	assert.Equal(t, []string{
		"/api/unstable/on-prem-management-service/runner/encryption-key/workload_token",
		"/api/unstable/on-prem-management-service/runner/encryption-key",
	}, paths())
}

func TestRegisterEncryptionKeyOnceWithoutWIF(t *testing.T) {
	srv, paths := registrationServer(t, http.StatusNoContent)
	auth := &delegatedauthmock.Mock{GetWorkloadTokenFunc: func(context.Context, string, common.WorkloadTokenRequest) (string, error) {
		t.Fatal("no workload token is requested without WIF")
		return "", nil
	}}
	runner, cfg, key := newRegistrationRunner(t, srv, "", auth)

	require.NoError(t, runner.registerEncryptionKeyOnce(context.Background(), cfg, key))

	assert.Equal(t, []string{"/api/unstable/on-prem-management-service/runner/encryption-key"}, paths())
}

func TestRegisterEncryptionKeyOnceTokenErrorIsRetried(t *testing.T) {
	srv, paths := registrationServer(t, http.StatusNoContent)
	auth := &delegatedauthmock.Mock{GetWorkloadTokenFunc: func(context.Context, string, common.WorkloadTokenRequest) (string, error) {
		return "", errors.New("token service unavailable")
	}}
	runner, cfg, key := newRegistrationRunner(t, srv, "test-org", auth)

	err := runner.registerEncryptionKeyOnce(context.Background(), cfg, key)
	require.ErrorContains(t, err, "token service unavailable")
	assert.False(t, errors.Is(stopRetryingRegistration(err), backoff.ErrPermanent))
	assert.Empty(t, paths(), "nothing is registered without the token")
}
