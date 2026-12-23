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

var t0 = time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)

func newMsg(tags ...string) *message.Message {
	src := sources.NewLogSource("", &config.LogsConfig{Source: "nginx", Service: "web", Tags: tags})
	return message.NewMessageWithSource([]byte("hello"), "", src, 0)
}

// snap builds a config with one quota per list, its elements ANDed into the quota's tag_scope_query.
func snap(expiresAt time.Time, tagLists ...[]string) []byte {
	entries := make([]string, len(tagLists))
	for i, tags := range tagLists {
		entries[i] = fmt.Sprintf(`{"id":"q%d","tag_scope_query":%q,"expires_at":%d}`, i, andScope(tags...), expiresAt.Unix())
	}
	return []byte(`{"quotas":[` + strings.Join(entries, ",") + `]}`)
}

func andScope(elements ...string) string {
	return strings.Join(elements, " AND ")
}

// tailer is a source with static tags, sending logs through a tag snapshot or, as a source without one does,
// through the fallback path.
type tailer struct {
	source      *sources.LogSource
	static      []string
	snapshotter message.TagSnapshotter
	msgService  string
}

func newTailer(configTags, static []string, category string) *tailer {
	return newServiceTailer(configTags, static, category, "")
}

func newServiceTailer(configTags, static []string, category, service string) *tailer {
	return &tailer{
		source: sources.NewLogSource("", &config.LogsConfig{Tags: configTags, SourceCategory: category, Service: service}),
		static: static,
	}
}

func (s *tailer) msg(dynamic, msgTags []string) *message.Message {
	origin := message.NewOrigin(s.source)
	tags := slices.Concat(s.static, dynamic, msgTags)
	origin.SetTagsWithSnapshot(tags, s.snapshotter.Get(s.source, s.static, dynamic), msgTags)
	origin.SetService(s.msgService)
	return message.NewMessage([]byte("hello"), origin, "", 0)
}

func (s *tailer) fallbackMsg(dynamic, msgTags []string) *message.Message {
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

// referenceMatch is the matching rule written out directly: a filter is present if it is a host tag on a local log,
// one of the log's transport tags, or names the service, source or hostname (its own, else the agent's) it is sent
// with. It checks every filter of every quota, without the index.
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
	for _, q := range rs.quotas {
		if q.expr == nil || !slices.ContainsFunc(q.expr.leaves, func(t string) bool { return !present(t) }) {
			return q
		}
	}
	return nil
}

