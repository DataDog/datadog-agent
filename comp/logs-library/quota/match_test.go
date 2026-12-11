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

	"github.com/DataDog/datadog-agent/comp/logs-library/tagfilter"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

// snapshotSource is a tailer: a source with static tags, sending logs through a tag snapshot or, as a source
// without one does, through the fallback path.
type snapshotSource struct {
	source      *sources.LogSource
	static      []string
	snapshotter message.TagSnapshotter
	msgService  string
}

func newSnapshotSource(configTags, static []string, category string) *snapshotSource {
	return newServiceSource(configTags, static, category, "")
}

func newServiceSource(configTags, static []string, category, service string) *snapshotSource {
	return &snapshotSource{
		source: sources.NewLogSource("", &config.LogsConfig{Tags: configTags, SourceCategory: category, Service: service}),
		static: static,
	}
}

func (s *snapshotSource) msg(dynamic, msgTags []string) *message.Message {
	origin := message.NewOrigin(s.source)
	tags := slices.Concat(s.static, dynamic, msgTags)
	origin.SetTagsWithSnapshot(tags, s.snapshotter.Get(s.source, s.static, dynamic), msgTags)
	origin.SetService(s.msgService)
	return message.NewMessage([]byte("hello"), origin, "", 0)
}

func (s *snapshotSource) fallbackMsg(dynamic, msgTags []string) *message.Message {
	origin := message.NewOrigin(s.source)
	origin.SetTags(slices.Concat(s.static, dynamic, msgTags))
	origin.SetService(s.msgService)
	return message.NewMessage([]byte("hello"), origin, "", 0)
}

func compileFilter(t testing.TB, include, exclude []string) sources.TagFilter {
	f, report := tagfilter.Compile(include, exclude)
	require.Empty(t, report.Rejected)
	if scoped := tagfilter.NewScoped(f, nil); scoped != nil {
		return scoped
	}
	return nil
}

func setFilter(t testing.TB, src *sources.LogSource, include, exclude []string) {
	if f := compileFilter(t, include, exclude); f != nil {
		require.True(t, src.SetTagFilterIfUnset(f))
	}
}

func ruleSetOf(t *testing.T, tagLists ...[]string) *ruleSet {
	quotas, _, err := parseSnapshot(snap(t0.Add(time.Hour), tagLists...))
	require.NoError(t, err)
	return newRuleSet(quotas, t0, "", nil)
}

// vocab has filters on every kind of tag a quota can name, in mixed case, which must match exactly.
var vocab = []string{
	"env:prod", "env:dev", "ENV:prod", "team:a", "team:b", "Team:A", "app:x", "region:us", "stream:stderr", "stream:stdout",
	"service:web", "service:api", "Service:WEB", "source:nginx", "source:apache", "Source:NGINX",
	"sourcecategory:cat", "sourcecategory:other", "host:my-host", "host:other", "Host:MY-HOST",
}

func oneOf[T any](rng *rand.Rand, xs ...T) T { return xs[rng.IntN(len(xs))] }

