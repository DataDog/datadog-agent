// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package message

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

func TestMessage(t *testing.T) {

	message := NewMessage([]byte("hello"), nil, "", 0)
	assert.Equal(t, "hello", string(message.GetContent()))

	message.SetContent([]byte("world"))
	assert.Equal(t, "world", string(message.GetContent()))
	assert.Equal(t, StatusInfo, message.GetStatus())
}

func TestRawDataLenForCheckpoint(t *testing.T) {
	msg := NewMessage([]byte("hello"), nil, "", 0)
	assert.Equal(t, msg.RawDataLen, msg.RawDataLenForCheckpoint())

	msg.SetRawDataLenForCheckpoint(0)
	assert.Zero(t, msg.RawDataLenForCheckpoint())
	assert.Equal(t, len("hello"), msg.RawDataLen)

	msg.SetRawDataLenForCheckpoint(42)
	assert.Equal(t, 42, msg.RawDataLenForCheckpoint())
}

func TestLogTimestamp(t *testing.T) {
	const containerTS = "2000-01-01T00:00:00.123456789Z"
	parsedContainerTS, err := time.Parse(time.RFC3339Nano, containerTS)
	require.NoError(t, err)
	ingested := time.Date(2001, 2, 3, 4, 5, 6, 7, time.UTC)

	t.Run("serverless timestamp wins", func(t *testing.T) {
		fixed := time.Date(2024, 3, 1, 12, 0, 0, 0, time.UTC)
		msg := NewMessage([]byte("a"), nil, "", ingested.UnixNano())
		msg.ServerlessExtra.Timestamp = fixed
		msg.ParsingExtra.Timestamp = containerTS
		assert.Equal(t, fixed, msg.LogTimestamp(true))
	})

	t.Run("container timestamp when enabled", func(t *testing.T) {
		msg := NewMessage([]byte("a"), nil, "", ingested.UnixNano())
		msg.ParsingExtra.Timestamp = containerTS
		assert.Equal(t, parsedContainerTS, msg.LogTimestamp(true))
	})

	t.Run("ingestion timestamp when the container timestamp is disabled or unparseable", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			ts        string
			container bool
		}{
			{"disabled", containerTS, false},
			{"unparseable", "not-a-timestamp", true},
			{"absent", "", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				msg := NewMessage([]byte("a"), nil, "", ingested.UnixNano())
				msg.ParsingExtra.Timestamp = tc.ts
				ts := msg.LogTimestamp(tc.container)
				assert.Equal(t, ingested, ts)
				assert.Equal(t, time.UTC, ts.Location())
			})
		}
	})

	t.Run("current time when the ingestion timestamp is not positive", func(t *testing.T) {
		for _, ingestion := range []int64{0, time.Time{}.UnixNano()} {
			msg := NewMessage([]byte("a"), nil, "", ingestion)
			before := time.Now()
			ts := msg.LogTimestamp(false)
			after := time.Now()

			assert.Equal(t, time.UTC, ts.Location())
			assert.False(t, ts.Before(before))
			assert.False(t, ts.After(after))
		}
	})
}

func TestHasContent(t *testing.T) {
	t.Run("unstructured with content", func(t *testing.T) {
		msg := NewMessage([]byte("hello"), nil, "", 0)
		assert.True(t, msg.HasContent())
	})

	t.Run("unstructured empty", func(t *testing.T) {
		msg := NewMessage([]byte{}, nil, "", 0)
		assert.False(t, msg.HasContent())
	})

	t.Run("structured with message", func(t *testing.T) {
		sc := &BasicStructuredContent{Data: map[string]interface{}{"message": "hello"}}
		msg := NewStructuredMessage(sc, nil, "", 0)
		assert.True(t, msg.HasContent())
	})

	t.Run("structured with empty message", func(t *testing.T) {
		sc := &BasicStructuredContent{Data: map[string]interface{}{"message": "", "siem": map[string]interface{}{"format": "CEF"}}}
		msg := NewStructuredMessage(sc, nil, "", 0)
		assert.True(t, msg.HasContent())
	})

	t.Run("structured nil content", func(t *testing.T) {
		msg := &Message{MessageContent: MessageContent{State: StateStructured, structuredContent: nil}}
		assert.False(t, msg.HasContent())
	})

	t.Run("rendered with content", func(t *testing.T) {
		msg := NewMessage([]byte("hello"), nil, "", 0)
		msg.SetRendered([]byte(`{"message":"hello"}`))
		assert.True(t, msg.HasContent())
	})

	t.Run("rendered empty", func(t *testing.T) {
		msg := NewMessage(nil, nil, "", 0)
		msg.SetRendered([]byte{})
		assert.False(t, msg.HasContent())
	})
}

