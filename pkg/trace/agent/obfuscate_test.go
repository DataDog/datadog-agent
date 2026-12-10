// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"testing"

	gzip "github.com/DataDog/datadog-agent/comp/trace/compression/impl-gzip"
	"github.com/DataDog/datadog-agent/pkg/obfuscate"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace/idx"
	"github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/trace/log"
	"github.com/DataDog/datadog-agent/pkg/trace/telemetry"

	"github.com/go-viper/mapstructure/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-go/v5/statsd"
)

func TestNewCreditCardsObfuscator(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	cfg.Obfuscation.CreditCards.Enabled = true
	a := NewAgent(ctx, cfg, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, gzip.NewComponent())
	assert.True(t, a.conf.Obfuscation.CreditCards.Enabled)
}

func TestObfuscateStatsGroup(t *testing.T) {
	statsGroup := func(typ, resource string) *pb.ClientGroupedStats {
		return &pb.ClientGroupedStats{
			Type:     typ,
			Resource: resource,
		}
	}
	agnt, stop := agentWithDefaults(t.Context())
	defer stop()
	for _, tt := range []struct {
		in  *pb.ClientGroupedStats // input stats
		out string                 // output obfuscated resource
	}{
		{statsGroup("sql", "SELECT 1 FROM db"), "SELECT ? FROM db"},
		{statsGroup("sql", "SELECT 1\nFROM Blogs AS [b\nORDER BY [b]"), textNonParsable},
		{statsGroup("redis", "ADD 1, 2"), "ADD"},
		{statsGroup("valkey", "ADD 1, 2"), "ADD"},
		{statsGroup("other", "ADD 1, 2"), "ADD 1, 2"},
	} {
		agnt.obfuscateStatsGroup(tt.in)
		assert.Equal(t, tt.in.Resource, tt.out)
	}
}

// TestObfuscateStatsGroupNeverLogsRawSQL checks that a stats group resource that
// cannot be obfuscated is not written to the logs at any level, because the raw
// query can contain sensitive values.
func TestObfuscateStatsGroupNeverLogsRawSQL(t *testing.T) {
	var b bytes.Buffer
	// The buffer logger records every level, DEBUG included.
	oldLogger := log.SetLogger(log.NewBufferLogger(&b))
	defer log.SetLogger(oldLogger)

	agnt, stop := agentWithDefaults(t.Context())
	defer stop()

	const secret = "s3cr3t-token-9f3c"
	in := &pb.ClientGroupedStats{
		Type:     "sql",
		Resource: "SELECT 1\nFROM users AS [b\nWHERE token = '" + secret + "'",
	}
	agnt.obfuscateStatsGroup(in)

	assert.Equal(t, textNonParsable, in.Resource)
	assert.Contains(t, b.String(), "[DEBUG] Error obfuscating stats group resource", "the obfuscation failure should still be logged")
	assert.NotContains(t, b.String(), secret)
	assert.NotContains(t, b.String(), "FROM users")
}

// TestObfuscateDefaults ensures that running the obfuscator with no config continues to obfuscate/quantize
// SQL queries and Redis commands in span resources.
func TestObfuscateDefaults(t *testing.T) {
	t.Run("redis", func(t *testing.T) {
		cmd := "SET k v\nGET k"
		span := &pb.Span{
			Type:     "redis",
			Resource: cmd,
			Meta:     map[string]string{"redis.raw_command": cmd},
		}
		agnt, stop := agentWithDefaults(t.Context())
		defer stop()
		agnt.ObfuscateSpan(span)
		assert.Equal(t, cmd, span.Meta["redis.raw_command"])
		assert.Equal(t, "SET GET", span.Resource)
	})

	t.Run("valkey", func(t *testing.T) {
		cmd := "SET k v\nGET k"
		span := &pb.Span{
			Type:     "valkey",
			Resource: cmd,
			Meta:     map[string]string{"valkey.raw_command": cmd},
		}
		agnt, stop := agentWithDefaults(t.Context())
		defer stop()
		agnt.ObfuscateSpan(span)
		assert.Equal(t, cmd, span.Meta["valkey.raw_command"])
		assert.Equal(t, "SET GET", span.Resource)
	})

	t.Run("sql", func(t *testing.T) {
		query := "UPDATE users(name) SET ('Jim')"
		span := &pb.Span{
			Type:     "sql",
			Resource: query,
			Meta:     map[string]string{"sql.query": query},
		}
		agnt, stop := agentWithDefaults(t.Context())
		defer stop()
		agnt.ObfuscateSpan(span)
		assert.Equal(t, "UPDATE users ( name ) SET ( ? )", span.Meta["sql.query"])
		assert.Equal(t, "UPDATE users ( name ) SET ( ? )", span.Resource)
	})
}