func randomScope(rng *rand.Rand, depth int) string {
	if depth == 0 || rng.IntN(3) == 0 {
		t := oneOf(rng, vocab...)
		if rng.IntN(4) == 0 {
			return "NOT " + t
		}
		return t
	}
	op := oneOf(rng, " AND ", " OR ")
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

// referenceMatch is the matching rule written out directly: a filter is present if it is a host tag on a local log,
// one of the log's transport tags, or names the service, source or hostname (its own, else the agent's) it is sent
// with. It evaluates scopes on the tree, without the index or truth tables.
func referenceMatch(rs *ruleSet, o *message.Origin, logHostname, agentHostname string, hostTags []string) *quota {
	local := logHostname == "" || logHostname == agentHostname
	have := o.TransportTags()
	if service := o.Service(); service != "" {
		have = append(have, "service:"+service)
	}
	if source := o.Source(); source != "" {
		have = append(have, "source:"+source)
	}
	if hostname := cmp.Or(logHostname, agentHostname); hostname != "" {
		have = append(have, "host:"+hostname)
	}
	present := func(t string) bool {
		return local && slices.Contains(hostTags, t) || slices.Contains(have, t)
	}
	var holds func(n *scopeNode) bool
	holds = func(n *scopeNode) bool {
		switch n.op {
		case opLeaf:
			return present(n.tag)
		case opNot:
			return !holds(n.kids[0])
		case opAnd:
			return !slices.ContainsFunc(n.kids, func(k *scopeNode) bool { return !holds(k) })
		}
		return slices.ContainsFunc(n.kids, holds)
	}
	for _, q := range rs.quotas {
		if q.expr == nil && !slices.ContainsFunc(q.tags, func(t string) bool { return !present(t) }) ||
			q.expr != nil && holds(q.expr.root) {
			return q
		}
	}
	return nil
}

// podQuotas names pod_name:p0 to p<pods-1>, plainly and in expressions, alongside quotas on tags every tailer shares.
func podQuotas(rng *rand.Rand, pods int) [][]string {
	var tagLists [][]string
	for range 4 + rng.IntN(20) {
		pod := "pod_name:p" + strconv.Itoa(rng.IntN(pods))
		switch rng.IntN(5) {
		case 0:
			tagLists = append(tagLists, []string{pod})
		case 1:
			tagLists = append(tagLists, []string{pod, oneOf(rng, vocab...)})
		case 2:
			tagLists = append(tagLists, []string{"(" + pod + " OR " + randomScope(rng, 1) + ") AND NOT " + oneOf(rng, vocab...)})
		case 3:
			// Holds when the pod is absent, so the less specific indexes must skip it.
			tagLists = append(tagLists, []string{"NOT " + pod + " AND " + oneOf(rng, vocab...)})
		default:
			tagLists = append(tagLists, []string{randomScope(rng, 2)})
		}
	}
	for i := range pods {
		tagLists = append(tagLists, []string{"pod_name:p" + strconv.Itoa(i), "team:none"})
	}
	return tagLists
}

// TestMatchesReference checks match against referenceMatch on random quotas, tailers, tag filters, host tags and
// hostnames: through the tag snapshot, again from its cache, and through the fallback path.
func TestMatchesReference(t *testing.T) {
	for i, c := range []struct {
		name          string
		rounds, steps int
		tailers       int // at most
		expiry        bool
		pods          int // tailers told apart by a pod_name that quotas name
	}{
		{"one tailer", 500, 20, 1, false, 0},
		{"tailers and expiry", 300, 60, 10, true, 0},
		{"per-pod quotas", 20, 600, 1, false, 300},
	} {
		t.Run(c.name, func(t *testing.T) {
			rng := rand.New(rand.NewPCG(uint64(i), 1))
			pick := func(max int) []string {
				var out []string
				for range rng.IntN(max + 1) {
					out = append(out, oneOf(rng, vocab...))
				}
				return out
			}
			filters := []sources.TagFilter{nil}
			for _, f := range []struct{ include, exclude []string }{
				{exclude: []string{"env:*"}},
				{exclude: []string{"team:*", "stream:std*"}},
				{include: []string{"team:a"}, exclude: []string{"team:*"}},
				{exclude: []string{"sourcecategory:cat", "region:*"}},
				{exclude: []string{"service:*", "host:*", "team:a"}},
				{exclude: []string{"host:*", "source:*"}},
			} {
				filters = append(filters, compileFilter(t, f.include, f.exclude))
			}
			for round := range c.rounds {
				var tagLists [][]string
				if c.pods > 0 {
					tagLists = podQuotas(rng, c.pods)
				}
				for range 1 + rng.IntN(8) {
					switch rng.IntN(3) {
					case 0:
						tagLists = append(tagLists, pick(3))
					case 1:
						tagLists = append(tagLists, append([]string{randomScope(rng, 2)}, pick(2)...))
					default:
						tagLists = append(tagLists, []string{randomScope(rng, 2)})
					}
				}
				var quotas []*quota
				for _, tags := range tagLists {
					expiresAt := t0.Add(time.Hour)
					if c.expiry {
						expiresAt = t0.Add(time.Duration(1+rng.IntN(len(tagLists))) * time.Minute)
					}
					qs, rejected, err := parseSnapshot(snap(expiresAt, tags))
					require.NoError(t, err)
					if len(rejected) == 0 {
						quotas = append(quotas, qs...)
					}
				}
				hostTags := normalizeHostTags(pick(3))
				rs := newRuleSet(quotas, t0, "my-host", hostTags)
				srcs := make([]*snapshotSource, max(c.pods, 1+rng.IntN(c.tailers)))
				for i := range srcs {
					static := pick(2)
					if c.pods > 0 {
						static = append(static, "pod_name:p"+strconv.Itoa(i))
					}
					srcs[i] = newServiceSource(pick(2), static, oneOf(rng, "", "cat"), oneOf(rng, "", "web", "api", "API"))
					srcs[i].source.Config.Source = oneOf(rng, "", "nginx", "Apache")
					if f := oneOf(rng, filters...); f != nil {
						require.True(t, srcs[i].source.SetTagFilterIfUnset(f))
					}
				}
				now := t0
				for step := range c.steps {
					if c.expiry && step%10 == 9 {
						now = now.Add(time.Minute)
						rs = rs.expire(now)
					}
					src := oneOf(rng, srcs...)
					src.msgService = oneOf(rng, "", "web", "api", "db", "Web")
					dynamic, msgTags := pick(3), pick(2)
					hostname := oneOf(rng, "", "my-host", "MY-HOST", "other")
					msg := src.msg(dynamic, msgTags)
					_, _, _, ok := msg.Origin.TagSnapshot()
					require.True(t, ok)
					want := referenceMatch(rs, msg.Origin, hostname, "my-host", hostTags)
					ctx := fmt.Sprintf("round %d step %d quotas %v host tags %v hostname %q tags %v",
						round, step, tagLists, hostTags, hostname, msg.Origin.Tags())
					require.Same(t, want, rs.match(msg.Origin, hostname), "snapshot "+ctx)
					require.Same(t, want, rs.match(msg.Origin, hostname), "cached "+ctx)
					require.Same(t, want, rs.match(src.fallbackMsg(dynamic, msgTags).Origin, hostname), "fallback "+ctx)
				}
			}
		})
	}
}

// TestMatchExamples spells out the matching rules TestMatchesReference checks at random. The tailer's source is
// nginx, the agent's host my-host with host tag region:us.
func TestMatchExamples(t *testing.T) {
	for _, c := range []struct {
		name     string
		quotas   [][]string
		static   []string // the tailer's tags
		exclude  []string // its tag filter
		msgTags  []string
		service  string
		hostname string
		want     int // the matching quota, or -1
	}{
		{"all tags required", [][]string{{"env:prod", "team:a"}}, []string{"env:prod"}, nil, []string{"team:b"}, "", "", -1},
		{"earlier partial match beats later full", [][]string{{"env:prod", "stream:stderr"}, {"env:prod"}}, []string{"env:prod"}, nil, []string{"stream:stderr"}, "", "", 0},
		{"case sensitive", [][]string{{"Env:PROD"}, {"ENV:prod OR source:NGINX"}}, []string{"env:prod"}, nil, nil, "", "", -1},
		{"filtered tag is absent", [][]string{{"env:prod", "team:a"}, {"env:prod"}}, []string{"env:prod", "team:a"}, []string{"team:*"}, nil, "", "", 1},
		{"filtered message tag is absent", [][]string{{"stream:stderr"}}, nil, []string{"stream:*"}, []string{"stream:stderr"}, "", "", -1},
		{"service survives its filter", [][]string{{"service:web"}}, nil, []string{"service:*"}, nil, "web", "", 0},
		{"filtered service tag isn't the service", [][]string{{"service:stale"}}, []string{"service:stale"}, []string{"service:*"}, nil, "web", "", -1},
		{"source", [][]string{{"source:apache OR source:nginx"}}, nil, nil, nil, "", "", 0},
		{"host is the log's hostname", [][]string{{"host:web-2", "env:prod"}}, []string{"env:prod"}, nil, nil, "", "web-2", 0},
		{"host defaults to the agent's", [][]string{{"host:my-host"}}, nil, []string{"host:*"}, nil, "", "", 0},
		{"remote log isn't on the agent's host", [][]string{{"NOT host:my-host"}}, nil, nil, nil, "", "other", 0},
		{"host tags apply to local logs", [][]string{{"region:us", "app:x"}}, []string{"app:x"}, nil, nil, "", "my-host", 0},
		{"host tags don't apply to remote logs", [][]string{{"region:us", "app:x"}}, []string{"app:x"}, nil, nil, "", "other", -1},
		{"host tags ignore the filter", [][]string{{"region:us"}}, nil, []string{"region:*"}, nil, "", "", 0},
		{"OR", [][]string{{"team:a OR team:b"}}, []string{"team:b"}, nil, nil, "", "", 0},
		{"NOT a missing tag", [][]string{{"NOT env:dev"}}, nil, nil, nil, "", "", 0},
		{"NOT a present tag", [][]string{{"NOT env:dev"}}, []string{"env:dev"}, nil, nil, "", "", -1},
		{"NOT a filtered tag", [][]string{{"NOT team:a"}, {"team:a OR env:x"}}, []string{"team:a"}, []string{"team:*"}, nil, "", "", 0},
		{"filtered required leaf", [][]string{{"team:a AND (env:x OR app:y)"}}, []string{"team:a", "env:x"}, []string{"team:*"}, nil, "", "", -1},
		{"expression before a host-only quota", [][]string{{"NOT env:x"}, {"region:us"}}, []string{"env:x"}, nil, nil, "", "", 1},
		{"empty scope matches everything", [][]string{{"team:z"}, {}}, nil, nil, nil, "", "other", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			quotas, rejected, err := parseSnapshot(snap(t0.Add(time.Hour), c.quotas...))
			require.NoError(t, err)
			require.Empty(t, rejected)
			rs := newRuleSet(quotas, t0, "my-host", []string{"region:us"})
			src := newSnapshotSource(nil, c.static, "")
			src.source.Config.Source = "nginx"
			src.msgService = c.service
			setFilter(t, src.source, nil, c.exclude)
			var want *quota
			if c.want >= 0 {
				want = rs.quotas[c.want]
			}
			assert.Same(t, want, rs.match(src.msg(nil, c.msgTags).Origin, c.hostname), "snapshot")
			assert.Same(t, want, rs.match(src.fallbackMsg(nil, c.msgTags).Origin, c.hostname), "fallback")
		})
	}
}

