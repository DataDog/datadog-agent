// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package gnmitest provides a real gNMI component for tests.
package gnmitest

import (
	"context"
	"testing"

	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	gnmidef "github.com/DataDog/datadog-agent/comp/networkdevices/gnmi/def"
	gnmiimpl "github.com/DataDog/datadog-agent/comp/networkdevices/gnmi/impl"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/status"
)

type lifecycle struct{ hooks []compdef.Hook }

func (l *lifecycle) Append(h compdef.Hook) { l.hooks = append(l.hooks, h) }

// NewComponent returns a gNMI component that is stopped when the test ends,
// together with its agent status provider.
func NewComponent(t testing.TB) (gnmidef.Component, func() map[string]interface{}) {
	t.Helper()
	lc := &lifecycle{}
	provides := gnmiimpl.NewComponent(gnmiimpl.Requires{Lifecycle: lc, Secrets: secretsmock.New(t)})
	t.Cleanup(func() {
		for _, h := range lc.hooks {
			if h.OnStop != nil {
				_ = h.OnStop(context.Background())
			}
		}
	})
	statusJSON := func() map[string]interface{} {
		stats := map[string]interface{}{}
		_ = provides.StatusProvider.Provider.JSON(false, stats)
		return stats
	}
	return provides.Comp, statusJSON
}

// Devices returns the devices exposed by a status provider's JSON output.
func Devices(t testing.TB, statusJSON func() map[string]interface{}) []status.DeviceDisplay {
	t.Helper()
	devices, ok := statusJSON()["devices"].([]status.DeviceDisplay)
	if !ok {
		t.Fatalf("unexpected devices type %T", statusJSON()["devices"])
	}
	return devices
}
