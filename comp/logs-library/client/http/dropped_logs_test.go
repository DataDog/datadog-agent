// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package http

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs-library/client"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

func logLine(source, service string, size int) *message.MessageMetadata {
	origin := message.NewOrigin(sources.NewLogSource(source, &config.LogsConfig{Source: source, Service: service}))
	return &message.MessageMetadata{Origin: origin, RawDataLen: size}
}

func TestStatusErrorKeepsMessageAndSentinel(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden"}

	clientErr := newStatusError(errClient, resp)
	assert.Equal(t, fmt.Errorf("%w: %s", errClient, resp.Status).Error(), clientErr.Error(),
		"the log line and any caller matching on the message must see the old text")
	assert.ErrorIs(t, clientErr, errClient)

	retryable := client.NewRetryableError(newStatusError(errServer, resp))
	assert.ErrorIs(t, retryable, errServer)
	assert.Equal(t, metrics.DropReasonAuth, dropReasonFor(retryable),
		"the status must survive the RetryableError wrapper")
}

func TestDropReasonFor(t *testing.T) {
	status := func(code int) error {
		return newStatusError(errClient, &http.Response{StatusCode: code, Status: http.StatusText(code)})
	}
	tests := []struct {
		err  error
		want metrics.DropReason
	}{
		{status(http.StatusUnauthorized), metrics.DropReasonAuth},
		{status(http.StatusForbidden), metrics.DropReasonAuth},
		{status(http.StatusRequestEntityTooLarge), metrics.DropReasonTooLarge},
		{status(http.StatusBadRequest), metrics.DropReasonMalformed},
		{client.NewRetryableError(newStatusError(errServer, &http.Response{StatusCode: 503})), metrics.DropReasonSendFailed},
		{fmt.Errorf("wrapped: %w", errCredentialNotReady), metrics.DropReasonAuth},
		{client.NewRetryableError(errors.New("connection refused")), metrics.DropReasonSendFailed},
	}
	for _, tc := range tests {
		t.Run(tc.err.Error(), func(t *testing.T) {
			assert.Equal(t, tc.want, dropReasonFor(tc.err))
		})
	}
}

// A 413 followed by a delivered payload is a one-off: the 2xx ends the refusal at
// once, so a later 413 starts a new incident instead of stretching this one.
func TestDeliveredEndsRefusal(t *testing.T) {
	metrics.ResetDroppedLogsForTest()
	t.Cleanup(metrics.ResetDroppedLogsForTest)

	server := NewTestServer(http.StatusRequestEntityTooLarge, configmock.New(t))
	defer server.Stop()
	input, output := make(chan *message.Payload), make(chan *message.Payload)
	server.Destination.Start(input, output, nil)
	send := func() {
		input <- &message.Payload{MessageMetas: []*message.MessageMetadata{logLine("nginx", "web", 10)}, Encoded: []byte("p")}
		<-output
	}

	send()
	got := metrics.DroppedLogsSnapshot()
	require.Len(t, got, 1)
	assert.Equal(t, metrics.DropReasonTooLarge, got[0].Reason)
	assert.Equal(t, metrics.DropTarget{Kind: metrics.EndpointMain, Host: server.Destination.host}, got[0].Target)

	server.ChangeStatus(http.StatusOK)
	send()
	assert.Empty(t, metrics.DroppedLogsSnapshot(), "the endpoint accepted logs again")
}

