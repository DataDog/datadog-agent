// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !serverless

package agentimpl

import (
	"errors"

	"github.com/DataDog/datadog-agent/comp/logs-library/processor/ottl"
	"github.com/DataDog/datadog-agent/comp/logs-library/routing"
)

type endpointCondition struct {
	id    string
	match func(*ottl.EndpointContext) (bool, error)
}

// endpointSelector holds ordered endpoint conditions without delivery settings.
type endpointSelector []endpointCondition

func (s endpointSelector) selectMatches(view routing.RecordView) (matches []string, err error) {
	var ctx *ottl.EndpointContext
	for _, condition := range s {
		if condition.match == nil {
			matches = append(matches, condition.id)
			continue
		}
		if ctx == nil {
			ctx = ottl.AcquireEndpointContext(view.Content(), view.LocalTags, view.Source(), view.Service())
			defer ottl.ReleaseEndpointContext(ctx)
		}
		matched, matchErr := condition.match(ctx)
		if matchErr != nil {
			logsEndpointSelectorFailures.Add(1)
			err = errors.Join(err, routing.EndpointSelectionError(condition.id))
		} else if matched {
			matches = append(matches, condition.id)
		}
	}
	return matches, err
}
