// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package quota

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/logs/message"
)

func exprEnforcer(t *testing.T, tagLists ...[]string) *Enforcer {
	now := t0
	e := newTestEnforcer(&now)
	res := e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), tagLists...)})
	require.NoError(t, res["c"])
	return e
}

func TestExpressionOr(t *testing.T) {
	e := exprEnforcer(t, []string{"team:a OR team:b"})
	assert.True(t, e.Check(newMsg("team:a")))
	assert.True(t, e.Check(newMsg("team:b")))
	assert.False(t, e.Check(newMsg("Team:B")))
	assert.False(t, e.Check(newMsg("team:c")))
}

// TestExpressionUsesAllTwentyTerms checks the 17th to 20th leaves of a scope count, on both the tag snapshot path
// and the reference, with and without a truth table.
func TestExpressionUsesAllTwentyTerms(t *testing.T) {
	leaves := make([]string, maxTerms)
	for i := range leaves {
		leaves[i] = fmt.Sprintf("k%d:v", i)
	}
	anyOf := strings.Join(leaves, " OR ")
	allButLast := strings.Join(leaves[:maxTerms-1], " AND ") + " AND NOT " + leaves[maxTerms-1]
	e := exprEnforcer(t, []string{anyOf})
	for i := range leaves {
		assert.True(t, e.Check(newMsg(leaves[i])), "only %s", leaves[i])
	}
	assert.False(t, e.Check(newMsg("k20:v")))

	e = exprEnforcer(t, []string{allButLast})
	assert.True(t, e.Check(newMsg(leaves[:maxTerms-1]...)))
	assert.False(t, e.Check(newMsg(leaves...)), "the NOT on the 20th leaf must count")
	assert.False(t, e.Check(newMsg(leaves[1:maxTerms-1]...)), "the 1st leaf is required")
	assert.False(t, e.Check(newMsg(append(slices.Clone(leaves[:16]), leaves[17:maxTerms-1]...)...)), "the 17th leaf is required")

	for _, s := range []string{anyOf, allButLast} {
		x, err := compileScope(s)
		require.NoError(t, err)
		require.Len(t, x.leaves, maxTerms)
		assert.Nil(t, x.table, "no 128 KiB table for %d leaves", maxTerms)
		assert.Equal(t, s == anyOf, x.eval(1<<(maxTerms-1)))
	}
}

func TestExpressionNotMissingKey(t *testing.T) {
	e := exprEnforcer(t, []string{"NOT env:dev"})
	assert.True(t, e.Check(newMsg()))
	assert.True(t, e.Check(newMsg("env:prod")))
	assert.False(t, e.Check(newMsg("env:dev")))
}

func TestExpressionMixedElements(t *testing.T) {
	e := exprEnforcer(t, []string{"env:prod", "team:a OR team:b", "NOT service:canary"})
	assert.True(t, e.Check(newMsg("env:prod", "team:a")))
	assert.False(t, e.Check(newMsg("env:dev", "team:a")))
	assert.False(t, e.Check(newMsg("env:prod", "team:c")))
	assert.False(t, e.Check(newMsg("env:prod", "team:a", "service:canary")))
}

func TestScopeRejectsNonFilterTerms(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	many := make([]string, maxTerms+1)
	for i := range many {
		many[i] = "k" + strconv.Itoa(i) + ":v"
	}
	res := e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{"image:nginx:1.25"}, []string{"bare"}, many)})
	require.Error(t, res["c"])
	for _, code := range []string{codeInvalidValue, codeNotKeyValue, codeTooManyTerms} {
		assert.ErrorContains(t, res["c"], code)
	}
	assert.False(t, e.Check(newMsg(append(many, "image:nginx:1.25", "bare")...)))
}

func TestPlainWildcardRejected(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	res := e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{"team:pay*"})})
	assert.ErrorContains(t, res["c"], codeUnsupportedWildcard)
	assert.False(t, e.Check(newMsg("team:pay*")))
}

