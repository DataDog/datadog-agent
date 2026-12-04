// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package intake

import (
	"net/http"

	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/stream"
)

// Process handles the client payload.
func Process(r *http.Request, reader *stream.Reader, originTags OriginTags) error {
	if _, err := parsePath(r); err != nil {
		return err
	}
	var p payload
	return p.ingest(reader, originTags)
}
