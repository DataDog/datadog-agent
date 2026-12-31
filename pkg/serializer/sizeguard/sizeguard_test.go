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

// splitPayload implements Splitter with splitByGroup.
type splitPayload struct{ basePayload }

func (p *splitPayload) Split(target, maxChunks int) ([]Chunk, error) {
	return splitByGroup(p.basePayload, target, maxChunks, func(b basePayload) marshaler.TypedJSONMarshaler {
		return &splitPayload{b}
	})
}

// splitByGroup is a minimal Splitter for the tests: one group of the section per chunk, each with
// the whole base. A chunk's size is the size of the base with an empty section, plus the group as
// the section's only member.
func splitByGroup(p basePayload, target, maxChunks int, wrap func(basePayload) marshaler.TypedJSONMarshaler) ([]Chunk, error) {
	empty := basePayload{Host: p.Host, Section: map[string][]entry{}, Optional: p.Optional}
	base, err := empty.MarshalJSON()
	if err != nil {
		return nil, err
	}
	if len(base) > target {
		return nil, ErrBaseTooLarge
	}
	names := slices.Sorted(maps.Keys(p.Section))
	if len(names) > maxChunks {
		return nil, ErrTooManyChunks
	}
	if len(names) == 0 {
		return []Chunk{{Payload: wrap(empty), Size: len(base)}}, nil
	}
	chunks := make([]Chunk, len(names))
	for i, name := range names {
		member, err := MemberSize(name, p.Section[name])
		if err != nil {
			return nil, err
		}
		chunk := basePayload{Host: p.Host, Section: map[string][]entry{name: p.Section[name]}, Optional: maps.Clone(p.Optional)}
		chunks[i] = Chunk{Payload: wrap(chunk), Size: len(base) + member}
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
	pl, err := New().Evaluate(p, body, Policy{Target: len(body), Mode: ModeReshape, MaxChunks: 4})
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
		p    marshaler.TypedJSONMarshaler
		mode Mode
	}{
		"report mode":         {split, ModeReport},
		"report, no policies": {plain, ModeReport},
		"zero mode":           {split, ""},
		"unknown mode":        {split, "enforce"},
	} {
		t.Run(name, func(t *testing.T) {
			body := marshal(t, tc.p)
			pl, err := New().Evaluate(tc.p, body, Policy{Target: 100, Mode: tc.mode, MaxChunks: 32})
			require.NoError(t, err)
			assert.Equal(t, DecisionOverLimit, pl.Decision)
			parts, err := pl.Collect()
			require.NoError(t, err, "an over_limit payload is sent unchanged")
			require.Len(t, parts, 1)
			assert.Equal(t, body, parts[0].Body)
		})
	}
}

func TestReshapeDropsWithoutPolicies(t *testing.T) {
	p := &plainPayload{basePayload{Host: "h", Section: section(4, 4, 100)}}
	pl, err := New().Evaluate(p, marshal(t, p), Policy{Target: 100, Mode: ModeReshape, MaxChunks: 32})
	require.NoError(t, err)
	assert.Equal(t, DecisionDrop, pl.Decision)
	assert.Equal(t, ReasonOverTarget, pl.Reason)
	assert.Zero(t, pl.Len())
}

func TestDropOnly(t *testing.T) {
	for name, p := range map[string]marshaler.TypedJSONMarshaler{
		"splittable": &splitPayload{basePayload{Host: "h", Section: section(4, 4, 100)}},
		"trimmable":  &trimPayload{basePayload: basePayload{Host: "h", Optional: optional(2, 100)}},
		"plain":      &plainPayload{basePayload{Host: "h", Section: section(4, 4, 100)}},
	} {
		t.Run(name, func(t *testing.T) {
			body := marshal(t, p)
			pl, err := New().Evaluate(p, body, Policy{Target: 100, Mode: ModeDropOnly, MaxChunks: 32})
			require.NoError(t, err)
			assert.Equal(t, DecisionDrop, pl.Decision)
			assert.Equal(t, ReasonOverTarget, pl.Reason)
			assert.Zero(t, pl.Len())
		})
	}
	t.Run("under the target", func(t *testing.T) {
		p := &splitPayload{basePayload{Host: "h", Section: section(2, 2, 10)}}
		body := marshal(t, p)
		pl, err := New().Evaluate(p, body, Policy{Target: len(body), Mode: ModeDropOnly, MaxChunks: 32})
		require.NoError(t, err)
		assert.Equal(t, DecisionNoop, pl.Decision)
	})
}

