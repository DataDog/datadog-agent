// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package rcserviceimpl

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/common"
	delegatedauthmock "github.com/DataDog/datadog-agent/comp/core/delegatedauth/mock"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameimpl"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	rcservice "github.com/DataDog/datadog-agent/comp/remote-config/rcservice/def"
	remoteconfig "github.com/DataDog/datadog-agent/pkg/config/remote/service"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

type noopTelemetryReporter struct{}

func (noopTelemetryReporter) IncTimeout()                                {}
func (noopTelemetryReporter) IncRateLimit()                              {}
func (noopTelemetryReporter) IncConfigSubscriptionsConnectedCounter()    {}
func (noopTelemetryReporter) IncConfigSubscriptionsDisconnectedCounter() {}
func (noopTelemetryReporter) SetConfigSubscriptionsActive(int)           {}
func (noopTelemetryReporter) SetConfigSubscriptionClientsTracked(int)    {}

type testLifecycle struct {
	hooks []compdef.Hook
}

func (l *testLifecycle) Append(h compdef.Hook) { l.hooks = append(l.hooks, h) }

func (l *testLifecycle) start(t *testing.T) {
	t.Helper()
	for _, h := range l.hooks {
		if h.OnStart != nil {
			require.NoError(t, h.OnStart(context.Background()))
		}
	}
}

func (l *testLifecycle) stop(t *testing.T) {
	t.Helper()
	for i := len(l.hooks) - 1; i >= 0; i-- {
		if l.hooks[i].OnStop != nil {
			require.NoError(t, l.hooks[i].OnStop(context.Background()))
		}
	}
}

func TestRCServiceWorkloadTokenWiring(t *testing.T) {
	newDeps := func(t *testing.T, serverURL string, da *delegatedauthmock.Mock, extraCfg func(config.Component), params *rcservice.Params) (Dependencies, *testLifecycle) {
		t.Helper()
		cfg := config.NewMock(t)
		cfg.SetInTest("remote_configuration.enabled", true)
		cfg.SetInTest("remote_configuration.rc_dd_url", serverURL)
		cfg.SetInTest("remote_configuration.no_tls", true)
		cfg.SetInTest("remote_configuration.no_tls_validation", true)
		cfg.SetInTest("api_key", "managed-intake-key")
		cfg.SetInTest("run_path", t.TempDir())
		if extraCfg != nil {
			extraCfg(cfg)
		}
		lc := &testLifecycle{}
		deps := Dependencies{
			Lc:                    lc,
			Params:                params,
			DdRcTelemetryReporter: noopTelemetryReporter{},
			Hostname:              hostnameimpl.NewHostnameService(),
			Cfg:                   cfg,
			Logger:                logmock.New(t),
			Tagger:                option.None[tagger.Component](),
		}
		if da != nil {
			deps.DelegatedAuth = da
		}
		return deps, lc
	}

	t.Run("attaches Authorization Bearer workload token alongside DD-Api-Key when delegated_auth.org_uuid is configured", func(t *testing.T) {
		firstHeaders := make(chan http.Header, 1)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case firstHeaders <- r.Header.Clone():
			default:
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer ts.Close()

		da := &delegatedauthmock.Mock{
			GetWorkloadTokenFunc: func(_ context.Context, key string, req common.WorkloadTokenRequest) (string, error) {
				require.Equal(t, "api_key", key)
				require.Equal(t, []string{"remote_config"}, req.Grants)
				require.Empty(t, req.JWKThumbprint)
				return "rc-workload-token", nil
			},
		}

		deps, lc := newDeps(t, ts.URL, da, func(cfg config.Component) {
			cfg.SetInTest("delegated_auth.org_uuid", "11111111-1111-1111-1111-111111111111")
		}, &rcservice.Params{
			Options: []remoteconfig.Option{remoteconfig.WithAgentPollLoopDisabled()},
		})
		provides := NewComponent(deps)
		_, ok := provides.Comp.Get()
		require.True(t, ok)

		lc.start(t)
		t.Cleanup(func() { lc.stop(t) })

		select {
		case got := <-firstHeaders:
			require.Equal(t, "Bearer rc-workload-token", got.Get("Authorization"))
			require.Equal(t, "managed-intake-key", got.Get("DD-Api-Key"))
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for first RC request")
		}
	})

	for _, tc := range []struct {
		name           string
		extraCfg       func(config.Component)
		opts           []remoteconfig.Option
		expectedAPIKey string
	}{
		{
			name: "skips when remote_configuration.api_key is configured",
			extraCfg: func(cfg config.Component) {
				cfg.SetInTest("delegated_auth.org_uuid", "11111111-1111-1111-1111-111111111111")
				cfg.SetInTest("remote_configuration.api_key", "static-rc-override")
			},
			expectedAPIKey: "static-rc-override",
		},
		{
			name:           "skips when delegated_auth.org_uuid is unset",
			expectedAPIKey: "managed-intake-key",
		},
		{
			name: "skips when delegated_auth.org_uuid is whitespace-only",
			extraCfg: func(cfg config.Component) {
				cfg.SetInTest("delegated_auth.org_uuid", "   ")
			},
			expectedAPIKey: "managed-intake-key",
		},
		{
			name: "skips when WithPARJWT is configured",
			extraCfg: func(cfg config.Component) {
				cfg.SetInTest("delegated_auth.org_uuid", "11111111-1111-1111-1111-111111111111")
			},
			opts: []remoteconfig.Option{remoteconfig.WithPARJWT("par-jwt")},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			firstReq := make(chan http.Header, 1)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case firstReq <- r.Header.Clone():
				default:
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer ts.Close()

			called := make(chan struct{}, 1)
			da := &delegatedauthmock.Mock{
				GetWorkloadTokenFunc: func(context.Context, string, common.WorkloadTokenRequest) (string, error) {
					called <- struct{}{}
					return "", nil
				},
			}

			opts := append([]remoteconfig.Option{remoteconfig.WithAgentPollLoopDisabled()}, tc.opts...)
			deps, lc := newDeps(t, ts.URL, da, tc.extraCfg, &rcservice.Params{Options: opts})
			provides := NewComponent(deps)
			_, ok := provides.Comp.Get()
			require.True(t, ok)

			lc.start(t)
			t.Cleanup(func() { lc.stop(t) })

			select {
			case got := <-firstReq:
				require.Empty(t, got.Get("Authorization"))
				if tc.expectedAPIKey != "" {
					require.Equal(t, tc.expectedAPIKey, got.Get("DD-Api-Key"))
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for RC request")
			}

			select {
			case <-called:
				t.Fatal("workload token must not be requested")
			default:
			}
		})
	}
}