// A 3xx is not an acceptance: the intake never took the payload, so an open 401
// refusal must stay open, through both the retrying and the blocking send paths.
func TestNonSuccessStatusKeepsRefusalOpen(t *testing.T) {
	payload := func() *message.Payload {
		return &message.Payload{MessageMetas: []*message.MessageMetadata{logLine("nginx", "web", 10)}, Encoded: []byte("p")}
	}
	assertStillRefused := func(t *testing.T, host string) {
		got := metrics.DroppedLogsSnapshot()
		require.Len(t, got, 1, "a 3xx must not end the refusal")
		assert.Equal(t, metrics.DropReasonAuth, got[0].Reason)
		assert.Equal(t, metrics.DropTarget{Kind: metrics.EndpointMain, Host: host}, got[0].Target)
	}

	t.Run("destination", func(t *testing.T) {
		metrics.ResetDroppedLogsForTest()
		t.Cleanup(metrics.ResetDroppedLogsForTest)

		server := NewTestServer(http.StatusUnauthorized, configmock.New(t))
		defer server.Stop()
		input, output := make(chan *message.Payload), make(chan *message.Payload)
		server.Destination.Start(input, output, nil)
		send := func() {
			input <- payload()
			<-output
		}

		send()
		assertStillRefused(t, server.Destination.host)
		server.ChangeStatus(http.StatusNotModified)
		send()
		assertStillRefused(t, server.Destination.host)
		server.ChangeStatus(http.StatusOK)
		send()
		assert.Empty(t, metrics.DroppedLogsSnapshot(), "a 2xx ends the refusal")
	})

	t.Run("blocking destination", func(t *testing.T) {
		metrics.ResetDroppedLogsForTest()
		t.Cleanup(metrics.ResetDroppedLogsForTest)

		cfg := configmock.New(t)
		server := NewTestServer(http.StatusUnauthorized, cfg)
		defer server.Stop()
		blocking := NewBlockingDestination(server.Endpoint, JSONContentType, client.NewNoopDestinationMetadata(), cfg)

		require.Error(t, blocking.Send(context.Background(), payload()))
		assertStillRefused(t, blocking.destination.host)
		server.ChangeStatus(http.StatusNotModified)
		require.NoError(t, blocking.Send(context.Background(), payload()))
		assertStillRefused(t, blocking.destination.host)
		server.ChangeStatus(http.StatusOK)
		require.NoError(t, blocking.Send(context.Background(), payload()))
		assert.Empty(t, metrics.DroppedLogsSnapshot(), "a 2xx ends the refusal")
	})
}

// A rejected payload is attributed per source and service, under the reason the
// intake gave, while event-platform messages riding the same code path are not.
func TestPermanentErrorRecordsDroppedLogs(t *testing.T) {
	tests := []struct {
		code int
		want metrics.DropReason
	}{
		{http.StatusForbidden, metrics.DropReasonAuth},
		{http.StatusRequestEntityTooLarge, metrics.DropReasonTooLarge},
		{http.StatusBadRequest, metrics.DropReasonMalformed},
	}
	for _, tc := range tests {
		t.Run(http.StatusText(tc.code), func(t *testing.T) {
			metrics.ResetDroppedLogsForTest()
			t.Cleanup(metrics.ResetDroppedLogsForTest)

			server := NewTestServer(tc.code, configmock.New(t))
			defer server.Stop()
			input, output := make(chan *message.Payload), make(chan *message.Payload)
			server.Destination.Start(input, output, nil)

			input <- &message.Payload{
				MessageMetas: []*message.MessageMetadata{
					logLine("nginx", "web", 100),
					logLine("nginx", "web", 50),
					logLine("redis", "cache", 10),
					{RawDataLen: 999}, // an event-platform message: no Origin
				},
				Encoded: []byte("payload"),
			}
			<-output

			got := metrics.DroppedLogsSnapshot()
			require.Len(t, got, 2)
			assert.Equal(t, "nginx", got[0].Source)
			assert.Equal(t, int64(2), got[0].Logs)
			assert.Equal(t, int64(150), got[0].Bytes)
			assert.Equal(t, tc.want, got[0].Reason)
			assert.Equal(t, metrics.DropTarget{Kind: metrics.EndpointMain, Host: server.Destination.host}, got[0].Target)
			assert.Equal(t, "redis", got[1].Source)
		})
	}
}

// With endpoint filtering on, a permanent rejection goes to the terminal-loss
// channel instead of the output. Those logs are still lost, so they must still count.
func TestTerminalLossStillRecordsDroppedLogs(t *testing.T) {
	metrics.ResetDroppedLogsForTest()
	t.Cleanup(metrics.ResetDroppedLogsForTest)

	server := NewTestServer(http.StatusForbidden, configmock.New(t))
	defer server.Stop()
	terminalLoss := make(chan *message.Payload, 1)
	server.Destination.SetTerminalLossOutput(terminalLoss)
	input, output := make(chan *message.Payload), make(chan *message.Payload, 1)
	server.Destination.Start(input, output, nil)

	input <- &message.Payload{MessageMetas: []*message.MessageMetadata{logLine("nginx", "web", 100)}, Encoded: []byte("payload")}
	<-terminalLoss

	got := metrics.DroppedLogsSnapshot()
	require.Len(t, got, 1)
	assert.Equal(t, "nginx", got[0].Source)
	assert.Equal(t, int64(1), got[0].Logs)
	assert.Equal(t, metrics.DropReasonAuth, got[0].Reason)
	assert.Empty(t, output, "a rejected payload is reported as lost, not delivered")
}

