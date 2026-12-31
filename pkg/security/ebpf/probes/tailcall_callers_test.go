// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package probes

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
)

// TestFentryTailCallRouteCallers makes sure that the tail call route callers stay in sync with the probes and routes,
// a stale entry would silently drop events in fentry mode
func TestFentryTailCallRouteCallers(t *testing.T) {
	programs := make(map[string]bool)
	for _, probe := range AllProbes(true, "") {
		programs[probe.EBPFFuncName] = true
	}

	routes := AllTailRoutes(true, true, true, true, true)
	for _, route := range routes {
		programs[route.ProbeIdentificationPair.EBPFFuncName] = true
	}

	for _, rc := range AllFentryTailCallRouteCallers() {
		found := false
		for _, route := range routes {
			if route.ProgArrayName == rc.ProgArrayName && route.Key == rc.Key {
				found = true
				break
			}
		}
		assert.True(t, found, "no tail call route for key %d of %s", rc.Key, rc.ProgArrayName)

		assert.NotEmpty(t, rc.Callers, "no caller for key %d of %s", rc.Key, rc.ProgArrayName)
		for _, caller := range rc.Callers {
			assert.True(t, programs[caller], "unknown caller %s for key %d of %s", caller, rc.Key, rc.ProgArrayName)
		}
	}
}

func TestAllMapSpecEditorsExcludedCgroups(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts MapSpecEditorOpts
		want bool
	}{
		{"all samplers off", MapSpecEditorOpts{}, false},
		{"open enabled", MapSpecEditorOpts{EventSamplingOpenEnabled: true}, true},
		{"bind enabled", MapSpecEditorOpts{EventSamplingBindEnabled: true}, true},
		{"connect enabled", MapSpecEditorOpts{EventSamplingConnectEnabled: true}, true},
		{"syscalls enabled", MapSpecEditorOpts{EventSamplingSyscallsEnabled: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			editors := AllMapSpecEditors(4, tc.opts, &kernel.Version{})
			editor, ok := editors["excluded_cgroups"]
			assert.Equal(t, tc.want, ok)
			if tc.want {
				assert.Equal(t, uint32(ExcludedCgroupsMaxEntries), editor.MaxEntries)
			}
			pidEditor, pidOK := editors["open_sample_pid_limiters"]
			assert.Equal(t, tc.opts.EventSamplingOpenEnabled, pidOK)
			if tc.opts.EventSamplingOpenEnabled {
				assert.Equal(t, uint32(OpenSamplePidLimitersMaxEntries), pidEditor.MaxEntries)
			}
		})
	}
}