func TestExpressionLeafRemovedByFilterIsAbsent(t *testing.T) {
	for _, snapshot := range []bool{false, true} {
		e := exprEnforcer(t, []string{"NOT team:a"}, []string{"team:a OR env:x"})
		src := newSnapshotSource(nil, []string{"team:a"}, "")
		setFilter(t, src.source, nil, []string{"team:*"})
		msg := src.fallbackMsg(nil, nil)
		if snapshot {
			msg = src.msg(nil, nil)
		}
		assert.True(t, e.Check(msg), "snapshot=%v", snapshot)
		_, configs := e.Status()
		assert.EqualValues(t, 1, configs[0].Quotas[0].DroppedEvents, "snapshot=%v", snapshot)
		assert.EqualValues(t, 0, configs[0].Quotas[1].DroppedEvents, "snapshot=%v", snapshot)
	}
}

func TestExpressionHostTags(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	e.SetHostTags([]string{"env:dev", "team:a"}, "h")
	e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{"NOT env:dev AND NOT app:x"}, []string{"team:a OR team:b", "app:x"})})
	assert.False(t, e.Check(newMsg()))
	assert.True(t, e.Check(withHostname(newMsg(), "other")))
	assert.True(t, e.Check(newMsg("app:x")))
	assert.False(t, e.Check(withHostname(newMsg("app:x"), "other")))
}

func TestExpressionFirstMatchOrder(t *testing.T) {
	for _, exprFirst := range []bool{true, false} {
		lists := [][]string{{"team:a OR team:never"}, {"team:a"}}
		if !exprFirst {
			slices.Reverse(lists)
		}
		e := exprEnforcer(t, lists...)
		require.True(t, e.Check(newMsg("team:a")))
		src := newSnapshotSource(nil, []string{"team:a"}, "")
		require.True(t, e.Check(src.msg(nil, nil)))
		_, configs := e.Status()
		assert.EqualValues(t, 2, configs[0].Quotas[0].DroppedEvents, "exprFirst=%v", exprFirst)
		assert.EqualValues(t, 0, configs[0].Quotas[1].DroppedEvents, "exprFirst=%v", exprFirst)
	}
}

func TestExpressionBeforeHostOnlyQuota(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	e.SetHostTags([]string{"team:a"}, "h")
	e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{"NOT env:x"}, []string{"team:a"})})
	require.True(t, e.Check(newMsg("env:x")))
	_, configs := e.Status()
	assert.EqualValues(t, 0, configs[0].Quotas[0].DroppedEvents)
	assert.EqualValues(t, 1, configs[0].Quotas[1].DroppedEvents)
}

func TestBadQuotaRejectedAlone(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	exp := strconv.FormatInt(t0.Add(time.Hour).Unix(), 10)
	res := e.Update(map[string][]byte{"c": []byte(`{"quotas":[` +
		`{"id":"a","tag_scope_query":"team:a","expires_at":` + exp + `},` +
		`{"id":"b","tag_scope_query":"team:b OR","expires_at":` + exp + `},` +
		`{"id":"c","tag_scope_query":"team:c"},` +
		`{"id":"d","tag_scope_query":"team:d OR team:e","expires_at":` + exp + `}]}`)})
	require.Error(t, res["c"])
	assert.Contains(t, res["c"].Error(), "quotas[1]")
	assert.Contains(t, res["c"].Error(), "quotas[2]")
	assert.NotContains(t, res["c"].Error(), "quotas[0]")

	assert.True(t, e.Check(newMsg("team:a")))
	assert.False(t, e.Check(newMsg("team:b")))
	assert.False(t, e.Check(newMsg("team:c")))
	assert.True(t, e.Check(newMsg("team:e")))

	_, configs := e.Status()
	require.Len(t, configs, 1)
	assert.Empty(t, configs[0].Error)
	states := []string{}
	for _, q := range configs[0].Quotas {
		states = append(states, q.State)
	}
	assert.Equal(t, []string{"enforcing", "rejected", "rejected", "enforcing"}, states)
	assert.Contains(t, configs[0].Quotas[1].Error, codeSyntax)
}

