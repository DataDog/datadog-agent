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

	"github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/trace/testutil"
)

// TestOnServing verifies the OnServing callbacks run once, in order, at the
// end of Start, when the TCP listener already accepts connections.
func TestOnServing(t *testing.T) {
	conf := newTestReceiverConfigNoPort()
	ln := testutil.TCPListener(t)
	tcpAddr := ln.Addr().(*net.TCPAddr)
	conf.ReceiverHost = tcpAddr.IP.String()
	conf.ReceiverPort = tcpAddr.Port
	r := newTestReceiverFromConfig(conf)
	r.SetTCPListener(ln)

	var calls []string
	var dialErr error
	r.OnServing(func() {
		calls = append(calls, "first")
		conn, err := net.DialTimeout("tcp", r.Addr().String(), time.Second)
		dialErr = err
		if err == nil {
			conn.Close()
		}
	})
	r.OnServing(func() { calls = append(calls, "second") })
	assert.Empty(t, calls, "callbacks must not run before Start")

	r.Start()
	defer r.Stop()

	assert.Equal(t, []string{"first", "second"}, calls)
	require.NoError(t, dialErr, "the listener must accept connections when the callbacks run")
}

// TestOnServing_NotServing verifies the callbacks don't run when no listener
// serves.
func TestOnServing_NotServing(t *testing.T) {
	for name, mutate := range map[string]func(c *config.AgentConfig){
		"receiver disabled": func(c *config.AgentConfig) {
			c.ReceiverEnabled = false
			c.ReceiverPort = 8126
		},
		"listeners disabled": func(c *config.AgentConfig) {
			c.ReceiverPort = 0
			c.ReceiverSocket = ""
		},
		"uds dir missing": func(c *config.AgentConfig) {
			c.ReceiverPort = 0
			c.ReceiverSocket = "/nonexistent-dir-for-test/apm.socket"
		},
	} {
		t.Run(name, func(t *testing.T) {
			conf := newTestReceiverConfigNoPort()
			conf.WindowsPipeName = ""
			mutate(conf)
			r := newTestReceiverFromConfig(conf)
			called := false
			r.OnServing(func() { called = true })

			r.Start()
			defer r.Stop()

			assert.False(t, called)
		})
	}
}
