// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package instrumentation

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/fx"

	autodiscovery "github.com/DataDog/datadog-agent/comp/core/autodiscovery/def"
	"github.com/DataDog/datadog-agent/comp/core/config"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	"github.com/DataDog/datadog-agent/comp/instrumentation/common"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func TestBundleDependencies(t *testing.T) {
	fxutil.TestBundle(t, Bundle(), telemetrymock.Module(), fx.Provide(func() config.Component { return config.NewMock(t) }), fx.Provide(func() autodiscovery.Component { return nil }))
}

func TestBundleRegistersHandlersInGroup(t *testing.T) {
	handlers := fxutil.Test[common.Handlers](t, Bundle(), telemetrymock.Module(), fx.Provide(func() config.Component { return config.NewMock(t) }), fx.Provide(func() autodiscovery.Component { return nil }))

	names := make([]string, 0, len(handlers))
	for _, h := range handlers {
		names = append(names, h.Name())
	}
	assert.Equal(t, []string{"apm", "checks", "logs"}, names)
}