func TestGetStructuredAttribute(t *testing.T) {
	t.Run("top-level string", func(t *testing.T) {
		sc := &BasicStructuredContent{Data: map[string]interface{}{"message": "hello"}}
		msg := NewStructuredMessage(sc, nil, "", 0)
		val, ok := msg.GetStructuredAttribute("message")
		assert.True(t, ok)
		assert.Equal(t, "hello", val)
	})

	t.Run("nested dot path", func(t *testing.T) {
		sc := &BasicStructuredContent{Data: map[string]interface{}{
			"siem": map[string]interface{}{
				"device_vendor": "Security",
			},
		}}
		msg := NewStructuredMessage(sc, nil, "", 0)
		val, ok := msg.GetStructuredAttribute("siem.device_vendor")
		assert.True(t, ok)
		assert.Equal(t, "Security", val)
	})

	t.Run("deeply nested", func(t *testing.T) {
		sc := &BasicStructuredContent{Data: map[string]interface{}{
			"a": map[string]interface{}{
				"b": map[string]interface{}{
					"c": "deep",
				},
			},
		}}
		msg := NewStructuredMessage(sc, nil, "", 0)
		val, ok := msg.GetStructuredAttribute("a.b.c")
		assert.True(t, ok)
		assert.Equal(t, "deep", val)
	})

	t.Run("numeric leaf", func(t *testing.T) {
		sc := &BasicStructuredContent{Data: map[string]interface{}{
			"count": float64(42),
		}}
		msg := NewStructuredMessage(sc, nil, "", 0)
		val, ok := msg.GetStructuredAttribute("count")
		assert.True(t, ok)
		assert.Equal(t, "42", val)
	})

	t.Run("missing key returns false", func(t *testing.T) {
		sc := &BasicStructuredContent{Data: map[string]interface{}{"message": "hello"}}
		msg := NewStructuredMessage(sc, nil, "", 0)
		_, ok := msg.GetStructuredAttribute("nonexistent")
		assert.False(t, ok)
	})

	t.Run("missing nested key returns false", func(t *testing.T) {
		sc := &BasicStructuredContent{Data: map[string]interface{}{
			"siem": map[string]interface{}{},
		}}
		msg := NewStructuredMessage(sc, nil, "", 0)
		_, ok := msg.GetStructuredAttribute("siem.device_vendor")
		assert.False(t, ok)
	})

	t.Run("unstructured message returns false", func(t *testing.T) {
		msg := NewMessage([]byte("hello"), nil, "", 0)
		_, ok := msg.GetStructuredAttribute("message")
		assert.False(t, ok)
	})

	t.Run("map leaf returns false", func(t *testing.T) {
		sc := &BasicStructuredContent{Data: map[string]interface{}{
			"siem": map[string]interface{}{
				"nested": map[string]interface{}{"a": "b"},
			},
		}}
		msg := NewStructuredMessage(sc, nil, "", 0)
		_, ok := msg.GetStructuredAttribute("siem.nested")
		assert.False(t, ok)
	})
}