func TestWrongFieldTypeRejectsOnlyThatQuota(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	exp := strconv.FormatInt(t0.Add(time.Hour).Unix(), 10)
	res := e.Update(map[string][]byte{"c": []byte(`{"quotas":[` +
		`{"id":"a","tag_scope_query":"team:a","expires_at":` + exp + `},` +
		`{"id":"b","tag_scope_query":"team:b","expires_at":"tomorrow"},` +
		`{"id":"c","tag_scope_query":["team:c"],"expires_at":` + exp + `},` +
		`"not an object"]}`)})
	require.Error(t, res["c"])
	for _, i := range []string{"quotas[1]", "quotas[2]", "quotas[3]"} {
		assert.Contains(t, res["c"].Error(), i)
	}
	assert.True(t, e.Check(newMsg("team:a")))
	assert.False(t, e.Check(newMsg("team:b")))
	_, configs := e.Status()
	assert.Empty(t, configs[0].Error)
	assert.Len(t, configs[0].Quotas, 4)
}

func TestUnreadableConfigStillRejectedWhole(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	res := e.Update(map[string][]byte{"c": []byte(`{"quotas":[{"id":"a","tag_scope_query":"team:a","expires_at":1}`)})
	require.Error(t, res["c"])
	_, configs := e.Status()
	assert.NotEmpty(t, configs[0].Error)
	assert.Empty(t, configs[0].Quotas)
}

func TestStatusShowsExpressionPath(t *testing.T) {
	e := exprEnforcer(t, []string{"env:prod", "team:a OR team:b"}, []string{"env:prod"})
	_, configs := e.Status()
	require.Len(t, configs[0].Quotas, 2)
	assert.Equal(t, "env:prod AND (team:a OR team:b)", configs[0].Quotas[0].Scope)
	assert.Equal(t, "expression", configs[0].Quotas[0].Path)
	assert.Equal(t, "plain", configs[0].Quotas[1].Path)
}

func TestSourceMatches(t *testing.T) {
	src := newSnapshotSource(nil, []string{"team:a"}, "")
	src.source.Config.Source = "nginx"
	for _, c := range []struct {
		quota []string
		want  bool
	}{
		{[]string{"source:nginx"}, true},
		{[]string{"source:nginx", "team:a"}, true},
		{[]string{"team:a", "source:apache"}, false},
		{[]string{"NOT source:nginx"}, false},
		{[]string{"NOT source:apache AND team:a"}, true},
		{[]string{"source:apache OR source:nginx"}, true},
	} {
		e := exprEnforcer(t, c.quota)
		assert.Equal(t, c.want, e.Check(src.msg(nil, nil)), "snapshot %v", c.quota)
		assert.Equal(t, c.want, e.Check(src.fallbackMsg(nil, nil)), "fallback %v", c.quota)
	}
}

func TestHostMatchesAgentHostname(t *testing.T) {
	src := newSnapshotSource(nil, []string{"team:a"}, "")
	for _, c := range []struct {
		quota []string
		want  bool
	}{
		{[]string{"host:web-1"}, true},
		{[]string{"host:web-1", "team:a"}, true},
		{[]string{"host:web-2"}, false},
		{[]string{"NOT host:web-1"}, false},
		{[]string{"NOT host:web-2 AND team:a"}, true},
	} {
		now := t0
		e := newTestEnforcer(&now)
		e.SetHostTags(nil, "web-1")
		e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), c.quota)})
		assert.Equal(t, c.want, e.Check(src.msg(nil, nil)), "snapshot %v", c.quota)
		assert.Equal(t, c.want, e.Check(src.fallbackMsg(nil, nil)), "fallback %v", c.quota)
	}
}

func TestExpressionScopeIsCaseSensitive(t *testing.T) {
	e := exprEnforcer(t, []string{"Service:A OR env:b"}, []string{"service:a OR ENV:B"})
	require.True(t, e.Check(newMsg("env:b")))
	assert.False(t, e.Check(newMsg("ENV:b")))
	_, configs := e.Status()
	assert.Equal(t, "Service:A OR env:b", configs[0].Quotas[0].Scope)
	assert.Equal(t, "service:a OR ENV:B", configs[0].Quotas[1].Scope)
	assert.EqualValues(t, 1, configs[0].Quotas[0].DroppedEvents)
	assert.EqualValues(t, 0, configs[0].Quotas[1].DroppedEvents)
}

