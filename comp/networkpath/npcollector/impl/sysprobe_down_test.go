// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package npcollectorimpl

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsSystemProbeUnreachable(t *testing.T) {
	// What the remote traceroute returns when the system-probe socket is missing.
	dial := &url.Error{Op: "Get", URL: "http://sysprobe/traceroute/x", Err: &net.OpError{Op: "dial", Net: "unix", Err: errors.New("no such file or directory")}}
	assert.True(t, isSystemProbeUnreachable(fmt.Errorf("%w, please check that the traceroute module is enabled", dial)))

	// A traceroute that ran and failed is still logged at error level every time.
	assert.False(t, isSystemProbeUnreachable(errors.New("traceroute request failed: status code: 500")))
	assert.False(t, isSystemProbeUnreachable(&net.OpError{Op: "read", Err: errors.New("connection reset")}))
}