func agentWithDefaults(ctx context.Context, features ...string) (agnt *Agent, stop func()) {
	ctx, cancelFunc := context.WithCancel(ctx)
	cfg := config.New()
	for _, f := range features {
		cfg.Features[f] = struct{}{}
	}
	cfg.Endpoints[0].APIKey = "test"
	return NewAgent(ctx, cfg, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, gzip.NewComponent()), cancelFunc
}

func TestObfuscateConfig(t *testing.T) {
	// testConfig returns a test function which creates a span of type typ,
	// having a tag with key/val, runs the obfuscator on it using the given
	// configuration and asserts that the new tag value matches exp.
	testConfig := func(
		typ, key, val, exp string,
		ocfg *config.ObfuscationConfig,
	) func(*testing.T) {
		return func(t *testing.T) {
			ctx, cancelFunc := context.WithCancel(t.Context())
			cfg := config.New()
			cfg.Endpoints[0].APIKey = "test"
			cfg.Obfuscation = ocfg
			agnt := NewAgent(ctx, cfg, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, gzip.NewComponent())
			defer cancelFunc()
			span := &pb.Span{Type: typ, Meta: map[string]string{key: val}}
			agnt.ObfuscateSpan(span)
			assert.Equal(t, exp, span.Meta[key])
		}
	}

	t.Run("redis/enabled", testConfig(
		"redis",
		"redis.raw_command",
		"SET key val",
		"SET key ?",
		&config.ObfuscationConfig{Redis: obfuscate.RedisConfig{Enabled: true}},
	))

	t.Run("redis/remove_all_args", testConfig(
		"redis",
		"redis.raw_command",
		"SET key val",
		"SET ?",
		&config.ObfuscationConfig{Redis: obfuscate.RedisConfig{
			Enabled:       true,
			RemoveAllArgs: true,
		}},
	))

	t.Run("redis/disabled", testConfig(
		"redis",
		"redis.raw_command",
		"SET key val",
		"SET key val",
		&config.ObfuscationConfig{},
	))

	t.Run("valkey/enabled", testConfig(
		"valkey",
		"valkey.raw_command",
		"SET key val",
		"SET key ?",
		&config.ObfuscationConfig{Valkey: obfuscate.ValkeyConfig{Enabled: true}},
	))

	t.Run("valkey/remove_all_args", testConfig(
		"valkey",
		"valkey.raw_command",
		"SET key val",
		"SET ?",
		&config.ObfuscationConfig{Valkey: obfuscate.ValkeyConfig{
			Enabled:       true,
			RemoveAllArgs: true,
		}},
	))

	t.Run("valkey/disabled", testConfig(
		"valkey",
		"valkey.raw_command",
		"SET key val",
		"SET key val",
		&config.ObfuscationConfig{},
	))

	t.Run("http/enabled", testConfig(
		"http",
		"http.url",
		"http://mysite.mydomain/1/2?q=asd",
		"http://mysite.mydomain/?/??",
		&config.ObfuscationConfig{HTTP: obfuscate.HTTPConfig{
			RemovePathDigits:  true,
			RemoveQueryString: true,
		}},
	))

	t.Run("http/disabled", testConfig(
		"http",
		"http.url",
		"http://mysite.mydomain/1/2?q=asd",
		"http://mysite.mydomain/1/2?q=asd",
		&config.ObfuscationConfig{},
	))

	t.Run("web/enabled", testConfig(
		"web",
		"http.url",
		"http://mysite.mydomain/1/2?q=asd",
		"http://mysite.mydomain/?/??",
		&config.ObfuscationConfig{HTTP: obfuscate.HTTPConfig{
			RemovePathDigits:  true,
			RemoveQueryString: true,
		}},
	))

	t.Run("web/disabled", testConfig(
		"web",
		"http.url",
		"http://mysite.mydomain/1/2?q=asd",
		"http://mysite.mydomain/1/2?q=asd",
		&config.ObfuscationConfig{},
	))

	t.Run("elasticsearch/enabled", testConfig(
		"elasticsearch",
		"elasticsearch.body",
		`{"role": "database"}`,
		`{"role":"?"}`,
		&config.ObfuscationConfig{
			ES: obfuscate.JSONConfig{Enabled: true},
		},
	))

	t.Run("elasticsearch/disabled", testConfig(
		"elasticsearch",
		"elasticsearch.body",
		`{"role": "database"}`,
		`{"role": "database"}`,
		&config.ObfuscationConfig{},
	))

	t.Run("opensearch/elasticsearch-type", testConfig(
		"elasticsearch",
		"opensearch.body",
		`{"role": "database"}`,
		`{"role":"?"}`,
		&config.ObfuscationConfig{
			OpenSearch: obfuscate.JSONConfig{Enabled: true},
		},
	))

	t.Run("opensearch/opensearch-type", testConfig(
		"opensearch",
		"opensearch.body",
		`{"role": "database"}`,
		`{"role":"?"}`,
		&config.ObfuscationConfig{
			OpenSearch: obfuscate.JSONConfig{Enabled: true},
		},
	))

	t.Run("opensearch/disabled", testConfig(
		"elasticsearch",
		"opensearch.body",
		`{"role": "database"}`,
		`{"role": "database"}`,
		&config.ObfuscationConfig{},
	))

	t.Run("memcached/enabled", testConfig(
		"memcached",
		"memcached.command",
		"set key 0 0 0\r\nvalue",
		"",
		&config.ObfuscationConfig{Memcached: obfuscate.MemcachedConfig{Enabled: true}},
	))

	t.Run("memcached/keep_command", testConfig(
		"memcached",
		"memcached.command",
		"set key 0 0 0\r\nvalue",
		"set key 0 0 0",
		&config.ObfuscationConfig{Memcached: obfuscate.MemcachedConfig{
			Enabled:     true,
			KeepCommand: true,
		}},
	))

	t.Run("memcached/disabled", testConfig(
		"memcached",
		"memcached.command",
		"set key 0 0 0 noreply\r\nvalue",
		"set key 0 0 0 noreply\r\nvalue",
		&config.ObfuscationConfig{},
	))

	t.Run("creditcard", func(t *testing.T) {
		for _, tt := range []struct {
			k, v string
			out  string
		}{
			// these tags are not even checked:
			{"error", "5105-1051-0510-5100", "5105-1051-0510-5100"},
			{"_dd.something", "5105-1051-0510-5100", "5105-1051-0510-5100"},
			{"env", "5105-1051-0510-5100", "5105-1051-0510-5100"},
			{"service", "5105-1051-0510-5100", "5105-1051-0510-5100"},
			{"version", "5105-1051-0510-5100", "5105-1051-0510-5100"},

			{"card.number", "5105", "5105"},
			{"card.number", "5105-1051-0510-5100", "?"},
		} {
			t.Run(tt.k, testConfig("generic",
				tt.k,
				tt.v,
				tt.out,
				&config.ObfuscationConfig{
					CreditCards: obfuscate.CreditCardsConfig{Enabled: true},
				}))
		}
	})
}

