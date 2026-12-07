// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package intake

import (
	"net/http"

	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/stream"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"
)

// OriginTags returns the tagger tags of the origin of a request, for a tag
// cardinality: none for None, and those of the default cardinality for Unset.
type OriginTags func(card pb.TagCardinality) []string

// Process handles the client payload.
func Process(r *http.Request, reader *stream.Reader, originTags OriginTags) error {
	if _, err := parsePath(r); err != nil {
		return err
	}
	var p payload
	err := p.decode(reader, windowDuration)
	if err != nil {
		return err
	}
	p.buildTagsets(reader, originTags)
	p.sort(reader)
	return nil
}