func TestStatusHostTagsSkipNegatedLeaves(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	e.SetHostTags([]string{"env:prod", "team:a"}, "h")
	e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{"team:a OR service:x", "NOT env:prod"})})
	_, configs := e.Status()
	assert.Equal(t, "team:a", configs[0].Quotas[0].HostTags)
}

var exprVocab = []string{"env:prod", "env:dev", "team:a", "team:b", "app:x", "region:us", "service:web", "service:api", "sourcecategory:cat", "source:nginx", "source:apache", "host:my-host", "host:other"}

func randomScope(rng *rand.Rand, depth int) string {
	if depth == 0 || rng.IntN(3) == 0 {
		t := exprVocab[rng.IntN(len(exprVocab))]
		if rng.IntN(4) == 0 {
			return "NOT " + t
		}
		return t
	}
	op := []string{" AND ", " OR "}[rng.IntN(2)]
	parts := make([]string, 2+rng.IntN(2))
	for i := range parts {
		parts[i] = randomScope(rng, depth-1)
	}
	s := "(" + strings.Join(parts, op) + ")"
	if rng.IntN(5) == 0 {
		return "NOT " + s
	}
	return s
}

// referenceMatch is the matching rule written out directly: a leaf is present if it is a host tag on a
// local log, or one of the log's transport tags, payload attribute tags or service.
func referenceMatch(rs *ruleSet, o *message.Origin, logHostname, agentHostname string, hostTags []string) *quota {
	local := len(hostTags) > 0 && (logHostname == "" || logHostname == agentHostname)
	have := o.TransportTags()
	if service := o.Service(); service != "" {
		have = append(have, "service:"+service)
	}
	if source := o.Source(); source != "" {
		have = append(have, "source:"+source)
	}
	// The encoder sends the log's own hostname, else the agent's.
	if hostname := cmp.Or(logHostname, agentHostname); hostname != "" {
		have = append(have, "host:"+hostname)
	}
	present := func(t string) bool {
		if local && slices.Contains(hostTags, t) {
			return true
		}
		return slices.Contains(have, t)
	}
	for _, q := range rs.quotas {
		if q.expr == nil {
			if !slices.ContainsFunc(q.tags, func(t string) bool { return !present(t) }) {
				return q
			}
			continue
		}
		var mask leafMask
		for i, l := range q.expr.leaves {
			if present(l) {
				mask |= 1 << i
			}
		}
		if q.expr.eval(mask) {
			return q
		}
	}
	return nil
}

func TestExpressionMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	filters := [][]string{nil, {"env:*"}, {"team:*", "app:*"}, {"region:*", "service:*"}, {"host:*", "source:*"}}
	hostnames := []string{"", "my-host", "other"}
	pick := func(max int) []string {
		var out []string
		for range rng.IntN(max + 1) {
			out = append(out, exprVocab[rng.IntN(len(exprVocab))])
		}
		return out
	}
	for round := range 500 {
		var tagLists [][]string
		for range 1 + rng.IntN(6) {
			if rng.IntN(3) == 0 {
				tagLists = append(tagLists, pick(3))
				continue
			}
			list := []string{randomScope(rng, 2)}
			if rng.IntN(2) == 0 {
				list = append(list, pick(2)...)
			}
			tagLists = append(tagLists, list)
		}
		quotas, rejected, err := parseSnapshot(snap(t0.Add(time.Hour), tagLists...))
		require.NoError(t, err)
		if len(rejected) > 0 {
			continue
		}
		hostTags := pick(3)
		rs := newRuleSet(quotas, t0, "my-host", normalizeHostTags(hostTags))
		category := ""
		if rng.IntN(2) == 0 {
			category = "cat"
		}
		src := newServiceSource(pick(2), pick(2), category, []string{"", "web", "api"}[rng.IntN(3)])
		src.source.Config.Source = []string{"", "nginx", "Apache"}[rng.IntN(3)]
		if f := filters[rng.IntN(len(filters))]; f != nil {
			setFilter(t, src.source, nil, f)
		}
		for range 20 {
			src.msgService = []string{"", "web", "api"}[rng.IntN(3)]
			dynamic, msgTags := pick(3), pick(2)
			hostname := hostnames[rng.IntN(len(hostnames))]
			msg := src.msg(dynamic, msgTags)
			want := referenceMatch(rs, msg.Origin, hostname, "my-host", hostTags)
			ctx := fmt.Sprintf("round %d quotas %v host %v hostname %q tags %v", round, tagLists, hostTags, hostname, msg.Origin.Tags())
			require.Same(t, want, rs.match(msg.Origin, hostname), ctx)
			require.Same(t, want, rs.match(msg.Origin, hostname), "cached "+ctx)
			require.Same(t, want, rs.match(src.fallbackMsg(dynamic, msgTags).Origin, hostname), "fallback "+ctx)
		}
	}
}