// TestObfuscateSpan_openSearchWhenElasticEnabledWithoutElasticBody documents a bug in
// obfuscateSpanInternal: when both elasticsearch and opensearch JSON obfuscation are enabled,
// the code returns early if elasticsearch.body is missing and never obfuscates opensearch.body.
func TestObfuscateSpan_openSearchWhenElasticEnabledWithoutElasticBody(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	cfg.Obfuscation = &config.ObfuscationConfig{
		ES:         obfuscate.JSONConfig{Enabled: true},
		OpenSearch: obfuscate.JSONConfig{Enabled: true},
	}
	agnt := NewAgent(ctx, cfg, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, gzip.NewComponent())

	raw := `{"role": "database"}`
	want := `{"role":"?"}`
	span := &pb.Span{
		Type: "opensearch",
		Meta: map[string]string{
			"opensearch.body": raw,
		},
	}
	agnt.ObfuscateSpan(span)
	assert.Equal(t, want, span.Meta["opensearch.body"],
		"opensearch.body should still be obfuscated when elasticsearch.body is absent")

	t.Run("elasticsearch-span-type-same-bug", func(t *testing.T) {
		span := &pb.Span{
			Type: "elasticsearch",
			Meta: map[string]string{
				"opensearch.body": raw,
			},
		}
		agnt.ObfuscateSpan(span)
		assert.Equal(t, want, span.Meta["opensearch.body"],
			"OpenSearch-instrumented spans may use type elasticsearch with only opensearch.body")
	})
}

func SQLSpan(query string) *pb.Span {
	return &pb.Span{
		Resource: query,
		Type:     "sql",
		Meta: map[string]string{
			"sql.query": query,
		},
	}
}

func TestSQLResourceQuery(t *testing.T) {
	assert := assert.New(t)
	testCases := []*struct {
		span *pb.Span
	}{
		{
			&pb.Span{
				Resource: "SELECT * FROM users WHERE id = 42",
				Type:     "sql",
			},
		},
		{
			&pb.Span{
				Resource: "SELECT * FROM users WHERE id = 42",
				Type:     "sql",
				Meta: map[string]string{ // ensure that any existing sql.query tag gets overwritten with obfuscated value
					"sql.query": "SELECT * FROM users WHERE id = 42",
				},
			},
		},
	}

	agnt, stop := agentWithDefaults(t.Context())
	defer stop()
	for _, tc := range testCases {
		_, hadSQLQuery := tc.span.Meta["sql.query"]
		agnt.ObfuscateSpan(tc.span)
		assert.Equal("SELECT * FROM users WHERE id = ?", tc.span.Resource)
		if hadSQLQuery {
			assert.Equal("SELECT * FROM users WHERE id = ?", tc.span.Meta["sql.query"])
		} else {
			assert.NotContains(tc.span.Meta, "sql.query")
		}
	}
}

