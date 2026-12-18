// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks && kubeapiserver

package check

import (
	"go.uber.org/fx"

	traceroute "github.com/DataDog/datadog-agent/comp/networkpath/traceroute/def"
)

// The Cluster Agent has no system-probe and ignores the traceroute component in commonchecks.RegisterChecks.
func getTracerouteModule() fx.Option {
	return fx.Provide(func() traceroute.Component { return nil })
}
