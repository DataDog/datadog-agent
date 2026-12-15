// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package intake

import (
	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/stream"
)

// Process ingests a client payload.
func Process(reader *stream.Reader, originTags OriginTags) error {
	var p payload
	return p.ingest(reader, originTags)
}