func TestSQLResourceWithError(t *testing.T) {
	assert := assert.New(t)
	testCases := []*struct {
		span *pb.Span
	}{
		{
			&pb.Span{
				Resource: "SELECT * FROM users WHERE id = '' AND '",
				Type:     "sql",
				Meta: map[string]string{ // ensure that any existing sql.query tag gets overwritten with obfuscated value
					"sql.query": "SELECT * FROM users WHERE id = '' AND '",
				},
			},
		},
		{
			&pb.Span{
				Resource: "SELECT * FROM users WHERE id = '' AND '",
				Type:     "sql",
			},
		},
		{
			&pb.Span{
				Resource: "INSERT INTO pages (id, name) VALUES (%(id0)s, %(name0)s), (%(id1)s, %(name1",
				Type:     "sql",
			},
		},
		{
			&pb.Span{
				Resource: "INSERT INTO pages (id, name) VALUES (%(id0)s, %(name0)s), (%(id1)s, %(name1)",
				Type:     "sql",
			},
		},
		{
			&pb.Span{
				Resource: `SELECT [b].[BlogId], [b].[Name]
FROM [Blogs] AS [b
ORDER BY [b].[Name]`,
				Type: "sql",
			},
		},
	}

	agnt, stop := agentWithDefaults(t.Context())
	defer stop()
	for _, tc := range testCases {
		_, hadSQLQuery := tc.span.Meta["sql.query"]
		agnt.ObfuscateSpan(tc.span)
		assert.Equal("Non-parsable SQL query", tc.span.Resource)
		if hadSQLQuery {
			assert.Equal("Non-parsable SQL query", tc.span.Meta["sql.query"])
		} else {
			assert.NotContains(tc.span.Meta, "sql.query")
		}
	}
}

