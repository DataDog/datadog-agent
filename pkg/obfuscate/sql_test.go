// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package obfuscate

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
)

type sqlTestCase struct {
	query    string
	expected string
}

type sqlTokenizerTestCase struct {
	str          string
	expected     string
	expectedKind TokenKind
}

func TestScanDollarQuotedString(t *testing.T) {
	for _, tt := range []struct {
		in  string
		out string
		err bool
	}{
		{`$tag$abc$tag$`, `abc`, false},
		{`$func$abc$func$`, `abc`, false},
		{`$tag$textwith\n\rnewlinesand\r\\\$tag$`, `textwith\n\rnewlinesand\r\\\`, false},
		{`$tag$ab$tactac$tx$tag$`, `ab$tactac$tx`, false},
		{`$$abc$$`, `abc`, false},
		{`$$abc`, `abc`, true},
		{`$$abc$`, `abc`, true},
		// A tag cannot contain '$', so a '$' right after the opening tag starts the
		// content (or the closing tag), and is never an escaped delimiter.
		{`$tag$$tag$`, ``, false},
		{`$eEGKEwMKHi$$eEGKEwMKHi$`, ``, false},
		{`$tag$$5.00$tag$`, `$5.00`, false},
		{`$tag$$$tag$`, `$`, false},
	} {
		t.Run("", func(t *testing.T) {
			tok := NewSQLTokenizer(tt.in, false, nil)
			kind, str := tok.Scan()
			if tt.err {
				if kind != LexError {
					t.Fatalf("Expected error, got %s", kind)
				}
				return
			}
			assert.Equal(t, tt.out, string(str))
			assert.Equal(t, DollarQuotedString, kind)
		})
	}

	t.Run("dollar_quoted_func", func(t *testing.T) {
		t.Run("off", func(t *testing.T) {
			tok := NewSQLTokenizer("$func$abc$func$", false, nil)
			kind, _ := tok.Scan()
			assert.Equal(t, DollarQuotedString, kind)
		})

		t.Run("on", func(t *testing.T) {
			tok := NewSQLTokenizer("$func$abc$func$", false, &SQLConfig{
				DollarQuotedFunc: true,
			})
			kind, _ := tok.Scan()
			assert.Equal(t, DollarQuotedFunc, kind)
		})
	})
}

func TestSQLMetadata(t *testing.T) {
	assert := assert.New(t)
	for _, tt := range []struct {
		in, out  string
		cfg      SQLConfig
		metadata SQLMetadata
	}{
		{
			`
/* Multi-line comment */
SELECT * FROM clients WHERE (clients.first_name = 'Andy') LIMIT 1 BEGIN INSERT INTO owners (created_at, first_name, locked, orders_count, updated_at) VALUES ('2011-08-30 05:22:57', 'Andy', 1, NULL, '2011-08-30 05:22:57') COMMIT`,
			"SELECT * FROM clients WHERE ( clients.first_name = ? ) LIMIT ? BEGIN INSERT INTO owners ( created_at, first_name, locked, orders_count, updated_at ) VALUES ( ? ) COMMIT",
			SQLConfig{
				TableNames:      true,
				CollectCommands: true,
				CollectComments: true,
				ReplaceDigits:   false,
			},
			SQLMetadata{
				TablesCSV: "clients,owners",
				Commands:  []string{"SELECT", "BEGIN", "INSERT", "COMMIT"},
				Comments:  []string{"/* Multi-line comment */"},
			},
		},
		{
			`
-- Single line comment
-- Another single line comment
-- Another another single line comment
GRANT USAGE, DELETE ON SCHEMA datadog TO datadog`,
			"GRANT USAGE, DELETE ON SCHEMA datadog TO datadog",
			SQLConfig{
				TableNames:      true,
				CollectCommands: true,
				CollectComments: true,
				ReplaceDigits:   false,
			},
			SQLMetadata{
				TablesCSV: "",
				Commands:  []string{"GRANT", "DELETE"},
				Comments: []string{
					"-- Single line comment",
					"-- Another single line comment",
					"-- Another another single line comment",
				},
			},
		},
		{
			// Complex query is sourced and modified from https://www.ibm.com/support/knowledgecenter/SSCRJT_6.0.0/com.ibm.swg.im.bigsql.doc/doc/tut_bsql_uc_complex_query.html
			`
/* Multi-line comment
with line breaks */
WITH sales AS
(SELECT sf2.*
	FROM gosalesdw28391.sls_order_method_dim AS md,
		gosalesdw1920.sls_product_dim391 AS pd190,
		gosalesdw3819.emp_employee_dim AS ed,
		gosalesdw3919.sls_sales_fact3819 AS sf2
	WHERE pd190.product_key = sf2.product_key
	AND pd190.product_number381 > 10000
	AND pd190.base_product_key > 30
	AND md.order_method_key = sf2.order_method_key8319
	AND md.order_method_code > 5
	AND ed.employee_key = sf2.employee_key
	AND ed.manager_code1 > 20),
inventory3118 AS
(SELECT if.*
	FROM gosalesdw1592.go_branch_dim AS bd3221,
	gosalesdw.dist_inventory_fact AS if
	WHERE if.branch_key = bd3221.branch_key
	AND bd3221.branch_code > 20)
SELECT sales1828.product_key AS PROD_KEY,
SUM(CAST (inventory3118.quantity_shipped AS BIGINT)) AS INV_SHIPPED3118,
SUM(CAST (sales1828.quantity AS BIGINT)) AS PROD_QUANTITY,
RANK() OVER ( ORDER BY SUM(CAST (sales1828.quantity AS BIGINT)) DESC) AS PROD_RANK
FROM sales1828, inventory3118
WHERE sales1828.product_key = inventory3118.product_key
GROUP BY sales1828.product_key`,
			"WITH sales SELECT sf?.* FROM gosalesdw?.sls_order_method_dim, gosalesdw?.sls_product_dim?, gosalesdw?.emp_employee_dim, gosalesdw?.sls_sales_fact? WHERE pd?.product_key = sf?.product_key AND pd?.product_number? > ? AND pd?.base_product_key > ? AND md.order_method_key = sf?.order_method_key? AND md.order_method_code > ? AND ed.employee_key = sf?.employee_key AND ed.manager_code? > ? ) inventory? SELECT if.* FROM gosalesdw?.go_branch_dim, gosalesdw.dist_inventory_fact WHERE if.branch_key = bd?.branch_key AND bd?.branch_code > ? ) SELECT sales?.product_key, SUM ( CAST ( inventory?.quantity_shipped ) ), SUM ( CAST ( sales?.quantity ) ), RANK ( ) OVER ( ORDER BY SUM ( CAST ( sales?.quantity ) ) DESC ) FROM sales?, inventory? WHERE sales?.product_key = inventory?.product_key GROUP BY sales?.product_key",
			SQLConfig{
				TableNames:      true,
				CollectCommands: true,
				CollectComments: true,
				ReplaceDigits:   true,
			},
			SQLMetadata{
				TablesCSV: "gosalesdw?.sls_order_method_dim,gosalesdw?.go_branch_dim,sales?",
				Commands:  []string{"SELECT", "SELECT", "SELECT"},
				Comments:  []string{"/* Multi-line comment with line breaks */"},
			},
		},
		{
			`
/*
Multi-line comment
with line breaks
*/
/* Two multi-line comments with
line breaks */
SELECT clients.* FROM clients INNER JOIN posts ON posts.author_id = author.id AND posts.published = 't'`,
			"SELECT clients.* FROM clients INNER JOIN posts ON posts.author_id = author.id AND posts.published = ?",
			SQLConfig{
				TableNames:      false,
				CollectCommands: false,
				CollectComments: false,
				ReplaceDigits:   false,
			},
			SQLMetadata{
				TablesCSV: "",
				Commands:  []string(nil),
				Comments:  []string(nil),
			},
		},
		{
			`CREATE TRIGGER dogwatcher SELECT ON w1 BEFORE (UPDATE d1 SET (c1, c2, c3) = (c1 + 1, c2 + 1, c3 + 1))`,
			"CREATE TRIGGER dogwatcher SELECT ON w1 BEFORE ( UPDATE d1 SET ( c1, c2, c3 ) = ( c1 + ? c2 + ? c3 + ? ) )",
			SQLConfig{
				TableNames:      true,
				CollectCommands: true,
				CollectComments: false,
				ReplaceDigits:   false,
			},
			SQLMetadata{
				TablesCSV: "d1",
				Commands:  []string{"CREATE", "SELECT", "UPDATE"},
			},
		},
		{
			`
-- Testing table value constructor SQL expression
SELECT * FROM (VALUES (1, 'dog')) AS d (id, animal)`,
			"SELECT * FROM ( VALUES ( ? ) ) ( id, animal )",
			SQLConfig{
				TableNames:      true,
				CollectCommands: true,
				CollectComments: false,
				ReplaceDigits:   false,
			},
			SQLMetadata{
				TablesCSV: "",
				Commands:  []string{"SELECT"},
			},
		},
		{
			`ALTER TABLE table DROP COLUMN column`,
			"ALTER TABLE table DROP COLUMN column",
			SQLConfig{
				TableNames:      true,
				CollectCommands: true,
				CollectComments: false,
				ReplaceDigits:   false,
			},
			SQLMetadata{
				TablesCSV: "",
				Commands:  []string{"ALTER", "DROP"},
			},
		},
		{
			`REVOKE ALL ON SCHEMA datadog FROM datadog`,
			"REVOKE ALL ON SCHEMA datadog FROM datadog",
			SQLConfig{
				TableNames:      true,
				CollectCommands: true,
				CollectComments: false,
				ReplaceDigits:   false,
			},
			SQLMetadata{
				TablesCSV: "datadog",
				Commands:  []string{"REVOKE"},
			},
		},
		{
			`TRUNCATE TABLE datadog`,
			"TRUNCATE TABLE datadog",
			SQLConfig{
				TableNames:      true,
				CollectCommands: true,
				CollectComments: false,
				ReplaceDigits:   false,
			},
			SQLMetadata{
				TablesCSV: "",
				Commands:  []string{"TRUNCATE"},
			},
		},
		{
			// Sourced from: SQL and Relational Theory, 2nd Edition by C.J. Date
			`
-- Testing explicit table SQL expression
WITH T1 AS (SELECT PNO , PNAME , COLOR , WEIGHT , CITY FROM P WHERE  CITY = 'London'),
T2 AS (SELECT PNO, PNAME, COLOR, WEIGHT, CITY, 2 * WEIGHT AS NEW_WEIGHT, 'Oslo' AS NEW_CITY FROM T1),
T3 AS ( SELECT PNO , PNAME, COLOR, NEW_WEIGHT AS WEIGHT, NEW_CITY AS CITY FROM T2),
T4 AS ( TABLE P EXCEPT CORRESPONDING TABLE T1)
TABLE T4 UNION CORRESPONDING TABLE T3`,
			"WITH T1 SELECT PNO, PNAME, COLOR, WEIGHT, CITY FROM P WHERE CITY = ? ) T2 SELECT PNO, PNAME, COLOR, WEIGHT, CITY, ? * WEIGHT, ? FROM T1 ), T3 SELECT PNO, PNAME, COLOR, NEW_WEIGHT, NEW_CITY FROM T2 ), T4 TABLE P EXCEPT CORRESPONDING TABLE T1 ) TABLE T4 UNION CORRESPONDING TABLE T3",
			SQLConfig{
				TableNames:      true,
				CollectCommands: true,
				CollectComments: true,
				ReplaceDigits:   false,
			},
			SQLMetadata{
				TablesCSV: "P,T1,T2",
				Commands:  []string{"SELECT", "SELECT", "SELECT"},
				Comments: []string{
					"-- Testing explicit table SQL expression",
				},
			},
		},
	} {
		t.Run("", func(_ *testing.T) {
			oq, err := NewObfuscator(Config{SQL: tt.cfg}).ObfuscateSQLString(tt.in)
			assert.NoError(err)
			assert.Equal(tt.out, oq.Query)
			assert.Equal(tt.metadata.TablesCSV, oq.Metadata.TablesCSV)
			assert.Equal(tt.metadata.Commands, oq.Metadata.Commands)
			assert.Equal(tt.metadata.Comments, oq.Metadata.Comments)
			size := len(tt.metadata.TablesCSV)
			for _, s := range slices.Concat(tt.metadata.Commands, tt.metadata.Comments) {
				size += len(s)
			}
			assert.Equal(int64(size), oq.Metadata.Size)
			// Cost() includes the query text size, metadata size and struct overhead
			assert.Equal(oq.Cost()-int64(len(oq.Query))-oq.Metadata.Size, int64(320))
		})
	}
}

func TestSQLTokenizerIgnoreEscapeFalse(t *testing.T) {
	cases := []sqlTokenizerTestCase{
		{
			`'Simple string'`,
			"Simple string",
			String,
		},
		{
			`'String with backslash at end \'`,
			"String with backslash at end '",
			LexError,
		},
		{
			`'String with backslash \ in the middle'`,
			"String with backslash  in the middle",
			String,
		},
		{
			`'String with double-backslash at end \\'`,
			"String with double-backslash at end \\",
			String,
		},
		{
			`'String with double-backslash \\ in the middle'`,
			"String with double-backslash \\ in the middle",
			String,
		},
		{
			`'String with backslash-escaped quote at end \''`,
			"String with backslash-escaped quote at end '",
			String,
		},
		{
			`'String with backslash-escaped quote \' in middle'`,
			"String with backslash-escaped quote ' in middle",
			String,
		},
		{
			`'String with backslash-escaped embedded string \'foo\' in the middle'`,
			"String with backslash-escaped embedded string 'foo' in the middle",
			String,
		},
		{
			`'String with backslash-escaped embedded string at end \'foo\''`,
			"String with backslash-escaped embedded string at end 'foo'",
			String,
		},
		{
			`'String with double-backslash-escaped embedded string at the end \\'foo\\''`,
			"String with double-backslash-escaped embedded string at the end \\",
			String,
		},
		{
			`'String with double-backslash-escaped embedded string \\'foo\\' in the middle'`,
			"String with double-backslash-escaped embedded string \\",
			String,
		},
		{
			`'String with backslash-escaped embedded string \'foo\' in the middle followed by one at the end \'`,
			"String with backslash-escaped embedded string 'foo' in the middle followed by one at the end '",
			LexError,
		},
		{
			`'String with embedded string at end ''foo'''`,
			"String with embedded string at end 'foo'",
			String,
		},
		{
			`'String with embedded string ''foo'' in the middle'`,
			"String with embedded string 'foo' in the middle",
			String,
		},
		{
			`'String with tab at end	'`,
			"String with tab at end\t",
			String,
		},
		{
			`'String with tab	in the middle'`,
			"String with tab\tin the middle",
			String,
		},
		{
			`'String with newline at the end
'`,
			"String with newline at the end\n",
			String,
		},
		{
			`'String with newline
in the middle'`,
			"String with newline\nin the middle",
			String,
		},
		{
			`'Simple string missing closing quote`,
			"Simple string missing closing quote",
			LexError,
		},
		{
			`'String missing closing quote with backslash at end \`,
			"String missing closing quote with backslash at end ",
			LexError,
		},
		{
			`'String with backslash \ in the middle missing closing quote`,
			"String with backslash  in the middle missing closing quote",
			LexError,
		},
		{
			`::`,
			`::`,
			ColonCast,
		},
		// The following case will treat the final quote as unescaped
		{
			`'String missing closing quote with backslash-escaped quote at end \'`,
			"String missing closing quote with backslash-escaped quote at end '",
			LexError,
		},
	}

	for _, c := range cases {
		t.Run("tokenize_"+c.str, func(t *testing.T) {
			tokenizer := NewSQLTokenizer(c.str, false, nil)
			kind, buffer := tokenizer.Scan()
			assert.Equal(t, c.expectedKind, kind)
			assert.Equal(t, c.expected, string(buffer))
		})
	}
}

