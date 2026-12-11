// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package quota

import (
	"fmt"
	"math/rand/v2"
	"runtime"
	"strconv"
	"testing"
	"time"
	"weak"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs-library/tagfilter"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

// scopedFilter compiles exclude into a filter that every source given it shares, as sources with only global
// filters do.
func scopedFilter(t testing.TB, exclude []string) sources.TagFilter {
	if exclude == nil {
		return nil
	}
	f, report := tagfilter.Compile(nil, exclude)
	require.Empty(t, report.Rejected)
	return tagfilter.NewScoped(f, nil)
}

// TestSharedPlansMatchReference runs many tailers against one rule set, so they share views and deltas, while its
// quotas expire one by one, and checks every log against the matching rule written out directly.
func TestSharedPlansMatchReference(t *testing.T) {
	rng := rand.New(rand.NewPCG(11, 12))
	excludes := [][]string{nil, {"env:*"}, {"team:*", "app:*"}, {"region:*", "service:*"}, {"host:*", "source:*"}}
	hostnames := []string{"", "my-host", "other"}
	pick := func(max int) []string {
		var out []string
		for range rng.IntN(max + 1) {
			out = append(out, exprVocab[rng.IntN(len(exprVocab))])
		}
		return out
	}
	for round := range 300 {
		filters := make([]sources.TagFilter, len(excludes))
		for i, ex := range excludes {
			filters[i] = scopedFilter(t, ex)
		}
		var tagLists [][]string
		for range 2 + rng.IntN(8) {
			if rng.IntN(2) == 0 {
				tagLists = append(tagLists, pick(3))
				continue
			}
			tagLists = append(tagLists, []string{randomScope(rng, 2)})
		}
		var quotas []*quota
		for k, tags := range tagLists {
			qs, rejected, err := parseSnapshot(snap(t0.Add(time.Duration(k+1)*time.Minute), tags))
			require.NoError(t, err)
			if len(rejected) == 0 {
				quotas = append(quotas, qs...)
			}
		}
		hostTags := normalizeHostTags(pick(2))
		rs := newRuleSet(quotas, t0, "my-host", hostTags)
		compiledAtStart := rs.compiled
		srcs := make([]*snapshotSource, 2+rng.IntN(10))
		for i := range srcs {
			srcs[i] = newServiceSource(pick(2), pick(2), []string{"", "cat"}[rng.IntN(2)], []string{"", "web", "api"}[rng.IntN(3)])
			srcs[i].source.Config.Source = []string{"", "nginx", "apache"}[rng.IntN(3)]
			if f := filters[rng.IntN(len(filters))]; f != nil {
				require.True(t, srcs[i].source.SetTagFilterIfUnset(f))
			}
		}
		now := t0
		for step := range 60 {
			if step%10 == 9 {
				now = now.Add(time.Minute)
				rs = rs.expire(now)
				require.Same(t, compiledAtStart, rs.compiled, "expiry must not rebuild the compiled quotas")
			}
			ref := newRuleSet(rs.liveQuotas(), now, "my-host", hostTags)
			src := srcs[rng.IntN(len(srcs))]
			src.msgService = []string{"", "web", "api"}[rng.IntN(3)]
			dynamic, msgTags := pick(2), pick(2)
			hostname := hostnames[rng.IntN(len(hostnames))]
			msg := src.msg(dynamic, msgTags)
			want := referenceMatch(ref, msg.Origin, hostname, "my-host", hostTags)
			ctx := fmt.Sprintf("round %d step %d quotas %v dead %v host %v hostname %q tags %v", round, step, tagLists, rs.dead, hostTags, hostname, msg.Origin.Tags())
			require.Same(t, want, rs.match(msg.Origin, hostname), ctx)
			require.Same(t, want, rs.match(src.fallbackMsg(dynamic, msgTags).Origin, hostname), "fallback "+ctx)
		}
		assert.LessOrEqual(t, len(rs.viewSlots), 2*len(excludes))
	}
}

// TestTailerChurnKeepsSlotsBounded starts and stops more tailers than there are slots, each with its own filter
// and tags, and checks that matching stays right once plans hold their own indexes and that slots stay bounded.
func TestTailerChurnKeepsSlotsBounded(t *testing.T) {
	var tagLists [][]string
	for i := range 50 {
		n := strconv.Itoa(i)
		tagLists = append(tagLists, []string{"pod:p" + n, "team:t" + n}, []string{"pod:p" + n + " AND NOT env:dev"})
	}
	tagLists = append(tagLists, []string{"env:prod"})
	rs := ruleSetOf(t, tagLists...)
	for gen := range 3 * maxDeltas {
		n := strconv.Itoa(gen % 50)
		src := newSnapshotSource([]string{"env:prod"}, []string{"pod:p" + n, "container_id:" + strconv.Itoa(gen)}, "")
		// A filter per tailer, as sources with their own tag_filters have.
		f, _ := tagfilter.Compile(nil, []string{"region:" + strconv.Itoa(gen)})
		src2, _ := tagfilter.Compile(nil, []string{"zone:" + strconv.Itoa(gen)})
		require.True(t, src.source.SetTagFilterIfUnset(tagfilter.NewScoped(f, src2)))
		for _, msgTags := range [][]string{nil, {"team:t" + n}} {
			msg := src.msg(nil, msgTags)
			want := rs.match(src.fallbackMsg(nil, msgTags).Origin, "")
			require.Same(t, want, rs.match(msg.Origin, ""), "gen %d tags %v", gen, msgTags)
		}
	}
	assert.Len(t, rs.viewSlots, maxViews)
	assert.LessOrEqual(t, len(rs.common.keys), maxDeltas)
	assert.LessOrEqual(t, len(rs.wide.keys), maxDeltas)
}

func TestSnapshotsShareViewsAndDeltas(t *testing.T) {
	rs := ruleSetOf(t, []string{"env:prod", "team:a"}, []string{"team:b AND NOT env:dev"}, []string{"app:x"})
	global, report := tagfilter.Compile(nil, []string{"region:*"})
	require.Empty(t, report.Rejected)
	var plans []*plan
	for i := range 10 {
		src := newSnapshotSource([]string{"env:prod"}, []string{"container_id:" + strconv.Itoa(i)}, "")
		// Each source resolves its own Scoped, as ResolveSourceTagFilter does, around the same global filter.
		require.True(t, src.source.SetTagFilterIfUnset(tagfilter.NewScoped(global, nil)))
		msg := src.msg(nil, []string{"team:a"})
		require.Same(t, rs.quotas[0], rs.match(msg.Origin, ""))
		snap, _, _, _ := msg.Origin.TagSnapshot()
		plans = append(plans, snap.Cached().(*plan))
	}
	for _, p := range plans {
		assert.Equal(t, plans[0].view, p.view)
		assert.Equal(t, plans[0].delta, p.delta)
		assert.Nil(t, p.ownView)
		assert.Nil(t, p.delta.own)
		assert.Equal(t, noDelta, p.wide)
	}
	assert.Len(t, rs.viewSlots, 1)
	assert.Len(t, rs.common.keys, 1, "container_id names no quota, so it must not split the delta")
}

func TestExpiryKeepsPlansUntilHalfExpire(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	var tagLists []string
	for i := range 4 {
		tagLists = append(tagLists, fmt.Sprintf(`{"id":"q%d","tag_scope_query":"team:t%d","expires_at":%d}`, i, i, t0.Add(time.Duration(i+1)*time.Minute).Unix()))
	}
	e.Update(map[string][]byte{"c": []byte(`{"quotas":[` + tagLists[0] + "," + tagLists[1] + "," + tagLists[2] + "," + tagLists[3] + `]}`)})
	src := newSnapshotSource(nil, []string{"team:t1"}, "")
	msg := src.msg(nil, nil)
	require.True(t, e.Check(msg))
	snap, _, _, _ := msg.Origin.TagSnapshot()
	p := snap.Cached()
	c := e.active.Load().compiled

	now = t0.Add(time.Minute)
	e.tick()
	assert.Same(t, c, e.active.Load().compiled, "one of four expired: keep the compiled quotas")
	assert.True(t, e.Check(src.msg(nil, nil)))
	assert.Same(t, p, snap.Cached(), "expiry must not rebuild the plan")

	now = t0.Add(2 * time.Minute)
	e.tick()
	assert.NotSame(t, c, e.active.Load().compiled, "half expired: compact")
	assert.False(t, e.Check(src.msg(nil, nil)))
	assert.Equal(t, 2, e.active.Load().live)
	assert.True(t, e.Active())

	now = t0.Add(4 * time.Minute)
	e.tick()
	assert.False(t, e.Active())
}

func TestUnchangedUpdateKeepsRuleSet(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	cfg := snap(t0.Add(time.Hour), []string{"team:a"}, []string{"env:prod OR app:x"})
	e.Update(map[string][]byte{"c": cfg, "d": []byte(`{"quotas":[]}`)})
	rs := e.active.Load()
	require.True(t, e.Check(newMsg("team:a")))

	now = t0.Add(time.Second)
	e.Update(map[string][]byte{"c": slicesClone(cfg), "d": []byte(`{"quotas":[]}`)})
	assert.Same(t, rs, e.active.Load(), "an identical config must not rebuild the rule set")
	_, configs := e.Status()
	assert.EqualValues(t, 1, configs[0].Quotas[0].DroppedEvents)
	assert.Same(t, rs.quotas[0], e.configs["c"].quotas[0], "configs hold the active quotas")

	e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{"team:a"}, []string{"env:prod OR app:y"})})
	rs2 := e.active.Load()
	assert.NotSame(t, rs, rs2)
	assert.Same(t, rs.quotas[0], rs2.quotas[0], "the unchanged quota is reused")

	e.UpdateWithHostTags(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{"team:a"}, []string{"env:prod OR app:y"})}, []string{"env:prod"}, "h")
	assert.NotSame(t, rs2, e.active.Load(), "new host tags rebuild")
	assert.True(t, e.Check(newMsg()))
}

