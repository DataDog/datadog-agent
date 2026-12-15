// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package obfuscate

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// redisCorpus holds the Redis obfuscation test cases. libdatadog's Rust obfuscator
// (libdd-trace-obfuscation) checks its output against a copy of this file, so add
// new cases here rather than in Go code. See testdata/README.md for the format.
//
//go:embed testdata/redis_obfuscation.jsonl
var redisCorpus []byte

// redisCorpusCase is one line of testdata/redis_obfuscation.jsonl.
type redisCorpusCase struct {
	// Fn is the function under test: "quantize" (QuantizeRedisString),
	// "obfuscate" (ObfuscateRedisString) or "remove_all_args" (RemoveAllRedisArgs).
	Fn string `json:"fn"`
	// In is the Redis command passed to Fn.
	In string `json:"in"`
	// Out is what Fn must return.
	Out string `json:"out"`
	// line is the case's 1-based line number in the corpus file.
	line int
}

var redisCorpusFns = map[string]func(*Obfuscator, string) string{
	"quantize":        (*Obfuscator).QuantizeRedisString,
	"obfuscate":       (*Obfuscator).ObfuscateRedisString,
	"remove_all_args": (*Obfuscator).RemoveAllRedisArgs,
}

// loadRedisCorpus parses the embedded corpus and fails the test on any malformed
// line, unknown field or unknown function, so a bad edit can't silently drop cases.
func loadRedisCorpus(t *testing.T) []redisCorpusCase {
	t.Helper()
	var cases []redisCorpusCase
	sc := bufio.NewScanner(bytes.NewReader(redisCorpus))
	sc.Buffer(nil, 1<<20)
	for line := 1; sc.Scan(); line++ {
		dec := json.NewDecoder(bytes.NewReader(sc.Bytes()))
		dec.DisallowUnknownFields()
		var c redisCorpusCase
		require.NoError(t, dec.Decode(&c), "testdata/redis_obfuscation.jsonl:%d", line)
		require.Contains(t, redisCorpusFns, c.Fn, "testdata/redis_obfuscation.jsonl:%d: unknown fn", line)
		c.line = line
		cases = append(cases, c)
	}
	require.NoError(t, sc.Err())
	require.NotEmpty(t, cases)
	return cases
}

func runRedisCorpus(t *testing.T, fn string) {
	o := NewObfuscator(Config{})
	ran := 0
	for _, c := range loadRedisCorpus(t) {
		if c.Fn != fn {
			continue
		}
		ran++
		t.Run("line_"+strconv.Itoa(c.line), func(t *testing.T) {
			assert.Equal(t, c.Out, redisCorpusFns[fn](o, c.In), c.In)
		})
	}
	require.NotZero(t, ran, "no %q cases in testdata/redis_obfuscation.jsonl", fn)
}

func TestRedisQuantizer(t *testing.T) { runRedisCorpus(t, "quantize") }

func TestRedisObfuscator(t *testing.T) { runRedisCorpus(t, "obfuscate") }

func TestRemoveAllRedisArgs(t *testing.T) { runRedisCorpus(t, "remove_all_args") }

func BenchmarkRedisObfuscator(b *testing.B) {
	cmd := strings.Repeat("GEOADD key longitude latitude member longitude latitude member longitude latitude member\n", 5)
	o := NewObfuscator(Config{})
	b.Run(fmt.Sprintf("%db", len(cmd)), func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			o.ObfuscateRedisString(cmd)
		}
	})
}

func BenchmarkRedisQuantizer(b *testing.B) {
	b.ReportAllocs()
	cmd := `DEL k1\nDEL k2\nHMSET k1 "a" 1 "b" 2 "c" 3\nHMSET k2 "d" "4" "e" "4"\nDEL k3\nHMSET k3 "f" "5"\nDEL k1\nDEL k2\nHMSET k1 "a" 1 "b" 2 "c" 3\nHMSET k2 "d" "4" "e" "4"\nDEL k3\nHMSET k3 "f" "5"\nDEL k1\nDEL k2\nHMSET k1 "a" 1 "b" 2 "c" 3\nHMSET k2 "d" "4" "e" "4"\nDEL k3\nHMSET k3 "f" "5"\nDEL k1\nDEL k2\nHMSET k1 "a" 1 "b" 2 "c" 3\nHMSET k2 "d" "4" "e" "4"\nDEL k3\nHMSET k3 "f" "5"`
	o := NewObfuscator(Config{})

	for i := 0; i < b.N; i++ {
		o.QuantizeRedisString(cmd)
	}
}
