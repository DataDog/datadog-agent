// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package eventplatformimpl

import (
	logshttp "github.com/DataDog/datadog-agent/comp/logs-library/client/http"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
)

const eventTypeDoQueryResults = "do-query-results"

func getDataObservabilityPipelines() []passthroughPipelineDesc {
	return []passthroughPipelineDesc{
		{
			eventType:                     eventTypeDoQueryResults,
			category:                      "DO",
			contentType:                   logshttp.JSONContentType,
			endpointsConfigPrefix:         "data_observability.forwarder.",
			hostnameEndpointPrefix:        "data-obs-intake.",
			intakeTrackType:               "query-actions",
			defaultBatchMaxConcurrentSend: 10,
			defaultBatchMaxContentSize:    constants.DefaultDataObservabilityBatchMaxContentSize,
			defaultBatchMaxSize:           constants.DefaultBatchMaxSize,
			defaultInputChanSize:          500,
		},
	}
}
