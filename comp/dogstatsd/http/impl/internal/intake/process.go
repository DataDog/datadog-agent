// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package intake

import (
	"io"

	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/stream"
)

// Process ingests a client payload and writes it to out in the spool format.
func Process(reader *stream.Reader, originTags OriginTags, out io.Writer) error {
	var p payload
	if err := p.ingest(reader, originTags); err != nil {
		return err
	}
	return p.writeTo(out, reader)
}