func TestNewPayload(t *testing.T) {
	messages := []*Message{
		NewMessage([]byte("hello"), nil, "", 0),
		NewMessage([]byte("world"), nil, "", 0),
		NewMessage([]byte("test"), nil, "", 0),
	}
	messageMetas := make([]*MessageMetadata, len(messages))
	for i, msg := range messages {
		messageMetas[i] = &msg.MessageMetadata
	}
	encoded := []byte("encoded content")
	encoding := "gzip"
	unencodedSize := 100

	payload := NewPayload(messageMetas, encoded, encoding, unencodedSize)

	// Test basic payload properties
	assert.Equal(t, 3, len(payload.MessageMetas))
	assert.Equal(t, encoded, payload.Encoded)
	assert.Equal(t, encoding, payload.Encoding)
	assert.Equal(t, unencodedSize, payload.UnencodedSize)

	// Test Count method
	assert.Equal(t, int64(3), payload.Count())

	// Test Size method (each message is 5, 5, and 4 bytes respectively)
	assert.Equal(t, int64(14), payload.Size())
}
func TestPayloadPreservesMessageOrder(t *testing.T) {
	messages := []*Message{
		NewMessage([]byte("1"), nil, "", 1),    // datalen = 1
		NewMessage([]byte("22"), nil, "", 2),   // datalen = 2
		NewMessage([]byte("333"), nil, "", 3),  // datalen = 3
		NewMessage([]byte("4444"), nil, "", 4), // datalen = 4
	}
	messageMetas := make([]*MessageMetadata, len(messages))
	for i, msg := range messages {
		messageMetas[i] = &msg.MessageMetadata
	}

	payload := NewPayload(messageMetas, []byte(""), "", 0)

	expectedLengths := []int{1, 2, 3, 4}
	assert.Equal(t, len(expectedLengths), len(payload.MessageMetas), "Should have same number of message metas")

	for i, msg := range messages {
		assert.Equal(t, msg.RawDataLen, payload.MessageMetas[i].RawDataLen, "Message at index %d should have RawDataLen of %d", i, msg.GetContent())
		assert.Equal(t, msg.IngestionTimestamp, payload.MessageMetas[i].IngestionTimestamp, "Message at index %d should have ingestion timestamp %d", i, msg.IngestionTimestamp)
	}
}

func TestPayloadAllowsMessageContentGC(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(1)

	// Create a function to track when our test content gets GC'd
	wasGCd := false
	trackGC := func(_ *[]byte) {
		wasGCd = true
		wg.Done()
	}

	var payload *Payload

	// Create scope to allow message to be GC'd
	func() {
		// Create message with content we want to track
		content := make([]byte, 1000000) // Large enough to be noticeable for GC
		message := NewMessage(content, nil, "", 2)

		// Set up finalizer to track when content is GC'd
		runtime.SetFinalizer(&message.content, trackGC)

		// Create payload from message
		meta := message.MessageMetadata // Copy metadata instead of taking reference
		payload = NewPayload([]*MessageMetadata{&meta}, []byte("encoded"), "", 0)
		message = nil

		// Ensure payload captured metadata
		require.Equal(t, 1, len(payload.MessageMetas))
		require.Equal(t, int64(2), payload.MessageMetas[0].IngestionTimestamp)
	}()

	// Clear any references and force GC
	runtime.GC()

	// Wait for finalizer with timeout
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		assert.True(t, wasGCd, "Message content should have been garbage collected")
	case <-time.After(time.Second):
		t.Fatal("Message content was not garbage collected")
	}

	// Verify payload metadata still intact
	assert.Equal(t, 1, len(payload.MessageMetas))
	assert.Equal(t, int64(2), payload.MessageMetas[0].IngestionTimestamp)
}

