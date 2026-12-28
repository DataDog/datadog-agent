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

	t.Run("sqllexer_for_dbms_cached", func(t *testing.T) {
		o := NewObfuscator(Config{
			SQL: SQLConfig{
				ObfuscationMode: ObfuscateAndNormalize,
				TableNames:      true,
				CollectCommands: true,
			},
			Cache: CacheConfig{
				Enabled: true,
				MaxSize: 1024 * 1024,
			},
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

func TestObfuscateRedisConcurrently(t *testing.T) {
	o := NewObfuscator(Config{
		Redis: RedisConfig{Enabled: true},
	})
	defer o.Stop()

	type redisCase struct {
		name string
		fn   func() string
		want string
	}
	cases := []redisCase{
		{
			name: "obfuscate_set",
			fn:   func() string { return o.ObfuscateRedisString(`SET session:user1 "super-secret-token" EX 3600`) },
			want: "SET session:user1 ? EX 3600",
		},
		{
			name: "obfuscate_auth",
			fn:   func() string { return o.ObfuscateRedisString("AUTH my-super-secret-password") },
			want: "AUTH ?",
		},
		{
			name: "obfuscate_hset",
			fn:   func() string { return o.ObfuscateRedisString("HSET user:42 email alice@example.com phone 555-0199") },
			want: "HSET user:42 email ? phone ?",
		},
		{
			name: "obfuscate_multiline",
			fn:   func() string { return o.ObfuscateRedisString("SET k1 secret1\nMSET k2 secret2 k3 secret3") },
			want: "SET k1 ?\nMSET k2 ? k3 ?",
		},
		{
			name: "obfuscate_config_set",
			fn:   func() string { return o.ObfuscateRedisString("CONFIG SET requirepass s3cr3tpass") },
			want: "CONFIG SET requirepass ?",
		},
		{
			name: "remove_all_args_set",
			fn:   func() string { return o.RemoveAllRedisArgs("SET user:42 secret-value EX 60") },
			want: "SET ?",
		},
		{
			name: "remove_all_args_compound",
			fn:   func() string { return o.RemoveAllRedisArgs("CONFIG SET requirepass s3cr3tpass") },
			want: "CONFIG SET ?",
		},
		{
			name: "quantize_single",
			fn:   func() string { return o.QuantizeRedisString("SET session:user1 secret-value EX 3600") },
			want: "SET",
		},
		{
			name: "quantize_compound_pipeline",
			fn: func() string {
				return o.QuantizeRedisString("CONFIG SET requirepass secret\nGET k1\nSET k2 val\nDEL k3")
			},
			want: "CONFIG SET GET SET ...",
		},
	}

	runConcurrentStress(t, 500, func(w, i int) error {
		tc := cases[(w+i)%len(cases)]
		if got := tc.fn(); got != tc.want {
			return fmt.Errorf("%s mismatch: got %q, want %q", tc.name, got, tc.want)
		}
		return nil
	})
}

func TestObfuscateHTTPConcurrently(t *testing.T) {
	o := NewObfuscator(Config{
		HTTP: HTTPConfig{
			RemoveQueryString: true,
			RemovePathDigits:  true,
		},
	})
	defer o.Stop()

	cases := []inOutTest{
		{
			in:  "https://alice:s3cr3t@api.example.com/api/users/12345/orders/98765?token=abc&email=alice@example.com",
			out: "https://api.example.com/api/users/?/orders/??",
		},
		{
			in:  "http://service.internal/items/abc123def/details?api_key=secret#section",
			out: "http://service.internal/items/?/details?#section",
		},
		{
			in:  "https://example.com/healthz",
			out: "https://example.com/healthz",
		},
		{
			in:  "http://user:pass@foo.com/accounts/42/profile",
			out: "http://foo.com/accounts/?/profile",
		},
		{
			in:  "http://example.com/search?q=sensitive-query&page=2",
			out: "http://example.com/search?",
		},
		{
			in:  "://invalid-url-with-secret",
			out: "?",
		},
	}

	runConcurrentStress(t, 500, func(w, i int) error {
		tc := cases[(w+i)%len(cases)]
		if got := o.ObfuscateURLString(tc.in); got != tc.out {
			return fmt.Errorf("ObfuscateURLString(%q): got %q, want %q", tc.in, got, tc.out)
		}
		return nil
	})
}

func TestObfuscateCreditCardConcurrently(t *testing.T) {
	for _, luhn := range []bool{true, false} {
		t.Run(fmt.Sprintf("luhn_%t", luhn), func(t *testing.T) {
			o := NewObfuscator(Config{
				CreditCard: CreditCardsConfig{
					Enabled:    true,
					Luhn:       luhn,
					KeepValues: []string{"safe_card_tag", "invoice_ref"},
				},
			})
			defer o.Stop()

			luhnInvalidWant := "4111 1111 1111 1112"
			if !luhn {
				luhnInvalidWant = "?"
			}

			valCases := []inOutTest{
				{in: "4166 6766 6766 6746", out: "?"},
				{in: "4111-1111-1111-1111", out: "?"},
				{in: "5500000000000004", out: "?"},
				{in: "378282246310005", out: "?"},
				{in: "6011111111111117", out: "?"},
				{in: "4111 1111 1111 1112", out: luhnInvalidWant},
				{in: "not-a-card-number", out: "not-a-card-number"},
				{in: "1234567890", out: "1234567890"},
			}
			keyCases := []struct {
				key  string
				want bool
			}{
				{key: "credit_card_number", want: true},
				{key: "payment.card", want: true},
				{key: "safe_card_tag", want: false},
				{key: "invoice_ref", want: false},
				{key: "account_id", want: false},
				{key: "_dd.internal", want: false},
				{key: "databricks_job_id", want: false},
			}

			runConcurrentStress(t, 500, func(w, i int) error {
				vc := valCases[(w+i)%len(valCases)]
				if got := o.ObfuscateCreditCardNumber(vc.in); got != vc.out {
					return fmt.Errorf("ObfuscateCreditCardNumber(%q): got %q, want %q", vc.in, got, vc.out)
				}
				kc := keyCases[(w+i)%len(keyCases)]
				if got := o.ShouldObfuscateCCKey(kc.key); got != kc.want {
					return fmt.Errorf("ShouldObfuscateCCKey(%q): got %t, want %t", kc.key, got, kc.want)
				}
				return nil
			})
		})
	}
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
