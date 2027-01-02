// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver && clusterchecks

// Package fx provides the fx module for the Data Observability query actions component
package fx

import (
	queryactionsimpl "github.com/DataDog/datadog-agent/comp/dataobs/queryactions/impl"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

// ClusterModule provides the Cluster Agent Data Observability query actions runtime.
// Unlike Module, it does not require Python or the regular Agent rcclient component.
func ClusterModule() fxutil.Module {
	return fxutil.Component(
		fxutil.ProvideComponentConstructor(
			queryactionsimpl.NewClusterComponent,
		),
	)
}
