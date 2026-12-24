// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sizeguard

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/serializer/marshaler"
)

type entry struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// basePayload is a payload with a {group: [entries]} section and optional low-value fields.
type basePayload struct {
	Host     string             `json:"hostname"`
	Section  map[string][]entry `json:"section"`
	Optional map[string]string  `json:"optional,omitempty"`
}

func (p *basePayload) MarshalJSON() ([]byte, error) {
	type alias basePayload
	return json.Marshal((*alias)(p))
}

func (p *basePayload) PayloadType() marshaler.MetadataPayloadType {
	return marshaler.MetadataPayloadTypeClusterCheck
}

// plainPayload implements neither Splitter nor Trimmer.
type plainPayload struct{ basePayload }

// splitPayload implements Splitter with PackGroups.
type splitPayload struct{ basePayload }

func (p *splitPayload) Split(target, maxChunks int) ([]Chunk, error) {
	empty := &basePayload{Host: p.Host, Section: map[string][]entry{}, Optional: p.Optional}
	base, err := empty.MarshalJSON()
	if err != nil {
		return nil, err
	}
	packs, err := PackGroups(p.Section, len(base), target, maxChunks)
	if err != nil {
		return nil, err
	}
	chunks := make([]Chunk, len(packs))
	for i, pack := range packs {
		chunks[i] = Chunk{
			Payload: &splitPayload{basePayload{Host: p.Host, Section: pack.Groups, Optional: p.Optional}},
			Size:    pack.Size,
		}
	}
	return chunks, nil
}

// trimPayload implements Trimmer: each step removes one optional field, in sorted key order.
type trimPayload struct {
	basePayload
	// lie is added to the saving each step reports, to test mismatches.
	lie     int
	failing string
}

func (p *trimPayload) TrimLadder() []TrimStep {
	var ladder []TrimStep
	for _, key := range slices.Sorted(maps.Keys(p.Optional)) {
		ladder = append(ladder, TrimStep{
			Name:   key,
			Action: ActionRemove,
			Apply: func() (int, int, error) {
				if key == p.failing {
					return 0, 0, errors.New("boom")
				}
				saved, err := MemberSize(key, p.Optional[key])
				if err != nil {
					return 0, 0, err
				}
				// Optional fields are the last members: removing one also removes a comma, and
				// removing the last one removes the whole "optional" member.
				saved++
				if len(p.Optional) == 1 {
					saved = len(`,"optional":{}`) + saved - 1
				}
				delete(p.Optional, key)
				return saved + p.lie, 1, nil
			},
		})
	}
	return ladder
}

func marshal(t testing.TB, p marshaler.TypedJSONMarshaler) []byte {
	t.Helper()
	b, err := p.MarshalJSON()
	require.NoError(t, err)
	return b
}

func section(groups, entries, valueSize int) map[string][]entry {
	s := map[string][]entry{}
	for g := range groups {
		name := fmt.Sprintf("integration_%02d", g)
		for e := range entries {
			s[name] = append(s[name], entry{Name: fmt.Sprintf("instance_%d", e), Value: strings.Repeat("x", valueSize)})
		}
	}
	return s
}

func TestNoopUnderTarget(t *testing.T) {
	p := &splitPayload{basePayload{Host: "h", Section: section(2, 2, 10)}}
	body := marshal(t, p)
	pl, err := New().Evaluate(p, body, Policy{Target: len(body), Enforce: true, MaxChunks: 4})
	require.NoError(t, err)
	assert.Equal(t, DecisionNoop, pl.Decision)
	parts, err := pl.Collect()
	require.NoError(t, err)
	require.Len(t, parts, 1)
	assert.Equal(t, body, parts[0].Body)
}

func TestNoTargetIsNoop(t *testing.T) {
	p := &plainPayload{basePayload{Host: "h", Section: section(2, 2, 10)}}
	pl, err := New().Evaluate(p, marshal(t, p), Policy{})
	require.NoError(t, err)
	assert.Equal(t, DecisionNoop, pl.Decision)
}

