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
	"math/bits"
	"slices"
	"strings"

	"go.opentelemetry.io/collector/pdata/pcommon"

	"github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/metrics/internal/utils"
)

// Dimensions of a metric that identify a timeseries uniquely.
// This is similar to the concept of 'context' in DogStatsD/check metrics.
// NOTE: Keep this in sync with the TestDimensions struct.
type Dimensions struct {
	name     string
	tags     []string
	host     string
	originID string
	unit     string

	originProduct       OriginProduct
	originSubProduct    OriginSubProduct
	originProductDetail OriginProductDetail
}

// Name of the metric.
func (d *Dimensions) Name() string {
	return d.name
}

// Tags of the metric (read-only).
func (d *Dimensions) Tags() []string {
	return d.tags
}

// Host of the metric (may be empty).
func (d *Dimensions) Host() string {
	return d.host
}

// Unit of the metric (may be empty).
func (d *Dimensions) Unit() string {
	return d.unit
}

// OriginID of the metric (may be empty).
func (d *Dimensions) OriginID() string {
	return d.originID
}

// OriginProduct of the metric.
func (d *Dimensions) OriginProduct() OriginProduct {
	return d.originProduct
}

// OriginSubProduct of the metric.
func (d *Dimensions) OriginSubProduct() OriginSubProduct {
	return d.originSubProduct
}

// OriginProductDetail of the metric.
func (d *Dimensions) OriginProductDetail() OriginProductDetail {
	return d.originProductDetail
}

// getTags maps an attributeMap into a slice of Datadog tags
func getTags(labels pcommon.Map) []string {
	tags := make([]string, 0, labels.Len())
	labels.Range(func(key string, value pcommon.Value) bool {
		v := value.AsString()
		tags = append(tags, utils.FormatKeyValueTag(key, v))
		return true
	})
	return tags
}

// AddTags to metrics dimensions.
func (d *Dimensions) AddTags(tags ...string) *Dimensions {
	// defensively copy the tags
	newTags := make([]string, 0, len(tags)+len(d.tags))
	newTags = append(newTags, tags...)
	newTags = append(newTags, d.tags...)
	return &Dimensions{
		name:                d.name,
		tags:                newTags,
		host:                d.host,
		originID:            d.originID,
		unit:                d.unit,
		originProduct:       d.originProduct,
		originSubProduct:    d.originSubProduct,
		originProductDetail: d.originProductDetail,
	}
}

// WithAttributeMap creates a new metricDimensions struct with additional tags from attributes.
func (d *Dimensions) WithAttributeMap(labels pcommon.Map) *Dimensions {
	return d.AddTags(getTags(labels)...)
}

// WithSuffix creates a new dimensions struct with an extra name suffix.
func (d *Dimensions) WithSuffix(suffix string) *Dimensions {
	return &Dimensions{
		name:                d.name + "." + suffix,
		host:                d.host,
		tags:                d.tags,
		originID:            d.originID,
		unit:                d.unit,
		originProduct:       d.originProduct,
		originSubProduct:    d.originSubProduct,
		originProductDetail: d.originProductDetail,
	}
}

// WithoutUnit creates a new dimensions struct with the unit cleared.
func (d *Dimensions) WithoutUnit() *Dimensions {
	newDims := *d
	newDims.unit = ""
	return &newDims
}

// String returns a key identifying the series: name, host and originID, then the sorted tags,
// each prefixed with its uvarint length. The prefixes make the encoding injective over
// (name, host, originID, tag multiset) for any field contents; tag order does not matter.
func (d *Dimensions) String() string {
	// Sort a copy, since d.tags may be shared; up to len(buf) tags stay on the stack.
	var buf [16]string
	tags := append(buf[:0], d.tags...)
	slices.Sort(tags)

	size := lenPrefixedSize(d.name) + lenPrefixedSize(d.host) + lenPrefixedSize(d.originID)
	for _, tag := range tags {
		size += lenPrefixedSize(tag)
	}

	var b strings.Builder
	b.Grow(size)
	writeLenPrefixed(&b, d.name)
	writeLenPrefixed(&b, d.host)
	writeLenPrefixed(&b, d.originID)
	for _, tag := range tags {
		writeLenPrefixed(&b, tag)
	}
	return b.String()
}

// lenPrefixedSize is the number of bytes writeLenPrefixed writes for s.
func lenPrefixedSize(s string) int {
	// A uvarint takes one byte per 7 bits of the value, and one byte for 0.
	return (bits.Len64(uint64(len(s))|1)+6)/7 + len(s)
}

// writeLenPrefixed writes len(s) as a uvarint, then s.
func writeLenPrefixed(b *strings.Builder, s string) {
	// 7 bits per byte, low group first; a clear high bit ends the length.
	n := uint64(len(s))
	for ; n >= 0x80; n >>= 7 {
		b.WriteByte(byte(n) | 0x80)
	}
	b.WriteByte(byte(n))
	b.WriteString(s)
}