// TestObfuscateSQLSpanDBAttributes checks, for both the v0 (pb.Span) and v1
// (idx.InternalSpan) formats, that the sql.query, db.statement and
// db.query.text attributes of SQL spans are obfuscated when present and that
// sql.query is never added.
func TestObfuscateSQLSpanDBAttributes(t *testing.T) {
	const (
		rawQuery        = "SELECT * FROM users WHERE id = 42"
		obfuscatedQuery = "SELECT * FROM users WHERE id = ?"
		otherRawQuery   = "SELECT name FROM orders WHERE total > 100"
		otherObfuscated = "SELECT name FROM orders WHERE total > ?"
		unparsableQuery = "SELECT * FROM users WHERE id = '' AND '"
	)
	for _, tt := range []struct {
		name         string
		spanType     string
		resource     string
		meta         map[string]string
		wantResource string
		wantMeta     map[string]string // expected values; "" means the attribute must be absent
	}{
		{
			name:         "sql.query not added",
			spanType:     "sql",
			resource:     rawQuery,
			wantResource: obfuscatedQuery,
			wantMeta:     map[string]string{"sql.query": ""},
		},
		{
			name:         "empty sql.query dropped",
			spanType:     "sql",
			resource:     rawQuery,
			meta:         map[string]string{"sql.query": ""},
			wantResource: obfuscatedQuery,
			wantMeta:     map[string]string{"sql.query": ""},
		},
		{
			name:         "sql.query equal to resource",
			spanType:     "sql",
			resource:     rawQuery,
			meta:         map[string]string{"sql.query": rawQuery},
			wantResource: obfuscatedQuery,
			wantMeta:     map[string]string{"sql.query": obfuscatedQuery},
		},
		{
			name:         "sql.query different from resource",
			spanType:     "cassandra",
			resource:     rawQuery,
			meta:         map[string]string{"sql.query": otherRawQuery},
			wantResource: obfuscatedQuery,
			wantMeta:     map[string]string{"sql.query": otherObfuscated},
		},
		{
			name:         "unparsable sql.query",
			spanType:     "sql",
			resource:     rawQuery,
			meta:         map[string]string{"sql.query": unparsableQuery},
			wantResource: obfuscatedQuery,
			wantMeta:     map[string]string{"sql.query": textNonParsable},
		},
		{
			name:         "db.statement equal to resource",
			spanType:     "sql",
			resource:     rawQuery,
			meta:         map[string]string{"db.statement": rawQuery},
			wantResource: obfuscatedQuery,
			wantMeta:     map[string]string{"db.statement": obfuscatedQuery, "sql.query": ""},
		},
		{
			name:         "db.statement different from resource",
			spanType:     "cassandra",
			resource:     rawQuery,
			meta:         map[string]string{"db.statement": otherRawQuery},
			wantResource: obfuscatedQuery,
			wantMeta:     map[string]string{"db.statement": otherObfuscated},
		},
		{
			name:         "db.query.text equal to resource",
			spanType:     "sql",
			resource:     rawQuery,
			meta:         map[string]string{"db.query.text": rawQuery},
			wantResource: obfuscatedQuery,
			wantMeta:     map[string]string{"db.query.text": obfuscatedQuery},
		},
		{
			name:         "db.query.text different from resource",
			spanType:     "sql",
			resource:     rawQuery,
			meta:         map[string]string{"db.query.text": otherRawQuery},
			wantResource: obfuscatedQuery,
			wantMeta:     map[string]string{"db.query.text": otherObfuscated},
		},
		{
			name:         "unparsable db.statement",
			spanType:     "sql",
			resource:     rawQuery,
			meta:         map[string]string{"db.statement": unparsableQuery, "db.query.text": unparsableQuery},
			wantResource: obfuscatedQuery,
			wantMeta:     map[string]string{"db.statement": textNonParsable, "db.query.text": textNonParsable},
		},
		{
			name:         "unparsable resource",
			spanType:     "sql",
			resource:     unparsableQuery,
			meta:         map[string]string{"db.statement": unparsableQuery, "db.query.text": otherRawQuery, "sql.query": unparsableQuery},
			wantResource: textNonParsable,
			wantMeta:     map[string]string{"db.statement": textNonParsable, "db.query.text": otherObfuscated, "sql.query": textNonParsable},
		},
		{
			name:         "unparsable resource without sql.query",
			spanType:     "sql",
			resource:     unparsableQuery,
			wantResource: textNonParsable,
			wantMeta:     map[string]string{"sql.query": ""},
		},
		{
			name:         "empty resource",
			spanType:     "sql",
			resource:     "",
			meta:         map[string]string{"db.statement": rawQuery, "db.query.text": unparsableQuery, "sql.query": otherRawQuery},
			wantResource: "",
			wantMeta:     map[string]string{"db.statement": obfuscatedQuery, "db.query.text": textNonParsable, "sql.query": otherObfuscated},
		},
		{
			name:         "empty resource without sql.query",
			spanType:     "sql",
			resource:     "",
			meta:         map[string]string{"db.statement": rawQuery},
			wantResource: "",
			wantMeta:     map[string]string{"db.statement": obfuscatedQuery, "sql.query": ""},
		},
		{
			name:         "non-sql span untouched",
			spanType:     "db",
			resource:     rawQuery,
			meta:         map[string]string{"db.statement": rawQuery, "sql.query": rawQuery},
			wantResource: rawQuery,
			wantMeta:     map[string]string{"db.statement": rawQuery, "sql.query": rawQuery},
		},
	} {
		agnt, stop := agentWithDefaults(t.Context())
		assertSpan := func(t *testing.T, span obfuscateSpan) {
			assert.Equal(t, tt.wantResource, span.Resource())
			for k, want := range tt.wantMeta {
				got, ok := span.GetAttributeAsString(k)
				if want == "" {
					assert.False(t, ok, "attribute %q should be absent, got %q", k, got)
					continue
				}
				assert.Equal(t, want, got, "attribute %q", k)
			}
		}
		t.Run(tt.name+"/v0", func(t *testing.T) {
			meta := make(map[string]string, len(tt.meta))
			for k, v := range tt.meta {
				meta[k] = v
			}
			span := &pb.Span{Type: tt.spanType, Resource: tt.resource, Meta: meta}
			agnt.ObfuscateSpan(span)
			assertSpan(t, &obfuscateSpanV0{span: span})
		})
		t.Run(tt.name+"/v1", func(t *testing.T) {
			span := idx.NewInternalSpan(idx.NewStringTable(), &idx.Span{})
			span.SetType(tt.spanType)
			span.SetResource(tt.resource)
			for k, v := range tt.meta {
				span.SetStringAttribute(k, v)
			}
			agnt.obfuscateSpanInternal(agnt.lazyInitObfuscator(), span)
			assertSpan(t, span)
		})
		stop()
	}
}

func TestSQLTableNames(t *testing.T) {
	t.Run("on", func(t *testing.T) {
		span := &pb.Span{
			Resource: "SELECT * FROM users WHERE id = 42",
			Type:     "sql",
		}
		agnt, stop := agentWithDefaults(t.Context(), "table_names")
		defer stop()
		agnt.ObfuscateSpan(span)
		assert.Equal(t, "users", span.Meta["sql.tables"])
	})

	t.Run("off", func(t *testing.T) {
		span := &pb.Span{
			Resource: "SELECT * FROM users WHERE id = 42",
			Type:     "sql",
		}
		agnt, stop := agentWithDefaults(t.Context())
		defer stop()
		agnt.ObfuscateSpan(span)
		assert.Empty(t, span.Meta["sql.tables"])
	})
}