func TestSplitEscapedPath(t *testing.T) {
	tests := []struct {
		input string
		want  []string
	}{
		{"syslog.hostname", []string{"syslog", "hostname"}},
		{`syslog.structured_data.my\.org@99999.status`, []string{"syslog", "structured_data", "my.org@99999", "status"}},
		{`a\\b.c`, []string{`a\b`, "c"}},
		{`trailing\`, []string{`trailing\`}},
		{`a\\.b`, []string{`a\`, "b"}},
		{`no_dots`, []string{"no_dots"}},
		{"", []string{""}},
		{`\.`, []string{"."}},
		{`\\`, []string{`\`}},
		{`a.b.c.d`, []string{"a", "b", "c", "d"}},
		{`a\.b\.c.d`, []string{"a.b.c", "d"}},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got := splitEscapedPath(tc.input)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestGetStructuredAttribute_EscapedDotInKey(t *testing.T) {
	t.Run("dotted map key reachable with escape", func(t *testing.T) {
		sc := &BasicStructuredContent{Data: map[string]interface{}{
			"syslog": map[string]interface{}{
				"structured_data": map[string]interface{}{
					"my.org@99999": map[string]interface{}{
						"status": "ok",
					},
				},
			},
		}}
		msg := NewStructuredMessage(sc, nil, "", 0)
		val, ok := msg.GetStructuredAttribute(`syslog.structured_data.my\.org@99999.status`)
		assert.True(t, ok)
		assert.Equal(t, "ok", val)
	})

	t.Run("unescaped dot in dotted key fails", func(t *testing.T) {
		sc := &BasicStructuredContent{Data: map[string]interface{}{
			"syslog": map[string]interface{}{
				"structured_data": map[string]interface{}{
					"my.org@99999": map[string]interface{}{
						"status": "ok",
					},
				},
			},
		}}
		msg := NewStructuredMessage(sc, nil, "", 0)
		_, ok := msg.GetStructuredAttribute("syslog.structured_data.my.org@99999.status")
		assert.False(t, ok)
	})

	t.Run("escaped backslash in path", func(t *testing.T) {
		sc := &BasicStructuredContent{Data: map[string]interface{}{
			`back\slash`: "found",
		}}
		msg := NewStructuredMessage(sc, nil, "", 0)
		val, ok := msg.GetStructuredAttribute(`back\\slash`)
		assert.True(t, ok)
		assert.Equal(t, "found", val)
	})
}

func TestRoutingBarrierMetadataCopiesPreserveValues(t *testing.T) {
	var original MessageMetadata
	require.Nil(t, original.RoutingBarrier())
	require.Nil(t, original.RoutingBarrierContext())
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()
	secondCtx, cancelSecond := context.WithCancel(context.Background())
	defer cancelSecond()
	firstDone, secondDone := make(chan struct{}), make(chan struct{})
	// Both setters must preserve the other value, regardless of setter order.
	original.SetRoutingBarrierContext(firstCtx)
	original.SetRoutingBarrier(firstDone)
	snapshot := original
	original.SetRoutingBarrierContext(secondCtx)
	require.Equal(t, firstDone, original.RoutingBarrier())
	original.SetRoutingBarrier(secondDone)
	require.Equal(t, firstDone, snapshot.RoutingBarrier())
	require.Same(t, firstCtx, snapshot.RoutingBarrierContext())
	require.Equal(t, secondDone, original.RoutingBarrier())
	require.Same(t, secondCtx, original.RoutingBarrierContext())
	snapshot.SetRoutingBarrier(nil)
	require.Same(t, firstCtx, snapshot.RoutingBarrierContext())
}

func TestRecordProcessingRuleFailure(t *testing.T) {
	source := sources.NewLogSource("nginx", &config.LogsConfig{})
	msg := NewMessage([]byte("hello"), NewOrigin(source), "", 0)

	assert.EqualValues(t, 1, msg.RecordProcessingRuleFailure("mask_sequences", "mask_password", "not JSON", "dropped"))
	assert.EqualValues(t, 2, msg.RecordProcessingRuleFailure("mask_sequences", "mask_password", "not JSON", "dropped"))
	assert.EqualValues(t, 1, msg.RecordProcessingRuleFailure("include_at_match", "keep", "not JSON", "skipped"))

	assert.EqualValues(t, 2, source.ProcessingInfo.GetFailureCount("mask_sequences:mask_password", "not JSON", "dropped"))
	assert.EqualValues(t, 1, source.ProcessingInfo.GetFailureCount("include_at_match:keep", "not JSON", "skipped"))
	// A failure is not an application of the rule.
	assert.EqualValues(t, 0, source.ProcessingInfo.GetCount("mask_sequences:mask_password"))
	assert.Equal(t, []string{
		"Rule [include_at_match:keep] could not run on 1 log(s): not JSON (skipped)",
		"Rule [mask_sequences:mask_password] could not run on 2 log(s): not JSON (dropped)",
	}, source.ProcessingInfo.Info())

	// Without a source there is nothing to record on, as for RecordProcessingRule.
	assert.NotPanics(t, func() {
		assert.Zero(t, NewMessage([]byte("hello"), nil, "", 0).RecordProcessingRuleFailure("mask_sequences", "m", "not JSON", "dropped"))
		assert.Zero(t, NewMessage([]byte("hello"), &Origin{}, "", 0).RecordProcessingRuleFailure("mask_sequences", "m", "not JSON", "dropped"))
	})
}
