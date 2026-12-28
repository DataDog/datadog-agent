// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package obfuscate

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func concurrentWorkerCount() int {
	return min(max(runtime.GOMAXPROCS(0)*4, 32), 64)
}

// runConcurrentStress launches a bounded worker pool behind a start barrier so all
// goroutines contend simultaneously on shared obfuscator state. Any error returned by
// fn is captured safely and asserted on the test goroutine.
func runConcurrentStress(t *testing.T, iterationsPerWorker int, fn func(worker, iter int) error) {
	t.Helper()
	workers := concurrentWorkerCount()
	start := make(chan struct{})
	var (
		wg      sync.WaitGroup
		errOnce sync.Once
		firstEr error
	)
	for w := range workers {
		wg.Go(func() {
			<-start
			for i := range iterationsPerWorker {
				if err := fn(w, i); err != nil {
					errOnce.Do(func() {
						firstEr = fmt.Errorf("worker %d iter %d: %w", w, i, err)
					})
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
	require.NoError(t, firstEr)
}

func TestObfuscateSQLConcurrently(t *testing.T) {
	t.Run("legacy_tokenizer_cached", func(t *testing.T) {
		cfg := Config{
			SQL: SQLConfig{
				TableNames:      true,
				CollectCommands: true,
				CollectComments: true,
				ReplaceDigits:   true,
			},
			Cache: CacheConfig{
				Enabled: true,
				MaxSize: 1024 * 1024,
			},
		}
		o := NewObfuscator(cfg)
		defer o.Stop()

		type sqlCase struct {
			query         string
			wantQuery     string
			wantTablesCSV string
			wantCommands  []string
			wantComments  []string
		}
		cases := []sqlCase{
			{
				query:         "SELECT id, email FROM users_2024 WHERE email = 'alice@example.com' AND age > 30",
				wantQuery:     "SELECT id, email FROM users_? WHERE email = ? AND age > ?",
				wantTablesCSV: "users_?",
				wantCommands:  []string{"SELECT"},
			},
			{
				query:         "/* trace */ INSERT INTO orders_99 (user_id, total, note) VALUES (42, 199.95, 'secret-note')",
				wantQuery:     "INSERT INTO orders_? ( user_id, total, note ) VALUES ( ? )",
				wantTablesCSV: "orders_?",
				wantCommands:  []string{"INSERT"},
				wantComments:  []string{"/* trace */"},
			},
			{
				query:         "UPDATE accounts SET password_hash = 'hunter2', balance = 5000 WHERE id IN (1, 2, 3, 4)",
				wantQuery:     "UPDATE accounts SET password_hash = ? balance = ? WHERE id IN ( ? )",
				wantTablesCSV: "accounts",
				wantCommands:  []string{"UPDATE"},
			},
			{
				query:         `SELECT * FROM logs WHERE message = 'it\'s a secret' AND code = 404`,
				wantQuery:     "SELECT * FROM logs WHERE message = ? AND code = ?",
				wantTablesCSV: "logs",
				wantCommands:  []string{"SELECT"},
			},
		}

		altOpts := SQLConfig{KeepSQLAlias: true}
		altOptsStr := `{"keep_sql_alias":true}`

		runConcurrentStress(t, 400, func(w, i int) error {
			tc := cases[(w+i)%len(cases)]
			var (
				oq  *ObfuscatedQuery
				err error
			)
			switch (w + i) % 3 {
			case 0:
				oq, err = o.ObfuscateSQLString(tc.query)
			case 1:
				oq, err = o.ObfuscateSQLStringForDBMS(tc.query, "postgres")
			case 2:
				oq, err = o.ObfuscateSQLStringWithOptions(
					"SELECT u.secret AS s FROM users u WHERE u.id = 12345",
					&altOpts,
					altOptsStr,
				)
				if err != nil {
					return fmt.Errorf("ObfuscateSQLStringWithOptions error: %w", err)
				}
				const wantAlt = "SELECT u.secret AS s FROM users u WHERE u.id = ?"
				if oq.Query != wantAlt {
					return fmt.Errorf("ObfuscateSQLStringWithOptions: got %q, want %q", oq.Query, wantAlt)
				}
				return nil
			}
			if err != nil {
				return fmt.Errorf("SQL obfuscation error for %q: %w", tc.query, err)
			}
			if oq.Query != tc.wantQuery {
				return fmt.Errorf("query mismatch: got %q, want %q", oq.Query, tc.wantQuery)
			}
			if oq.Metadata.TablesCSV != tc.wantTablesCSV {
				return fmt.Errorf("tables mismatch: got %q, want %q", oq.Metadata.TablesCSV, tc.wantTablesCSV)
			}
			if !slices.Equal(oq.Metadata.Commands, tc.wantCommands) {
				return fmt.Errorf("commands mismatch: got %v, want %v", oq.Metadata.Commands, tc.wantCommands)
			}
			if !slices.Equal(oq.Metadata.Comments, tc.wantComments) {
				return fmt.Errorf("comments mismatch: got %v, want %v", oq.Metadata.Comments, tc.wantComments)
			}
			return nil
		})
	})

	for _, cacheCfg := range []struct {
		name  string
		cache CacheConfig
	}{
		{name: "sqllexer_for_dbms_cached", cache: CacheConfig{Enabled: true, MaxSize: 1024 * 1024}},
		{name: "sqllexer_for_dbms_uncached", cache: CacheConfig{Enabled: false}},
	} {
		t.Run(cacheCfg.name, func(t *testing.T) {
			o := NewObfuscator(Config{
				SQL: SQLConfig{
					ObfuscationMode: ObfuscateAndNormalize,
					TableNames:      true,
					CollectCommands: true,
				},
				Cache: cacheCfg.cache,
			})
			defer o.Stop()

			cases := []struct {
				dbms      string
				query     string
				wantQuery string
			}{
				{
					dbms:      "postgres",
					query:     `SELECT * FROM "users" WHERE email = 'alice@example.com' AND id = 42`,
					wantQuery: "SELECT * FROM users WHERE email = ? AND id = ?",
				},
				{
					dbms:      "mysql",
					query:     "SELECT * FROM `orders` WHERE customer = \"bob@example.com\" AND total > 100",
					wantQuery: "SELECT * FROM orders WHERE customer = ? AND total > ?",
				},
				{
					dbms:      "sqlserver",
					query:     "SELECT [name] FROM [accounts] WHERE [ssn] = '123-45-6789' AND [id] = 7",
					wantQuery: "SELECT name FROM accounts WHERE ssn = ? AND id = ?",
				},
				// Same query across different DBMSes: double-quoted string is a literal in MySQL
				// but an identifier in PostgreSQL, verifying no cross-DBMS cache or DBMS aliasing.
				{
					dbms:      "mysql",
					query:     `SELECT * FROM t WHERE col = "sensitive_val"`,
					wantQuery: "SELECT * FROM t WHERE col = ?",
				},
				{
					dbms:      "postgres",
					query:     `SELECT * FROM t WHERE col = "sensitive_val"`,
					wantQuery: "SELECT * FROM t WHERE col = sensitive_val",
				},
				{
					dbms:      "",
					query:     "DELETE FROM sessions WHERE token = 'tok_live_secret_999' AND expires < 1700000000",
					wantQuery: "DELETE FROM sessions WHERE token = ? AND expires < ?",
				},
			}

			runConcurrentStress(t, 300, func(w, i int) error {
				tc := cases[(w+i)%len(cases)]
				oq, err := o.ObfuscateSQLStringForDBMS(tc.query, tc.dbms)
				if err != nil {
					return fmt.Errorf("ObfuscateSQLStringForDBMS(%q): %w", tc.dbms, err)
				}
				if oq.Query != tc.wantQuery {
					return fmt.Errorf("dbms=%q query mismatch: got %q, want %q", tc.dbms, oq.Query, tc.wantQuery)
				}
				return nil
			})
		})
	}
}

func TestObfuscateJSONTypesConcurrently(t *testing.T) {
	o := NewObfuscator(Config{
		SQL: SQLConfig{
			ObfuscationMode: ObfuscateOnly,
		},
		ES: JSONConfig{
			Enabled:    true,
			KeepValues: []string{"index", "type"},
		},
		OpenSearch: JSONConfig{
			Enabled:    true,
			KeepValues: []string{"index"},
		},
		Mongo: JSONConfig{
			Enabled:    true,
			KeepValues: []string{"collection"},
		},
		SQLExecPlan: JSONConfig{
			Enabled:            true,
			KeepValues:         []string{"Node Type"},
			ObfuscateSQLValues: []string{"Filter"},
		},
		SQLExecPlanNormalize: JSONConfig{
			Enabled:            true,
			KeepValues:         []string{"Node Type"},
			ObfuscateSQLValues: []string{"Filter"},
		},
		Cache: CacheConfig{
			Enabled: true,
			MaxSize: 1024 * 1024,
		},
	})
	defer o.Stop()

	type jsonCase struct {
		name string
		fn   func() (string, error)
		want string
	}
	cases := []jsonCase{
		{
			name: "es_match",
			fn: func() (string, error) {
				return o.ObfuscateElasticSearchString(`{"index":"users","query":{"match":{"email":"alice@example.com"}}}`), nil
			},
			want: `{"index":"users","query":{"match":{"email":"?"}}}`,
		},
		{
			name: "es_bool",
			fn: func() (string, error) {
				return o.ObfuscateElasticSearchString(`{"type":"doc","query":{"bool":{"must":[{"term":{"ssn":"123-45-6789"}},{"range":{"age":{"gte":21}}}]}}}`), nil
			},
			want: `{"type":"doc","query":{"bool":{"must":[{"term":{"ssn":"?"}},{"range":{"age":{"gte":"?"}}}]}}}`,
		},
		{
			name: "es_arrays_and_kept_non_strings",
			fn: func() (string, error) {
				return o.ObfuscateElasticSearchString(`{"index":[10,20],"items":["secret-a","secret-b"],"nested":{"token":"xyz","type":{"code":200}}}`), nil
			},
			want: `{"index":[10,20],"items":["?","?"],"nested":{"token":"?","type":{"code":200}}}`,
		},
		{
			name: "opensearch",
			fn: func() (string, error) {
				return o.ObfuscateOpenSearchString(`{"index":"logs","query":{"term":{"secret_key":"top-secret-value"}}}`), nil
			},
			want: `{"index":"logs","query":{"term":{"secret_key":"?"}}}`,
		},
		{
			name: "mongo_find",
			fn: func() (string, error) {
				return o.ObfuscateMongoDBString(`{"collection":"customers","filter":{"email":"bob@example.com","pin":9876}}`), nil
			},
			want: `{"collection":"customers","filter":{"email":"?","pin":"?"}}`,
		},
		{
			name: "mongo_update",
			fn: func() (string, error) {
				return o.ObfuscateMongoDBString(`{"collection":"sessions","$set":{"token":"tok_abc123","active":true}}`), nil
			},
			want: `{"collection":"sessions","$set":{"token":"?","active":"?"}}`,
		},
		{
			name: "sql_exec_plan",
			fn: func() (string, error) {
				return o.ObfuscateSQLExecPlan(`{"Node Type":"Seq Scan","Filter":"(email = 'alice@example.com' AND id = 42)","Actual Rows":10}`, false)
			},
			want: `{"Node Type":"Seq Scan","Filter":"(email = ? AND id = ?)","Actual Rows":"?"}`,
		},
		{
			name: "sql_exec_plan_normalize",
			fn: func() (string, error) {
				return o.ObfuscateSQLExecPlan(`{"Node Type":"Index Scan","Filter":"(token = 'secret_val_99')","Total Cost":12.5}`, true)
			},
			want: `{"Node Type":"Index Scan","Filter":"(token = ?)","Total Cost":"?"}`,
		},
	}

	runConcurrentStress(t, 400, func(w, i int) error {
		tc := cases[(w+i)%len(cases)]
		got, err := tc.fn()
		if err != nil {
			return fmt.Errorf("%s returned error: %w", tc.name, err)
		}
		if got != tc.want {
			return fmt.Errorf("%s mismatch: got %q, want %q", tc.name, got, tc.want)
		}
		return nil
	})
}

func TestObfuscateAllConcurrently(t *testing.T) {
	o := NewObfuscator(Config{
		SQL: SQLConfig{
			TableNames:      true,
			ObfuscationMode: ObfuscateAndNormalize,
		},
		ES: JSONConfig{
			Enabled:    true,
			KeepValues: []string{"index"},
		},
		Mongo: JSONConfig{
			Enabled:    true,
			KeepValues: []string{"collection"},
		},
		Redis: RedisConfig{
			Enabled: true,
		},
		HTTP: HTTPConfig{
			RemoveQueryString: true,
			RemovePathDigits:  true,
		},
		CreditCard: CreditCardsConfig{
			Enabled:    true,
			Luhn:       true,
			KeepValues: []string{"safe_id"},
		},
		Cache: CacheConfig{
			Enabled: true,
			MaxSize: 1024 * 1024,
		},
	})
	defer o.Stop()

	runConcurrentStress(t, 300, func(w, i int) error {
		switch (w + i) % 6 {
		case 0:
			oq, err := o.ObfuscateSQLStringForDBMS("SELECT * FROM payments WHERE card_holder = 'Alice' AND amount = 500", "postgres")
			if err != nil {
				return err
			}
			if want := "SELECT * FROM payments WHERE card_holder = ? AND amount = ?"; oq.Query != want {
				return fmt.Errorf("sql: got %q, want %q", oq.Query, want)
			}
		case 1:
			got := o.ObfuscateElasticSearchString(`{"index":"audit","query":{"term":{"user":"alice@example.com"}}}`)
			if want := `{"index":"audit","query":{"term":{"user":"?"}}}`; got != want {
				return fmt.Errorf("es: got %q, want %q", got, want)
			}
		case 2:
			got := o.ObfuscateMongoDBString(`{"collection":"users","filter":{"ssn":"123-45-6789"}}`)
			if want := `{"collection":"users","filter":{"ssn":"?"}}`; got != want {
				return fmt.Errorf("mongo: got %q, want %q", got, want)
			}
		case 3:
			got := o.ObfuscateRedisString("SET auth:alice secret-session-token EX 300")
			if want := "SET auth:alice ? EX 300"; got != want {
				return fmt.Errorf("redis: got %q, want %q", got, want)
			}
		case 4:
			got := o.ObfuscateURLString("https://alice:pw@api.example.com/users/999/cards?cvv=123")
			if want := "https://api.example.com/users/?/cards?"; got != want {
				return fmt.Errorf("http: got %q, want %q", got, want)
			}
		case 5:
			if !o.ShouldObfuscateCCKey("card_number") || o.ShouldObfuscateCCKey("safe_id") {
				return errors.New("cc key check failed")
			}
			if got := o.ObfuscateCreditCardNumber("4166 6766 6766 6746"); got != "?" {
				return fmt.Errorf("cc: got %q, want %q", got, "?")
			}
		}
		return nil
	})
}