func BenchmarkCCObfuscation(b *testing.B) {
	ctx, cancelFunc := context.WithCancel(b.Context())
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	cfg.Obfuscation = &config.ObfuscationConfig{
		CreditCards: obfuscate.CreditCardsConfig{Enabled: true},
	}
	agnt := NewAgent(ctx, cfg, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, gzip.NewComponent())
	defer cancelFunc()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		span := &pb.Span{Type: "typ", Meta: map[string]string{
			"akey":         "somestring",
			"bkey":         "somestring",
			"card.number":  "5105-1051-0510-5100",
			"_sample_rate": "1",
			"sql.query":    "SELECT * FROM users WHERE id = 42",
		}}
		agnt.ObfuscateSpan(span)
	}
}

func TestObfuscateSpanEvent(t *testing.T) {
	assert := assert.New(t)
	ctx, cancelFunc := context.WithCancel(t.Context())
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	cfg.Obfuscation = &config.ObfuscationConfig{
		CreditCards: obfuscate.CreditCardsConfig{Enabled: true},
	}
	agnt := NewAgent(ctx, cfg, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, gzip.NewComponent())
	defer cancelFunc()
	testCases := []*struct {
		span *pb.Span
	}{
		{
			&pb.Span{
				Resource: "rrr",
				Type:     "aaa",
				Meta:     map[string]string{},
				SpanEvents: []*pb.SpanEvent{
					{
						Name: "evt",
						Attributes: map[string]*pb.AttributeAnyValue{
							"str": {
								Type:        pb.AttributeAnyValue_STRING_VALUE,
								StringValue: "5105-1051-0510-5100",
							},
							"int": {
								Type:     pb.AttributeAnyValue_INT_VALUE,
								IntValue: 5105105105105100,
							},
							"dbl": {
								Type:        pb.AttributeAnyValue_DOUBLE_VALUE,
								DoubleValue: 5105105105105100,
							},
							"arr": {
								Type: pb.AttributeAnyValue_ARRAY_VALUE,
								ArrayValue: &pb.AttributeArray{
									Values: []*pb.AttributeArrayValue{
										{
											Type:        pb.AttributeArrayValue_STRING_VALUE,
											StringValue: "5105-1051-0510-5100",
										},
										{
											Type:     pb.AttributeArrayValue_INT_VALUE,
											IntValue: 5105105105105100,
										},
										{
											Type:        pb.AttributeArrayValue_DOUBLE_VALUE,
											DoubleValue: 5105105105105100,
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
	for _, tc := range testCases {
		agnt.ObfuscateSpan(tc.span)
		for _, v := range tc.span.SpanEvents[0].Attributes {
			if v.Type == pb.AttributeAnyValue_ARRAY_VALUE {
				for _, arrayValue := range v.ArrayValue.Values {
					assert.Equal("?", arrayValue.StringValue)
				}
			} else {
				assert.Equal("?", v.StringValue)
			}
		}
	}
}

func TestObfuscateSpanV1CreditCards(t *testing.T) {
	const card = "5105-1051-0510-5100"
	newAgent := func(t *testing.T, enabled bool) *Agent {
		ctx, cancelFunc := context.WithCancel(t.Context())
		t.Cleanup(cancelFunc)
		cfg := config.New()
		cfg.Endpoints[0].APIKey = "test"
		cfg.Obfuscation = &config.ObfuscationConfig{
			CreditCards: obfuscate.CreditCardsConfig{Enabled: enabled},
		}
		return NewAgent(ctx, cfg, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, gzip.NewComponent())
	}
	newSpan := func() *idx.InternalSpan {
		st := idx.NewStringTable()
		str := func(s string) *idx.AnyValue {
			return &idx.AnyValue{Value: &idx.AnyValue_StringValueRef{StringValueRef: st.Add(s)}}
		}
		span := idx.NewInternalSpan(st, &idx.Span{
			Events: []*idx.SpanEvent{{
				NameRef: st.Add("evt"),
				Attributes: map[uint32]*idx.AnyValue{
					st.Add("str"):      str(card),
					st.Add("int"):      {Value: &idx.AnyValue_IntValue{IntValue: 5105105105105100}},
					st.Add("double"):   {Value: &idx.AnyValue_DoubleValue{DoubleValue: 5105105105105100}},
					st.Add("bytes"):    {Value: &idx.AnyValue_BytesValue{BytesValue: []byte(card)}},
					st.Add("bool"):     {Value: &idx.AnyValue_BoolValue{BoolValue: true}},
					st.Add("plain"):    str("hello"),
					st.Add("error"):    str(card), // excluded by ShouldObfuscateCCKey
					st.Add("nil-attr"): nil,
					st.Add("array"): {Value: &idx.AnyValue_ArrayValue{ArrayValue: &idx.ArrayValue{Values: []*idx.AnyValue{
						str(card),
						{Value: &idx.AnyValue_IntValue{IntValue: 5105105105105100}},
						{Value: &idx.AnyValue_DoubleValue{DoubleValue: 5105105105105100}},
						{Value: &idx.AnyValue_BoolValue{BoolValue: false}},
						str("hello"),
						nil,
						{Value: &idx.AnyValue_ArrayValue{ArrayValue: &idx.ArrayValue{Values: []*idx.AnyValue{str(card)}}}},
					}}}},
					st.Add("kvlist"): {Value: &idx.AnyValue_KeyValueList{KeyValueList: &idx.KeyValueList{KeyValues: []*idx.KeyValue{
						{Key: st.Add("card"), Value: str(card)},
						{Key: st.Add("error"), Value: str(card)}, // excluded by ShouldObfuscateCCKey
					}}}},
					st.Add("nil-array"): {Value: &idx.AnyValue_ArrayValue{}},
				},
			}},
		})
		span.SetStringAttribute("card.number", card)
		return span
	}
	get := func(t *testing.T, span *idx.InternalSpan, key string) *idx.AnyValue {
		v, ok := span.Events()[0].GetAttribute(key)
		require.True(t, ok, key)
		require.NotNil(t, v, key)
		return v
	}
	asString := func(span *idx.InternalSpan, v *idx.AnyValue) string { return v.AsString(span.Strings) }

	t.Run("enabled", func(t *testing.T) {
		span := newSpan()
		origArr := get(t, span, "array").GetArrayValue()
		origElem0 := origArr.Values[0]
		newAgent(t, true).obfuscateSpanV1(span)

		cc, _ := span.GetAttributeAsString("card.number")
		assert.Equal(t, "?", cc)
		for _, k := range []string{"str", "int", "double", "bytes"} {
			v := get(t, span, k)
			assert.IsType(t, &idx.AnyValue_StringValueRef{}, v.Value, k)
			assert.Equal(t, "?", asString(span, v), k)
		}
		assert.Equal(t, &idx.AnyValue_BoolValue{BoolValue: true}, get(t, span, "bool").Value)
		assert.Equal(t, "hello", asString(span, get(t, span, "plain")))
		assert.Equal(t, card, asString(span, get(t, span, "error")))
		arr := get(t, span, "array").GetArrayValue()
		require.NotNil(t, arr)
		require.Len(t, arr.Values, 7)
		assert.Equal(t, "?", asString(span, arr.Values[0]))
		assert.Equal(t, "?", asString(span, arr.Values[1]))
		assert.Equal(t, "?", asString(span, arr.Values[2]))
		assert.Equal(t, &idx.AnyValue_BoolValue{BoolValue: false}, arr.Values[3].Value)
		assert.Equal(t, "hello", asString(span, arr.Values[4]))
		assert.Nil(t, arr.Values[5])
		assert.Equal(t, "[?]", asString(span, arr.Values[6]))
		// Copy-on-write: the original shared ArrayValue slice must not be mutated.
		assert.Equal(t, origElem0, origArr.Values[0])
		kvl := get(t, span, "kvlist").GetKeyValueList()
		require.NotNil(t, kvl)
		require.Len(t, kvl.KeyValues, 2)
		assert.Equal(t, "?", asString(span, kvl.KeyValues[0].Value))
		assert.Equal(t, card, asString(span, kvl.KeyValues[1].Value))
		assert.Nil(t, get(t, span, "nil-array").GetArrayValue())
	})

	t.Run("disabled", func(t *testing.T) {
		span := newSpan()
		newAgent(t, false).obfuscateSpanV1(span)

		assert.Equal(t, card, asString(span, get(t, span, "str")))
		assert.Equal(t, &idx.AnyValue_IntValue{IntValue: 5105105105105100}, get(t, span, "int").Value)
		arr := get(t, span, "array").GetArrayValue()
		require.NotNil(t, arr)
		require.Len(t, arr.Values, 7)
		assert.Equal(t, card, asString(span, arr.Values[0]))
		assert.Equal(t, &idx.AnyValue_IntValue{IntValue: 5105105105105100}, arr.Values[1].Value)
		assert.Equal(t, &idx.AnyValue_DoubleValue{DoubleValue: 5105105105105100}, arr.Values[2].Value)
		assert.Nil(t, arr.Values[5])
		assert.Equal(t, "["+card+"]", asString(span, arr.Values[6]))
	})
}

func TestLexerObfuscation(t *testing.T) {
	ctx, cancelFunc := context.WithCancel(t.Context())
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	cfg.Features["sqllexer"] = struct{}{}
	agnt := NewAgent(ctx, cfg, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, gzip.NewComponent())
	defer cancelFunc()
	span := &pb.Span{
		Resource: "SELECT * FROM [u].[users]",
		Type:     "sql",
		Meta:     map[string]string{"db.type": "sqlserver"},
	}
	agnt.ObfuscateSpan(span)
	assert.Equal(t, "SELECT * FROM [u].[users]", span.Resource)
}

func TestObfuscateSpanParameterized(t *testing.T) {
	type RawTestCase struct {
		Name     string                 `json:"name"`
		Input    pb.Span                `json:"input"`
		Expected pb.Span                `json:"expected"`
		Config   map[string]interface{} `json:"config"`
	}
	f, err := os.Open("./testdata/obfuscation_test_spans.jsonl")
	assert.NoError(t, err)
	d := json.NewDecoder(f)
	for {
		var raw RawTestCase
		if err := d.Decode(&raw); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("failed to decode test case: %v", err)
		}
		t.Run("TestObfuscateSpanParameterized name="+raw.Name, func(t *testing.T) {
			assert.NotEmpty(t, raw.Name)

			var ocfg config.ObfuscationConfig
			decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
				Result:  &ocfg,
				TagName: "mapstructure",
			})
			assert.NoError(t, err)
			assert.NoError(t, decoder.Decode(raw.Config))

			ctx, cancelFunc := context.WithCancel(t.Context())
			defer cancelFunc()
			cfg := config.New()
			cfg.Endpoints[0].APIKey = "test"
			cfg.Features["sqllexer"] = struct{}{}
			cfg.Obfuscation = &ocfg
			agnt := NewAgent(ctx, cfg, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, gzip.NewComponent())
			agnt.ObfuscateSpan(&raw.Input)
			assertSpanEqual(t, &raw.Expected, &raw.Input)
		})
	}
}

func assertSpanEqual(t *testing.T, expected *pb.Span, actual *pb.Span) {
	assert.Equal(t, expected.Service, actual.Service)
	assert.Equal(t, expected.Name, actual.Name)
	assert.Equal(t, expected.Resource, actual.Resource)
	assert.Equal(t, expected.TraceID, actual.TraceID)
	assert.Equal(t, expected.SpanID, actual.SpanID)
	assert.Equal(t, expected.ParentID, actual.ParentID)
	assert.Equal(t, expected.Start, actual.Start)
	assert.Equal(t, expected.Duration, actual.Duration)
	assert.Equal(t, expected.Error, actual.Error)
	assert.Equal(t, expected.Meta, actual.Meta)
	assert.Equal(t, expected.Metrics, actual.Metrics)
	assert.Equal(t, expected.Type, actual.Type)
	assert.Equal(t, expected.MetaStruct, actual.MetaStruct)
	assert.Equal(t, expected.SpanLinks, actual.SpanLinks)
	assert.Equal(t, expected.SpanEvents, actual.SpanEvents)
}

// TestObfuscateSpanEventNilArrayValueDoesNotPanic verifies that obfuscating a
// span whose event attribute declares Type=ARRAY_VALUE but has a nil ArrayValue
// does not panic; the credit-card obfuscator skips the nil array.
func TestObfuscateSpanEventNilArrayValueDoesNotPanic(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := config.New()
	cfg.Endpoints[0].APIKey = "test"
	cfg.Obfuscation = &config.ObfuscationConfig{
		CreditCards: obfuscate.CreditCardsConfig{Enabled: true},
	}
	agnt := NewAgent(ctx, cfg, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, gzip.NewComponent())

	span := &pb.Span{
		Resource: "rrr",
		Type:     "aaa",
		Meta:     map[string]string{},
		SpanEvents: []*pb.SpanEvent{
			{
				Name: "evt",
				Attributes: map[string]*pb.AttributeAnyValue{
					// "cc" is not on the CC key denylist and does not start with
					// "_", so ShouldObfuscateCCKey returns true and the obfuscator
					// descends into the array branch.
					"cc": {
						Type:       pb.AttributeAnyValue_ARRAY_VALUE,
						ArrayValue: nil, // type says array, value is absent
					},
					// The msgpack decoder can store a nil element inside a
					// non-nil array (a nil wire element), which the obfuscator
					// must also tolerate.
					"cc2": {
						Type: pb.AttributeAnyValue_ARRAY_VALUE,
						ArrayValue: &pb.AttributeArray{
							Values: []*pb.AttributeArrayValue{nil},
						},
					},
				},
			},
		},
	}

	assert.NotPanics(t, func() {
		agnt.ObfuscateSpan(span)
	})

	// The attributes are left untouched.
	got := span.SpanEvents[0].Attributes["cc"]
	assert.Equal(t, pb.AttributeAnyValue_ARRAY_VALUE, got.Type)
	assert.Nil(t, got.ArrayValue)

	got2 := span.SpanEvents[0].Attributes["cc2"]
	assert.Equal(t, pb.AttributeAnyValue_ARRAY_VALUE, got2.Type)
	assert.Equal(t, []*pb.AttributeArrayValue{nil}, got2.ArrayValue.Values)
}
