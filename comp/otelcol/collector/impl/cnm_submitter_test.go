// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build otlp && test

package collectorimpl

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	defaultforwarderimpl "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/impl"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
	"github.com/DataDog/datadog-agent/pkg/process/util/api/headers"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/version"
)

func TestCNMSubmitterForwardsPayloadsAndHeaders(t *testing.T) {
	flavor.SetFlavor(flavor.OTelAgent)
	t.Cleanup(func() { flavor.SetFlavor(flavor.DefaultAgent) })
	agentVersion, err := version.Agent()
	require.NoError(t, err)

	hdrs := http.Header{"X-Dd-Hostname": []string{"test-host"}}
	// The Agent's identity, as system-probe sends it: the version number and flavor.
	want := hdrs.Clone()
	want.Set(headers.ProcessVersionHeader, agentVersion.GetNumber())
	want.Set(headers.PayloadSource, "otel_agent")
	fwd := &defaultforwarderimpl.MockedForwarder{}
	var sent transaction.BytesPayloads
	fwd.On("SubmitConnectionChecks", mock.Anything, want).
		Run(func(args mock.Arguments) { sent = args.Get(0).(transaction.BytesPayloads) }).
		Return(nil)

	s := newCNMSubmitter(fwd, logmock.New(t))
	require.NoError(t, s.SubmitConnections([][]byte{[]byte("first"), []byte("second")}, hdrs))

	fwd.AssertExpectations(t)
	assert.Empty(t, hdrs.Get(headers.PayloadSource), "the caller's headers are left as they were")
	require.Len(t, sent, 2)
	assert.Equal(t, []byte("first"), sent[0].GetContent())
	assert.Equal(t, []byte("second"), sent[1].GetContent())
}

func TestCNMSubmitterReturnsForwarderErrors(t *testing.T) {
	fwd := &defaultforwarderimpl.MockedForwarder{}
	fwd.On("SubmitConnectionChecks", mock.Anything, mock.Anything).Return(errors.New("queue full"))

	s := newCNMSubmitter(fwd, logmock.New(t))
	assert.EqualError(t, s.SubmitConnections([][]byte{[]byte("p")}, http.Header{}), "queue full")
}
