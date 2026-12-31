// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package testsuite

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/cmd/trace-agent/test"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace/idx"
)

// secretMarker is embedded in every sensitive string submitted by
// TestConcurrentObfuscationPipeline, and must never reach the backend.
const secretMarker = "s3cr3t"

type obfuscationCase struct {
	spanType     string
	resource     string
	meta         map[string]string
	wantResource string
	wantMeta     map[string]string
}

// obfuscationCases returns one case per obfuscated span type. Values are unique
// to n so that concurrent queries don't all hit the obfuscator's cache.
func obfuscationCases(n int) []obfuscationCase {
	secret := fmt.Sprintf("%s-%d", secretMarker, n)
	pgQuery := fmt.Sprintf("SELECT id, email FROM users WHERE email = '%s' AND pin = %d", secret, 10000+n)
	mysqlQuery := fmt.Sprintf("SELECT * FROM orders WHERE customer = '%s' AND total > %d", secret, 10000+n)
	redisCmd := fmt.Sprintf("SET session:%d %s EX 3600", n, secret)
	const (
		wantPostgres = "SELECT id, email FROM users WHERE email = ? AND pin = ?"
		wantMySQL    = "SELECT * FROM orders WHERE customer = ? AND total > ?"
	)
	return []obfuscationCase{
		{
			spanType:     "sql",
			resource:     pgQuery,
			meta:         map[string]string{"db.type": "postgresql", "sql.query": pgQuery},
			wantResource: wantPostgres,
			wantMeta:     map[string]string{"sql.query": wantPostgres},
		},
		{
			spanType:     "sql",
			resource:     mysqlQuery,
			meta:         map[string]string{"db.type": "mysql", "sql.query": mysqlQuery},
			wantResource: wantMySQL,
			wantMeta:     map[string]string{"sql.query": wantMySQL},
		},
		{
			spanType:     "elasticsearch",
			resource:     "POST /audit/_search",
			meta:         map[string]string{"elasticsearch.body": fmt.Sprintf(`{"index":"audit","query":{"match":{"email":"%s"}}}`, secret)},
			wantResource: "POST /audit/_search",
			wantMeta:     map[string]string{"elasticsearch.body": `{"index":"audit","query":{"match":{"email":"?"}}}`},
		},
		{
			spanType:     "mongodb",
			resource:     "customers.find",
			meta:         map[string]string{"mongodb.query": fmt.Sprintf(`{"collection":"customers","filter":{"ssn":"%s","pin":%d}}`, secret, n)},
			wantResource: "customers.find",
			wantMeta:     map[string]string{"mongodb.query": `{"collection":"customers","filter":{"ssn":"?","pin":"?"}}`},
		},
		{
			spanType:     "redis",
			resource:     redisCmd,
			meta:         map[string]string{"redis.raw_command": redisCmd},
			wantResource: "SET",
			wantMeta:     map[string]string{"redis.raw_command": fmt.Sprintf("SET session:%d ? EX 3600", n)},
		},
		{
			spanType:     "http",
			resource:     "GET /users/orders",
			meta:         map[string]string{"http.url": fmt.Sprintf("https://alice:%s@api.example.com/users/%d/orders?token=%s", secret, n, secret)},
			wantResource: "GET /users/orders",
			wantMeta:     map[string]string{"http.url": "https://api.example.com/users/?/orders?"},
		},
		{
			spanType:     "custom",
			resource:     "charge",
			meta:         map[string]string{"credit_card_number": "4166 6766 6766 6746", "safe_card_ref": "4111 1111 1111 1111"},
			wantResource: "charge",
			wantMeta:     map[string]string{"credit_card_number": "?", "safe_card_ref": "4111 1111 1111 1111"},
		},
	}
}