func TestOverLimit(t *testing.T) {
	split := &splitPayload{basePayload{Host: "h", Section: section(4, 4, 100)}}
	plain := &plainPayload{basePayload{Host: "h", Section: section(4, 4, 100)}}
	for name, tc := range map[string]struct {
		p       marshaler.TypedJSONMarshaler
		enforce bool
	}{
		"report mode":          {split, false},
		"enforce, no policies": {plain, true},
	} {
		t.Run(name, func(t *testing.T) {
			body := marshal(t, tc.p)
			pl, err := New().Evaluate(tc.p, body, Policy{Target: 100, Enforce: tc.enforce, MaxChunks: 32})
			require.NoError(t, err)
			assert.Equal(t, DecisionOverLimit, pl.Decision)
			parts, err := pl.Collect()
			require.NoError(t, err, "an over_limit payload is sent unchanged")
			require.Len(t, parts, 1)
			assert.Equal(t, body, parts[0].Body)
		})
	}
}

func TestSplit(t *testing.T) {
	p := &splitPayload{basePayload{Host: "h", Section: section(5, 7, 200), Optional: map[string]string{"k": "v"}}}
	body := marshal(t, p)
	target := len(body) / 3
	pl, err := New().Evaluate(p, body, Policy{Target: target, Enforce: true, MaxChunks: 32})
	require.NoError(t, err)
	require.Equal(t, DecisionSplit, pl.Decision)

	parts, err := pl.Collect()
	require.NoError(t, err)
	require.Greater(t, len(parts), 3)

	merged := map[string][]entry{}
	var id string
	for i, part := range parts {
		assert.LessOrEqual(t, len(part.Body), target)
		var got struct {
			basePayload
			Chunk chunkMarker `json:"_chunk"`
		}
		require.NoError(t, json.Unmarshal(part.Body, &got))
		assert.Equal(t, "h", got.Host)
		assert.Equal(t, map[string]string{"k": "v"}, got.Optional, "the base is in every chunk")
		assert.Equal(t, i, got.Chunk.Index)
		assert.Equal(t, len(parts), got.Chunk.Count)
		if i == 0 {
			id = got.Chunk.ID
			assert.Len(t, id, 32)
		}
		assert.Equal(t, id, got.Chunk.ID, "chunks share one id")
		for name, entries := range got.Section {
			merged[name] = append(merged[name], entries...)
		}
	}
	assert.Equal(t, p.Section, merged, "the chunks hold every entry, in order")
}

func TestSplitIsDeterministic(t *testing.T) {
	p := &splitPayload{basePayload{Host: "h", Section: section(6, 6, 150)}}
	body := marshal(t, p)
	g := New()
	g.newID = func() string { return "fixed" }
	var runs [][]Part
	for range 3 {
		pl, err := g.Evaluate(p, body, Policy{Target: len(body) / 4, Enforce: true, MaxChunks: 32})
		require.NoError(t, err)
		parts, err := pl.Collect()
		require.NoError(t, err)
		runs = append(runs, parts)
	}
	assert.Equal(t, runs[0], runs[1])
	assert.Equal(t, runs[0], runs[2])
}

func TestSplitDrops(t *testing.T) {
	t.Run("too many chunks", func(t *testing.T) {
		p := &splitPayload{basePayload{Host: "h", Section: section(8, 8, 200)}}
		body := marshal(t, p)
		pl, err := New().Evaluate(p, body, Policy{Target: len(body) / 4, Enforce: true, MaxChunks: 2})
		require.NoError(t, err)
		assert.Equal(t, DecisionDrop, pl.Decision)
		assert.Equal(t, ReasonTooManyChunks, pl.Reason)
		assert.Zero(t, pl.Len())
	})
	t.Run("unit too large", func(t *testing.T) {
		s := section(2, 2, 10)
		s["huge"] = []entry{{Name: "big", Value: strings.Repeat("y", 5000)}}
		p := &splitPayload{basePayload{Host: "h", Section: s}}
		pl, err := New().Evaluate(p, marshal(t, p), Policy{Target: 1000, Enforce: true, MaxChunks: 32})
		require.NoError(t, err)
		assert.Equal(t, DecisionDrop, pl.Decision)
		assert.Equal(t, ReasonOverTargetAfterTrim, pl.Reason)
	})
}