func slicesClone(b []byte) []byte {
	return append([]byte(nil), b...)
}

// TestPlansDontPinRuleSet checks that a snapshot whose tailer went idle doesn't keep a superseded rule set's
// compiled quotas, views or deltas alive.
func TestPlansDontPinRuleSet(t *testing.T) {
	tagLists := make([][]string, 200)
	for i := range tagLists {
		tagLists[i] = []string{"team:t" + strconv.Itoa(i), "env:prod"}
	}
	rs := ruleSetOf(t, tagLists...)
	src := newSnapshotSource([]string{"env:prod"}, nil, "")
	msg := src.msg(nil, []string{"team:t3"})
	require.Same(t, rs.quotas[3], rs.match(msg.Origin, ""))
	snap, _, _, _ := msg.Origin.TagSnapshot()
	require.NotNil(t, snap.Cached())
	gone := weak.Make(rs.compiled)
	rs = nil
	for range 3 {
		runtime.GC()
	}
	assert.Nil(t, gone.Value(), "the snapshot's plan must not keep the compiled quotas alive")
	runtime.KeepAlive(snap)
}

// podQuotas names pod_name:p0 to p<pods-1>, more values than wideKeyValues, plainly and in expressions, alongside quotas
// on tags every tailer shares.
func podQuotas(rng *rand.Rand, pods int) [][]string {
	var tagLists [][]string
	for range 4 + rng.IntN(20) {
		pod := "pod_name:p" + strconv.Itoa(rng.IntN(pods))
		switch rng.IntN(5) {
		case 0:
			tagLists = append(tagLists, []string{pod})
		case 4:
			// Holds when the pod is absent, so the less specific indexes must skip it.
			tagLists = append(tagLists, []string{"NOT " + pod + " AND " + exprVocab[rng.IntN(len(exprVocab))]})
		case 1:
			tagLists = append(tagLists, []string{pod, exprVocab[rng.IntN(len(exprVocab))]})
		case 2:
			tagLists = append(tagLists, []string{"(" + pod + " OR " + randomScope(rng, 1) + ") AND NOT " + exprVocab[rng.IntN(len(exprVocab))]})
		default:
			tagLists = append(tagLists, []string{randomScope(rng, 2)})
		}
	}
	// Every pod is named, so pod_name is wide and the pods outnumber the wide delta slots.
	for i := range pods {
		tagLists = append(tagLists, []string{"pod_name:p" + strconv.Itoa(i), "team:none"})
	}
	return tagLists
}