func TestParseMode(t *testing.T) {
	for _, m := range []Mode{ModeReport, ModeDropOnly, ModeReshape} {
		got, ok := ParseMode(string(m))
		assert.True(t, ok)
		assert.Equal(t, m, got)
	}
	for _, s := range []string{"", "enforce", "RESHAPE", "fit", "dry_run"} {
		got, ok := ParseMode(s)
		assert.False(t, ok, s)
		assert.Equal(t, ModeReport, got, s)
	}
}

func TestSplit(t *testing.T) {
	p := &splitPayload{basePayload{Host: "h", Section: section(5, 7, 200), Optional: map[string]string{"k": "v"}}}
	body := marshal(t, p)
	target := len(body) / 3
	pl, err := New().Evaluate(p, body, Policy{Target: target, Mode: ModeReshape, MaxChunks: 32})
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
		pl, err := g.Evaluate(p, body, Policy{Target: len(body) / 4, Mode: ModeReshape, MaxChunks: 32})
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
		pl, err := New().Evaluate(p, body, Policy{Target: len(body) / 4, Mode: ModeReshape, MaxChunks: 2})
		require.NoError(t, err)
		assert.Equal(t, DecisionDrop, pl.Decision)
		assert.Equal(t, ReasonTooManyChunks, pl.Reason)
		assert.Zero(t, pl.Len())
	})
	t.Run("oversized chunk without trim ladder", func(t *testing.T) {
		s := section(2, 2, 10)
		s["huge"] = []entry{{Name: "big", Value: strings.Repeat("y", 5000)}}
		p := &splitPayload{basePayload{Host: "h", Section: s}}
		pl, err := New().Evaluate(p, marshal(t, p), Policy{Target: 1000, Mode: ModeReshape, MaxChunks: 32})
		require.NoError(t, err)
		assert.Equal(t, DecisionDrop, pl.Decision)
		assert.Equal(t, ReasonOverTarget, pl.Reason)
	})
	t.Run("base too large, even with a trim ladder", func(t *testing.T) {
		// Trimming the optional fields would make the base fit, but the base isn't trimmed before
		// the split.
		p := &splitTrimPayload{trimPayload{basePayload: basePayload{Host: "h", Section: section(2, 2, 10), Optional: optional(2, 1000)}}}
		pl, err := New().Evaluate(p, marshal(t, p), Policy{Target: 1500, Mode: ModeReshape, MaxChunks: 32})
		require.NoError(t, err)
		assert.Equal(t, DecisionDrop, pl.Decision)
		assert.Equal(t, ReasonOverTarget, pl.Reason)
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
	pl, err := New().Evaluate(p, body, Policy{Target: target, Mode: ModeReshape, MaxChunks: 32})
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
	pl, err := New().Evaluate(p, body, Policy{Target: target, Mode: ModeReshape, MaxChunks: 32})
	require.NoError(t, err)
	require.Equal(t, DecisionTrim, pl.Decision)
	assert.Positive(t, pl.Mismatches)
	parts, err := pl.Collect()
	require.NoError(t, err)
	require.Len(t, parts, 1)
	assert.LessOrEqual(t, len(parts[0].Body), target)
	assert.Equal(t, []string{"opt_00", "opt_01", "opt_02"}, stepNames(parts[0].Trimmed),
		"the ladder goes on from the real size, and stops at the step that makes the payload fit")
}

func TestTrimUnderReportedSaving(t *testing.T) {
	// Each step claims 600 bytes less than it saves: the prediction never fits, and the payload
	// fits only once the ladder is exhausted.
	p := &trimPayload{basePayload: basePayload{Host: "h", Optional: optional(5, 1000)}, lie: -600}
	body := marshal(t, p)
	target := len(body) - 2500 // three steps would be enough
	pl, err := New().Evaluate(p, body, Policy{Target: target, Mode: ModeReshape, MaxChunks: 32})
	require.NoError(t, err)
	require.Equal(t, DecisionTrim, pl.Decision, "the payload is sent, not dropped")
	parts, err := pl.Collect()
	require.NoError(t, err)
	require.Len(t, parts, 1)
	assert.LessOrEqual(t, len(parts[0].Body), target)
	assert.Equal(t, []string{"opt_00", "opt_01", "opt_02", "opt_03", "opt_04"}, stepNames(parts[0].Trimmed),
		"every step is applied")
}

func stepNames(records []TrimRecord) []string {
	var names []string
	for _, r := range records {
		names = append(names, r.Step)
	}
	return names
}

// bodyPayload is a chunk whose Splitter provides its marshalled JSON: its own MarshalJSON fails,
// so that a test sees when the framework marshals it.
type bodyPayload struct{ basePayload }

func (p *bodyPayload) MarshalJSON() ([]byte, error) { return nil, errors.New("marshalled") }

// bodySplitPayload implements Splitter with chunks that carry their Body.
type bodySplitPayload struct{ basePayload }

func (p *bodySplitPayload) Split(target, maxChunks int) ([]Chunk, error) {
	chunks, err := splitByGroup(p.basePayload, target, maxChunks, func(b basePayload) marshaler.TypedJSONMarshaler {
		return &bodyPayload{b}
	})
	if err != nil {
		return nil, err
	}
	for i := range chunks {
		if chunks[i].Body, err = chunks[i].Payload.(*bodyPayload).basePayload.MarshalJSON(); err != nil {
			return nil, err
		}
	}
	return chunks, nil
}

func TestSplitUsesChunkBody(t *testing.T) {
	p := &bodySplitPayload{basePayload{Host: "h", Section: section(3, 2, 200)}}
	body := marshal(t, &p.basePayload)
	pl, err := New().Evaluate(p, body, Policy{Target: len(body) / 2, Mode: ModeReshape, MaxChunks: 8})
	require.NoError(t, err)
	require.Equal(t, DecisionSplit, pl.Decision)
	parts, err := pl.Collect()
	require.NoError(t, err, "the chunks are not marshalled again")
	require.Len(t, parts, 3)
	chunks, err := p.Split(len(body)/2-chunkMarkerReserve(8), 8)
	require.NoError(t, err)
	for i, part := range parts {
		want := chunks[i].Body
		assert.Equal(t, string(want[:len(want)-1]), string(part.Body[:len(want)-1]), "part %d starts with the chunk's Body", i)
		var got struct {
			Chunk chunkMarker `json:"_chunk"`
		}
		require.NoError(t, json.Unmarshal(part.Body, &got))
		assert.Equal(t, i, got.Chunk.Index)
		assert.Equal(t, 3, got.Chunk.Count)
	}
}

func TestSplitChecksTheChunkBodySize(t *testing.T) {
	p := &wrongBodySizePayload{bodySplitPayload{basePayload{Host: "h", Section: section(3, 2, 200)}}}
	body := marshal(t, &p.basePayload)
	pl, err := New().Evaluate(p, body, Policy{Target: len(body) / 2, Mode: ModeReshape, MaxChunks: 8})
	require.ErrorContains(t, err, "reported as")
	assert.Equal(t, DecisionDrop, pl.Decision)
	assert.Equal(t, ReasonPolicyError, pl.Reason)
}

// wrongBodySizePayload implements Splitter with chunks that carry their Body, and report a size
// one byte smaller.
type wrongBodySizePayload struct{ bodySplitPayload }

func (p *wrongBodySizePayload) Split(target, maxChunks int) ([]Chunk, error) {
	chunks, err := p.bodySplitPayload.Split(target, maxChunks)
	for i := range chunks {
		chunks[i].Size--
	}
	return chunks, err
}

// changingSplitPayload implements Splitter, and changes its first chunk once it is planned.
type changingSplitPayload struct {
	basePayload
	chunks []Chunk
}

func (p *changingSplitPayload) Split(target, maxChunks int) ([]Chunk, error) {
	chunks, err := splitByGroup(p.basePayload, target, maxChunks, func(b basePayload) marshaler.TypedJSONMarshaler {
		return &plainPayload{b}
	})
	p.chunks = chunks
	return chunks, err
}

func TestEmitChecksThePlannedSize(t *testing.T) {
	p := &changingSplitPayload{basePayload: basePayload{Host: "h", Section: section(3, 2, 200)}}
	body := marshal(t, &p.basePayload)
	pl, err := New().Evaluate(p, body, Policy{Target: len(body) / 2, Mode: ModeReshape, MaxChunks: 8})
	require.NoError(t, err)
	require.Equal(t, DecisionSplit, pl.Decision)
	// Data removed after planning, as a trim through a shared map would: the chunk still fits.
	first := p.chunks[0].Payload.(*plainPayload)
	for name, entries := range first.Section {
		first.Section[name] = entries[:1]
	}
	_, err = pl.Collect()
	require.ErrorContains(t, err, "planned as")
}

func TestTrimDrops(t *testing.T) {
	t.Run("ladder exhausted", func(t *testing.T) {
		p := &trimPayload{basePayload: basePayload{Host: "h", Section: section(3, 3, 500), Optional: optional(2, 100)}}
		pl, err := New().Evaluate(p, marshal(t, p), Policy{Target: 1000, Mode: ModeReshape, MaxChunks: 32})
		require.NoError(t, err)
		assert.Equal(t, DecisionDrop, pl.Decision)
		assert.Equal(t, ReasonOverTarget, pl.Reason)
	})
	t.Run("step error", func(t *testing.T) {
		p := &trimPayload{basePayload: basePayload{Host: "h", Optional: optional(3, 1000)}, failing: "opt_01"}
		pl, err := New().Evaluate(p, marshal(t, p), Policy{Target: 500, Mode: ModeReshape, MaxChunks: 32})
		require.Error(t, err)
		assert.Equal(t, DecisionDrop, pl.Decision)
		assert.Equal(t, ReasonPolicyError, pl.Reason)
	})
}

// splitTrimPayload splits along its section and trims each chunk's optional fields.
type splitTrimPayload struct{ trimPayload }

func (p *splitTrimPayload) Split(target, maxChunks int) ([]Chunk, error) {
	return splitByGroup(p.basePayload, target, maxChunks, func(b basePayload) marshaler.TypedJSONMarshaler {
		return &splitTrimPayload{trimPayload{basePayload: b}}
	})
}

// overestimatingSplitPayload implements Splitter, and reports each chunk bigger than it is.
type overestimatingSplitPayload struct {
	trimPayload
	extra int
}

func (p *overestimatingSplitPayload) Split(target, maxChunks int) ([]Chunk, error) {
	chunks, err := splitByGroup(p.basePayload, target, maxChunks, func(b basePayload) marshaler.TypedJSONMarshaler {
		return &splitTrimPayload{trimPayload{basePayload: b}}
	})
	for i := range chunks {
		chunks[i].Size += p.extra
	}
	return chunks, err
}

func TestSplitChecksThePlannedSizeWhenTrimming(t *testing.T) {
	// Every chunk is reported over the target, though it fits: the guard marshals it to trim it,
	// and finds the wrong size, as Emit would.
	p := &overestimatingSplitPayload{trimPayload: trimPayload{basePayload: basePayload{Host: "h", Section: section(3, 2, 200)}}, extra: 4000}
	body := marshal(t, &p.basePayload)
	pl, err := New().Evaluate(p, body, Policy{Target: len(body) / 2, Mode: ModeReshape, MaxChunks: 8})
	require.ErrorContains(t, err, "planned as")
	assert.Equal(t, DecisionDrop, pl.Decision)
	assert.Equal(t, ReasonPolicyError, pl.Reason)
}

func TestSplitTrim(t *testing.T) {
	// One group doesn't fit a chunk with the base: that chunk alone is trimmed.
	s := section(4, 4, 200)
	s["huge"] = []entry{{Name: "big", Value: strings.Repeat("y", 3200)}}
	p := &splitTrimPayload{trimPayload{basePayload: basePayload{Host: "h", Section: s, Optional: optional(2, 500)}}}
	body := marshal(t, p)
	pl, err := New().Evaluate(p, body, Policy{Target: 4000, Mode: ModeReshape, MaxChunks: 32})
	require.NoError(t, err)
	require.Equal(t, DecisionSplitTrim, pl.Decision)
	parts, err := pl.Collect()
	require.NoError(t, err)
	require.Greater(t, len(parts), 1)
	var trimmed []string
	for _, part := range parts {
		assert.LessOrEqual(t, len(part.Body), 4000)
		if len(part.Trimmed) > 0 {
			trimmed = append(trimmed, string(part.Body))
		}
	}
	require.Len(t, trimmed, 1, "only the chunk holding the oversized group is trimmed")
	assert.Contains(t, trimmed[0], `"huge"`)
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
			assert.Equal(t, n+1, chunkMarkerSize(index, maxChunks))
		}
		n, err := MemberSize(chunkKey, chunkMarker{ID: newGroupID(), Index: maxChunks - 1, Count: maxChunks})
		require.NoError(t, err)
		assert.Equal(t, n+1, reserve, "the reserve is exact for the widest index")
	}
}

