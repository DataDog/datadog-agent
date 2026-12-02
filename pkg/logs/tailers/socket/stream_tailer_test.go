// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package socket

import (
	"fmt"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/decoder"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

const testFrameSize = 4096

func recvMsg(t *testing.T, ch <-chan *message.Message) *message.Message {
	t.Helper()
	select {
	case msg := <-ch:
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for message")
		return nil
	}
}

// ---------------------------------------------------------------------------
// Unstructured format tests
// ---------------------------------------------------------------------------

func TestStreamTailer_Unstructured_BasicMessages(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()

	source := sources.NewLogSource("test", &config.LogsConfig{})
	outputChan := make(chan *message.Message, 10)

	tailer := NewStreamTailer(source, serverConn, outputChan, testFrameSize, 0, "", nil)
	tailer.Start()

	clientConn.Write([]byte("foo\n"))
	msg := recvMsg(t, outputChan)
	assert.Equal(t, "foo", string(msg.GetContent()))

	clientConn.Write([]byte("bar\nboo\n"))
	msg = recvMsg(t, outputChan)
	assert.Equal(t, "bar", string(msg.GetContent()))
	msg = recvMsg(t, outputChan)
	assert.Equal(t, "boo", string(msg.GetContent()))

	clientConn.Close()
	tailer.Stop()
}

func TestStreamTailer_Unstructured_ConnectionCloseCleansUp(t *testing.T) {
	t.Helper()
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()

	source := sources.NewLogSource("test", &config.LogsConfig{})
	outputChan := make(chan *message.Message, 10)

	tailer := NewStreamTailer(source, serverConn, outputChan, testFrameSize, 0, "", nil)
	tailer.Start()

	// Close client side, tailer should stop gracefully.
	clientConn.Close()

	// Give the tailer a moment to observe EOF and shut down.
	time.Sleep(100 * time.Millisecond)
	tailer.Stop()
}

func TestStreamTailer_OnDoneCallbackFires(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()

	source := sources.NewLogSource("test", &config.LogsConfig{})
	outputChan := make(chan *message.Message, 10)

	tailer := NewStreamTailer(source, serverConn, outputChan, testFrameSize, 0, "", nil)

	done := make(chan struct{})
	tailer.SetOnDone(func() { close(done) })
	tailer.Start()

	clientConn.Close()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("onDone callback was not invoked after connection close")
	}

	tailer.Stop()
}

func TestStreamTailer_Unstructured_SourceHostTag(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()

	logsConfig := &config.LogsConfig{
		Tags: []string{"test:tag"},
	}
	source := sources.NewLogSource("test-source", logsConfig)
	outputChan := make(chan *message.Message, 10)

	tailer := NewStreamTailer(source, serverConn, outputChan, testFrameSize, 0, "192.168.1.100", nil)
	tailer.Start()

	clientConn.Write([]byte("foo\n"))
	msg := recvMsg(t, outputChan)
	assert.Contains(t, msg.Origin.Tags(), "source_host:192.168.1.100")

	clientConn.Close()
	tailer.Stop()
}

func TestStreamTailer_Unstructured_SourceHostTagFlagDisabled(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.BindEnvAndSetDefault("logs_config.use_sourcehost_tag", false)

	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()

	logsConfig := &config.LogsConfig{
		Tags: []string{"test:tag"},
	}
	source := sources.NewLogSource("test-source", logsConfig)
	outputChan := make(chan *message.Message, 10)

	// Even though sourceHostAddr is set, the tag should not appear when disabled.
	tailer := NewStreamTailer(source, serverConn, outputChan, testFrameSize, 0, "192.168.1.100", nil)
	tailer.Start()

	clientConn.Write([]byte("foo\n"))
	msg := recvMsg(t, outputChan)
	assert.NotContains(t, msg.Origin.Tags(), "source_host:192.168.1.100",
		"source_host tag should not be added when flag is disabled")

	clientConn.Close()
	tailer.Stop()
}

// ---------------------------------------------------------------------------
// Syslog format tests (migrated from syslog_stream_tailer_test.go)
// ---------------------------------------------------------------------------

// newSyslogTestSource builds a syslog log source with attribute parsing enabled
// so the syslog parser runs (it is gated off by default).
func newSyslogTestSource() *sources.LogSource {
	attrOn := true
	return sources.NewLogSource("test-syslog", &config.LogsConfig{Format: config.SyslogFormat, AttributeParsing: &attrOn})
}

