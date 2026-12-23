// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package interp

import (
	"context"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTelemetrySpanLimitIsConcurrentSafe(t *testing.T) {
	previous := telemetrySpansStarted.Swap(maxTelemetrySpans - 1)
	t.Cleanup(func() { telemetrySpansStarted.Store(previous) })

	ctx := context.Background()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			<-start
			span, _ := startTelemetrySpan(ctx, "test")
			span.Finish(nil)
		})
	}
	close(start)
	wg.Wait()

	assert.Equal(t, uint64(maxTelemetrySpans), telemetrySpansStarted.Load())
}

func TestRunContinuesAfterTelemetrySpanLimit(t *testing.T) {
	previous := telemetrySpansStarted.Swap(maxTelemetrySpans)
	t.Cleanup(func() { telemetrySpansStarted.Store(previous) })

	runner, err := New(allowAllCommandsOpt())
	require.NoError(t, err)
	t.Cleanup(func() { runner.Close() })

	require.NoError(t, runner.Run(context.Background(), parseScript(t, "true")))
	assert.Equal(t, uint64(maxTelemetrySpans), telemetrySpansStarted.Load())
}

func TestTruncateTelemetryTag(t *testing.T) {
	assert.Equal(t, "echo hi", truncateTelemetryTag("echo hi", 16))
	assert.Equal(t, "echo hi", truncateTelemetryTag("echo hi", 7))
	assert.Equal(t, "echo"+telemetryTruncatedMark, truncateTelemetryTag("echo hi", 4))
	assert.Equal(t, telemetryTruncatedMark, truncateTelemetryTag("echo hi", 0))

	// "é" is two bytes; a limit landing inside it backs off to the rune start.
	got := truncateTelemetryTag("aé", 2)
	assert.Equal(t, "a"+telemetryTruncatedMark, got)
	assert.True(t, utf8.ValidString(got))
}

func TestTruncateTelemetryTagDoesNotShareMemory(t *testing.T) {
	short := strings.Repeat("x", 8)
	long := strings.Repeat("x", 1<<16)
	for _, text := range []string{short, long} {
		got := truncateTelemetryTag(text, 1024)
		start := uintptr(unsafe.Pointer(unsafe.StringData(text)))
		gotStart := uintptr(unsafe.Pointer(unsafe.StringData(got)))
		assert.False(t, gotStart >= start && gotStart < start+uintptr(len(text)),
			"the tag must not keep the original string's memory reachable")
	}
}

func TestRunCommandTag(t *testing.T) {
	short := "curl --password=hunter2 https://example.com"
	// "echo hi " is 8 bytes: words ends 8 bytes before the limit, and fewerWords 16.
	words := strings.Repeat("echo hi ", maxRunCommandTagBytes/8-1)
	fewerWords := strings.Repeat("echo hi ", maxRunCommandTagBytes/8-2)
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "text within the limit",
			in:   short,
			want: truncateTelemetryTag(scrubCommandText(short), maxRunCommandTagBytes),
		},
		{
			name: "first token the limit splits",
			in:   strings.Repeat("x", maxRunCommandTagBytes+1),
			want: telemetryTruncatedMark,
		},
		{
			name: "bare value the limit splits",
			in:   words + "--password=hunter2",
			want: words + telemetryTruncatedMark,
		},
		{
			// "€" is three bytes: the limit and the byte past it both fall inside it.
			name: "multi-byte rune the limit splits",
			in:   words + "abcdefg€ tail",
			want: words + telemetryTruncatedMark,
		},
		{
			name: "quoted value the limit splits",
			in:   fewerWords + `--secret "top secret value"`,
			want: fewerWords + "--secret " + telemetryTruncatedMark,
		},
		{
			name: "quoted value closed before the limit",
			in:   `echo hi --secret "top secret value" ` + words,
			want: "echo hi --secret " + telemetryTruncatedMark,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, runCommandTag(tt.in))
		})
	}
}

// TestCommandTagCutKeepsNoSecret cuts texts at each byte around secrets of every redacted shape,
// after stray quotes or none, and checks that scrubbing the kept part keeps no part of any secret.
func TestCommandTagCutKeepsNoSecret(t *testing.T) {
	const secret = "Qz0123456789"
	openings := []struct {
		name string
		text string
	}{
		{name: "no quote", text: "echo hi "},
		{name: "stray double quote", text: `echo x"y `},
		{name: "stray single quote", text: "echo it's "},
	}
	shapes := []struct {
		name string
		text string
	}{
		{name: "key equals value", text: "--password=" + secret},
		{name: "flag space value", text: "--token " + secret},
		{name: "double-quoted value", text: `--secret "` + secret + ` with spaces"`},
		{name: "single-quoted value", text: "API_KEY='" + secret + " with spaces'"},
		{name: "url credentials", text: "https://user:" + secret + "@example.com"},
		{name: "basic auth flag", text: "-u admin:" + secret},
		{name: "authorization header", text: "Authorization: Bearer " + secret},
		{name: "jwt", text: secret + "." + secret + "." + secret},
		// Earlier passes remove a quote inside a redacted value, which later passes no longer see.
		{name: "quote in url credentials", text: `--password="` + secret + ` https://u:x"y@example.com with spaces"`},
		{name: "quote in key equals value", text: `--secret '` + secret + ` KEY="x'y" with spaces'`},
	}
	for _, opening := range openings {
		for _, shape := range shapes {
			t.Run(opening.name+"/"+shape.name, func(t *testing.T) {
				text := opening.text + shape.text + " echo hi"
				require.NotContains(t, scrubCommandText(text), "Qz")
				for limit := len(opening.text); limit < len(text); limit++ {
					cut := commandTagCut(text, limit)
					require.LessOrEqual(t, cut, limit)
					require.NotContains(t, scrubCommandText(text[:cut]), "Qz", "limit %d", limit)
				}
			})
		}
	}
}

func TestCommandFlagsTag(t *testing.T) {
	assert.Equal(t, "", commandFlagsTag(nil))
	assert.Equal(t, ",-n,--file,", commandFlagsTag([]string{"-n", "--file"}))
	assert.Equal(t, "", commandFlagsTag([]string{"--" + strings.Repeat("a", maxCommandFlagsTagBytes)}))

	many := make([]string, 1000)
	for i := range many {
		many[i] = "--flag"
	}
	got := commandFlagsTag(many)
	assert.LessOrEqual(t, len(got), maxCommandFlagsTagBytes)
	assert.Equal(t, strings.Repeat(",--flag", strings.Count(got, "--flag"))+",", got)
}

// TestCommandFlagsTagExactFit covers a flag list whose complete value is
// exactly maxCommandFlagsTagBytes: the last flag must be kept, and one more
// byte must drop it.
func TestCommandFlagsTagExactFit(t *testing.T) {
	flags := make([]string, 0, 341)
	for range 340 {
		flags = append(flags, "-e")
	}
	flags = append(flags, "-n")
	want := strings.Repeat(",-e", 340) + ",-n,"
	require.Len(t, want, maxCommandFlagsTagBytes)
	assert.Equal(t, want, commandFlagsTag(flags))

	flags[len(flags)-1] = "-nn"
	assert.Equal(t, strings.Repeat(",-e", 340)+",", commandFlagsTag(flags))
}

// BenchmarkRunCommandTagQuotedValues measures the tag of a command over the limit full of quoted
// values after sensitive keys, the worst case of commandTagCut.
func BenchmarkRunCommandTagQuotedValues(b *testing.B) {
	text := strings.Repeat(`pwd=" `, maxRunCommandTagBytes/6+1)
	for b.Loop() {
		runCommandTag(text)
	}
}