func optional(n, size int) map[string]string {
	m := map[string]string{}
	for i := range n {
		m[fmt.Sprintf("opt_%02d", i)] = strings.Repeat("z", size)
	}
	return m
}

func TestTrim(t *testing.T) {
	p := &trimPayload{basePayload: basePayload{Host: "h", Section: section(1, 1, 10), Optional: optional(5, 1000)}}
	body := marshal(t, p)
	target := len(body) - 2500 // needs three of the five steps
	pl, err := New().Evaluate(p, body, Policy{Target: target, Enforce: true, MaxChunks: 32})
	require.NoError(t, err)
	require.Equal(t, DecisionTrim, pl.Decision)
	assert.Zero(t, pl.Mismatches)

	parts, err := pl.Collect()
	require.NoError(t, err)
	require.Len(t, parts, 1)
	assert.LessOrEqual(t, len(parts[0].Body), target)

	var got struct {
		basePayload
		Trimmed []TrimRecord `json:"_trimmed"`
	}
	require.NoError(t, json.Unmarshal(parts[0].Body, &got))
	assert.Equal(t, []string{"opt_03", "opt_04"}, slices.Sorted(maps.Keys(got.Optional)), "the shortest prefix of the ladder is applied")
	require.Len(t, got.Trimmed, 3)
	for i, r := range got.Trimmed {
		assert.Equal(t, fmt.Sprintf("opt_%02d", i), r.Step)
		assert.Equal(t, ActionRemove, r.Action)
		assert.Equal(t, 1, r.Items)
		assert.Equal(t, "size", r.Reason)
	}
	assert.Equal(t, got.Trimmed, parts[0].Trimmed)
}

func TestTrimMismatch(t *testing.T) {
	// Each step claims 600 bytes more than it saves: the prediction fits one step too early.
	p := &trimPayload{basePayload: basePayload{Host: "h", Optional: optional(5, 1000)}, lie: 600}
	body := marshal(t, p)
	target := len(body) - 2500
	pl, err := New().Evaluate(p, body, Policy{Target: target, Enforce: true, MaxChunks: 32})
	require.NoError(t, err)
	require.Equal(t, DecisionTrim, pl.Decision)
	assert.Positive(t, pl.Mismatches)
	parts, err := pl.Collect()
	require.NoError(t, err)
	assert.LessOrEqual(t, len(parts[0].Body), target)
}

func TestTrimDrops(t *testing.T) {
	t.Run("ladder exhausted", func(t *testing.T) {
		p := &trimPayload{basePayload: basePayload{Host: "h", Section: section(3, 3, 500), Optional: optional(2, 100)}}
		pl, err := New().Evaluate(p, marshal(t, p), Policy{Target: 1000, Enforce: true, MaxChunks: 32})
		require.NoError(t, err)
		assert.Equal(t, DecisionDrop, pl.Decision)
		assert.Equal(t, ReasonOverTargetAfterTrim, pl.Reason)
	})
	t.Run("step error", func(t *testing.T) {
		p := &trimPayload{basePayload: basePayload{Host: "h", Optional: optional(3, 1000)}, failing: "opt_01"}
		pl, err := New().Evaluate(p, marshal(t, p), Policy{Target: 500, Enforce: true, MaxChunks: 32})
		require.Error(t, err)
		assert.Equal(t, DecisionDrop, pl.Decision)
		assert.Equal(t, ReasonPolicyError, pl.Reason)
	})
}

