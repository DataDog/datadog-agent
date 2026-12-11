// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package module

import (
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/comp/core/config"
	nooptelemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/impl/noops"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

// TestLateModuleFlushesBTF: an eBPF module created after Register (once the hostname resolved)
// flushes the BTF cache it loaded, as postRegister does for modules created at startup.
func TestLateModuleFlushesBTF(t *testing.T) {
	for _, tc := range []struct {
		name      string
		needsEBPF bool
		flushes   int32
	}{
		{"ebpf module", true, 1},
		{"non-ebpf module", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var flushes atomic.Int32
				origFlush := flushBTF
				flushBTF = func() { flushes.Add(1) }
				t.Cleanup(func() { flushBTF = origFlush })

				origLoader := l
				l = &loader{
					modules: make(map[sysconfigtypes.ModuleName]Module),
					errors:  make(map[sysconfigtypes.ModuleName]error),
					routers: make(map[sysconfigtypes.ModuleName]*Router),
					stats:   make(map[string]any),
				}
				t.Cleanup(func() { l = origLoader })
				l.configureTelemetry(nooptelemetry.GetCompatComponent())

				host := &fakeHostname{}
				host.available.Store(true)
				var calls atomic.Int32
				factory := hostnameFactory(&calls)
				factory.NeedsEBPF = func() bool { return tc.needsEBPF }
				deps := FactoryDependencies{
					CoreConfig: config.NewMockWithOverrides(t, map[string]interface{}{"cmd_socket_path": "/x/cmd.socket"}),
					Hostname:   host,
					Telemetry:  nooptelemetry.GetCompatComponent(),
				}

				l.createWhenHostnameResolves(factory, &sysconfigtypes.Config{}, http.NewServeMux(), deps, time.Second)
				assert.True(t, IsLoaded(hostnameModule))
				assert.Equal(t, tc.flushes, flushes.Load())

				stopLoader()
			})
		})
	}
}