// Retryable errors on a reliable destination block and retry; nothing is lost yet.
func TestRetriedPayloadIsNotRecorded(t *testing.T) {
	metrics.ResetDroppedLogsForTest()
	t.Cleanup(metrics.ResetDroppedLogsForTest)

	respondChan := make(chan int)
	server := NewTestServerWithOptions(http.StatusServiceUnavailable, 1, true, respondChan, configmock.New(t))
	input, output := make(chan *message.Payload), make(chan *message.Payload)
	isRetrying := make(chan bool, 1)
	server.Destination.Start(input, output, isRetrying)

	input <- &message.Payload{MessageMetas: []*message.MessageMetadata{logLine("nginx", "web", 10)}, Encoded: []byte("p")}
	// Two responses guarantee the destination is in its retry loop.
	<-respondChan
	<-respondChan
	require.True(t, <-isRetrying)

	assert.Empty(t, metrics.DroppedLogsSnapshot())

	server.ChangeStatus(http.StatusOK)
	// Drain the retries still in flight.
	for {
		if (<-respondChan) == http.StatusOK {
			break
		}
	}
	<-output
	assert.False(t, <-isRetrying)
	assert.Empty(t, metrics.DroppedLogsSnapshot(), "a payload delivered after retries was never lost")
	server.Stop()
}

// BlockingDestination (the OTel sync sender) records the same refusals as the
// send loop and ends them on the next accepted payload. A retryable error is the
// caller's to retry, so nothing is lost yet.
func TestBlockingDestinationRecordsDroppedLogs(t *testing.T) {
	metrics.ResetDroppedLogsForTest()
	t.Cleanup(metrics.ResetDroppedLogsForTest)

	cfg := configmock.New(t)
	server := NewTestServerWithOptions(http.StatusRequestEntityTooLarge, 1, true, nil, cfg)
	defer server.Stop()
	d := NewBlockingDestination(server.Endpoint, JSONContentType, client.NewNoopDestinationMetadata(), cfg)
	send := func() error {
		return d.Send(context.Background(), &message.Payload{MessageMetas: []*message.MessageMetadata{logLine("nginx", "web", 10)}, Encoded: []byte("p")})
	}

	require.Error(t, send())
	got := metrics.DroppedLogsSnapshot()
	require.Len(t, got, 1)
	assert.Equal(t, metrics.DropReasonTooLarge, got[0].Reason)
	assert.Equal(t, metrics.EndpointMain, got[0].Target.Kind)

	server.ChangeStatus(http.StatusServiceUnavailable)
	require.Error(t, send())
	assert.Len(t, metrics.DroppedLogsSnapshot(), 1, "a retryable error records nothing")

	server.ChangeStatus(http.StatusOK)
	require.NoError(t, send())
	assert.Empty(t, metrics.DroppedLogsSnapshot(), "the endpoint accepted logs again")
}

// No API key will ever arrive (a delegated-auth directive in a setting nothing
// writes back): a reliable destination drops the payload without acking it, and
// an unreliable one drops its copy. Both are lost logs, reported as auth.
func TestNoCredentialRecordsDroppedLogs(t *testing.T) {
	for _, reliable := range []bool{true, false} {
		t.Run(fmt.Sprintf("reliable=%t", reliable), func(t *testing.T) {
			metrics.ResetDroppedLogsForTest()
			t.Cleanup(metrics.ResetDroppedLogsForTest)

			server := NewTestServerWithOptions(http.StatusOK, 1, reliable, nil, configmock.New(t))
			defer server.Stop()
			server.Destination.endpoint = config.NewEndpoint("DELA[some-org-uuid, aws]", "unregistered.additional_endpoints",
				server.Endpoint.Host, server.Endpoint.Port, config.EmptyPathPrefix, false)

			payload := &message.Payload{MessageMetas: []*message.MessageMetadata{logLine("nginx", "web", 10)}, Encoded: []byte("p")}
			server.Destination.sendAndRetry(payload, make(chan *message.Payload, 1), make(chan bool, 1))

			got := metrics.DroppedLogsSnapshot()
			require.Len(t, got, 1)
			assert.Equal(t, metrics.DropReasonAuth, got[0].Reason)
			assert.Equal(t, int64(1), got[0].Logs)
		})
	}
}

// Every HTTP destination names itself in the dropped-logs issue; the sender does
// not record drops for one that can't.
var (
	_ interface{ DropTarget() metrics.DropTarget } = (*Destination)(nil)
	_ interface{ DropTarget() metrics.DropTarget } = (*SyncDestination)(nil)
)