// splitTrimPayload splits along its section and trims each chunk's optional fields.
type splitTrimPayload struct{ trimPayload }

func (p *splitTrimPayload) Split(target, maxChunks int) ([]Chunk, error) {
	empty := &basePayload{Host: p.Host, Section: map[string][]entry{}, Optional: p.Optional}
	base, err := empty.MarshalJSON()
	if err != nil {
		return nil, err
	}
	// The base alone is over target here: pack against the size the chunk has once trimmed.
	packs, err := PackGroups(p.Section, len(`{"hostname":"h","section":{}}`), target-300, maxChunks)
	if err != nil {
		return nil, err
	}
	chunks := make([]Chunk, len(packs))
	for i, pack := range packs {
		opt := maps.Clone(p.Optional)
		chunks[i] = Chunk{
			Payload: &splitTrimPayload{trimPayload{basePayload: basePayload{Host: p.Host, Section: pack.Groups, Optional: opt}}},
			Size:    pack.Size + len(base) - len(`{"hostname":"h","section":{}}`),
		}
	}
	return chunks, nil
}

func TestSplitTrim(t *testing.T) {
	p := &splitTrimPayload{trimPayload{basePayload: basePayload{Host: "h", Section: section(4, 4, 200), Optional: optional(2, 3000)}}}
	body := marshal(t, p)
	pl, err := New().Evaluate(p, body, Policy{Target: 4000, Enforce: true, MaxChunks: 32})
	require.NoError(t, err)
	require.Equal(t, DecisionSplitTrim, pl.Decision)
	parts, err := pl.Collect()
	require.NoError(t, err)
	require.Greater(t, len(parts), 1)
	for _, part := range parts {
		assert.LessOrEqual(t, len(part.Body), 4000)
		assert.NotEmpty(t, part.Trimmed)
	}
}

func TestPackGroupsExactSizes(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for iter := range 200 {
		s := map[string][]entry{}
		for g := range rng.IntN(8) {
			name := fmt.Sprintf("g%d<&\u2028", g) // escaped characters change the key size
			switch rng.IntN(5) {
			case 0:
				s[name] = nil
			case 1:
				s[name] = []entry{}
			default:
				for e := range 1 + rng.IntN(6) {
					s[name] = append(s[name], entry{Name: strconv.Itoa(e), Value: strings.Repeat("v", rng.IntN(300))})
				}
			}
		}
		base, err := (&basePayload{Host: "host", Section: map[string][]entry{}}).MarshalJSON()
		require.NoError(t, err)
		target := len(base) + 400 + rng.IntN(800)
		packs, err := PackGroups(s, len(base), target, 1000)
		if errors.Is(err, ErrUnitTooLarge) {
			continue
		}
		require.NoError(t, err, "iteration %d", iter)
		for _, pack := range packs {
			body, err := (&basePayload{Host: "host", Section: pack.Groups}).MarshalJSON()
			require.NoError(t, err)
			require.Equal(t, len(body), pack.Size, "iteration %d: the predicted size is exact", iter)
			require.LessOrEqual(t, pack.Size, target)
			section, err := json.Marshal(pack.Groups)
			require.NoError(t, err)
			require.Equal(t, string(section), string(pack.Section), "iteration %d: the section is marshalled as encoding/json does", iter)
		}
	}
}

// pointerEntry marshals differently through its MarshalJSON method, which has a pointer receiver.
type pointerEntry struct{ V string }

func (e *pointerEntry) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{"pointer": e.V})
}

