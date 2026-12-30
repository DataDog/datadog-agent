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
	"io"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sqlCorpus holds the SQL obfuscation test cases. Add new cases there rather than in
// Go code. See testdata/README.md for the format.
//
//go:embed testdata/sql_obfuscation.jsonl
var sqlCorpus []byte

// sqlCorpusCase is one line of testdata/sql_obfuscation.jsonl.
type sqlCorpusCase struct {
	// In is the query to obfuscate. It is a pointer to tell a missing query from an empty one.
	In *string `json:"in"`
	// DBMS is SQLConfig.DBMS: empty or one of the DBMS constants.
	DBMS string `json:"dbms"`
	// Opts holds the other SQLConfig options that change the obfuscated query.
	Opts SQLConfig `json:"opts"`
	// Out maps each key of sqlCorpusModes to the expected query, or to nil when
	// obfuscation must fail.
	Out map[string]*string `json:"out"`
	// Note explains the case.
	Note string `json:"note"`
	// line is the case's 1-based line number in the corpus file.
	line int
}

// sqlCorpusModes maps the keys of sqlCorpusCase.Out to obfuscation modes.
var sqlCorpusModes = map[string]ObfuscationMode{
	"default":                     "",
	string(ObfuscateOnly):         ObfuscateOnly,
	string(ObfuscateAndNormalize): ObfuscateAndNormalize,
	string(NormalizeOnly):         NormalizeOnly,
}

// loadSQLCorpus parses the embedded corpus and fails the test on any malformed line,
// unknown field or missing mode, so a bad edit can't silently drop checks.
func loadSQLCorpus(t *testing.T) []sqlCorpusCase {
	t.Helper()
	var cases []sqlCorpusCase
	seen := make(map[string]int)
	sc := bufio.NewScanner(bytes.NewReader(sqlCorpus))
	sc.Buffer(nil, 1<<20)
	for line := 1; sc.Scan(); line++ {
		dec := json.NewDecoder(bytes.NewReader(sc.Bytes()))
		dec.DisallowUnknownFields()
		var c sqlCorpusCase
		require.NoError(t, dec.Decode(&c), "testdata/sql_obfuscation.jsonl:%d", line)
		require.ErrorIs(t, dec.Decode(&struct{}{}), io.EOF, "testdata/sql_obfuscation.jsonl:%d: one case per line", line)

		require.NotNil(t, c.In, "testdata/sql_obfuscation.jsonl:%d: in is required", line)
		require.Contains(t, []string{"", DBMSSQLServer, DBMSPostgres, DBMSMySQL, DBMSOracle}, c.DBMS,
			"testdata/sql_obfuscation.jsonl:%d: unknown dbms", line)
		require.Len(t, c.Out, len(sqlCorpusModes), "testdata/sql_obfuscation.jsonl:%d: out needs every mode", line)
		for mode := range sqlCorpusModes {
			require.Contains(t, c.Out, mode, "testdata/sql_obfuscation.jsonl:%d", line)
		}

		require.Empty(t, c.Opts.DBMS, "testdata/sql_obfuscation.jsonl:%d: use the dbms field", line)
		require.Empty(t, c.Opts.ObfuscationMode, "testdata/sql_obfuscation.jsonl:%d: every mode is run", line)
		// TableNames is allowed because it can change the query in the default mode.
		require.False(t, c.Opts.CollectCommands || c.Opts.CollectComments || c.Opts.CollectProcedures || c.Opts.Cache,
			"testdata/sql_obfuscation.jsonl:%d: metadata and caching are not checked here", line)

		c.Opts.DBMS = c.DBMS
		key, err := json.Marshal(struct {
			In   *string
			Opts SQLConfig
		}{c.In, c.Opts})
		require.NoError(t, err)
		first, dup := seen[string(key)]
		require.False(t, dup, "testdata/sql_obfuscation.jsonl:%d: duplicate of line %d", line, first)
		seen[string(key)] = line

		c.line = line
		cases = append(cases, c)
	}
	require.NoError(t, sc.Err())
	require.NotEmpty(t, cases)
	return cases
}

func TestSQLCorpus(t *testing.T) {
	for _, c := range loadSQLCorpus(t) {
		for name, mode := range sqlCorpusModes {
			t.Run("line_"+strconv.Itoa(c.line)+"/"+name, func(t *testing.T) {
				cfg := c.Opts
				cfg.ObfuscationMode = mode
				// The obfuscator remembers how it last read backslashes, so use a new one.
				oq, err := NewObfuscator(Config{SQL: cfg}).ObfuscateSQLString(*c.In)
				want := c.Out[name]
				if want == nil {
					require.Error(t, err, *c.In)
					return
				}
				require.NoError(t, err, *c.In)
				assert.Equal(t, *want, oq.Query, *c.In)
			})
		}
	}
}