func TestHostTagsDocExample(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	e.SetHostTags([]string{"env:prod", "team:payments"}, "web-1")
	e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{"env:prod", "service:checkout"})})

	checkout := func(hostname string) *message.Message {
		src := sources.NewLogSource("", &config.LogsConfig{Service: "checkout"})
		return withHostname(message.NewMessageWithSource([]byte("x"), "", src, 0), hostname)
	}
	cart := sources.NewLogSource("", &config.LogsConfig{Service: "cart"})

	assert.True(t, e.Check(checkout("")))
	assert.True(t, e.Check(checkout("web-1")))
	assert.False(t, e.Check(checkout("WEB-1")))
	assert.False(t, e.Check(checkout("router-7")))
	assert.False(t, e.Check(message.NewMessageWithSource([]byte("x"), "", cart, 0)))
}

// TestExpressionUsesAllTwentyTerms checks the 17th to 20th leaves of a scope count, with no truth table past
// maxTableLeaves.
func TestExpressionUsesAllTwentyTerms(t *testing.T) {
	leaves := make([]string, maxTerms)
	for i := range leaves {
		leaves[i] = fmt.Sprintf("k%d:v", i)
	}
	anyOf := strings.Join(leaves, " OR ")
	allButLast := strings.Join(leaves[:maxTerms-1], " AND ") + " AND NOT " + leaves[maxTerms-1]
	rs := ruleSetOf(t, []string{anyOf})
	for i := range leaves {
		assert.NotNil(t, rs.match(newMsg(leaves[i]).Origin, ""), "only %s", leaves[i])
	}
	assert.Nil(t, rs.match(newMsg("k20:v").Origin, ""))

	rs = ruleSetOf(t, []string{allButLast})
	assert.NotNil(t, rs.match(newMsg(leaves[:maxTerms-1]...).Origin, ""))
	assert.Nil(t, rs.match(newMsg(leaves...).Origin, ""), "the NOT on the 20th leaf must count")
	assert.Nil(t, rs.match(newMsg(leaves[1:maxTerms-1]...).Origin, ""), "the 1st leaf is required")
	assert.Nil(t, rs.match(newMsg(append(slices.Clone(leaves[:16]), leaves[17:maxTerms-1]...)...).Origin, ""), "the 17th leaf is required")

	for _, s := range []string{anyOf, allButLast} {
		x, err := compileScope(s)
		require.NoError(t, err)
		require.Len(t, x.leaves, maxTerms)
		assert.Nil(t, x.table, "no 128 KiB table for %d leaves", maxTerms)
		assert.Equal(t, s == anyOf, x.eval(1<<(maxTerms-1)))
	}
}

