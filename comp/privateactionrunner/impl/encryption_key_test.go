// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package privateactionrunnerimpl

import (
	"errors"
	"net/http"
	"testing"

	"github.com/cenkalti/backoff/v7"
	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/opms"
)

func TestStopRetryingRegistration(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		permanent bool
	}{
		{"throttled", &opms.HTTPError{StatusCode: http.StatusTooManyRequests}, false},
		{"request timeout", &opms.HTTPError{StatusCode: http.StatusRequestTimeout}, false},
		{"server error", &opms.HTTPError{StatusCode: http.StatusBadGateway}, false},
		{"network error", errors.New("connection refused"), false},
		{"bad request", &opms.HTTPError{StatusCode: http.StatusBadRequest}, true},
		{"not found", &opms.HTTPError{StatusCode: http.StatusNotFound}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := stopRetryingRegistration(tc.err)
			assert.Equal(t, tc.permanent, errors.Is(err, backoff.ErrPermanent))
			assert.ErrorIs(t, err, tc.err)
		})
	}
}