func BenchmarkCheckExpression(b *testing.B) {
	static := make([]string, 26)
	for i := range static {
		static[i] = "key" + strconv.Itoa(i) + ":value"
	}
	msgTags := []string{"stream:stdout"}
	src := newSnapshotSource(nil, static, "")
	ors := func(n int, hit bool) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = "team:t" + strconv.Itoa(i)
		}
		if hit {
			parts[n-1] = static[25]
		}
		return strings.Join(parts, " OR ")
	}
	plain := make([][]string, 26)
	for i := range plain {
		plain[i] = []string{static[0], "team:p" + strconv.Itoa(i)}
	}
	type benchCase struct {
		name   string
		quotas [][]string
	}
	cases := []benchCase{
		{"none", nil},
		{"plain=1", plain[:1]},
		{"plain=26", plain},
		{"or2/miss", [][]string{{ors(2, false)}}},
		{"or2/hit", [][]string{{ors(2, true)}}},
		{"or5/miss", [][]string{{ors(5, false)}}},
		{"or10/miss", [][]string{{ors(10, false)}}},
		{"or10/hit", [][]string{{ors(10, true)}}},
		{"not/present", [][]string{{"NOT " + static[3]}}},
		{"not/missing", [][]string{{"NOT env:dev AND team:x"}}},
		{"nested2", [][]string{{"key0:value AND (team:x OR key1:value) AND NOT env:dev"}}},
		{"nested3", [][]string{{"key0:value AND (team:x OR (key1:value AND key2:value)) AND NOT env:dev"}}},
		{"nested4", [][]string{{"key0:value AND (team:x OR (key1:value AND (env:y OR key2:value))) AND NOT env:dev"}}},
		{"msgleaf/or", [][]string{{"team:x OR stream:stderr"}}},
		{"msgleaf/not", [][]string{{"NOT stream:stdout AND key0:value"}}},
		{"source/plain", append([][]string{{"team:x", "source:nginx"}}, plain...)},
		{"source/not", [][]string{{"NOT source:nginx AND key0:value"}}},
		{"host/not", [][]string{{"NOT host:other AND key0:value"}}},
	}
	for _, n := range []int{1, 5, 10} {
		qs := make([][]string, 0, n+len(plain))
		for i := range n {
			qs = append(qs, []string{"team:e" + strconv.Itoa(i) + " OR team:f" + strconv.Itoa(i)})
		}
		cases = append(cases, benchCase{fmt.Sprintf("expr=%d+plain=26", n), append(qs, plain...)})
	}
	scase := make([][]string, 22)
	for i := range scase {
		scase[i] = []string{fmt.Sprintf("scase:s%02d AND (team:x OR stream:stderr) AND NOT env:dev", i)}
	}
	cases = append(cases, benchCase{"scase=22/miss", scase})
	noreq := make([][]string, 15)
	for i := range noreq {
		noreq[i] = []string{fmt.Sprintf("(team:e%d OR team:f%d) AND NOT tier:canary", i, i)}
	}
	cases = append(cases, benchCase{"noreq=15/miss", noreq})
	for _, c := range cases {
		e := NewEnforcer()
		if len(c.quotas) > 0 {
			res := e.Update(map[string][]byte{"c": snap(time.Now().Add(time.Hour), c.quotas...)})
			require.NoError(b, res["c"])
		}
		snapshotted, linear := src.msg(nil, msgTags), src.fallbackMsg(nil, msgTags)
		b.Run(c.name+"/snapshot", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				e.Check(snapshotted)
			}
		})
		b.Run(c.name+"/linear", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				e.Check(linear)
			}
		})
	}
}

