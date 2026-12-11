// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"strings"

	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
)

// resolveLogGroupFn enables tests to instrument resolution without changing the engine.
var resolveLogGroupFn = resolveLogGroup

// groupedLogExtractor is the internal fast path for extractors that use tag grouping.
type groupedLogExtractor interface {
	processLogWithGroup(log observerdef.LogView, group TagGroupByKey) observerdef.LogMetricsExtractorOutput
}

// resolveLogGroup extracts grouping dimensions and applies the service and hostname overrides.
func resolveLogGroup(log observerdef.LogView) TagGroupByKey {
	group := tagGroupForPatternGrouping(log.Tags(), log.GetHostname())
	if service := log.GetService(); service != "" {
		group.Service = service
	}
	return group
}

// resolveLogService returns the log service, falling back to the first service tag.
func resolveLogService(log observerdef.LogView, tags []string) string {
	if service := log.GetService(); service != "" {
		return service
	}
	for _, tag := range tags {
		if value, ok := strings.CutPrefix(tag, "service:"); ok {
			return value
		}
	}
	return ""
}
