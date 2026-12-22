// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package module

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

type registrationFailureModule struct {
	Module
	err error
}

func (m *registrationFailureModule) Register(*Router) error {
	return m.err
}

func TestRegisterHealthReports(t *testing.T) {
	for _, tc := range []struct {
		name              string
		enabled           bool
		registrationFails bool
		hasHealthReports  bool
	}{
		{name: "creation failure", enabled: true, hasHealthReports: true},
		{name: "registration failure", enabled: true, registrationFails: true, hasHealthReports: true},
		{name: "disabled creation failure", hasHealthReports: true},
		{name: "disabled registration failure", registrationFails: true, hasHealthReports: true},
		{name: "failure without callback", enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetTestLoader(t)
			const name sysconfigtypes.ModuleName = "test"
			cfg := &sysconfigtypes.Config{EnabledModules: make(map[sysconfigtypes.ModuleName]struct{})}
			if tc.enabled {
				cfg.EnabledModules[name] = struct{}{}
			}
			loadErr := errors.New("module failed")
			created := false
			callbackCalled := false
			factory := &Factory{
				Name:      name,
				NeedsEBPF: func() bool { return false },
				Fn: func(*sysconfigtypes.Config, FactoryDependencies) (Module, error) {
					created = true
					if tc.registrationFails {
						return &registrationFailureModule{err: loadErr}, nil
					}
					return nil, loadErr
				},
			}
			if tc.hasHealthReports {
				factory.LoadErrorHealthReports = func(err error) []HealthReport {
					callbackCalled = true
					require.ErrorIs(t, err, loadErr)
					return []HealthReport{{IssueName: "load-issue"}}
				}
			}

			err := Register(cfg, http.NewServeMux(), []*Factory{factory}, nil, FactoryDependencies{})
			require.EqualError(t, err, "no module could be loaded")
			require.Equal(t, tc.enabled, created)
			reports := HealthReports(time.Time{})
			if tc.enabled && tc.hasHealthReports {
				require.Equal(t, []HealthReport{{IssueName: "load-issue"}}, reports)
			} else {
				require.Empty(t, reports)
			}
			require.Equal(t, tc.enabled && tc.hasHealthReports, callbackCalled)
		})
	}
}