func TestExpressionAnchors(t *testing.T) {
	rs := ruleSetOf(t,
		[]string{"stream:stdout AND team:q0 AND NOT env:dev"},
		[]string{"stream:stdout AND team:q1 AND NOT env:dev"},
		[]string{"NOT stream:stdout AND env:prod"},
		[]string{"stream:stdout OR team:z"},
	)
	src := newSnapshotSource(nil, []string{"env:prod"}, "")
	for _, c := range []struct {
		msgTags []string
		want    int
	}{
		{nil, 2},
		{[]string{"stream:stderr"}, 2},
		{[]string{"stream:stdout"}, 3},
		{[]string{"Stream:STDOUT"}, 2},
		{[]string{"stream:stdout", "team:q1"}, 1},
		{[]string{"team:q0", "stream:stdout"}, 0},
		{[]string{"team:q0"}, 2},
		{[]string{"team:z"}, 2},
	} {
		assert.Same(t, rs.quotas[c.want], rs.match(src.msg(nil, c.msgTags).Origin, ""), "%v", c.msgTags)
		assert.Same(t, rs.quotas[c.want], rs.match(src.fallbackMsg(nil, c.msgTags).Origin, ""), "fallback %v", c.msgTags)
	}
	snap, _, _, _ := src.msg(nil, nil).Origin.TagSnapshot()
	shape := shapeOf(rs, rs.planFor(snap, nil, false))
	assert.Equal(t, map[string][]int{"team:q0": {0}, "team:q1": {1}}, shape.exprAnchors)
	assert.Equal(t, []int{2, 3}, shape.loose)
}

// BenchmarkCheckExprMessageLeaf measures expressions sharing a leaf that the message's own tags name.
func BenchmarkCheckExprMessageLeaf(b *testing.B) {
	src := newSnapshotSource(nil, []string{"env:prod", "app:web"}, "")
	for _, n := range []int{50, 250, 1000} {
		quotas := make([][]string, n)
		for i := range quotas {
			quotas[i] = []string{"stream:stdout AND team:q" + strconv.Itoa(i)}
		}
		e := NewEnforcer()
		res := e.Update(map[string][]byte{"c": snap(time.Now().Add(time.Hour), quotas...)})
		require.NoError(b, res["c"])
		for _, stream := range []string{"stderr", "stdout"} {
			msg := src.msg(nil, []string{"stream:" + stream})
			b.Run(fmt.Sprintf("quotas=%d/%s", n, stream), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if e.Check(msg) {
						b.Fatal("dropped")
					}
				}
			})
		}
	}
}

func TestRequiredLeaves(t *testing.T) {
	for _, c := range []struct {
		elements []string
		want     []string
	}{
		{[]string{"scase:s07 AND (env:prod OR team:web)"}, []string{"scase:s07"}},
		{[]string{"scase:s07 AND NOT env:dev"}, []string{"scase:s07"}},
		{[]string{"env:prod", "team:a OR team:b"}, []string{"env:prod"}},
		{[]string{"a:1 AND (b:2 AND c:3)"}, []string{"a:1", "b:2", "c:3"}},
		{[]string{"Team:A"}, []string{"Team:A"}},
		{[]string{"env:prod OR team:web"}, nil},
		{[]string{"NOT env:dev"}, nil},
		{[]string{"NOT (env:dev AND team:a)"}, nil},
	} {
		x, err := compileScope(andScope(c.elements...))
		require.NoError(t, err, c.elements)
		var got []string
		for i, l := range x.leaves {
			if x.required&(1<<i) != 0 {
				got = append(got, l)
			}
		}
		assert.ElementsMatch(t, c.want, got, c.elements)
	}
}