func TestSQLTokenizerIgnoreEscapeTrue(t *testing.T) {
	cases := []sqlTokenizerTestCase{
		{
			`'Simple string'`,
			"Simple string",
			String,
		},
		{
			`'String with backslash at end \'`,
			"String with backslash at end \\",
			String,
		},
		{
			`'String with backslash \ in the middle'`,
			"String with backslash \\ in the middle",
			String,
		},
		{
			`'String with double-backslash at end \\'`,
			"String with double-backslash at end \\\\",
			String,
		},
		{
			`'String with double-backslash \\ in the middle'`,
			"String with double-backslash \\\\ in the middle",
			String,
		},
		// The following case will treat backslash as literal and double single quote as a single quote
		// thus missing the final single quote
		{
			`'String with backslash-escaped quote at end \''`,
			"String with backslash-escaped quote at end \\'",
			LexError,
		},
		{
			`'String with backslash-escaped quote \' in middle'`,
			"String with backslash-escaped quote \\",
			String,
		},
		{
			`'String with backslash-escaped embedded string at the end \'foo\''`,
			"String with backslash-escaped embedded string at the end \\",
			String,
		},
		{
			`'String with backslash-escaped embedded string \'foo\' in the middle'`,
			"String with backslash-escaped embedded string \\",
			String,
		},
		{
			`'String with double-backslash-escaped embedded string at end \\'foo\\''`,
			"String with double-backslash-escaped embedded string at end \\\\",
			String,
		},
		{
			`'String with double-backslash-escaped embedded string \\'foo\\' in the middle'`,
			"String with double-backslash-escaped embedded string \\\\",
			String,
		},
		{
			`'String with backslash-escaped embedded string \'foo\' in the middle followed by one at the end \'`,
			"String with backslash-escaped embedded string \\",
			String,
		},
		{
			`'String with embedded string at end ''foo'''`,
			"String with embedded string at end 'foo'",
			String,
		},
		{
			`'String with embedded string ''foo'' in the middle'`,
			"String with embedded string 'foo' in the middle",
			String,
		},
		{
			`'String with tab at end	'`,
			"String with tab at end\t",
			String,
		},
		{
			`'String with tab	in the middle'`,
			"String with tab\tin the middle",
			String,
		},
		{
			`'String with newline at the end
'`,
			"String with newline at the end\n",
			String,
		},
		{
			`'String with newline
in the middle'`,
			"String with newline\nin the middle",
			String,
		},
		{
			`'Simple string missing closing quote`,
			"Simple string missing closing quote",
			LexError,
		},
		{
			`'String missing closing quote with backslash at end \`,
			"String missing closing quote with backslash at end \\",
			LexError,
		},
		{
			`'String with backslash \ in the middle missing closing quote`,
			"String with backslash \\ in the middle missing closing quote",
			LexError,
		},
		// The following case will treat the final quote as unescaped
		{
			`'String missing closing quote with backslash-escaped quote at end \'`,
			"String missing closing quote with backslash-escaped quote at end \\",
			String,
		},
	}

	for _, c := range cases {
		t.Run("tokenize_"+c.str, func(t *testing.T) {
			tokenizer := NewSQLTokenizer(c.str, true, nil)
			tokenizer.literalEscapes = true
			kind, buffer := tokenizer.Scan()
			assert.Equal(t, c.expectedKind, kind)
			assert.Equal(t, c.expected, string(buffer))
		})
	}
}

