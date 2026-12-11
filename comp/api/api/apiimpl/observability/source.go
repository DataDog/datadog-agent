// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observability

import (
	"net/http"

	"github.com/DataDog/datadog-agent/cmd/agent/subcommands/launchgui/guisource"
)

// SourceQueryParam is the query parameter a client sets to say what made it call an
// endpoint. Its value is the "source" tag of the api_server request_duration_seconds metric.
const SourceQueryParam = "source"

// knownSources bounds the values of the "source" tag: the query parameter is set by
// the client, so any other value would let it create an unbounded number of series.
// Only what opens the Agent GUI is accepted for now.
var knownSources = func() map[string]struct{} {
	sources := make(map[string]struct{}, len(guisource.SourcesLaunchGUI))
	for _, source := range guisource.SourcesLaunchGUI {
		sources[source] = struct{}{}
	}
	return sources
}()

// sourceTag returns the request's SourceQueryParam value if it is a known source, and
// an empty string otherwise. Agent telemetry does not send tags with an empty value.
func sourceTag(r *http.Request) string {
	source := r.URL.Query().Get(SourceQueryParam)
	if _, ok := knownSources[source]; ok {
		return source
	}
	return ""
}