func TestPlanSkipsExpressionWithFilteredRequiredLeaf(t *testing.T) {
	rs := ruleSetOf(t, []string{"team:a AND (env:x OR app:y)"})
	for exclude, want := range map[string]int{"team:*": 0, "env:*": 1} {
		src := newSnapshotSource(nil, nil, "")
		setFilter(t, src.source, nil, []string{exclude})
		snap, _, _, _ := src.msg(nil, nil).Origin.TagSnapshot()
		f, _ := src.source.TagFilter()
		assert.Len(t, shapeOf(rs, rs.planFor(snap, f, false)).exprs, want, exclude)
	}
}

func TestPlanFixesExpressionsMessagesCannotChange(t *testing.T) {
	rs := ruleSetOf(t, []string{"team:x OR stream:stderr"}, []string{"source:nginx OR team:y"}, []string{"team:a OR team:b"})
	src := newSnapshotSource(nil, []string{"team:b"}, "")
	msg := func(source string, msgTags ...string) *message.Origin {
		o := src.msg(nil, msgTags).Origin
		o.SetSource(source)
		return o
	}
	snap, _, _, _ := msg("").TagSnapshot()
	shape := shapeOf(rs, rs.planFor(snap, nil, false))
	assert.Equal(t, []int{2}, shape.fixed)
	assert.Equal(t, []int{1}, shape.attr)

	for _, c := range []struct {
		source  string
		msgTags []string
		want    int
	}{
		{"apache", nil, 2},
		{"nginx", nil, 1},
		{"NGINX", nil, 2},
		{"apache", []string{"stream:stdout"}, 2},
		{"apache", []string{"stream:stderr"}, 0},
		{"apache", []string{"Stream:STDERR"}, 2},
	} {
		assert.Same(t, rs.quotas[c.want], rs.match(msg(c.source, c.msgTags...), ""), "source %q tags %v", c.source, c.msgTags)
	}
}

func TestPlanServiceLeafFixedWhenSnapshotHoldsService(t *testing.T) {
	rs := ruleSetOf(t, []string{"service:web OR team:x"})
	for _, c := range []struct {
		configService, msgService string
		attr                      int
		match                     bool
	}{
		{"", "web", 1, true},
		{"", "api", 1, false},
		{"web", "", 0, true},
		// The shared view keeps service:web as an attribute, but the snapshot's service hides the message's.
		{"api", "web", 1, false},
	} {
		src := newServiceSource(nil, nil, "", c.configService)
		src.msgService = c.msgService
		o := src.msg(nil, nil).Origin
		snap, _, _, _ := o.TagSnapshot()
		assert.Len(t, shapeOf(rs, rs.planFor(snap, nil, false)).attr, c.attr, "%+v", c)
		assert.Equal(t, c.match, rs.match(o, "") != nil, "%+v", c)
	}
}

func TestEvalTableMatchesTree(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 8))
	scopes := []string{
		"k0:v OR k1:v OR k2:v OR k3:v OR k4:v OR k5:v OR k6:v OR k7:v OR k8:v OR k9:v",
		"(k0:v AND NOT k1:v) OR (k2:v AND (k3:v OR NOT k4:v)) OR (k5:v AND k6:v AND NOT (k7:v OR k8:v)) OR k9:v",
	}
	for range 500 {
		scopes = append(scopes, randomScope(rng, 3))
	}
	for _, s := range scopes {
		x, err := compileScope(s)
		if err != nil {
			continue
		}
		if len(x.leaves) > maxTableLeaves {
			require.Nil(t, x.table, s)
			continue
		}
		require.NotNil(t, x.table, s)
		for m := range leafMask(1) << len(x.leaves) {
			require.Equal(t, x.root.eval(m), x.eval(m), "%s, mask %b", s, m)
		}
	}
}