// TestWideTagsMatchReference checks plans whose snapshots hold a wide tag (pod_name) against the matching rule
// written out directly, with more pods than delta slots so some plans hold their own wide deltas.
func TestWideTagsMatchReference(t *testing.T) {
	rng := rand.New(rand.NewPCG(21, 22))
	const pods = maxDeltas + 40
	for round := range 40 {
		tagLists := podQuotas(rng, pods)
		var quotas []*quota
		for _, tags := range tagLists {
			qs, rejected, err := parseSnapshot(snap(t0.Add(time.Hour), tags))
			require.NoError(t, err)
			if len(rejected) == 0 {
				quotas = append(quotas, qs...)
			}
		}
		rs := newRuleSet(quotas, t0, "my-host", nil)
		require.True(t, rs.wideKeys["pod_name"])
		for pod := range pods {
			var tags []string
			for _, i := range rng.Perm(len(exprVocab))[:rng.IntN(3)] {
				tags = append(tags, exprVocab[i])
			}
			src := newServiceSource(tags, []string{"pod_name:p" + strconv.Itoa(pod)}, "", []string{"", "web"}[rng.IntN(2)])
			for range 2 {
				var msgTags []string
				if rng.IntN(2) == 0 {
					msgTags = []string{exprVocab[rng.IntN(len(exprVocab))]}
				}
				msg := src.msg(nil, msgTags)
				want := referenceMatch(rs, msg.Origin, "", "my-host", nil)
				require.Same(t, want, rs.match(msg.Origin, ""), "round %d pod %d quotas %v tags %v", round, pod, tagLists, msg.Origin.Tags())
			}
		}
		assert.Len(t, rs.wide.keys, maxDeltas, "some plans must hold their own wide delta")
	}
}