// TestSQLTableNames checks the table names collected with ReplaceDigits. The obfuscated
// queries themselves are covered by testdata/sql_obfuscation.jsonl.
func TestSQLTableNames(t *testing.T) {
	for _, tt := range []struct {
		in     string
		dbms   string
		tables string
	}{
		{in: "select * from `backslashes` where id = 42", tables: "backslashes"},
		{in: `select * from "double-quotes" where id = 42`, tables: "double-quotes"},
		{in: "SELECT host FROM ec2_status WHERE org_id = 42", tables: "ec?_status"},
		{in: "SELECT * FROM (SELECT * FROM nested_table)", tables: "nested_table"},
		{in: "SELECT host.id AS host_id FROM host JOIN host_alias ON host_alias.host_id = host.id", tables: "host,host_alias"},
		{in: "REPLACE INTO sales_2019_07_01 (a) VALUES ((SELECT b FROM item1001))", tables: "sales_?_?_?,item?"},
		{in: "SELECT a FROM t1 JOIN t2 ON a = b", tables: "t?"},
		{in: "SELECT * FROM 1_users", tables: ""},
		{in: "select * from ##GlobalTemp where id = 1", dbms: DBMSSQLServer, tables: ""},
		{in: "SELECT * from [db_users] where [id] = @1", dbms: DBMSSQLServer, tables: "db_users"},
	} {
		t.Run(tt.in, func(t *testing.T) {
			cfg := SQLConfig{DBMS: tt.dbms, TableNames: true, ReplaceDigits: true}
			oq, err := NewObfuscator(Config{SQL: cfg}).ObfuscateSQLString(tt.in)
			require.NoError(t, err)
			assert.Equal(t, tt.tables, oq.Metadata.TablesCSV)

			cfg.TableNames = false
			oq, err = NewObfuscator(Config{SQL: cfg}).ObfuscateSQLString(tt.in)
			require.NoError(t, err)
			assert.Empty(t, oq.Metadata.TablesCSV)
		})
	}
}

func TestObfuscateSQLStringForDBMS(t *testing.T) {
	for _, mode := range []ObfuscationMode{"", ObfuscateOnly, ObfuscateAndNormalize} {
		t.Run(string(mode), func(t *testing.T) {
			o := NewObfuscator(Config{SQL: SQLConfig{ObfuscationMode: mode}})
			oq, err := o.ObfuscateSQLStringForDBMS("SELECT q'[it's]' FROM dual", DBMSOracle)
			require.NoError(t, err)
			assert.Equal(t, "SELECT ? FROM dual", oq.Query)
		})
	}
}

func TestSQLErrors(t *testing.T) {
	cases := []sqlTestCase{
		{
			"",
			"result is empty",
		},
		{
			"SELECT a FROM b WHERE a.x !* 2",
			`at position 27: unexpected char "*" (42) after "!"`,
		},
		{
			"SELECT a FROM b WHERE a.x !& 2",
			`at position 27: unexpected char "&" (38) after "!"`,
		},
		{
			"SELECT 🥒",
			`at position 11: unexpected byte 129362`,
		},
		{
			"SELECT %(asd)| FROM profile",
			`at position 13: invalid character after variable identifier: "|" (124)`,
		},

		{
			"USING $A FROM users",
			`at position 20: unexpected EOF in string`,
		},

		{
			"INSERT VALUES (1, 2) INTO {ABC",
			`at position 30: unexpected EOF in escape sequence`,
		},

		{
			"SELECT one, :.two FROM profile",
			`at position 13: bind variables should start with letters or digits, got "." (46)`,
		},

		{
			"SELECT age FROM profile WHERE name='John \\",
			`at position 43: unexpected EOF in string`,
		},

		{
			"SELECT age FROM profile WHERE name='John",
			`at position 41: unexpected EOF in string`,
		},

		{
			"/* abcd",
			`at position 7: unexpected EOF in comment`,
		},

		// using mixed cases of backslash escaping the single quote
		{
			"SELECT age FROM profile WHERE name='John\\' and place='John\\'s House'",
			`at position 59: unexpected byte 92`,
		},

		{
			"SELECT age FROM profile WHERE place='John\\'s House' and name='John\\'",
			`at position 69: unexpected EOF in string`,
		},

		{
			" \x80",
			"at position 1: invalid UTF-8 encoding beginning with 0x80",
		},

		{
			"\x3a\xdb",
			"at position 1: invalid UTF-8 encoding beginning with 0xdb",
		},

		{
			"select * from profile where age = \"\x3a\xeb\"",
			"at position 36: invalid UTF-8 encoding beginning with 0xeb",
		},
	}
	for _, tc := range cases {
		t.Run("", func(t *testing.T) {
			_, err := NewObfuscator(Config{}).ObfuscateSQLString(tc.query)
			require.Error(t, err)
			assert.Equal(t, tc.expected, err.Error())
		})
	}
}

