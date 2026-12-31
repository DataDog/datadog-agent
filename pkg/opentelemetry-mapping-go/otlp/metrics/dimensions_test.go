// Copyright  The OpenTelemetry Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package metrics

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
)

func TestWithAttributeMap(t *testing.T) {
	attributes := pcommon.NewMap()
	attributes.FromRaw(map[string]interface{}{
		"key1": "val1",
		"key2": "val2",
		"key3": "",
	})

	dims := Dimensions{}
	assert.ElementsMatch(t,
		dims.WithAttributeMap(attributes).tags,
		[...]string{"key1:val1", "key2:val2", "key3:n/a"},
	)
}

func TestMetricDimensionsString(t *testing.T) {
	getKey := func(name string, tags []string, host string) string {
		dims := Dimensions{name: name, tags: tags, host: host}
		return dims.String()
	}
	metricName := "metric.name"
	hostOne := "host-one"
	hostTwo := "host-two"
	noTags := getKey(metricName, []string{}, hostOne)
	someTags := getKey(metricName, []string{"key1:val1", "key2:val2"}, hostOne)
	sameTags := getKey(metricName, []string{"key2:val2", "key1:val1"}, hostOne)
	diffTags := getKey(metricName, []string{"key3:val3"}, hostOne)
	diffHost := getKey(metricName, []string{"key1:val1", "key2:val2"}, hostTwo)

	assert.NotEqual(t, noTags, someTags)
	assert.NotEqual(t, someTags, diffTags)
	assert.Equal(t, someTags, sameTags)
	assert.NotEqual(t, someTags, diffHost)
}

func TestMetricDimensionsStringNoTagsChange(t *testing.T) {
	// The original metricDimensionsToMapKey had an issue where:
	// - if the capacity of the tags array passed to it was higher than its length
	// - and the metric name is earlier (in alphabetical order) than one of the tags
	// then the original tag array would be modified (without a reallocation, since there is enough capacity),
	// and would contain a tag labeled as the metric name, while the final tag (in alphabetical order)
	// would get left out.
	// This test checks that this doesn't happen anymore.

	originalTags := make([]string, 2, 3)
	originalTags[0] = "key1:val1"
	originalTags[1] = "key2:val2"

	dims := Dimensions{
		name: "a.metric.name",
		tags: originalTags,
	}

	_ = dims.String()
	assert.Equal(t, []string{"key1:val1", "key2:val2"}, originalTags)

}

// testSeries builds point dimensions as the translator does, with point attributes as tags.
type testSeries struct {
	name, host, originID string
	attrs                map[string]any
}

func (s testSeries) dims(t *testing.T) *Dimensions {
	attrs := pcommon.NewMap()
	require.NoError(t, attrs.FromRaw(s.attrs))
	return (&Dimensions{name: s.name, host: s.host, originID: s.originID}).WithAttributeMap(attrs)
}