func TestAppendMemberKeepsInput(t *testing.T) {
	// Spare capacity must not let the marker be written into the caller's buffer.
	body := append(make([]byte, 0, 64), `{"a":2}`...)
	out, err := appendMember(body, "k", 1)
	require.NoError(t, err)
	assert.Equal(t, `{"a":2,"k":1}`, string(out))
	assert.Equal(t, `{"a":2}`, string(body))
}

func TestEmitTwice(t *testing.T) {
	// The trimmed chunk keeps its body in the plan: adding the chunk marker must leave it intact.
	s := section(4, 4, 200)
	s["huge"] = []entry{{Name: "big", Value: strings.Repeat("y", 3200)}}
	p := &splitTrimPayload{trimPayload{basePayload: basePayload{Host: "h", Section: s, Optional: optional(2, 500)}}}
	pl, err := New().Evaluate(p, marshal(t, p), Policy{Target: 4000, Mode: ModeReshape, MaxChunks: 32})
	require.NoError(t, err)
	require.Equal(t, DecisionSplitTrim, pl.Decision)
	first, err := pl.Collect()
	require.NoError(t, err)
	second, err := pl.Collect()
	require.NoError(t, err)
	assert.Equal(t, first, second)
}

func TestSplitBudgetsTheActualMarker(t *testing.T) {
	// Split gets room for the widest marker of MaxChunks chunks. Each chunk it returns is then
	// checked against the marker it carries: a chunk that fits the target with it is sent, not
	// dropped. With 10 chunks, every index has one digit.
	for _, groups := range []int{2, 10} {
		t.Run(strconv.Itoa(groups), func(t *testing.T) {
			p := &splitPayload{basePayload{Host: "h", Section: section(groups, 2, 100)}}
			chunks, err := p.Split(1<<20, 32)
			require.NoError(t, err)
			require.Len(t, chunks, groups)
			largest := 0
			for _, c := range chunks {
				largest = max(largest, c.Size)
			}
			target := largest + chunkMarkerSize(groups-1, groups)
			require.Greater(t, chunkMarkerReserve(32), chunkMarkerSize(groups-1, groups))

			pl, err := New().Evaluate(p, marshal(t, p), Policy{Target: target, Mode: ModeReshape, MaxChunks: 32})
			require.NoError(t, err)
			require.Equal(t, DecisionSplit, pl.Decision)
			parts, err := pl.Collect()
			require.NoError(t, err)
			for _, part := range parts {
				assert.LessOrEqual(t, len(part.Body), target)
			}
		})
	}
}