func TestLiteralEscapesUpdates(t *testing.T) {
	for _, c := range []struct {
		initial bool
		query   string
		err     error
		want    bool
	}{
		{
			false,
			`SELECT * FROM foo WHERE field1 = 'value1' AND field2 = 'value2'`,
			nil,
			false,
		},
		{
			true,
			`SELECT * FROM foo WHERE field1 = 'value1' AND field2 = 'value2'`,
			nil,
			true,
		},
		{
			false,
			`SELECT * FROM foo WHERE name = 'backslash\' AND id ='1234'`,
			nil,
			true,
		},
		{
			true,
			`SELECT * FROM foo WHERE name = 'embedded \'string\' in quotes' AND id ='1234'`,
			nil,
			false,
		},
		{
			false,
			`SELECT age FROM profile WHERE name='John\' and place='John\'s House'`,
			errors.New("at position 59: unexpected byte 92"),
			false,
		},
		{
			true,
			`SELECT age FROM profile WHERE name='John\' and place='John\'s House'`,
			errors.New("at position 69: unexpected EOF in string"),
			true,
		},
	} {
		t.Run("", func(t *testing.T) {
			o := NewObfuscator(Config{})
			o.setSQLLiteralEscapes(c.initial)
			_, err := o.ObfuscateSQLString(c.query)
			if c.err != nil {
				assert.Equal(t, c.err, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, c.want, o.useSQLLiteralEscapes(), "Unexpected final value of SQLLiteralEscapes")
		})
	}
}

// LargeQuery is sourced from https://stackoverflow.com/questions/12607667/issues-with-a-very-large-sql-query/12711494
var LargeQuery = `SELECT '%c%' as Chapter,
(SELECT count(ticket.id) AS Matches FROM engine.ticket INNER JOIN engine.ticket_custom ON ticket.id = ticket_custom.ticket
WHERE ticket_custom.name='chapter' AND ticket_custom.value LIKE '%c%' AND type='New material' AND milestone='1.1.12' AND component NOT LIKE 'internal_engine' AND ticket.status IN ('new','assigned') ) AS 'New',
(SELECT count(ticket.id) AS Matches FROM engine.ticket INNER JOIN engine.ticket_custom ON ticket.id = ticket_custom.ticket
WHERE ticket_custom.name='chapter' AND ticket_custom.value LIKE '%c%' AND type='New material' AND milestone='1.1.12' AND component NOT LIKE 'internal_engine' AND ticket.status='document_interface' ) AS 'Document\
 Interface',
(SELECT count(ticket.id) AS Matches FROM engine.ticket INNER JOIN engine.ticket_custom ON ticket.id = ticket_custom.ticket
WHERE ticket_custom.name='chapter' AND ticket_custom.value LIKE '%c%' AND type='New material' AND milestone='1.1.12' AND component NOT LIKE 'internal_engine' AND ticket.status='interface_development' ) AS 'Inter\
face Development',
(SELECT count(ticket.id) AS Matches FROM engine.ticket INNER JOIN engine.ticket_custom ON ticket.id = ticket_custom.ticket
WHERE ticket_custom.name='chapter' AND ticket_custom.value LIKE '%c%' AND type='New material' AND milestone='1.1.12' AND component NOT LIKE 'internal_engine' AND ticket.status='interface_check' ) AS 'Interface C\
heck',
(SELECT count(ticket.id) AS Matches FROM engine.ticket INNER JOIN engine.ticket_custom ON ticket.id = ticket_custom.ticket
WHERE ticket_custom.name='chapter' AND ticket_custom.value LIKE '%c%' AND type='New material' AND milestone='1.1.12' AND component NOT LIKE 'internal_engine' AND ticket.status='document_routine' ) AS 'Document R\
outine',
(SELECT count(ticket.id) AS Matches FROM engine.ticket INNER JOIN engine.ticket_custom ON ticket.id = ticket_custom.ticket
WHERE ticket_custom.name='chapter' AND ticket_custom.value LIKE '%c%' AND type='New material' AND milestone='1.1.12' AND component NOT LIKE 'internal_engine' AND ticket.status='full_development' ) AS 'Full Devel\
opment',
(SELECT count(ticket.id) AS Matches FROM engine.ticket INNER JOIN engine.ticket_custom ON ticket.id = ticket_custom.ticket
WHERE ticket_custom.name='chapter' AND ticket_custom.value LIKE '%c%' AND type='New material' AND milestone='1.1.12' AND component NOT LIKE 'internal_engine' AND ticket.status='peer_review_1' ) AS 'Peer Review O\
ne',
(SELECT count(ticket.id) AS Matches FROM engine.ticket INNER JOIN engine.ticket_custom ON ticket.id = ticket_custom.ticket
WHERE ticket_custom.name='chapter' AND ticket_custom.value LIKE '%c%'AND type='New material' AND milestone='1.1.12' AND component NOT LIKE 'internal_engine' AND ticket.status='peer_review_2' ) AS 'Peer Review Tw\
o',
(SELECT count(ticket.id) AS Matches FROM engine.ticket INNER JOIN engine.ticket_custom ON ticket.id = ticket_custom.ticket
WHERE ticket_custom.name='chapter' AND ticket_custom.value LIKE '%c%' AND type='New material' AND milestone='1.1.12' AND component NOT LIKE 'internal_engine' AND ticket.status='qa' ) AS 'QA',
(SELECT count(ticket.id) AS Matches FROM engine.ticket INNER JOIN engine.ticket_custom ON ticket.id = ticket_custom.ticket
WHERE ticket_custom.name='chapter' AND ticket_custom.value LIKE '%c%'AND type='New material' AND milestone='1.1.12' AND component NOT LIKE 'internal_engine' AND ticket.status='closed' ) AS 'Closed',
count(id) AS Total,
ticket.id AS _id
FROM engine.ticket
INNER JOIN engine.ticket_custom ON ticket.id = ticket_custom.ticket
WHERE ticket_custom.name='chapter' AND ticket_custom.value LIKE '%c%' AND type='New material' AND milestone='1.1.12' AND component NOT LIKE 'internal_engine'`

// query3 is sourced from https://www.ibm.com/support/knowledgecenter/SSCRJT_6.0.0/com.ibm.swg.im.bigsql.doc/doc/tut_bsql_uc_complex_query.html
var ComplexQuery = `WITH
 sales AS
 (SELECT sf.*
  FROM gosalesdw.sls_order_method_dim AS md,
       gosalesdw.sls_product_dim AS pd,
       gosalesdw.emp_employee_dim AS ed,
       gosalesdw.sls_sales_fact AS sf
  WHERE pd.product_key = sf.product_key
    AND pd.product_number > 10000
    AND pd.base_product_key > 30
    AND md.order_method_key = sf.order_method_key
    AND md.order_method_code > 5
    AND ed.employee_key = sf.employee_key
    AND ed.manager_code1 > 20),
 inventory AS
 (SELECT if.*
  FROM gosalesdw.go_branch_dim AS bd,
    gosalesdw.dist_inventory_fact AS if
  WHERE if.branch_key = bd.branch_key
    AND bd.branch_code > 20)
SELECT sales.product_key AS PROD_KEY,
 SUM(CAST (inventory.quantity_shipped AS BIGINT)) AS INV_SHIPPED,
 SUM(CAST (sales.quantity AS BIGINT)) AS PROD_QUANTITY,
 RANK() OVER ( ORDER BY SUM(CAST (sales.quantity AS BIGINT)) DESC) AS PROD_RANK
FROM sales, inventory
 WHERE sales.product_key = inventory.product_key
GROUP BY sales.product_key;
`

// Benchmark the Tokenizer using a SQL statement
func BenchmarkObfuscateSQLString(b *testing.B) {
	benchmarks := []struct {
		name  string
		query string
	}{
		{"Escaping", `INSERT INTO delayed_jobs (attempts, created_at, failed_at, handler, last_error, locked_at, locked_by, priority, queue, run_at, updated_at) VALUES (0, '2016-12-04 17:09:59', NULL, '--- !ruby/object:Delayed::PerformableMethod\nobject: !ruby/object:Item\n  store:\n  - a simple string\n  - an \'escaped \' string\n  - another \'escaped\' string\n  - 42\n  string: a string with many \\\\\'escapes\\\\\'\nmethod_name: :show_store\nargs: []\n', NULL, NULL, NULL, 0, NULL, '2016-12-04 17:09:59', '2016-12-04 17:09:59')`},
		{"Grouping", `INSERT INTO delayed_jobs (created_at, failed_at, handler) VALUES (0, '2016-12-04 17:09:59', NULL), (0, '2016-12-04 17:09:59', NULL), (0, '2016-12-04 17:09:59', NULL), (0, '2016-12-04 17:09:59', NULL)`},
		{"Large", LargeQuery},
		{"Complex", ComplexQuery},
	}
	obf := NewObfuscator(Config{})
	for _, bm := range benchmarks {
		b.Run(bm.name+"/"+strconv.Itoa(len(bm.query)), func(b *testing.B) {
			b.ResetTimer()
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_, err := obf.ObfuscateSQLStringWithOptions(bm.query, &SQLConfig{ReplaceDigits: true}, "")
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}

	b.Run("random", func(b *testing.B) {
		b.ReportAllocs()
		var j atomic.Uint64
		for i := 0; i < b.N; i++ {
			_, err := obf.ObfuscateSQLString(fmt.Sprintf("SELECT * FROM users WHERE id=%d", j.Inc()))
			if err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkQueryCacheTippingPoint is meant to help evaluate the minimum cache hit rate needed for the
// query cache to become performance beneficial.
//
// The first test in each suite (called "off") is the comparison point without a cache. The tipping
// point is the hit rate at which the results are better than "off", with cache.
func BenchmarkQueryCacheTippingPoint(b *testing.B) {
	queries := 1000

	bench1KQueries := func(
		fn func(*Obfuscator, string) (*ObfuscatedQuery, error), // obfuscating function
		hitrate float64, // desired cache hit rate
		queryfmt string, // actual query (passed to fmt.Sprintf)
	) func(*testing.B) {
		if hitrate < 0 || hitrate > 1 {
			b.Fatalf("invalid hit rate %.2f", hitrate)
		}
		return func(b *testing.B) {
			o := NewObfuscator(Config{})
			hitcount := int(float64(queries) * hitrate)
			var idx atomic.Uint64
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				for range hitcount {
					if _, err := fn(o, fmt.Sprintf(queryfmt, -1)); err != nil {
						b.Fatal(err)
					}
				}
				for n := 0; n < queries-hitcount; n++ {
					if _, err := fn(o, fmt.Sprintf(queryfmt, idx.Inc())); err != nil {
						b.Fatal(err)
					}
				}
			}
		}
	}

	for name, queryfmt := range map[string]string{
		"shorter":     `SELECT * FROM users WHERE id=%d`,
		"medium":      `INSERT INTO delayed_jobs (created_at, failed_at, handler) VALUES (%d, '2016-12-04 17:09:5912', NULL)`,
		"medium-long": `INSERT INTO delayed_jobs (created_at, failed_at, handler) VALUES (%d, '2016-12-04 17:09:59', NULL), (0, '2016-12-04 17:09:59', NULL), (0, '2016-12-04 17:09:59', NULL), (0, '2016-12-04 17:09:59', NULL)`,
		"long":        "SELECT\r\n\t                CodiFormacio\r\n\t                ,DataInici\r\n\t                ,DataFi\r\n\t                ,Tipo\r\n\t                ,CodiTecnicFormador\r\n\t                ,p.nombre AS TutorNombre\r\n\t                ,p.mail AS TutorMail\r\n\t                ,Sessions.Direccio\r\n\t                ,Sessions.NomEmpresa\r\n\t                ,Sessions.Telefon\r\n FROM\r\n\r\n\t when ModalitatSessio = '2' then 'Presencial'--Practica\r\n\t  when ModalitatSessio = '3' then 'Online'--Tutoria\r\n  when ModalitatSessio = '4' then 'Presencial'--Examen\r\n\t  ELSE 'Presencial'\r\n\t end as Tipo\r\n\t   ,ModalitatSessio\r\n\t ,DataInici\r\n\t  ,DataFi\r\n    ,CASE\r\n\t                   WHEn EsAltres = 1 then FormacioLlocImparticioDescripcio\r\n\t else Adreca + ' - ' + CodiPostal + ' ' + Poblacio\r\n\t                end as Direccio\r\n\t\r\n                FROM Consultas.dbo.View_AsActiva__FormacioSessions_InfoLlocImparticio) AS Sessions\r\n WHERE Sessions.CodiFormacio = '%d'",
		"longer":      "SELECT\r\n\t                CodiFormacio\r\n\t                ,DataInici\r\n\t                ,DataFi\r\n\t                ,Tipo\r\n\t                ,CodiTecnicFormador\r\n\t                ,p.nombre AS TutorNombre\r\n\t                ,p.mail AS TutorMail\r\n\t                ,Sessions.Direccio\r\n\t                ,Sessions.NomEmpresa\r\n\t                ,Sessions.Telefon\r\n                FROM\r\n                ----------------------------\r\n                (SELECT\r\n\t                CodiFormacio\r\n\t                ,case\r\n\t                   when ModalitatSessio = '1' then 'Presencial'--Teoria\r\n\t                   when ModalitatSessio = '2' then 'Presencial'--Practica\r\n\t                   when ModalitatSessio = '3' then 'Online'--Tutoria\r\n                       when ModalitatSessio = '4' then 'Presencial'--Examen\r\n\t                   ELSE 'Presencial'\r\n\t                end as Tipo\r\n\t                ,ModalitatSessio\r\n\t                ,DataInici\r\n\t                ,DataFi\r\n                     ,NomEmpresa\r\n\t                ,Telefon\r\n\t                ,CodiTecnicFormador\r\n\t                ,CASE\r\n\t                   WHEn EsAltres = 1 then FormacioLlocImparticioDescripcio\r\n\t                   else Adreca + ' - ' + CodiPostal + ' ' + Poblacio\r\n\t                end as Direccio\r\n\t\r\n                FROM Consultas.dbo.View_AsActiva__FormacioSessions_InfoLlocImparticio) AS Sessions\r\n                ----------------------------------------\r\n                LEFT JOIN Consultas.dbo.View_AsActiva_Operari AS o\r\n\t                ON o.CodiOperari = Sessions.CodiTecnicFormador\r\n                LEFT JOIN MainAPP.dbo.persona AS p\r\n\t                ON 'preven\\' + o.codioperari = p.codi\r\n                WHERE Sessions.CodiFormacio = '%d'",
		"xlong":       "select top ? percent IdTrebEmpresa, CodCli, NOMEMP, Baixa, CASE WHEN IdCentreTreball IS ? THEN ? ELSE CONVERT ( VARCHAR ( ? ) IdCentreTreball ) END, CASE WHEN NOMESTAB IS ? THEN ? ELSE NOMESTAB END, TIPUS, CASE WHEN IdLloc IS ? THEN ? ELSE CONVERT ( VARCHAR ( ? ) IdLloc ) END, CASE WHEN NomLlocComplert IS ? THEN ? ELSE NomLlocComplert END, CASE WHEN DesLloc IS ? THEN ? ELSE DesLloc END, IdLlocTreballUnic From ( SELECT ?, dbo.Treb_Empresa.IdTrebEmpresa, dbo.Treb_Empresa.IdTreballador, dbo.Treb_Empresa.CodCli, dbo.Clients.NOMEMP, dbo.Treb_Empresa.Baixa, dbo.Treb_Empresa.IdCentreTreball, dbo.Cli_Establiments.NOMESTAB, ?, ?, dbo.Treb_Empresa.DataInici, dbo.Treb_Empresa.DataFi, CASE WHEN dbo.Treb_Empresa.DesLloc IS ? THEN ? ELSE dbo.Treb_Empresa.DesLloc END DesLloc, dbo.Treb_Empresa.IdLlocTreballUnic FROM dbo.Clients WITH ( NOLOCK ) INNER JOIN dbo.Treb_Empresa WITH ( NOLOCK ) ON dbo.Clients.CODCLI = dbo.Treb_Empresa.CodCli LEFT OUTER JOIN dbo.Cli_Establiments WITH ( NOLOCK ) ON dbo.Cli_Establiments.Id_ESTAB_CLI = dbo.Treb_Empresa.IdCentreTreball AND dbo.Cli_Establiments.CODCLI = dbo.Treb_Empresa.CodCli WHERE dbo.Treb_Empresa.IdTreballador = ? AND Treb_Empresa.IdTecEIRLLlocTreball IS ? AND IdMedEIRLLlocTreball IS ? AND IdLlocTreballTemporal IS ? UNION ALL SELECT ?, dbo.Treb_Empresa.IdTrebEmpresa, dbo.Treb_Empresa.IdTreballador, dbo.Treb_Empresa.CodCli, dbo.Clients.NOMEMP, dbo.Treb_Empresa.Baixa, dbo.Treb_Empresa.IdCentreTreball, dbo.Cli_Establiments.NOMESTAB, dbo.Treb_Empresa.IdTecEIRLLlocTreball, dbo.fn_NomLlocComposat ( dbo.Treb_Empresa.IdTecEIRLLlocTreball ), dbo.Treb_Empresa.DataInici, dbo.Treb_Empresa.DataFi, CASE WHEN dbo.Treb_Empresa.DesLloc IS ? THEN ? ELSE dbo.Treb_Empresa.DesLloc END DesLloc, dbo.Treb_Empresa.IdLlocTreballUnic FROM dbo.Clients WITH ( NOLOCK ) INNER JOIN dbo.Treb_Empresa WITH ( NOLOCK ) ON dbo.Clients.CODCLI = dbo.Treb_Empresa.CodCli LEFT OUTER JOIN dbo.Cli_Establiments WITH ( NOLOCK ) ON dbo.Cli_Establiments.Id_ESTAB_CLI = dbo.Treb_Empresa.IdCentreTreball AND dbo.Cli_Establiments.CODCLI = dbo.Treb_Empresa.CodCli WHERE ( dbo.Treb_Empresa.IdTreballador = ? ) AND ( NOT ( dbo.Treb_Empresa.IdTecEIRLLlocTreball IS ? ) ) UNION ALL SELECT ?, dbo.Treb_Empresa.IdTrebEmpresa, dbo.Treb_Empresa.IdTreballador, dbo.Treb_Empresa.CodCli, dbo.Clients.NOMEMP, dbo.Treb_Empresa.Baixa, dbo.Treb_Empresa.IdCentreTreball, dbo.Cli_Establiments.NOMESTAB, dbo.Treb_Empresa.IdMedEIRLLlocTreball, dbo.fn_NomMedEIRLLlocComposat ( dbo.Treb_Empresa.IdMedEIRLLlocTreball ), dbo.Treb_Empresa.DataInici, dbo.Treb_Empresa.DataFi, CASE WHEN dbo.Treb_Empresa.DesLloc IS ? THEN ? ELSE dbo.Treb_Empresa.DesLloc END DesLloc, dbo.Treb_Empresa.IdLlocTreballUnic FROM dbo.Clients WITH ( NOLOCK ) INNER JOIN dbo.Treb_Empresa WITH ( NOLOCK ) ON dbo.Clients.CODCLI = dbo.Treb_Empresa.CodCli LEFT OUTER JOIN dbo.Cli_Establiments WITH ( NOLOCK ) ON dbo.Cli_Establiments.Id_ESTAB_CLI = dbo.Treb_Empresa.IdCentreTreball AND dbo.Cli_Establiments.CODCLI = dbo.Treb_Empresa.CodCli WHERE ( dbo.Treb_Empresa.IdTreballador = ? ) AND ( Treb_Empresa.IdTecEIRLLlocTreball IS ? ) AND ( NOT ( dbo.Treb_Empresa.IdMedEIRLLlocTreball IS ? ) ) UNION ALL SELECT ?, dbo.Treb_Empresa.IdTrebEmpresa, dbo.Treb_Empresa.IdTreballador, dbo.Treb_Empresa.CodCli, dbo.Clients.NOMEMP, dbo.Treb_Empresa.Baixa, dbo.Treb_Empresa.IdCentreTreball, dbo.Cli_Establiments.NOMESTAB, dbo.Treb_Empresa.IdLlocTreballTemporal, dbo.Lloc_Treball_Temporal.NomLlocTreball, dbo.Treb_Empresa.DataInici, dbo.Treb_Empresa.DataFi, CASE WHEN dbo.Treb_Empresa.DesLloc IS ? THEN ? ELSE dbo.Treb_Empresa.DesLloc END DesLloc, dbo.Treb_Empresa.IdLlocTreballUnic FROM dbo.Clients WITH ( NOLOCK ) INNER JOIN dbo.Treb_Empresa WITH ( NOLOCK ) ON dbo.Clients.CODCLI = dbo.Treb_Empresa.CodCli INNER JOIN dbo.Lloc_Treball_Temporal WITH ( NOLOCK ) ON dbo.Treb_Empresa.IdLlocTreballTemporal = dbo.Lloc_Treball_Temporal.IdLlocTreballTemporal LEFT OUTER JOIN dbo.Cli_Establiments WITH ( NOLOCK ) ON dbo.Cli_Establiments.Id_ESTAB_CLI = dbo.Treb_Empresa.IdCentreTreball AND dbo.Cli_Establiments.CODCLI = dbo.Treb_Empresa.CodCli WHERE dbo.Treb_Empresa.IdTreballador = ? AND Treb_Empresa.IdTecEIRLLlocTreball IS ? AND IdMedEIRLLlocTreball IS ? ) Where ? = %d",
	} {
		b.Run(fmt.Sprintf("%s-%d", name, len(queryfmt)), func(b *testing.B) {
			b.Run("off", bench1KQueries((*Obfuscator).ObfuscateSQLString, 1, queryfmt))
			b.Run("0%", bench1KQueries((*Obfuscator).ObfuscateSQLString, 0, queryfmt))
			b.Run("1%", bench1KQueries((*Obfuscator).ObfuscateSQLString, 0.01, queryfmt))
			b.Run("5%", bench1KQueries((*Obfuscator).ObfuscateSQLString, 0.05, queryfmt))
			b.Run("10%", bench1KQueries((*Obfuscator).ObfuscateSQLString, 0.1, queryfmt))
			b.Run("20%", bench1KQueries((*Obfuscator).ObfuscateSQLString, 0.2, queryfmt))
			b.Run("30%", bench1KQueries((*Obfuscator).ObfuscateSQLString, 0.3, queryfmt))
			b.Run("50%", bench1KQueries((*Obfuscator).ObfuscateSQLString, 0.5, queryfmt))
			b.Run("70%", bench1KQueries((*Obfuscator).ObfuscateSQLString, 0.7, queryfmt))
			b.Run("100%", bench1KQueries((*Obfuscator).ObfuscateSQLString, 1, queryfmt))
		})
	}
}

func TestUnicodeDigit(_ *testing.T) {
	hangStr := "٩"
	o := NewObfuscator(Config{})
	o.ObfuscateSQLString(hangStr)
}

// TestToUpper contains test data lifted from Go's bytes/bytes_test.go, but we test
// that our toUpper returns the same values as bytes.ToUpper.
func TestToUpper(t *testing.T) {
	var upperTests = []struct {
		in string
	}{
		{""},
		{"ONLYUPPER"},
		{"abc"},
		{"AbC123"},
		{"azAZ09_"},
		{"longStrinGwitHmixofsmaLLandcAps"},
		{"long\u0250string\u0250with\u0250nonascii\u2C6Fchars"},
		{"\u0250\u0250\u0250\u0250\u0250"}, // grows one byte per char
		{"a\u0080\U0010FFFF"},              // test utf8.RuneSelf and utf8.MaxRune
	}
	for name, tf := range map[string]func(in []byte) []byte{
		"nil-dst": func(in []byte) []byte {
			return toUpper(in, nil)
		},
		"empty-dst": func(in []byte) []byte {
			return toUpper(in, make([]byte, 0))
		},
		"small-dst": func(in []byte) []byte {
			return toUpper(in, make([]byte, 2))
		},
		"big-dst": func(in []byte) []byte {
			return toUpper(in, make([]byte, 200))
		},
		"big-cap-dst": func(in []byte) []byte {
			return toUpper(in, make([]byte, 0, 200))
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range upperTests {
				expect := bytes.ToUpper([]byte(tc.in))
				actual := tf([]byte(tc.in))
				if !bytes.Equal(actual, expect) {
					t.Errorf("toUpper(%q) = %q; want %q", tc.in, actual, expect)
				}
			}
		})
	}
}

// TestSQLLexerMetadata checks the metadata returned by the go-sqllexer modes that normalize.
// It also checks the queries, since testdata/sql_obfuscation.jsonl doesn't collect metadata.
func TestSQLLexerMetadata(t *testing.T) {
	for _, tt := range []struct {
		name              string
		query             string
		collectProcedures bool
		out               map[ObfuscationMode]string
		metadata          SQLMetadata
	}{
		{
			name:  "comments",
			query: "-- comment\n/* comment */\nSELECT id as id FROM users123 WHERE id in (1,2,3)",
			out: map[ObfuscationMode]string{
				NormalizeOnly:         "SELECT id FROM users123 WHERE id in ( 1, 2, 3 )",
				ObfuscateAndNormalize: "SELECT id FROM users123 WHERE id in ( ? )",
			},
			metadata: SQLMetadata{
				Size:       37,
				TablesCSV:  "users123",
				Commands:   []string{"SELECT"},
				Comments:   []string{"-- comment", "/* comment */"},
				Procedures: []string{},
			},
		},
		{
			name:              "procedures on",
			query:             "CREATE PROCEDURE TestProc AS BEGIN SELECT * FROM users WHERE id = 1 END",
			collectProcedures: true,
			out: map[ObfuscationMode]string{
				NormalizeOnly:         "CREATE PROCEDURE TestProc AS BEGIN SELECT * FROM users WHERE id = 1 END",
				ObfuscateAndNormalize: "CREATE PROCEDURE TestProc AS BEGIN SELECT * FROM users WHERE id = ? END",
			},
			metadata: SQLMetadata{
				Size:       30,
				TablesCSV:  "users",
				Commands:   []string{"CREATE", "BEGIN", "SELECT"},
				Comments:   []string{},
				Procedures: []string{"TestProc"},
			},
		},
		{
			name:  "procedures off",
			query: "CREATE PROCEDURE TestProc AS BEGIN UPDATE users SET name = 'test' WHERE id = 1 END",
			out: map[ObfuscationMode]string{
				NormalizeOnly:         "CREATE PROCEDURE TestProc AS BEGIN UPDATE users SET name = 'test' WHERE id = 1 END",
				ObfuscateAndNormalize: "CREATE PROCEDURE TestProc AS BEGIN UPDATE users SET name = ? WHERE id = ? END",
			},
			metadata: SQLMetadata{
				Size:       22,
				TablesCSV:  "users",
				Commands:   []string{"CREATE", "BEGIN", "UPDATE"},
				Comments:   []string{},
				Procedures: []string{},
			},
		},
		{
			name:  "CTE names are not tables",
			query: "WITH users AS (SELECT * FROM people) SELECT * FROM users where id = 1",
			out: map[ObfuscationMode]string{
				NormalizeOnly:         "WITH users AS ( SELECT * FROM people ) SELECT * FROM users where id = 1",
				ObfuscateAndNormalize: "WITH users AS ( SELECT * FROM people ) SELECT * FROM users where id = ?",
			},
			metadata: SQLMetadata{
				Size:       12,
				TablesCSV:  "people",
				Commands:   []string{"SELECT"},
				Comments:   []string{},
				Procedures: []string{},
			},
		},
	} {
		for _, mode := range []ObfuscationMode{NormalizeOnly, ObfuscateAndNormalize} {
			t.Run(tt.name+"/"+string(mode), func(t *testing.T) {
				oq, err := NewObfuscator(Config{
					SQL: SQLConfig{
						ObfuscationMode:   mode,
						TableNames:        true,
						CollectCommands:   true,
						CollectComments:   true,
						CollectProcedures: tt.collectProcedures,
					},
				}).ObfuscateSQLString(tt.query)
				require.NoError(t, err)
				assert.Equal(t, tt.metadata, oq.Metadata)
				assert.Equal(t, tt.out[mode], oq.Query)
			})
		}
	}

	// ReplaceDigits only applies to table names when the query is also obfuscated.
	t.Run("replace digits", func(t *testing.T) {
		oq, err := NewObfuscator(Config{
			SQL: SQLConfig{ObfuscationMode: ObfuscateAndNormalize, TableNames: true, ReplaceDigits: true},
		}).ObfuscateSQLString("SELECT * FROM users123 WHERE id = 1")
		require.NoError(t, err)
		assert.Equal(t, "users?", oq.Metadata.TablesCSV)
		assert.Equal(t, "SELECT * FROM users? WHERE id = ?", oq.Query)
	})
}

func TestSQLLexerObfuscationModeInvalid(t *testing.T) {
	t.Run("ObfuscateMode with invalid value", func(t *testing.T) {
		oq, err := NewObfuscator(Config{
			SQL: SQLConfig{
				ObfuscationMode:  "some_invalid_mode",
				ReplaceDigits:    true,
				DollarQuotedFunc: true,
				KeepSQLAlias:     true,
				TableNames:       true,
				CollectCommands:  true,
				CollectComments:  true,
			},
		}).ObfuscateSQLString("SELECT * FROM users WHERE id = 1")
		require.Error(t, err)
		require.Nil(t, oq)
	})
}

func TestObfuscatorCache(t *testing.T) {
	tests := []struct {
		mode ObfuscationMode
	}{
		{
			mode: "",
		},
		{
			mode: ObfuscateOnly,
		},
		{
			mode: NormalizeOnly,
		},
		{
			mode: ObfuscateAndNormalize,
		},
	}

	in := "select top ? percent IdTrebEmpresa, CodCli, NOMEMP, Baixa, CASE WHEN IdCentreTreball IS ? THEN ? ELSE CONVERT ( VARCHAR ( ? ) IdCentreTreball ) END, CASE WHEN NOMESTAB IS ? THEN ? ELSE NOMESTAB END, TIPUS, CASE WHEN IdLloc IS ? THEN ? ELSE CONVERT ( VARCHAR ( ? ) IdLloc ) END, CASE WHEN NomLlocComplert IS ? THEN ? ELSE NomLlocComplert END, CASE WHEN DesLloc IS ? THEN ? ELSE DesLloc END, IdLlocTreballUnic From ( SELECT ?, dbo.Treb_Empresa.IdTrebEmpresa, dbo.Treb_Empresa.IdTreballador, dbo.Treb_Empresa.CodCli, dbo.Clients.NOMEMP, dbo.Treb_Empresa.Baixa, dbo.Treb_Empresa.IdCentreTreball, dbo.Cli_Establiments.NOMESTAB, ?, ?, dbo.Treb_Empresa.DataInici, dbo.Treb_Empresa.DataFi, CASE WHEN dbo.Treb_Empresa.DesLloc IS ? THEN ? ELSE dbo.Treb_Empresa.DesLloc END DesLloc, dbo.Treb_Empresa.IdLlocTreballUnic FROM dbo.Clients WITH ( NOLOCK ) INNER JOIN dbo.Treb_Empresa WITH ( NOLOCK ) ON dbo.Clients.CODCLI = dbo.Treb_Empresa.CodCli LEFT OUTER JOIN dbo.Cli_Establiments WITH ( NOLOCK ) ON dbo.Cli_Establiments.Id_ESTAB_CLI = dbo.Treb_Empresa.IdCentreTreball AND dbo.Cli_Establiments.CODCLI = dbo.Treb_Empresa.CodCli WHERE dbo.Treb_Empresa.IdTreballador = ? AND Treb_Empresa.IdTecEIRLLlocTreball IS ? AND IdMedEIRLLlocTreball IS ? AND IdLlocTreballTemporal IS ? UNION ALL SELECT ?, dbo.Treb_Empresa.IdTrebEmpresa, dbo.Treb_Empresa.IdTreballador, dbo.Treb_Empresa.CodCli, dbo.Clients.NOMEMP, dbo.Treb_Empresa.Baixa, dbo.Treb_Empresa.IdCentreTreball, dbo.Cli_Establiments.NOMESTAB, dbo.Treb_Empresa.IdTecEIRLLlocTreball, dbo.fn_NomLlocComposat ( dbo.Treb_Empresa.IdTecEIRLLlocTreball ), dbo.Treb_Empresa.DataInici, dbo.Treb_Empresa.DataFi, CASE WHEN dbo.Treb_Empresa.DesLloc IS ? THEN ? ELSE dbo.Treb_Empresa.DesLloc END DesLloc, dbo.Treb_Empresa.IdLlocTreballUnic FROM dbo.Clients WITH ( NOLOCK ) INNER JOIN dbo.Treb_Empresa WITH ( NOLOCK ) ON dbo.Clients.CODCLI = dbo.Treb_Empresa.CodCli LEFT OUTER JOIN dbo.Cli_Establiments WITH ( NOLOCK ) ON dbo.Cli_Establiments.Id_ESTAB_CLI = dbo.Treb_Empresa.IdCentreTreball AND dbo.Cli_Establiments.CODCLI = dbo.Treb_Empresa.CodCli WHERE ( dbo.Treb_Empresa.IdTreballador = ? ) AND ( NOT ( dbo.Treb_Empresa.IdTecEIRLLlocTreball IS ? ) ) UNION ALL SELECT ?, dbo.Treb_Empresa.IdTrebEmpresa, dbo.Treb_Empresa.IdTreballador, dbo.Treb_Empresa.CodCli, dbo.Clients.NOMEMP, dbo.Treb_Empresa.Baixa, dbo.Treb_Empresa.IdCentreTreball, dbo.Cli_Establiments.NOMESTAB, dbo.Treb_Empresa.IdMedEIRLLlocTreball, dbo.fn_NomMedEIRLLlocComposat ( dbo.Treb_Empresa.IdMedEIRLLlocTreball ), dbo.Treb_Empresa.DataInici, dbo.Treb_Empresa.DataFi, CASE WHEN dbo.Treb_Empresa.DesLloc IS ? THEN ? ELSE dbo.Treb_Empresa.DesLloc END DesLloc, dbo.Treb_Empresa.IdLlocTreballUnic FROM dbo.Clients WITH ( NOLOCK ) INNER JOIN dbo.Treb_Empresa WITH ( NOLOCK ) ON dbo.Clients.CODCLI = dbo.Treb_Empresa.CodCli LEFT OUTER JOIN dbo.Cli_Establiments WITH ( NOLOCK ) ON dbo.Cli_Establiments.Id_ESTAB_CLI = dbo.Treb_Empresa.IdCentreTreball AND dbo.Cli_Establiments.CODCLI = dbo.Treb_Empresa.CodCli WHERE ( dbo.Treb_Empresa.IdTreballador = ? ) AND ( Treb_Empresa.IdTecEIRLLlocTreball IS ? ) AND ( NOT ( dbo.Treb_Empresa.IdMedEIRLLlocTreball IS ? ) ) UNION ALL SELECT ?, dbo.Treb_Empresa.IdTrebEmpresa, dbo.Treb_Empresa.IdTreballador, dbo.Treb_Empresa.CodCli, dbo.Clients.NOMEMP, dbo.Treb_Empresa.Baixa, dbo.Treb_Empresa.IdCentreTreball, dbo.Cli_Establiments.NOMESTAB, dbo.Treb_Empresa.IdLlocTreballTemporal, dbo.Lloc_Treball_Temporal.NomLlocTreball, dbo.Treb_Empresa.DataInici, dbo.Treb_Empresa.DataFi, CASE WHEN dbo.Treb_Empresa.DesLloc IS ? THEN ? ELSE dbo.Treb_Empresa.DesLloc END DesLloc, dbo.Treb_Empresa.IdLlocTreballUnic FROM dbo.Clients WITH ( NOLOCK ) INNER JOIN dbo.Treb_Empresa WITH ( NOLOCK ) ON dbo.Clients.CODCLI = dbo.Treb_Empresa.CodCli INNER JOIN dbo.Lloc_Treball_Temporal WITH ( NOLOCK ) ON dbo.Treb_Empresa.IdLlocTreballTemporal = dbo.Lloc_Treball_Temporal.IdLlocTreballTemporal LEFT OUTER JOIN dbo.Cli_Establiments WITH ( NOLOCK ) ON dbo.Cli_Establiments.Id_ESTAB_CLI = dbo.Treb_Empresa.IdCentreTreball AND dbo.Cli_Establiments.CODCLI = dbo.Treb_Empresa.CodCli WHERE dbo.Treb_Empresa.IdTreballador = ? AND Treb_Empresa.IdTecEIRLLlocTreball IS ? AND IdMedEIRLLlocTreball IS ? ) Where ? = %d"
	for _, tt := range tests {
		t.Run(string(tt.mode), func(t *testing.T) {
			obfuscator := NewObfuscator(Config{
				Cache: CacheConfig{
					Enabled: true,
					MaxSize: 50_000_000,
				},
				SQL: SQLConfig{
					ReplaceDigits:    true,
					DollarQuotedFunc: true,
					KeepSQLAlias:     true,
					TableNames:       true,
					CollectCommands:  true,
					CollectComments:  true,
				},
			})

			assert.NotNil(t, obfuscator.queryCache)
			assert.NotNil(t, obfuscator.queryCache.Metrics)

			oq, err := obfuscator.ObfuscateSQLStringWithOptions(in, &SQLConfig{ObfuscationMode: tt.mode}, "")
			require.NoError(t, err)
			require.NotNil(t, oq)
			// Wait for the cache to be updated
			// This method isn't documented so if this test becomes flakey
			// we should switch to polling for the cache to be set
			obfuscator.queryCache.Wait()
			oq2, err := obfuscator.ObfuscateSQLStringWithOptions(in, &SQLConfig{ObfuscationMode: tt.mode}, "")
			require.NoError(t, err)
			require.NotNil(t, oq2)
			assert.Equal(t, oq.Query, oq2.Query)
			assert.Equal(t, obfuscator.queryCache.Metrics.Hits(), uint64(1))
		})
	}
}

func TestObfuscatorCacheKey(t *testing.T) {

	in := "select top ? percent IdTrebEmpresa, CodCli AS Alias, NOMEMP, Baixa, CASE WHEN IdCentreTreball IS ? THEN ? ELSE CONVERT ( VARCHAR ( ? ) IdCentreTreball ) END, CASE WHEN NOMESTAB IS ? THEN ? ELSE NOMESTAB END, TIPUS, CASE WHEN IdLloc IS ? THEN ? ELSE CONVERT ( VARCHAR ( ? ) IdLloc ) END, CASE WHEN NomLlocComplert IS ? THEN ? ELSE NomLlocComplert END, CASE WHEN DesLloc IS ? THEN ? ELSE DesLloc END, IdLlocTreballUnic From ( SELECT ?, dbo.Treb_Empresa.IdTrebEmpresa, dbo.Treb_Empresa.IdTreballador, dbo.Treb_Empresa.CodCli, dbo.Clients.NOMEMP, dbo.Treb_Empresa.Baixa, dbo.Treb_Empresa.IdCentreTreball, dbo.Cli_Establiments.NOMESTAB, ?, ?, dbo.Treb_Empresa.DataInici, dbo.Treb_Empresa.DataFi, CASE WHEN dbo.Treb_Empresa.DesLloc IS ? THEN ? ELSE dbo.Treb_Empresa.DesLloc END DesLloc, dbo.Treb_Empresa.IdLlocTreballUnic FROM dbo.Clients WITH ( NOLOCK ) INNER JOIN dbo.Treb_Empresa WITH ( NOLOCK ) ON dbo.Clients.CODCLI = dbo.Treb_Empresa.CodCli LEFT OUTER JOIN dbo.Cli_Establiments WITH ( NOLOCK ) ON dbo.Cli_Establiments.Id_ESTAB_CLI = dbo.Treb_Empresa.IdCentreTreball AND dbo.Cli_Establiments.CODCLI = dbo.Treb_Empresa.CodCli WHERE dbo.Treb_Empresa.IdTreballador = ? AND Treb_Empresa.IdTecEIRLLlocTreball IS ? AND IdMedEIRLLlocTreball IS ? AND IdLlocTreballTemporal IS ? UNION ALL SELECT ?, dbo.Treb_Empresa.IdTrebEmpresa, dbo.Treb_Empresa.IdTreballador, dbo.Treb_Empresa.CodCli, dbo.Clients.NOMEMP, dbo.Treb_Empresa.Baixa, dbo.Treb_Empresa.IdCentreTreball, dbo.Cli_Establiments.NOMESTAB, dbo.Treb_Empresa.IdTecEIRLLlocTreball, dbo.fn_NomLlocComposat ( dbo.Treb_Empresa.IdTecEIRLLlocTreball ), dbo.Treb_Empresa.DataInici, dbo.Treb_Empresa.DataFi, CASE WHEN dbo.Treb_Empresa.DesLloc IS ? THEN ? ELSE dbo.Treb_Empresa.DesLloc END DesLloc, dbo.Treb_Empresa.IdLlocTreballUnic FROM dbo.Clients WITH ( NOLOCK ) INNER JOIN dbo.Treb_Empresa WITH ( NOLOCK ) ON dbo.Clients.CODCLI = dbo.Treb_Empresa.CodCli LEFT OUTER JOIN dbo.Cli_Establiments WITH ( NOLOCK ) ON dbo.Cli_Establiments.Id_ESTAB_CLI = dbo.Treb_Empresa.IdCentreTreball AND dbo.Cli_Establiments.CODCLI = dbo.Treb_Empresa.CodCli WHERE ( dbo.Treb_Empresa.IdTreballador = ? ) AND ( NOT ( dbo.Treb_Empresa.IdTecEIRLLlocTreball IS ? ) ) UNION ALL SELECT ?, dbo.Treb_Empresa.IdTrebEmpresa, dbo.Treb_Empresa.IdTreballador, dbo.Treb_Empresa.CodCli, dbo.Clients.NOMEMP, dbo.Treb_Empresa.Baixa, dbo.Treb_Empresa.IdCentreTreball, dbo.Cli_Establiments.NOMESTAB, dbo.Treb_Empresa.IdMedEIRLLlocTreball, dbo.fn_NomMedEIRLLlocComposat ( dbo.Treb_Empresa.IdMedEIRLLlocTreball ), dbo.Treb_Empresa.DataInici, dbo.Treb_Empresa.DataFi, CASE WHEN dbo.Treb_Empresa.DesLloc IS ? THEN ? ELSE dbo.Treb_Empresa.DesLloc END DesLloc, dbo.Treb_Empresa.IdLlocTreballUnic FROM dbo.Clients WITH ( NOLOCK ) INNER JOIN dbo.Treb_Empresa WITH ( NOLOCK ) ON dbo.Clients.CODCLI = dbo.Treb_Empresa.CodCli LEFT OUTER JOIN dbo.Cli_Establiments WITH ( NOLOCK ) ON dbo.Cli_Establiments.Id_ESTAB_CLI = dbo.Treb_Empresa.IdCentreTreball AND dbo.Cli_Establiments.CODCLI = dbo.Treb_Empresa.CodCli WHERE ( dbo.Treb_Empresa.IdTreballador = ? ) AND ( Treb_Empresa.IdTecEIRLLlocTreball IS ? ) AND ( NOT ( dbo.Treb_Empresa.IdMedEIRLLlocTreball IS ? ) ) UNION ALL SELECT ?, dbo.Treb_Empresa.IdTrebEmpresa, dbo.Treb_Empresa.IdTreballador, dbo.Treb_Empresa.CodCli, dbo.Clients.NOMEMP, dbo.Treb_Empresa.Baixa, dbo.Treb_Empresa.IdCentreTreball, dbo.Cli_Establiments.NOMESTAB, dbo.Treb_Empresa.IdLlocTreballTemporal, dbo.Lloc_Treball_Temporal.NomLlocTreball, dbo.Treb_Empresa.DataInici, dbo.Treb_Empresa.DataFi, CASE WHEN dbo.Treb_Empresa.DesLloc IS ? THEN ? ELSE dbo.Treb_Empresa.DesLloc END DesLloc, dbo.Treb_Empresa.IdLlocTreballUnic FROM dbo.Clients WITH ( NOLOCK ) INNER JOIN dbo.Treb_Empresa WITH ( NOLOCK ) ON dbo.Clients.CODCLI = dbo.Treb_Empresa.CodCli INNER JOIN dbo.Lloc_Treball_Temporal WITH ( NOLOCK ) ON dbo.Treb_Empresa.IdLlocTreballTemporal = dbo.Lloc_Treball_Temporal.IdLlocTreballTemporal LEFT OUTER JOIN dbo.Cli_Establiments WITH ( NOLOCK ) ON dbo.Cli_Establiments.Id_ESTAB_CLI = dbo.Treb_Empresa.IdCentreTreball AND dbo.Cli_Establiments.CODCLI = dbo.Treb_Empresa.CodCli WHERE dbo.Treb_Empresa.IdTreballador = ? AND Treb_Empresa.IdTecEIRLLlocTreball IS ? AND IdMedEIRLLlocTreball IS ? ) Where ? = %d"
	obfuscator := NewObfuscator(Config{
		Cache: CacheConfig{
			Enabled: true,
			MaxSize: 50_000_000,
		},
	})

	assert.NotNil(t, obfuscator.queryCache)
	assert.NotNil(t, obfuscator.queryCache.Metrics)

	opts := SQLConfig{
		ReplaceDigits:    true,
		DollarQuotedFunc: true,
		KeepSQLAlias:     true,
		TableNames:       true,
		CollectCommands:  true,
		CollectComments:  true,
	}

	oq, err := obfuscator.ObfuscateSQLStringWithOptions(in, &opts, "")
	require.NoError(t, err)
	require.NotNil(t, oq)
	// Wait for the cache to be updated
	// This method isn't documented so if this test becomes flakey
	// we should switch to polling for the cache to be set
	obfuscator.queryCache.Wait()

	// Test that with same opts cache is hit
	oq2, err := obfuscator.ObfuscateSQLStringWithOptions(in, &opts, "")
	require.NoError(t, err)
	require.NotNil(t, oq2)
	assert.Equal(t, oq.Query, oq2.Query)
	assert.Equal(t, obfuscator.queryCache.Metrics.Hits(), uint64(1))

	// Test that with different opts cache is not
	opts.KeepSQLAlias = false
	oq3, err := obfuscator.ObfuscateSQLStringWithOptions(in, &opts, "")
	require.NoError(t, err)
	require.NotNil(t, oq3)
	assert.NotEqual(t, oq3.Query, oq.Query)
	assert.Equal(t, obfuscator.queryCache.Metrics.Hits(), uint64(1))

	// Test that with explicit optsStr cache is not
	opts.KeepSQLAlias = false
	oq4, err := obfuscator.ObfuscateSQLStringWithOptions(in, &opts, "{opts}")
	require.NoError(t, err)
	require.NotNil(t, oq4)
	assert.NotEqual(t, oq4.Query, oq.Query)
	assert.Equal(t, obfuscator.queryCache.Metrics.Hits(), uint64(1))
}

func TestSQLTableNamesSkipLiteralsAfterFrom(t *testing.T) {
	for _, tt := range []struct {
		in     string
		out    string
		tables string
	}{
		{
			in:     "SELECT * FROM t WHERE a IS DISTINCT FROM 'hunter2'",
			out:    "SELECT * FROM t WHERE a IS DISTINCT FROM ?",
			tables: "t",
		},
		{
			in:     "SELECT TRIM(BOTH 'x' FROM 'secretvalue')",
			out:    "SELECT TRIM ( BOTH ? FROM ? )",
			tables: "",
		},
		{
			in:     "SELECT * FROM t WHERE a IS DISTINCT FROM $$hunter2$$",
			out:    "SELECT * FROM t WHERE a IS DISTINCT FROM ?",
			tables: "t",
		},
		{
			in:     "INSERT INTO /* secret */ users (name) VALUES ('alice')",
			out:    "INSERT INTO users ( name ) VALUES ( ? )",
			tables: "",
		},
		{
			in:     "UPDATE /* secret */ users SET name = 'alice'",
			out:    "UPDATE users SET name = ?",
			tables: "",
		},
		{
			in:     "SELECT * FROM t FOR UPDATE;",
			out:    "SELECT * FROM t FOR UPDATE",
			tables: "t",
		},
		{
			in:     "SELECT * INTO 'secret' FROM t",
			out:    "SELECT * INTO ? FROM t",
			tables: "t",
		},
		// must not regress: identifiers after FROM, JOIN, UPDATE and INTO are still table names
		{
			in:     "SELECT * FROM users u JOIN orders o ON u.id = o.uid WHERE u.name = 'x'",
			out:    "SELECT * FROM users u JOIN orders o ON u.id = o.uid WHERE u.name = ?",
			tables: "users,orders",
		},
		{
			in:     "INSERT INTO users (name) VALUES ('alice')",
			out:    "INSERT INTO users ( name ) VALUES ( ? )",
			tables: "users",
		},
		{
			in:     "UPDATE users SET name = 'alice'",
			out:    "UPDATE users SET name = ?",
			tables: "users",
		},
	} {
		for _, dbms := range []string{"", DBMSMySQL, DBMSPostgres, DBMSSQLServer, DBMSOracle} {
			t.Run(dbms+"/"+tt.in, func(t *testing.T) {
				oq, err := NewObfuscator(Config{}).ObfuscateSQLStringWithOptions(tt.in, &SQLConfig{
					DBMS:       dbms,
					TableNames: true,
				}, "")
				require.NoError(t, err)
				assert.Equal(t, tt.out, oq.Query)
				assert.Equal(t, tt.tables, oq.Metadata.TablesCSV)
			})
		}
	}
}

func TestSQLLiteralLeaksUnterminated(t *testing.T) {
	// An unterminated Oracle alternative quoted string must fail closed rather
	// than leak its contents.
	for _, in := range []string{
		"SELECT q'[unterminated it's",
		"SELECT q'[unterminated",
		"SELECT nq'{it's ]'",
		"SELECT q'!it's",
		// Trade-off: when the DBMS isn't configured, a column named q directly
		// followed by a quoted alias (MySQL, SQL Server) is read as an
		// unterminated q'...' literal.
		"SELECT q'x' FROM t",
	} {
		t.Run(in, func(t *testing.T) {
			_, err := NewObfuscator(Config{}).ObfuscateSQLString(in)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unexpected EOF in string")
		})
	}
}

func TestLiteralEscapesCommentLeak(t *testing.T) {
	for _, c := range []struct {
		initial bool
		query   string
		want    string
	}{
		{
			false,
			`SELECT * FROM t WHERE path = 'C:\' AND note = 'password hunter2 -- do not share'`,
			`SELECT * FROM t WHERE path = ? AND note = ?`,
		},
		{
			true,
			`UPDATE users SET name = 'O\'Brien', address = '12 Main St Apt #5' WHERE id = 1`,
			`UPDATE users SET name = ? address = ? WHERE id = ?`,
		},
		{
			// a real comment after a backslash must still be removed
			false,
			`SELECT * FROM t WHERE name = 'O\'Brien' -- lookup`,
			`SELECT * FROM t WHERE name = ?`,
		},
	} {
		t.Run("", func(t *testing.T) {
			o := NewObfuscator(Config{})
			o.setSQLLiteralEscapes(c.initial)
			oq, err := o.ObfuscateSQLString(c.query)
			require.NoError(t, err)
			assert.Equal(t, c.want, oq.Query)
		})
	}
}
