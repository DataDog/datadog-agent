// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package instrumentation provides the DatadogInstrumentation controller and product handlers.
package instrumentation

import (
	"go.uber.org/fx"

	adtypes "github.com/DataDog/datadog-agent/comp/core/autodiscovery/common/types"
	apmfx "github.com/DataDog/datadog-agent/comp/instrumentation/apm/fx"
	checksfx "github.com/DataDog/datadog-agent/comp/instrumentation/checks/fx"
	"github.com/DataDog/datadog-agent/comp/instrumentation/common"
	controllerfx "github.com/DataDog/datadog-agent/comp/instrumentation/controller/fx"
	logsfx "github.com/DataDog/datadog-agent/comp/instrumentation/logs/fx"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/instrumentation"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

// team: container-platform

// handlersIn collects the product handlers registered in the value group.
type handlersIn struct {
	fx.In
	Handlers []instrumentation.Handler `group:"instrumentation_handlers"`
}

// Bundle provides the controller, product handlers, and their shared stores.
//
// Product handler modules register themselves in the "instrumentation_handlers"
// value group; the controller consumes that group directly.
func Bundle() fxutil.BundleOptions {
	return fxutil.Bundle(
		controllerfx.Module(),
		checksfx.Module(),
		logsfx.Module(),
		apmfx.Module(),
		fx.Provide(common.NewCheckStore, common.NewServiceCheckTemplateStore, common.NewAPMTargetStore, newLeaderChecker),
		fx.Provide(func(s *common.CheckStore) common.ConfigWriter { return s }),
		fx.Provide(func(s *common.ServiceCheckTemplateStore) common.ServiceTemplateWriter { return s }),
		fx.Provide(func(s *common.ServiceCheckTemplateStore) adtypes.ServiceTracker { return s }),
		fx.Provide(func(in handlersIn) common.Handlers { return common.SortHandlers(in.Handlers) }),
	)
}