// podQuotas names pod_name:p0 to p<pods-1>, alone and with other filters, alongside quotas on tags every tailer
// shares.
func podQuotas(rng *rand.Rand, pods int) [][]string {
	var tagLists [][]string
	for range 4 + rng.IntN(20) {
		pod := "pod_name:p" + strconv.Itoa(rng.IntN(pods))
		switch rng.IntN(3) {
		case 0:
			tagLists = append(tagLists, []string{pod})
		case 1:
			tagLists = append(tagLists, []string{oneOf(rng, vocab...), pod})
		default:
			tagLists = append(tagLists, []string{oneOf(rng, vocab...), oneOf(rng, vocab...)})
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
					tagLists = append(tagLists, pick(4))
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
				srcs := make([]*tailer, max(c.pods, 1+rng.IntN(c.tailers)))
				for i := range srcs {
					static := pick(2)
					if c.pods > 0 {
						static = append(static, "pod_name:p"+strconv.Itoa(i))
					}
					srcs[i] = newServiceTailer(pick(2), static, oneOf(rng, "", "cat"), oneOf(rng, "", "web", "api", "API"))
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
					_, _, ok := msg.Origin.TagSnapshot()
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
		{"case sensitive", [][]string{{"Env:PROD"}, {"ENV:prod"}, {"Source:NGINX"}}, []string{"env:prod"}, nil, nil, "", "", -1},
		{"repeated filter", [][]string{{"env:prod", "env:prod"}}, []string{"env:prod"}, nil, nil, "", "", 0},
		{"filtered tag is absent", [][]string{{"env:prod", "team:a"}, {"env:prod"}}, []string{"env:prod", "team:a"}, []string{"team:*"}, nil, "", "", 1},
		{"filtered message tag is absent", [][]string{{"stream:stderr"}}, nil, []string{"stream:*"}, []string{"stream:stderr"}, "", "", -1},
		{"service survives its filter", [][]string{{"service:web"}}, nil, []string{"service:*"}, nil, "web", "", 0},
		{"filtered service tag isn't the service", [][]string{{"service:stale"}}, []string{"service:stale"}, []string{"service:*"}, nil, "web", "", -1},
		{"source", [][]string{{"source:apache"}, {"source:nginx"}}, nil, nil, nil, "", "", 1},
		{"host is the log's hostname", [][]string{{"host:web-2", "env:prod"}}, []string{"env:prod"}, nil, nil, "", "web-2", 0},
		{"host defaults to the agent's", [][]string{{"host:my-host"}}, nil, []string{"host:*"}, nil, "", "", 0},
		{"remote log isn't on the agent's host", [][]string{{"host:my-host"}}, nil, nil, nil, "", "other", -1},
		{"host tags apply to local logs", [][]string{{"region:us", "app:x"}}, []string{"app:x"}, nil, nil, "", "my-host", 0},
		{"host tags don't apply to remote logs", [][]string{{"region:us", "app:x"}}, []string{"app:x"}, nil, nil, "", "other", -1},
		{"host tags ignore the filter", [][]string{{"region:us"}}, nil, []string{"region:*"}, nil, "", "", 0},
		{"host-only quota after a partial match", [][]string{{"env:x", "app:y"}, {"region:us"}}, []string{"env:x"}, nil, nil, "", "", 1},
		{"empty scope matches everything", [][]string{{"team:z"}, {}}, nil, nil, nil, "", "other", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			quotas, rejected, err := parseSnapshot(snap(t0.Add(time.Hour), c.quotas...))
			require.NoError(t, err)
			require.Empty(t, rejected)
			rs := newRuleSet(quotas, t0, "my-host", []string{"region:us"})
			src := newTailer(nil, c.static, "")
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

// TestScopeUsesAllTwentyFilters checks every filter of a 20-filter scope is required.
func TestScopeUsesAllTwentyFilters(t *testing.T) {
	filters := make([]string, maxTerms)
	for i := range filters {
		filters[i] = fmt.Sprintf("k%d:v", i)
	}
	rs := ruleSetOf(t, filters)
	assert.NotNil(t, rs.match(newMsg(filters...).Origin, ""))
	for i := range filters {
		missing := slices.Delete(slices.Clone(filters), i, i+1)
		assert.Nil(t, rs.match(newMsg(missing...).Origin, ""), "without %s", filters[i])
	}
}

// TestIndexAnchors checks a quota is filed under its least-shared filter, under a host tag only when it has no other,
// and checked for every log only when its scope is empty.
func TestIndexAnchors(t *testing.T) {
	quotas, rejected, err := parseSnapshot(snap(t0.Add(time.Hour),
		[]string{"region:us", "env:prod", "team:a"},
		[]string{"env:prod", "team:b"},
		[]string{"region:us"},
		[]string{},
	))
	require.NoError(t, err)
	require.Empty(t, rejected)
	ix := newRuleSet(quotas, t0, "my-host", []string{"region:us"}).index
	anchored := func(tag string) []int { return ix.anchors[ix.ids[tag]] }
	assert.Equal(t, []int{0}, anchored("team:a"))
	assert.Equal(t, []int{1}, anchored("team:b"))
	assert.Empty(t, anchored("env:prod"))
	assert.Equal(t, []int{2}, anchored("region:us"))
	assert.Equal(t, []int{3}, ix.always)
}

func TestSnapshotCacheFollowsFilter(t *testing.T) {
	rs := ruleSetOf(t, []string{"team:a"})
	src := newTailer(nil, []string{"team:a"}, "")
	msg := src.msg(nil, nil)
	require.Same(t, rs.quotas[0], rs.match(msg.Origin, ""))

	setFilter(t, src.source, nil, []string{"team:*"})
	assert.Nil(t, rs.match(msg.Origin, ""), "a filter resolved after the first log must not reuse the unfiltered tags")
}

func TestSnapshotCacheReusedUntilSnapshotOrRuleSetChanges(t *testing.T) {
	rs := ruleSetOf(t, []string{"team:a"})
	src := newTailer(nil, nil, "")
	m1 := src.msg([]string{"team:a"}, nil)
	m2 := src.msg([]string{"team:a"}, nil)
	s1, _, _ := m1.Origin.TagSnapshot()
	s2, _, _ := m2.Origin.TagSnapshot()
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
	src := newTailer([]string{"env:prod"}, nil, "")
	msg := src.msg(nil, nil)
	require.Same(t, rs.quotas[0], rs.match(msg.Origin, ""))

	src.source.Config.Tags = []string{"env:dev"}
	_, _, ok := msg.Origin.TagSnapshot()
	assert.False(t, ok)
	assert.Nil(t, rs.match(msg.Origin, ""))
}
