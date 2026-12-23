// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package quota

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfigQuotaStates checks what a config yields per quota: "enforcing", or rejected with an error containing
// the given text. A config that can't be read at all is rejected whole.
func TestConfigQuotaStates(t *testing.T) {
	many := make([]string, maxTerms+1)
	for i := range many {
		many[i] = "k" + strconv.Itoa(i) + ":v"
	}
	for _, c := range []struct {
		name      string
		config    string // EXP stands for a deadline an hour away
		configErr string
		states    []string
		drops     string // a tag a log is dropped for
	}{
		{"truncated json", `{"quotas":[{"id":"a","tag_scope_query":"team:a","expires_at":1}`, "invalid json", nil, ""},
		{"no quotas key", `{"hello":"world"}`, "missing quotas", nil, ""},
		{"unknown fields ignored", `{"quotas":[{"id":"a","tag_scope_query":"env:prod","expires_at":EXP,"future":1}],"other":true}`,
			"", []string{"enforcing"}, "env:prod"},
		{"bad quotas rejected alone", `{"quotas":[{"id":"a","tag_scope_query":"team:a","expires_at":EXP},` +
			`{"id":"b","tag_scope_query":"team:b OR","expires_at":EXP},{"id":"c","tag_scope_query":"team:c"},` +
			`{"tag_scope_query":"team:c","expires_at":EXP},{"id":"d","tag_scope_query":"team:e","expires_at":EXP}]}`,
			"", []string{"enforcing", codeUnsupportedOperator, "missing expires_at", "missing id", "enforcing"}, "team:e"},
		{"missing or null scope", `{"quotas":[{"id":"a","tags":["env:prod"],"expires_at":EXP},{"id":"b","tag_scope_query":null,"expires_at":EXP}]}`,
			"", []string{"missing tag_scope_query", "missing tag_scope_query"}, ""},
		{"wrong field types", `{"quotas":[{"id":"a","tag_scope_query":"team:a","expires_at":EXP},` +
			`{"id":"b","tag_scope_query":"team:b","expires_at":"tomorrow"},{"id":"c","tag_scope_query":["team:c"],"expires_at":EXP},"not an object"]}`,
			"", []string{"enforcing", "cannot unmarshal", "cannot unmarshal", "cannot unmarshal"}, "team:a"},
		{"rejected scopes never drop all", fmt.Sprintf(`{"quotas":[{"id":"a","tag_scope_query":"  ","expires_at":1},`+
			`{"id":"b","tag_scope_query":"team:pay*","expires_at":EXP},{"id":"c","tag_scope_query":"image:nginx:1.25","expires_at":EXP},`+
			`{"id":"d","tag_scope_query":"bare","expires_at":EXP},{"id":"e","tag_scope_query":%q,"expires_at":EXP}]}`, strings.Join(many, " AND ")),
			"", []string{codeEmpty, codeUnsupportedWildcard, codeInvalidValue, codeNotKeyValue, codeTooManyTerms}, ""},
		{"empty scope beside a rejected one", `{"quotas":[{"id":"a","tag_scope_query":"","expires_at":EXP},{"id":"b","tag_scope_query":""}]}`,
			"", []string{"enforcing", "missing expires_at"}, "team:b"},
	} {
		t.Run(c.name, func(t *testing.T) {
			now := t0
			e := newTestEnforcer(&now)
			raw := strings.ReplaceAll(c.config, "EXP", strconv.FormatInt(t0.Add(time.Hour).Unix(), 10))
			err := e.Update(map[string][]byte{"c": []byte(raw)})["c"]
			_, configs := e.Status()
			require.Len(t, configs, 1)
			if c.configErr != "" {
				assert.ErrorContains(t, err, c.configErr)
				assert.Contains(t, configs[0].Error, c.configErr)
				assert.Empty(t, configs[0].Quotas)
				assert.False(t, e.Active())
				return
			}
			assert.Empty(t, configs[0].Error)
			require.Len(t, configs[0].Quotas, len(c.states))
			for i, want := range c.states {
				q, ref := configs[0].Quotas[i], fmt.Sprintf("quotas[%d]", i)
				if want == "enforcing" {
					assert.Equal(t, "enforcing", q.State, ref)
					if err != nil {
						assert.NotContains(t, err.Error(), ref)
					}
					continue
				}
				assert.Equal(t, "rejected", q.State, ref)
				assert.Contains(t, q.Error, want, ref)
				assert.ErrorContains(t, err, ref)
			}
			if c.drops == "" {
				assert.False(t, e.Active(), "a rejected quota must not enforce")
				assert.False(t, e.Check(newMsg()))
			} else {
				assert.True(t, e.Check(newMsg(c.drops)))
			}
		})
	}
}
