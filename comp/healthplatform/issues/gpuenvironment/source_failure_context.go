// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package gpuenvironment

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	// SystemProbeSourcesKey holds comma-separated source names in issue context.
	SystemProbeSourcesKey = "sources"
	// SystemProbeErrorClassSuffix identifies a source's error class in issue context.
	SystemProbeErrorClassSuffix = ".error_class"
	// SystemProbeErrorSuffix identifies a source's unescaped error text in issue context.
	SystemProbeErrorSuffix = ".error"
)

// EncodeSourceFailures encodes source failures with sources sorted by name, without mutating the input or error text.
func EncodeSourceFailures(failures []SystemProbeSourceFailure) map[string]string {
	context := make(map[string]string, 1+2*len(failures))
	sources := make([]string, 0, len(failures))
	for _, failure := range failures {
		sources = append(sources, failure.Source)
		context[failure.Source+SystemProbeErrorClassSuffix] = failure.ErrorClass
		context[failure.Source+SystemProbeErrorSuffix] = failure.Error
	}
	slices.Sort(sources)
	context[SystemProbeSourcesKey] = strings.Join(sources, ",")
	return context
}

// DecodeSourceFailures reads source failures, rejecting missing, unknown or duplicate sources.
func DecodeSourceFailures(context map[string]string) ([]SystemProbeSourceFailure, error) {
	if context[SystemProbeSourcesKey] == "" {
		return nil, errors.New("no failing system-probe sources")
	}
	sources := strings.Split(context[SystemProbeSourcesKey], ",")
	failures := make([]SystemProbeSourceFailure, 0, len(sources))
	seen := make(map[string]struct{}, len(sources))
	for _, source := range sources {
		if _, ok := systemProbeSources[source]; !ok {
			return nil, fmt.Errorf("unknown system-probe source: %s", source)
		}
		if _, ok := seen[source]; ok {
			return nil, fmt.Errorf("duplicate system-probe source: %s", source)
		}
		seen[source] = struct{}{}
		errorClass := context[source+SystemProbeErrorClassSuffix]
		if errorClass == "" {
			errorClass = SystemProbeErrorOther
		}
		failures = append(failures, SystemProbeSourceFailure{
			Source:     source,
			ErrorClass: errorClass,
			Error:      context[source+SystemProbeErrorSuffix],
		})
	}
	return failures, nil
}