func TestCoverLeaves(t *testing.T) {
	for _, c := range []struct {
		elements []string
		want     []string
	}{
		{[]string{"scase:s07 AND (env:prod OR team:web)"}, []string{"scase:s07"}},
		{[]string{"scase:s07 AND NOT env:dev"}, []string{"scase:s07"}},
		{[]string{"(a:1 OR b:2) AND (c:3 OR d:4 OR e:5)"}, []string{"a:1", "b:2"}},
		{[]string{"(a:1 OR NOT b:2) AND c:3"}, []string{"c:3"}},
		{[]string{"env:prod OR team:web"}, []string{"env:prod", "team:web"}},
		{[]string{"NOT env:dev"}, nil},
		{[]string{"NOT (env:dev AND team:a)"}, nil},
	} {
		x, err := compileScope(andScope(c.elements...))
		require.NoError(t, err, c.elements)
		ids := make([]tagID, len(x.leaves))
		for i := range ids {
			ids[i] = tagID(i)
		}
		under, _, _ := cover(x.root, ids, func(tagID) int { return 1 })
		var got []string
		for _, id := range under {
			got = append(got, x.leaves[id])
		}
		assert.ElementsMatch(t, c.want, got, c.elements)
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

func TestSnapshotCacheFollowsFilter(t *testing.T) {
	rs := ruleSetOf(t, []string{"team:a"})
	src := newSnapshotSource(nil, []string{"team:a"}, "")
	msg := src.msg(nil, nil)
	require.Same(t, rs.quotas[0], rs.match(msg.Origin, ""))

	setFilter(t, src.source, nil, []string{"team:*"})
	assert.Nil(t, rs.match(msg.Origin, ""), "a filter resolved after the first log must not reuse the unfiltered tags")
}

func TestSnapshotCacheReusedUntilSnapshotOrRuleSetChanges(t *testing.T) {
	rs := ruleSetOf(t, []string{"team:a"})
	src := newSnapshotSource(nil, nil, "")
	m1 := src.msg([]string{"team:a"}, nil)
	m2 := src.msg([]string{"team:a"}, nil)
	s1, _, _, _ := m1.Origin.TagSnapshot()
	s2, _, _, _ := m2.Origin.TagSnapshot()
	require.Same(t, s1, s2)
	rs.match(m1.Origin, "")
	cached := s1.Cached()
	rs.match(m2.Origin, "")
	assert.Same(t, cached, s1.Cached())

	m3 := src.msg([]string{"team:b"}, nil)
	assert.Nil(t, rs.match(m3.Origin, ""))
	assert.Same(t, rs.quotas[0], rs.match(m1.Origin, ""), "queued message keeps its own snapshot")

	rs2 := ruleSetOf(t, []string{"team:b"})
	assert.Same(t, rs2.quotas[0], rs2.match(m3.Origin, ""))
	assert.Nil(t, rs2.match(m1.Origin, ""))
}

func TestSnapshotIgnoredAfterConfigTagsChange(t *testing.T) {
	rs := ruleSetOf(t, []string{"env:prod"})
	src := newSnapshotSource([]string{"env:prod"}, nil, "")
	msg := src.msg(nil, nil)
	require.Same(t, rs.quotas[0], rs.match(msg.Origin, ""))

	src.source.Config.Tags = []string{"env:dev"}
	_, _, _, ok := msg.Origin.TagSnapshot()
	assert.False(t, ok)
	assert.Nil(t, rs.match(msg.Origin, ""))
}