// TestWideTagsShareTheCommonDelta checks that tailers told apart only by a wide tag share one common delta, and that
// a tailer past the wide slots holds a delta of only the quotas naming its own pod.
func TestWideTagsShareTheCommonDelta(t *testing.T) {
	const pods = maxDeltas + 50
	var tagLists [][]string
	for i := range pods {
		tagLists = append(tagLists, []string{"pod_name:p" + strconv.Itoa(i), "team:none"})
	}
	for i := range 100 {
		tagLists = append(tagLists, []string{"env:prod", "team:t" + strconv.Itoa(i)})
	}
	rs := ruleSetOf(t, tagLists...)
	var plans []*plan
	for i := range pods {
		src := newSnapshotSource([]string{"env:prod"}, []string{"pod_name:p" + strconv.Itoa(i)}, "")
		msg := src.msg(nil, []string{"team:t7"})
		require.Same(t, rs.quotas[pods+7], rs.match(msg.Origin, ""))
		msg = src.msg(nil, []string{"team:none"})
		require.Same(t, rs.quotas[i], rs.match(msg.Origin, ""))
		snap, _, _, _ := msg.Origin.TagSnapshot()
		plans = append(plans, snap.Cached().(*plan))
	}
	assert.Len(t, rs.common.keys, 1)
	assert.Len(t, rs.wide.keys, maxDeltas)
	for i, p := range plans {
		assert.Equal(t, plans[0].delta, p.delta)
		if i < maxDeltas {
			assert.Nil(t, p.wide.own)
			continue
		}
		require.NotNil(t, p.wide.own)
		assert.Len(t, p.wide.own.anchors, 1, "pod %d", i)
		require.Len(t, p.wide.own.anchors["team:none"], 1, "pod %d", i)
		assert.Equal(t, i, p.wide.own.anchors["team:none"][0].i)
		assert.Empty(t, p.wide.own.anchors["team:none"][0].rest)
	}
}
