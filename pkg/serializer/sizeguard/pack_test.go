// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sizeguard

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// packedPayload implements Splitter with PackGroups.
type packedPayload struct{ basePayload }

func (p *packedPayload) Split(target, maxChunks int) ([]Chunk, error) {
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
			Payload: &packedPayload{basePayload{Host: p.Host, Section: pack.Groups, Optional: p.Optional}},
			Size:    pack.Size,
		}
	}
	return chunks, nil
}

func TestSplitWithPackGroups(t *testing.T) {
	p := &packedPayload{basePayload{Host: "h", Section: section(5, 7, 200)}}
	body := marshal(t, p)
	target := len(body) / 3
	pl, err := New().Evaluate(p, body, Policy{Target: target, Mode: ModeReshape, MaxChunks: 32})
	require.NoError(t, err)
	require.Equal(t, DecisionSplit, pl.Decision)
	parts, err := pl.Collect()
	require.NoError(t, err)
	require.Greater(t, len(parts), 3)
	merged := map[string][]entry{}
	for _, part := range parts {
		assert.LessOrEqual(t, len(part.Body), target)
		var got basePayload
		require.NoError(t, json.Unmarshal(part.Body, &got))
		for name, entries := range got.Section {
			merged[name] = append(merged[name], entries...)
		}
	}
	assert.Equal(t, p.Section, merged, "the chunks hold every entry, in order")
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
			if pack.Size > target {
				values := 0
				for _, entries := range pack.Groups {
					values += max(len(entries), 1)
				}
				require.Equal(t, 1, values, "iteration %d: only a chunk holding a single value exceeds the target", iter)
			}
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

func TestPackGroupsOversizedEntry(t *testing.T) {
	groups := map[string][]entry{
		"a": {{Name: "1", Value: "small"}},
		"b": {{Name: "2", Value: strings.Repeat("x", 500)}, {Name: "3", Value: "small"}},
	}
	const base = len(`{"section":{}}`)
	packs, err := PackGroups(groups, base, 200, 10)
	require.NoError(t, err)
	require.Len(t, packs, 3, "the oversized entry is alone in the middle chunk")
	assert.Equal(t, map[string][]entry{"a": groups["a"]}, packs[0].Groups)
	assert.Equal(t, map[string][]entry{"b": groups["b"][:1]}, packs[1].Groups)
	assert.Greater(t, packs[1].Size, 200)
	assert.Equal(t, map[string][]entry{"b": groups["b"][1:]}, packs[2].Groups)
	for _, pack := range packs {
		want, err := json.Marshal(pack.Groups)
		require.NoError(t, err)
		assert.Equal(t, string(want), string(pack.Section))
		assert.Equal(t, base-len("{}")+len(want), pack.Size)
	}

	_, err = PackGroups(groups, base, 200, 2)
	assert.ErrorIs(t, err, ErrTooManyChunks, "an oversized entry's chunk counts toward the limit")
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

func BenchmarkSplit(b *testing.B) {
	for _, mib := range []int{4, 16} {
		b.Run(fmt.Sprintf("%dMiB", mib), func(b *testing.B) {
			// About 1 KiB per entry.
			entries := mib * 1024 / 100
			p := &packedPayload{basePayload{Host: "h", Section: section(100, entries, 1000)}}
			body := marshal(b, p)
			g := New()
			pol := Policy{Target: 3 << 20, Mode: ModeReshape, MaxChunks: 32}
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				pl, err := g.Evaluate(p, body, pol)
				if err != nil || pl.Decision != DecisionSplit {
					b.Fatalf("decision %s, err %v", pl.Decision, err)
				}
				if err := pl.Emit(func(Part) error { return nil }); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