func TestMetricDimensionsStringDistinctSeries(t *testing.T) {
	tests := []struct {
		name string
		a, b testSeries
	}{
		{
			name: "host attribute",
			a:    testSeries{name: "m", host: "A", attrs: map[string]any{"host": "B"}},
			b:    testSeries{name: "m", host: "B", attrs: map[string]any{"host": "A"}},
		},
		{
			name: "name attribute",
			a:    testSeries{name: "a", attrs: map[string]any{"name": "b"}},
			b:    testSeries{name: "b", attrs: map[string]any{"name": "a"}},
		},
		{
			name: "originID attribute",
			a:    testSeries{name: "m", originID: "x", attrs: map[string]any{"originID": "y"}},
			b:    testSeries{name: "m", originID: "y", attrs: map[string]any{"originID": "x"}},
		},
		{
			name: "NUL in attribute value",
			a:    testSeries{name: "m", attrs: map[string]any{"k": "x\x00l:y"}},
			b:    testSeries{name: "m", attrs: map[string]any{"k": "x", "l": "y"}},
		},
		{
			name: "NUL in metric name",
			a:    testSeries{name: "m\x00nb:v"},
			b:    testSeries{name: "m", attrs: map[string]any{"nb": "v"}},
		},
		{
			name: "NUL in host",
			a:    testSeries{name: "m", host: "h\x00i:v"},
			b:    testSeries{name: "m", host: "h", attrs: map[string]any{"i": "v"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.NotEqual(t, tt.a.dims(t).String(), tt.b.dims(t).String())
		})
	}
}

func TestMetricDimensionsStringTagOrder(t *testing.T) {
	tags := []string{"b:2", "host:h", "a:1", "k:x\x00l:y", "", "a:1", "name:m"}
	orig := slices.Clone(tags)
	want := (&Dimensions{name: "m", host: "h", originID: "o", tags: tags}).String()
	require.Equal(t, orig, tags, "String() reordered the caller's tags")
	for i := range tags {
		rotated := append(slices.Clone(tags[i:]), tags[:i]...)
		assert.Equal(t, want, (&Dimensions{name: "m", host: "h", originID: "o", tags: rotated}).String())
		slices.Reverse(rotated)
		assert.Equal(t, want, (&Dimensions{name: "m", host: "h", originID: "o", tags: rotated}).String())
	}
}

// A length is a uvarint, not one byte: a 256-byte name must not re-parse as later fields.
func TestMetricDimensionsStringLongField(t *testing.T) {
	long := Dimensions{name: "\xfd" + strings.Repeat("x", 253) + "\x00\x00"}
	split := Dimensions{host: strings.Repeat("x", 253), tags: []string{"", "", ""}}
	assert.NotEqual(t, long.String(), split.String())
}

// Keys must match exactly when (name, host, originID, tag multiset) match, whatever the field contents.
func TestMetricDimensionsStringInjective(t *testing.T) {
	frags := []string{"", "a", "b", ":", "\x00", "host:", "name:", "originID:"}
	rng := rand.New(rand.NewPCG(1, 2))
	field := func() string {
		var sb strings.Builder
		for range rng.IntN(4) {
			sb.WriteString(frags[rng.IntN(len(frags))])
		}
		return sb.String()
	}

	seen := make(map[string]string)
	for range 50000 {
		d := Dimensions{name: field(), host: field(), originID: field()}
		for range rng.IntN(4) {
			d.tags = append(d.tags, field())
		}
		id := fmt.Sprintf("%q", append([]string{d.name, d.host, d.originID}, slices.Sorted(slices.Values(d.tags))...))
		key := d.String()
		if prev, ok := seen[key]; ok {
			require.Equal(t, prev, id, "distinct series share a key")
		}
		seen[key] = id

		rng.Shuffle(len(d.tags), func(i, j int) { d.tags[i], d.tags[j] = d.tags[j], d.tags[i] })
		require.Equal(t, key, d.String(), "tag order changed the key of %s", id)
	}
}

func TestDistinctSeriesKeepSeparateDeltaState(t *testing.T) {
	seriesA := testSeries{name: "m", host: "A", attrs: map[string]any{"host": "B"}}.dims(t)
	seriesB := testSeries{name: "m", host: "B", attrs: map[string]any{"host": "A"}}.dims(t)
	cache := newTestCache()

	_, first, drop := cache.MonotonicDiff(seriesA, 1, 2, 10)
	require.True(t, first)
	require.False(t, drop)
	_, first, drop = cache.MonotonicDiff(seriesB, 1, 2, 100)
	require.True(t, first, "series B read the state of series A")
	require.False(t, drop, "series B read the state of series A")

	dx, _, _ := cache.MonotonicDiff(seriesA, 1, 3, 15)
	assert.Equal(t, 5.0, dx)
	dx, _, _ = cache.MonotonicDiff(seriesB, 1, 3, 130)
	assert.Equal(t, 30.0, dx)
}

func BenchmarkDimensionsString(b *testing.B) {
	for _, n := range []int{0, 8, 16, 32} {
		tags := make([]string, n)
		for i := range tags {
			tags[i] = fmt.Sprintf("attribute.key.%02d:attribute-value-%02d", n-i, i)
		}
		d := Dimensions{name: "otel.system.cpu.time", host: "ip-10-0-0-1.ec2.internal", tags: tags}
		b.Run(fmt.Sprintf("tags=%d", n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = d.String()
			}
		})
	}
}

var testDims = Dimensions{
	name: "test.metric",
	tags: []string{"key:val"},
	host: "host",
}

func TestWithSuffix(t *testing.T) {
	dimsSuf1 := testDims.WithSuffix("suffixOne")
	dimsSuf2 := testDims.WithSuffix("suffixTwo")

	assert.Equal(t, "test.metric", testDims.name)
	assert.Equal(t, "test.metric.suffixOne", dimsSuf1.name)
	assert.Equal(t, "test.metric.suffixTwo", dimsSuf2.name)
}

func TestAddTags(t *testing.T) {
	dimsWithTags := testDims.AddTags("key1:val1", "key2:val2")
	assert.ElementsMatch(t, []string{"key:val", "key1:val1", "key2:val2"}, dimsWithTags.tags)
	assert.ElementsMatch(t, []string{"key:val"}, testDims.tags)
}

func TestAllFieldsAreCopied(t *testing.T) {
	dims := &Dimensions{
		name:     "example.name",
		host:     "hostname",
		tags:     []string{"tagOne:a", "tagTwo:b"},
		originID: "origin_id",
	}

	attributes := pcommon.NewMap()
	attributes.FromRaw(map[string]interface{}{
		"tagFour": "d",
	})
	newDims := dims.
		AddTags("tagThree:c").
		WithSuffix("suffix").
		WithAttributeMap(attributes)

	assert.Equal(t, "example.name.suffix", newDims.Name())
	assert.Equal(t, "hostname", newDims.Host())
	assert.ElementsMatch(t, []string{"tagOne:a", "tagTwo:b", "tagThree:c", "tagFour:d"}, newDims.Tags())
	assert.Equal(t, "origin_id", newDims.OriginID())
}
