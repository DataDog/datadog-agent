// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package common

import (
	"slices"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/clusteragent/instrumentation"
)

// Handlers lists every product handler registered in the "instrumentation_handlers"
// Fx value group, sorted by name. The bundle provides it for consumers outside the
// component graph, such as the admission webhook wired by the start command.
type Handlers []instrumentation.Handler

// SortHandlers returns a copy of handlers sorted by Name. Fx does not guarantee
// value-group order, so consumers sort to keep reconciliation and validation output
// deterministic.
func SortHandlers(handlers []instrumentation.Handler) Handlers {
	sorted := slices.Clone(handlers)
	slices.SortFunc(sorted, func(a, b instrumentation.Handler) int {
		return strings.Compare(a.Name(), b.Name())
	})
	return sorted
}
