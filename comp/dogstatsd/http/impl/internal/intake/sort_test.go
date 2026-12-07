// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package intake

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/stream"
)

func TestCompareResources(t *testing.T) {
	host := func(name string) stream.Resource { return stream.Resource{Type: "host", Name: name} }
	require.Zero(t, compareResources(nil, nil))
	require.Negative(t, compareResources(nil, []stream.Resource{host("a")}))
	require.Negative(t, compareResources([]stream.Resource{host("zz"), host("zz")}, []stream.Resource{host("a"), host("a"), host("a")}))
	require.Negative(t, compareResources([]stream.Resource{{Type: "db", Name: "zz"}}, []stream.Resource{host("a")}))
	require.Negative(t, compareResources([]stream.Resource{host("b")}, []stream.Resource{host("aa")}))
	require.Zero(t, compareResources([]stream.Resource{host("a"), host("b")}, []stream.Resource{host("a"), host("b")}))
}

// values returns the value refs of headers, which identify them.
func values(headers []entryHeader) []uint32 {
	var vs []uint32
	for _, h := range headers {
		vs = append(vs, h.value)
	}
	return vs
}

func TestSortEntries(t *testing.T) {
	// orders by index; tagsets 0 and 2 are equal
	tagsets := []uint32{1, 0, 1}
	resources := []uint32{0, 1}
	names := []uint32{2, 0, 1}
	headers := []entryHeader{
		{value: 1, tagset: 0, resourcesRef: 0, nameRef: 0},
		{value: 2, tagset: 1, resourcesRef: 1, nameRef: 0},
		{value: 3, tagset: 1, resourcesRef: 0, nameRef: 0},
		{value: 4, tagset: 1, resourcesRef: 0, nameRef: 1},
		{value: 5, tagset: 2, resourcesRef: 0, nameRef: 0},
		{value: 6, tagset: 0, resourcesRef: 0, nameRef: 2},
		// a first name, after resources
		{value: 7, tagset: 1, resourcesRef: 1, nameRef: 1},
	}
	sortEntries(headers, tagsets, resources, names)
	vs := values(headers)
	require.Equal(t, []uint32{4, 3, 7, 2, 6}, vs[:5])
	// equal entries
	require.ElementsMatch(t, []uint32{1, 5}, vs[5:])
}
