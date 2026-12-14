// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package stream

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"
)

// FuzzReader checks that decoding never panics, and that a reused Reader
// decodes each message like a new one.
func FuzzReader(f *testing.F) {
	full := encode(f, fullMetricData(), fullTaggerTagRefs())
	minimal := encode(f, minimalMetricData(), nil)
	series := encode(f, seriesMetricData(), nil)
	f.Add(full, minimal)
	f.Add(minimal, series)
	f.Add(series, full)
	f.Add([]byte{}, full)

	f.Fuzz(func(t *testing.T, a, b []byte) {
		var reused Reader
		for _, data := range [][]byte{a, b} {
			var fresh Reader
			want, wantErr := decodeAll(&fresh, data)
			got, gotErr := decodeAll(&reused, data)
			require.Equal(t, wantErr, gotErr)
			// formatted, so that NaN values compare equal
			require.Equal(t, fmt.Sprintf("%#v", want), fmt.Sprintf("%#v", got))
		}
	})
}

// decodeAll decodes data with r, calling every accessor, and returns the
// metrics and the error that stopped decoding.
func decodeAll(r *Reader, data []byte) ([]metric, string) {
	if err := load(r, data); err != nil {
		return nil, err.Error()
	}
	var metrics []metric
	for r.NextMetric() {
		metrics = append(metrics, snapshot(r))
		for _, ref := range []uint32{r.ClientTagsRef(), r.TaggerTagsRef()} {
			for _, id := range r.DictTagset(ref) {
				_ = r.DictTag(id)
			}
		}
		_ = r.DictName(r.NameRef())
		_ = r.DictResources(r.ResourcesRef())
		_ = r.DictSourceTypeName(r.SourceTypeNameRef())
	}
	if err := r.Err(); err != nil {
		return metrics, err.Error()
	}
	return metrics, ""
}

// FuzzWriter checks that random metrics written in chunks of a random size
// read back unchanged.
func FuzzWriter(f *testing.F) {
	f.Add(uint64(1), uint8(10), uint16(256))
	f.Add(uint64(2), uint8(200), uint16(64))
	f.Add(uint64(3), uint8(50), uint16(0))

	f.Fuzz(func(t *testing.T, seed uint64, n uint8, maxSize uint16) {
		rng := rand.New(rand.NewPCG(seed, uint64(n)))
		ms := randMetrics(rng, int(n))
		size := int(maxSize) + 1
		data, ok, tooLarge := writeAllCount(t, ms, size)
		checkOutput(t, data, ok, size, tooLarge == 0)
	})
}