func TestPackGroupsPointerMarshaler(t *testing.T) {
	groups := map[string][]pointerEntry{"a": {{V: "1"}, {V: "2"}}, "b": {{V: "3"}}}
	packs, err := PackGroups(groups, len(`{"section":{}}`), 1000, 1)
	require.NoError(t, err)
	require.Len(t, packs, 1)
	want, err := json.Marshal(packs[0].Groups)
	require.NoError(t, err)
	assert.Contains(t, string(want), `"pointer"`)
	assert.Equal(t, string(want), string(packs[0].Section))
	assert.Equal(t, len(`{"section":}`)+len(want), packs[0].Size)
}

// emptyingPayload is an object of optional fields that its ladder removes one by one.
type emptyingPayload struct{ fields map[string]string }

func (p *emptyingPayload) MarshalJSON() ([]byte, error) { return json.Marshal(p.fields) }

func (p *emptyingPayload) PayloadType() marshaler.MetadataPayloadType {
	return marshaler.MetadataPayloadTypeClusterCheck
}

func TestTrimToEmptyObjectFitsExactly(t *testing.T) {
	p := &emptyingPayload{fields: map[string]string{"a": strings.Repeat("x", 100)}}
	body := marshal(t, p)
	saved, err := MemberSize("a", p.fields["a"])
	require.NoError(t, err)
	ladder := []TrimStep{{Name: "a", Action: ActionRemove, Apply: func() (int, int, error) {
		delete(p.fields, "a")
		return saved, 1, nil
	}}}
	records, err := json.Marshal([]TrimRecord{{Step: "a", Action: ActionRemove, Bytes: saved, Items: 1, Reason: trimReasonSize}})
	require.NoError(t, err)
	want := `{"` + trimmedKey + `":` + string(records) + `}`

	res, err := runLadder(p, ladder, body, len(want))
	require.NoError(t, err)
	assert.Equal(t, want, string(res.body), "an emptied object with its marker fits a budget of its exact size")
	assert.Zero(t, res.mismatches)
}

func TestPackGroupsEmptySection(t *testing.T) {
	packs, err := PackGroups(map[string][]entry{}, 30, 100, 1)
	require.NoError(t, err)
	require.Len(t, packs, 1)
	assert.Equal(t, 30, packs[0].Size)
	assert.Equal(t, "{}", string(packs[0].Section))

	_, err = PackGroups(map[string][]entry{}, 300, 100, 1)
	assert.ErrorIs(t, err, ErrUnitTooLarge)
}

func TestAppendRawMember(t *testing.T) {
	base := []byte(`{"a":1}`)
	out, err := AppendRawMember(base, "s", []byte(`{"g":[1]}`))
	require.NoError(t, err)
	assert.Equal(t, `{"a":1,"s":{"g":[1]}}`, string(out))
	assert.Equal(t, `{"a":1}`, string(base), "the base is not changed")
	out, err = AppendRawMember([]byte(`{}`), "s", []byte(`[]`))
	require.NoError(t, err)
	assert.Equal(t, `{"s":[]}`, string(out))
	_, err = AppendRawMember([]byte(`[]`), "s", []byte(`1`))
	assert.Error(t, err)
}

func TestAppendMember(t *testing.T) {
	out, err := appendMember([]byte(`{}`), "k", 1)
	require.NoError(t, err)
	assert.Equal(t, `{"k":1}`, string(out))
	out, err = appendMember([]byte(`{"a":2}`), "k", "v")
	require.NoError(t, err)
	assert.Equal(t, `{"a":2,"k":"v"}`, string(out))
	_, err = appendMember([]byte(`[1]`), "k", 1)
	assert.Error(t, err)
}

func TestChunkMarkerReserve(t *testing.T) {
	for _, maxChunks := range []int{1, 9, 10, 32, 1000} {
		reserve := chunkMarkerReserve(maxChunks)
		for _, index := range []int{0, maxChunks - 1} {
			n, err := MemberSize(chunkKey, chunkMarker{ID: newGroupID(), Index: index, Count: maxChunks})
			require.NoError(t, err)
			assert.LessOrEqual(t, n+1, reserve)
		}
	}
}