func TestTrimSkipsStepsThatRemoveNothing(t *testing.T) {
	// A step that removes nothing is not recorded: its record would not fit the budget.
	p := &emptyingPayload{fields: map[string]string{"a": strings.Repeat("x", 100)}}
	body := marshal(t, p)
	saved, err := MemberSize("a", p.fields["a"])
	require.NoError(t, err)
	ladder := []TrimStep{
		{Name: "absent", Action: ActionRemove, Apply: func() (int, int, error) { return 0, 0, nil }},
		{Name: "a", Action: ActionRemove, Apply: func() (int, int, error) {
			delete(p.fields, "a")
			return saved, 1, nil
		}},
	}
	records, err := json.Marshal([]TrimRecord{{Step: "a", Action: ActionRemove, Bytes: saved, Items: 1, Reason: trimReasonSize}})
	require.NoError(t, err)
	want := `{"` + trimmedKey + `":` + string(records) + `}`

	res, err := runLadder(p, ladder, body, len(want))
	require.NoError(t, err)
	assert.Equal(t, want, string(res.body))
}

func TestSplitNeedsTwoChunks(t *testing.T) {
	// With at most one chunk, the payload isn't split: it is trimmed against the whole target.
	p := &splitTrimPayload{trimPayload{basePayload: basePayload{Host: "h", Section: section(3, 2, 100), Optional: optional(3, 1000)}}}
	body := marshal(t, p)
	pl, err := New().Evaluate(p, body, Policy{Target: len(body) - 1500, Mode: ModeReshape, MaxChunks: 1})
	require.NoError(t, err)
	require.Equal(t, DecisionTrim, pl.Decision)
	parts, err := pl.Collect()
	require.NoError(t, err)
	require.Len(t, parts, 1)
	assert.LessOrEqual(t, len(parts[0].Body), len(body)-1500)
	assert.NotContains(t, string(parts[0].Body), chunkKey)
}