// TestConcurrentObfuscationPipeline stresses the trace-agent processing pipeline
// with concurrent trace submissions containing mixed sensitive payloads across
// SQL, Elasticsearch JSON, MongoDB JSON, Redis, HTTP URLs, and credit cards,
// asserting that every expected span arrives with exact obfuscated output and
// no leaked sensitive data.
func TestConcurrentObfuscationPipeline(t *testing.T) {
	r := test.Runner{ChannelSize: 512}
	require.NoError(t, r.Start())
	defer func() {
		if err := r.Shutdown(time.Second); err != nil {
			t.Log("shutdown: ", err)
		}
	}()

	baseConf := `
apm_config:
  env: obfuscation-stress
  max_cpu_percent: 0
  max_memory: 0
  obfuscation:
    cache:
      enabled: true
      max_size: 1048576
    elasticsearch:
      enabled: true
      keep_values: ["index"]
    mongodb:
      enabled: true
      keep_values: ["collection"]
    redis:
      enabled: true
      remove_all_args: false
    http:
      remove_query_string: true
      remove_paths_with_digits: true
    credit_cards:
      enabled: true
      luhn: true
      keep_values: ["safe_card_ref"]
`

	for name, extraConf := range map[string]string{
		"default":  "",
		"sqllexer": "  features: [\"sqllexer\"]\n",
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, r.RunAgent([]byte(baseConf+extraConf)))
			defer r.KillAgent()

			const (
				workers          = 8
				batchesPerWorker = 10
			)

			// Pre-build all payloads and expected outputs keyed by unique SpanID.
			now := time.Now().UnixNano()
			var payloads [workers][batchesPerWorker]pb.Traces
			expected := make(map[uint64]obfuscationCase)
			for w := range workers {
				for b := range batchesPerWorker {
					n := w*batchesPerWorker + b
					traceID := uint64(n*10 + 1)
					var spans pb.Trace
					for i, c := range obfuscationCases(n) {
						span := &pb.Span{
							Service:  "obf-stress-svc",
							Name:     "obf.stress",
							Resource: c.resource,
							TraceID:  traceID,
							SpanID:   traceID + uint64(i),
							Start:    now,
							Duration: 1_000_000,
							Type:     c.spanType,
							Meta:     c.meta,
						}
						if i == 0 {
							span.Metrics = map[string]float64{"_sampling_priority_v1": 2}
						} else {
							span.ParentID = traceID
						}
						spans = append(spans, span)
						expected[span.SpanID] = c
					}
					payloads[w][b] = pb.Traces{spans}
				}
			}

			// Concurrently post all payloads from multiple goroutines while draining r.Out().
			postErrs := make(chan error, workers)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for w := range workers {
				wg.Go(func() {
					<-start
					for b := range batchesPerWorker {
						if err := r.Post(payloads[w][b]); err != nil {
							postErrs <- fmt.Errorf("worker %d batch %d post failed: %w", w, b, err)
							return
						}
					}
				})
			}
			close(start)

			seen := make(map[uint64]bool, len(expected))
			timeout := time.After(30 * time.Second)
			for len(seen) < len(expected) {
				select {
				case err := <-postErrs:
					require.NoErrorf(t, err, "agent log:\n%s", r.AgentLog())
				case p := <-r.Out():
					ap, ok := p.(*pb.AgentPayload)
					if !ok {
						continue
					}
					for _, tp := range ap.IdxTracerPayloads {
						for _, chunk := range tp.Chunks {
							for _, span := range chunk.Spans {
								want, known := expected[span.SpanID]
								require.Truef(t, known, "received unexpected span ID %d", span.SpanID)
								require.Falsef(t, seen[span.SpanID], "received duplicate span ID %d", span.SpanID)
								seen[span.SpanID] = true
								verifyObfuscatedIdxSpan(t, tp.Strings, span, want)
							}
						}
					}
				case <-timeout:
					t.Fatalf("timed out waiting for obfuscated spans: got %d/%d, agent log:\n%s", len(seen), len(expected), r.AgentLog())
				}
			}

			wg.Wait()
			close(postErrs)
			require.NoError(t, <-postErrs)
			require.NotContains(t, r.AgentLog(), "WARNING: DATA RACE")
		})
	}
}

func verifyObfuscatedIdxSpan(t *testing.T, strs []string, span *idx.Span, want obfuscationCase) {
	t.Helper()
	gotResource := idxStr(strs, span.ResourceRef)
	assert.Equalf(t, want.wantResource, gotResource, "span %d resource mismatch", span.SpanID)
	for k, wantVal := range want.wantMeta {
		gotVal, ok := idxStrAttr(strs, span.Attributes, k)
		require.Truef(t, ok, "span %d missing attribute %q", span.SpanID, k)
		assert.Equalf(t, wantVal, gotVal, "span %d attribute %q mismatch", span.SpanID, k)
	}
	// Exact matches above cover the known fields; also catch leaks into any other attribute.
	for kRef, av := range span.Attributes {
		if sv, ok := av.Value.(*idx.AnyValue_StringValueRef); ok {
			assert.NotContainsf(t, idxStr(strs, sv.StringValueRef), secretMarker, "span %d attribute %q leaked", span.SpanID, idxStr(strs, kRef))
		}
	}
}