func TestStreamTailer_Syslog_NonTransparent(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()

	source := newSyslogTestSource()
	outputChan := make(chan *message.Message, 10)

	tailer := NewStreamTailer(source, serverConn, outputChan, testFrameSize, 0, "", nil)
	tailer.Start()

	clientConn.Write([]byte("<14>1 2003-10-11T22:14:15.003Z myhost myapp - - - Hello world\n"))
	clientConn.Write([]byte("<11>1 2003-10-11T22:14:16.003Z myhost otherapp - - - Error occurred\n"))

	msg := recvMsg(t, outputChan)
	assert.Equal(t, message.StateStructured, msg.State)
	assert.Equal(t, "<14>1 2003-10-11T22:14:15.003Z myhost myapp - - - Hello world", string(msg.GetContent()))
	assert.Equal(t, message.StatusInfo, msg.Status)

	msg = recvMsg(t, outputChan)
	assert.Equal(t, "<11>1 2003-10-11T22:14:16.003Z myhost otherapp - - - Error occurred", string(msg.GetContent()))
	assert.Equal(t, message.StatusError, msg.Status)

	clientConn.Close()
	tailer.Stop()
}

func TestStreamTailer_Syslog_OctetCounted(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()

	source := newSyslogTestSource()
	outputChan := make(chan *message.Message, 10)

	tailer := NewStreamTailer(source, serverConn, outputChan, testFrameSize, 0, "", nil)
	tailer.Start()

	syslogMsg := "<14>1 2003-10-11T22:14:15.003Z h app - - - Hi"
	frame := []byte(fmt.Sprintf("%d %s", len(syslogMsg), syslogMsg))
	clientConn.Write(frame)

	msg := recvMsg(t, outputChan)
	assert.Equal(t, message.StateStructured, msg.State)
	assert.Equal(t, "<14>1 2003-10-11T22:14:15.003Z h app - - - Hi", string(msg.GetContent()))

	clientConn.Close()
	tailer.Stop()
}

func TestStreamTailer_Syslog_NULFraming(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()

	source := newSyslogTestSource()
	outputChan := make(chan *message.Message, 10)

	tailer := NewStreamTailer(source, serverConn, outputChan, testFrameSize, 0, "", nil)
	tailer.Start()

	clientConn.Write([]byte("<14>1 2003-10-11T22:14:15.003Z myhost myapp - - - NUL hello\x00"))
	clientConn.Write([]byte("<11>1 2003-10-11T22:14:16.003Z myhost otherapp - - - NUL world\x00"))

	msg := recvMsg(t, outputChan)
	assert.Equal(t, message.StateStructured, msg.State)
	assert.Equal(t, "<14>1 2003-10-11T22:14:15.003Z myhost myapp - - - NUL hello", string(msg.GetContent()))
	assert.Equal(t, message.StatusInfo, msg.Status)

	msg = recvMsg(t, outputChan)
	assert.Equal(t, "<11>1 2003-10-11T22:14:16.003Z myhost otherapp - - - NUL world", string(msg.GetContent()))
	assert.Equal(t, message.StatusError, msg.Status)

	clientConn.Close()
	tailer.Stop()
}

// ---------------------------------------------------------------------------
// AGNTLOG-434: connect-send-close-per-message framing
// ---------------------------------------------------------------------------
//
// Some forwarders frame each message as its own TCP connection: connect,
// write a single message *without* a trailing newline/delimiter, then close.
// These tests verify the agent receives the message via the decoder's
// end-of-stream flush rather than dropping it on EOF.

func TestStreamTailer_Unstructured_NoTrailingNewlineOnClose(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()

	source := sources.NewLogSource("test", &config.LogsConfig{})
	outputChan := make(chan *message.Message, 10)

	tailer := NewStreamTailer(source, serverConn, outputChan, testFrameSize, 0, "", nil)
	tailer.Start()

	// Customer behaviour: connect, send a single message with no trailing
	// newline, then close the connection.
	clientConn.Write([]byte("orphan-message"))
	clientConn.Close()

	msg := recvMsg(t, outputChan)
	assert.Equal(t, "orphan-message", string(msg.GetContent()))

	tailer.Stop()
}

func TestStreamTailer_Syslog_NonTransparent_NoTrailerOnClose(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()

	source := newSyslogTestSource()
	outputChan := make(chan *message.Message, 10)

	tailer := NewStreamTailer(source, serverConn, outputChan, testFrameSize, 0, "", nil)
	tailer.Start()

	// Non-transparent syslog framing without a trailing LF — the message
	// boundary is the connection close itself.
	clientConn.Write([]byte("<14>1 2003-10-11T22:14:15.003Z myhost myapp - - - one-shot message"))
	clientConn.Close()

	msg := recvMsg(t, outputChan)
	assert.Equal(t, message.StateStructured, msg.State)
	assert.Equal(t, "<14>1 2003-10-11T22:14:15.003Z myhost myapp - - - one-shot message", string(msg.GetContent()))

	tailer.Stop()
}

