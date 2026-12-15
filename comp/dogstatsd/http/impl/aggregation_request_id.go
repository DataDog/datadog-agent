// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package httpimpl

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/intake"
)

// aggregateURLPattern is the ServeMux pattern of the aggregation endpoint.
// aggregationRequestIDFromURL reads its path values, so the handler must be
// registered with it.
const aggregateURLPattern = "POST /dogstatsd/aggregate/{client}/{ts}/{duration}/{seq}"

// errInvalidPath is wrapped by the errors of aggregationRequestIDFromURL.
var errInvalidPath = errors.New("invalid payload path")

// AggregationRequestID holds the path values of an aggregation request, which
// identify a client payload. The window duration is always intake.WindowDuration.
type AggregationRequestID struct {
	// client is the client id, a lowercase UUID.
	client string
	// timestamp is the start of the window in unix seconds, a multiple of
	// intake.WindowDuration.
	timestamp uint64
	// seq numbers the payloads of a client within a window.
	seq uint64
}

// aggregationRequestIDFromURL parses the path of a request routed with
// aggregateURLPattern.
// Numbers must be canonical decimals, without sign or leading zeros, and the
// client id a lowercase UUID in its 36 character form.
func aggregationRequestIDFromURL(r *http.Request) (AggregationRequestID, error) {
	var p AggregationRequestID
	if p.client = r.PathValue("client"); !validUUID(p.client) {
		return AggregationRequestID{}, fmt.Errorf("%w: client id %q is not a lowercase UUID", errInvalidPath, p.client)
	}
	var ok bool
	if p.timestamp, ok = parseDecimal(r.PathValue("ts")); !ok {
		return AggregationRequestID{}, fmt.Errorf("%w: bad window timestamp %q", errInvalidPath, r.PathValue("ts"))
	}
	duration, ok := parseDecimal(r.PathValue("duration"))
	if !ok {
		return AggregationRequestID{}, fmt.Errorf("%w: bad window duration %q", errInvalidPath, r.PathValue("duration"))
	}
	if duration != intake.WindowDuration {
		return AggregationRequestID{}, fmt.Errorf("%w: unsupported window duration %d", errInvalidPath, duration)
	}
	if p.timestamp%intake.WindowDuration != 0 {
		return AggregationRequestID{}, fmt.Errorf("%w: window timestamp %d is not a multiple of %d", errInvalidPath, p.timestamp, intake.WindowDuration)
	}
	if p.seq, ok = parseDecimal(r.PathValue("seq")); !ok {
		return AggregationRequestID{}, fmt.Errorf("%w: bad seq %q", errInvalidPath, r.PathValue("seq"))
	}
	return p, nil
}

func parseDecimal(s string) (uint64, bool) {
	if s == "" || s[0] < '0' || s[0] > '9' || (s[0] == '0' && len(s) > 1) {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return n, err == nil
}

// validUUID reports whether s is a lowercase UUID in the 8-4-4-4-12 form.
func validUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range []byte(s) {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				return false
			}
		}
	}
	return true
}
