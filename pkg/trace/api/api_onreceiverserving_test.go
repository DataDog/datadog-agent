// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package api

import (
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/trace/testutil"
)

func TestOnReceiverServing(t *testing.T) {
	conf := newTestReceiverConfigNoPort()
	ln := testutil.TCPListener(t)
	conf.ReceiverHost = ln.Addr().(*net.TCPAddr).IP.String()
	conf.ReceiverPort = ln.Addr().(*net.TCPAddr).Port
	var r *HTTPReceiver
	var dialErr error
	called := false
	conf.OnReceiverServing = func() {
		called = true
		var conn net.Conn
		if conn, dialErr = net.DialTimeout("tcp", r.Addr().String(), time.Second); dialErr == nil {
			conn.Close()
		}
	}
	r = newTestReceiverFromConfig(conf)
	r.SetTCPListener(ln)
	r.Start()
	defer r.Stop()

	require.True(t, called)
	assert.NoError(t, dialErr, "the listener accepts connections when f runs")
}

func TestOnReceiverServingDisabled(t *testing.T) {
	conf := newTestReceiverConfigNoPort()
	conf.ReceiverEnabled = false
	conf.OnReceiverServing = func() { t.Error("OnReceiverServing called with the receiver disabled") }
	r := newTestReceiverFromConfig(conf)
	r.Start()
	defer r.Stop()
}
