// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package intake decodes client payloads of the DogStatsD HTTP aggregation
// endpoint.
package intake

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
)

// URLPattern is the ServeMux pattern of the aggregation endpoint. Process reads
// its path values, so the handler must be registered with it.
const URLPattern = "POST /dogstatsd/aggregate/{client}/{ts}/{duration}/{seq}"

// windowDuration is the only window duration clients may send, in seconds.
const windowDuration = 10

// errInvalidPath is wrapped by the errors of parsePath.
var errInvalidPath = errors.New("invalid payload path")

// path holds the path values of an aggregation request, which identify a
// client payload. The window duration is always windowDuration.
type path struct {
	// client is the client id, a lowercase UUID.
	client string
	// timestamp is the start of the window in unix seconds, a multiple of
	// windowDuration.
	timestamp uint64
	// seq numbers the payloads of a client within a window.
	seq uint64
}

// parsePath parses the path of a request routed with URLPattern.
// Numbers must be canonical decimals, without sign or leading zeros, and the
// client id a lowercase UUID in its 36 character form.
func parsePath(r *http.Request) (path, error) {
	var p path
	if p.client = r.PathValue("client"); !validUUID(p.client) {
		return path{}, fmt.Errorf("%w: client id %q is not a lowercase UUID", errInvalidPath, p.client)
	}
	var ok bool
	if p.timestamp, ok = parseDecimal(r.PathValue("ts")); !ok {
		return path{}, fmt.Errorf("%w: bad window timestamp %q", errInvalidPath, r.PathValue("ts"))
	}
	duration, ok := parseDecimal(r.PathValue("duration"))
	if !ok {
		return path{}, fmt.Errorf("%w: bad window duration %q", errInvalidPath, r.PathValue("duration"))
	}
	if duration != windowDuration {
		return path{}, fmt.Errorf("%w: unsupported window duration %d", errInvalidPath, duration)
	}
	if p.timestamp%windowDuration != 0 {
		return path{}, fmt.Errorf("%w: window timestamp %d is not a multiple of %d", errInvalidPath, p.timestamp, windowDuration)
	}
	if p.seq, ok = parseDecimal(r.PathValue("seq")); !ok {
		return path{}, fmt.Errorf("%w: bad seq %q", errInvalidPath, r.PathValue("seq"))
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