func TestStreamTailer_Syslog_NoSourceServiceOverride(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()

	source := newSyslogTestSource()
	outputChan := make(chan *message.Message, 10)

	tailer := NewStreamTailer(source, serverConn, outputChan, testFrameSize, 0, "", nil)
	tailer.Start()

	clientConn.Write([]byte("<14>1 2003-10-11T22:14:15.003Z myhost myapp - - - hello\n"))

	msg := recvMsg(t, outputChan)
	assert.Empty(t, msg.Origin.Source(), "syslog parser should not override source directly")
	assert.Empty(t, msg.Origin.Service(), "syslog parser should not override service")

	clientConn.Close()
	tailer.Stop()
}

func TestStreamTailer_Syslog_AttributeParsingDisabled(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()

	// attribute_parsing explicitly disabled: the decoder installs the noop
	// parser, so syslog lines pass through raw and unstructured even though the
	// source format is syslog.
	attrOff := false
	source := sources.NewLogSource("test-syslog", &config.LogsConfig{Format: config.SyslogFormat, AttributeParsing: &attrOff})
	outputChan := make(chan *message.Message, 10)

	tailer := NewStreamTailer(source, serverConn, outputChan, testFrameSize, 0, "", nil)
	tailer.Start()

	clientConn.Write([]byte("<14>1 2003-10-11T22:14:15.003Z myhost myapp - - - Hello world\n"))

	msg := recvMsg(t, outputChan)
	assert.Equal(t, message.StateUnstructured, msg.State)
	assert.Equal(t, "<14>1 2003-10-11T22:14:15.003Z myhost myapp - - - Hello world", string(msg.GetContent()))

	clientConn.Close()
	tailer.Stop()
}

func TestStreamTailerSuppressesSampledCheckpoint(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	enabled, disabled, rate, burst, threshold := true, false, 0.0, 1.0, 1.0
	source := sources.NewLogSource("socket-checkpoint", &config.LogsConfig{
		AutoMultiLine: &disabled,
		ExperimentalAdaptiveSampling: &config.SourceAdaptiveSamplingOptions{
			Enabled:        &enabled,
			RateLimit:      &rate,
			BurstSize:      &burst,
			MatchThreshold: &threshold,
			Include:        []*config.AdaptiveSamplingRule{{Regex: "^repeat$"}},
		},
	})
	output := make(chan *message.Message, 4)
	tailer := NewStreamTailer(source, server, output, testFrameSize, 0, "", nil)
	tailer.Start()
	_, err := client.Write([]byte("repeat\nrepeat\nkept after drop\n"))
	require.NoError(t, err)
	require.NoError(t, client.Close())
	<-tailer.done
	require.EqualValues(t, 3, tailer.decoder.GetLineCount())
	require.Len(t, output, 2)
	require.Equal(t, "repeat", string((<-output).GetContent()))
	require.Equal(t, "kept after drop", string((<-output).GetContent()))
}

func TestSocketForwardersSuppressCheckpointOnly(t *testing.T) {
	for _, mode := range []string{"stream", "datagram"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				source := sources.NewLogSource("socket-checkpoint", &config.LogsConfig{})
				output := make(chan *message.Message, 3)
				monitor := metrics.NewTelemetryPipelineMonitor()
				capacity := monitor.GetCapacityMonitor("checkpoint-socket", mode)
				d := decoder.NewMockDecoder()
				marker := message.NewCheckpointOnlyMessage(17)
				d.OutputChan() <- marker
				kept := message.NewMessage([]byte("kept"), nil, message.StatusInfo, 0)
				d.OutputChan() <- kept
				close(d.OutputChan())
				done := make(chan struct{})
				if mode == "stream" {
					(&StreamTailer{source: source, outputChan: output, decoder: d, done: done, capacityMonitor: capacity}).forwardMessages()
				} else {
					(&DatagramTailer{source: source, outputChan: output, decoder: d, done: done, capacityMonitor: capacity}).forwardMessages()
				}
				require.Len(t, output, 1)
				require.Same(t, kept, <-output)
				require.Same(t, source, kept.Origin.LogSource)
				require.Nil(t, marker.Origin)
				<-time.After(time.Second) // advance only the synctest capacity ticker
				capacity.AddEgress(&message.Payload{})
				s := monitor.Snapshots()
				require.Len(t, s, 1)
				require.EqualValues(t, 1, s[0].RawItems)
				require.Equal(t, kept.Size(), s[0].RawBytes)
			})
		})
	}
}
