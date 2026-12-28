// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package testsuite

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/cmd/trace-agent/test"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace/idx"
)

type expectedObfuscatedSpan struct {
	wantResource  string
	wantAttrs     map[string]string
	forbiddenSubs []string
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

	subtests := []struct {
		name            string
		extraConf       string
		wantPostgresSQL string
		wantMySQL       string
	}{
		{
			name:            "default",
			extraConf:       "",
			wantPostgresSQL: "SELECT id, email FROM users WHERE email = ? AND pin = ?",
			wantMySQL:       "SELECT * FROM orders WHERE customer = ? AND total > ?",
		},
		{
			name:            "sqllexer",
			extraConf:       "  features: [\"sqllexer\"]\n",
			wantPostgresSQL: "SELECT id, email FROM users WHERE email = ? AND pin = ?",
			wantMySQL:       "SELECT * FROM orders WHERE customer = ? AND total > ?",
		},
	}

	for _, st := range subtests {
		t.Run(st.name, func(t *testing.T) {
			require.NoError(t, r.RunAgent([]byte(baseConf+st.extraConf)))
			defer r.KillAgent()

			const (
				workers          = 8
				batchesPerWorker = 10
			)

			// Pre-build all payloads and expected obfuscated outputs keyed by unique SpanID.
			now := time.Now().UnixNano()
			payloads := make([][]pb.Traces, workers)
			expected := make(map[uint64]expectedObfuscatedSpan, workers*batchesPerWorker*7)

			for w := range workers {
				payloads[w] = make([]pb.Traces, batchesPerWorker)
				for b := range batchesPerWorker {
					baseID := uint64((w*batchesPerWorker+b)*10 + 1)
					traceID := baseID
					tag := fmt.Sprintf("w%d-b%d", w, b)

					pgSecret := fmt.Sprintf("alice-%s@secret.example", tag)
					pgPin := 10000 + w*100 + b
					pgQuery := fmt.Sprintf("SELECT id, email FROM users WHERE email = '%s' AND pin = %d", pgSecret, pgPin)

					mysqlSecret := fmt.Sprintf("bob-%s@secret.example", tag)
					mysqlTotal := 2000 + w*100 + b
					mysqlQuery := fmt.Sprintf("SELECT * FROM orders WHERE customer = '%s' AND total > %d", mysqlSecret, mysqlTotal)

					esSecret := "es-secret-" + tag
					esBody := fmt.Sprintf(`{"index":"audit","query":{"match":{"email":"%s"}}}`, esSecret)

					mongoSecret := "mongo-secret-" + tag
					mongoQuery := fmt.Sprintf(`{"collection":"customers","filter":{"ssn":"%s","pin":%d}}`, mongoSecret, pgPin)

					redisSecret := "redis-token-" + tag
					redisCmd := fmt.Sprintf("SET session:%s %s EX 3600", tag, redisSecret)

					httpSecret := fmt.Sprintf("tok-%s-secret", tag)
					httpURL := fmt.Sprintf("https://alice:%s@api.example.com/users/%d/orders?token=%s", httpSecret, pgPin, httpSecret)

					// Luhn-valid Visa card number (from cards_test.go).
					const cardNumber = "4166 6766 6766 6746"
					const keptCardRef = "4111 1111 1111 1111"

					spans := pb.Trace{
						{
							Service:  "obf-stress-svc",
							Name:     "postgres.query",
							Resource: pgQuery,
							TraceID:  traceID,
							SpanID:   baseID + 1,
							Start:    now,
							Duration: 1_000_000,
							Type:     "sql",
							Meta: map[string]string{
								"db.type":   "postgresql",
								"sql.query": pgQuery,
							},
							Metrics: map[string]float64{"_sampling_priority_v1": 2},
						},
						{
							Service:  "obf-stress-svc",
							Name:     "mysql.query",
							Resource: mysqlQuery,
							TraceID:  traceID,
							SpanID:   baseID + 2,
							ParentID: baseID + 1,
							Start:    now,
							Duration: 1_000_000,
							Type:     "sql",
							Meta: map[string]string{
								"db.type":   "mysql",
								"sql.query": mysqlQuery,
							},
						},
						{
							Service:  "obf-stress-svc",
							Name:     "elasticsearch.query",
							Resource: "POST /audit/_search",
							TraceID:  traceID,
							SpanID:   baseID + 3,
							ParentID: baseID + 1,
							Start:    now,
							Duration: 1_000_000,
							Type:     "elasticsearch",
							Meta: map[string]string{
								"elasticsearch.body": esBody,
							},
						},
						{
							Service:  "obf-stress-svc",
							Name:     "mongodb.query",
							Resource: "customers.find",
							TraceID:  traceID,
							SpanID:   baseID + 4,
							ParentID: baseID + 1,
							Start:    now,
							Duration: 1_000_000,
							Type:     "mongodb",
							Meta: map[string]string{
								"mongodb.query": mongoQuery,
							},
						},
						{
							Service:  "obf-stress-svc",
							Name:     "redis.command",
							Resource: redisCmd,
							TraceID:  traceID,
							SpanID:   baseID + 5,
							ParentID: baseID + 1,
							Start:    now,
							Duration: 1_000_000,
							Type:     "redis",
							Meta: map[string]string{
								"redis.raw_command": redisCmd,
							},
						},
						{
							Service:  "obf-stress-svc",
							Name:     "http.request",
							Resource: "GET /users/orders",
							TraceID:  traceID,
							SpanID:   baseID + 6,
							ParentID: baseID + 1,
							Start:    now,
							Duration: 1_000_000,
							Type:     "http",
							Meta: map[string]string{
								"http.url": httpURL,
							},
						},
						{
							Service:  "obf-stress-svc",
							Name:     "payment.charge",
							Resource: "charge",
							TraceID:  traceID,
							SpanID:   baseID + 7,
							ParentID: baseID + 1,
							Start:    now,
							Duration: 1_000_000,
							Type:     "custom",
							Meta: map[string]string{
								"credit_card_number": cardNumber,
								"safe_card_ref":      keptCardRef,
								"safe_note":          "order-" + tag,
							},
						},
					}

					payloads[w][b] = pb.Traces{spans}

					expected[baseID+1] = expectedObfuscatedSpan{
						wantResource:  st.wantPostgresSQL,
						wantAttrs:     map[string]string{"sql.query": st.wantPostgresSQL},
						forbiddenSubs: []string{pgSecret, strconv.Itoa(pgPin)},
					}
					expected[baseID+2] = expectedObfuscatedSpan{
						wantResource:  st.wantMySQL,
						wantAttrs:     map[string]string{"sql.query": st.wantMySQL},
						forbiddenSubs: []string{mysqlSecret, strconv.Itoa(mysqlTotal)},
					}
					expected[baseID+3] = expectedObfuscatedSpan{
						wantResource:  "POST /audit/_search",
						wantAttrs:     map[string]string{"elasticsearch.body": `{"index":"audit","query":{"match":{"email":"?"}}}`},
						forbiddenSubs: []string{esSecret},
					}
					expected[baseID+4] = expectedObfuscatedSpan{
						wantResource:  "customers.find",
						wantAttrs:     map[string]string{"mongodb.query": `{"collection":"customers","filter":{"ssn":"?","pin":"?"}}`},
						forbiddenSubs: []string{mongoSecret, strconv.Itoa(pgPin)},
					}
					expected[baseID+5] = expectedObfuscatedSpan{
						wantResource:  "SET",
						wantAttrs:     map[string]string{"redis.raw_command": fmt.Sprintf("SET session:%s ? EX 3600", tag)},
						forbiddenSubs: []string{redisSecret},
					}
					expected[baseID+6] = expectedObfuscatedSpan{
						wantResource:  "GET /users/orders",
						wantAttrs:     map[string]string{"http.url": "https://api.example.com/users/?/orders?"},
						forbiddenSubs: []string{httpSecret, strconv.Itoa(pgPin), "alice:"},
					}
					expected[baseID+7] = expectedObfuscatedSpan{
						wantResource: "charge",
						wantAttrs: map[string]string{
							"credit_card_number": "?",
							"safe_card_ref":      keptCardRef,
							"safe_note":          "order-" + tag,
						},
						forbiddenSubs: []string{cardNumber},
					}
				}
			}

			// Concurrently post all payloads from multiple goroutines while draining r.Out().
			postErrs := make(chan error, workers*batchesPerWorker)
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

			postsDone := make(chan struct{})
			go func() {
				wg.Wait()
				close(postsDone)
			}()

			seen := make(map[uint64]bool, len(expected))
			timeout := time.After(30 * time.Second)
			out := r.Out()

			for len(seen) < len(expected) {
				select {
				case err := <-postErrs:
					require.NoError(t, err)
				case p := <-out:
					ap, ok := p.(*pb.AgentPayload)
					if !ok {
						continue
					}
					for _, tp := range ap.IdxTracerPayloads {
						strs := tp.Strings
						for _, chunk := range tp.Chunks {
							for _, span := range chunk.Spans {
								want, known := expected[span.SpanID]
								require.Truef(t, known, "received unexpected span ID %d", span.SpanID)
								require.Falsef(t, seen[span.SpanID], "received duplicate span ID %d", span.SpanID)
								seen[span.SpanID] = true
								verifyObfuscatedIdxSpan(t, strs, span, want)
							}
						}
					}
				case <-timeout:
					t.Fatalf("timed out waiting for obfuscated spans: got %d/%d, agent log:\n%s", len(seen), len(expected), r.AgentLog())
				}
			}

			<-postsDone
			close(postErrs)
			for err := range postErrs {
				require.NoError(t, err)
			}
			assert.Len(t, seen, len(expected))
			exited, exitErr := r.AgentExited()
			require.Falsef(t, exited, "trace-agent exited unexpectedly (%v), log:\n%s", exitErr, r.AgentLog())
			require.NotContains(t, r.AgentLog(), "WARNING: DATA RACE")
		})
	}
}

func verifyObfuscatedIdxSpan(t *testing.T, strs []string, span *idx.Span, want expectedObfuscatedSpan) {
	t.Helper()
	gotResource := idxStr(strs, span.ResourceRef)
	assert.Equalf(t, want.wantResource, gotResource, "span %d resource mismatch", span.SpanID)

	for k, wantVal := range want.wantAttrs {
		gotVal, ok := idxStrAttr(strs, span.Attributes, k)
		require.Truef(t, ok, "span %d missing attribute %q", span.SpanID, k)
		assert.Equalf(t, wantVal, gotVal, "span %d attribute %q mismatch", span.SpanID, k)
	}

	for _, secret := range want.forbiddenSubs {
		assert.Falsef(t, strings.Contains(gotResource, secret), "span %d resource leaked sensitive substring %q in %q", span.SpanID, secret, gotResource)
		for kRef, av := range span.Attributes {
			if sv, ok := av.Value.(*idx.AnyValue_StringValueRef); ok {
				val := idxStr(strs, sv.StringValueRef)
				assert.Falsef(t, strings.Contains(val, secret), "span %d attribute %q leaked sensitive substring %q in %q", span.SpanID, idxStr(strs, kRef), secret, val)
			}
		}
	}
}
