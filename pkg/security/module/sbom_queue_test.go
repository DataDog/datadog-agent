// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package module

import (
	"fmt"
	"slices"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
)

// report returns a usage report of the container id, or of the host for "",
// which at tells apart from the other reports of the workload.
func report(id string, at int64) *usage.Report {
	r := &usage.Report{ObservedSince: at, KeyKind: usage.KeyHost}
	if id != "" {
		r.KeyKind, r.ContainerIDs = usage.KeyContainer, []string{id}
	}
	return r
}

// queued returns the workloads and the ObservedSince of the reports q holds,
// which the tests use to tell reports apart.
func queued(q *sbomQueue) []string {
	var got []string
	for _, r := range q.take() {
		got = append(got, fmt.Sprintf("%s@%d", sbom.UsageKeyOf(r).ID, r.ObservedSince))
	}
	return got
}

func TestSBOMQueueKeepsLatestReport(t *testing.T) {
	q := newSBOMQueue(10, usageQueueKeys)
	q.push(report("a", 1))
	q.push(report("", 1))
	q.push(report("a", 2))

	if got, want := queued(q), []string{"@1", "a@2"}; !slices.Equal(got, want) {
		t.Errorf("queued = %v, want %v", got, want)
	}
	if got := queued(q); len(got) != 0 {
		t.Errorf("queued after take = %v, want none", got)
	}
}

func TestSBOMQueueDropsOldest(t *testing.T) {
	q := newSBOMQueue(2, usageQueueKeys)
	if q.push(report("a", 1)) != 0 || q.push(report("b", 1)) != 0 {
		t.Errorf("a report was dropped below the size of the queue")
	}
	if dropped := q.push(report("c", 1)); dropped != 1 {
		t.Errorf("%d reports dropped above the size of the queue, want 1", dropped)
	}

	if got, want := queued(q), []string{"b@1", "c@1"}; !slices.Equal(got, want) {
		t.Errorf("queued = %v, want %v", got, want)
	}
}

// TestSBOMQueueBoundsKeys checks that the oldest reports go to keep the keys of
// the queue within its bound, and that a report alone stays whatever its keys.
func TestSBOMQueueBoundsKeys(t *testing.T) {
	q := newSBOMQueue(10, 3)
	withKeys := func(id string, keys ...uint64) *usage.Report {
		r := report(id, 1)
		r.Keys, r.LastSeen, r.Flags = keys, make([]int64, len(keys)), make([]uint8, len(keys))
		return r
	}
	if dropped := q.push(withKeys("a", 1, 2)); dropped != 0 {
		t.Errorf("%d reports dropped below the bound", dropped)
	}
	if dropped := q.push(withKeys("b", 3, 4)); dropped != 1 {
		t.Errorf("%d reports dropped above the bound of keys, want 1", dropped)
	}
	if dropped := q.push(withKeys("c", 5, 6, 7, 8)); dropped != 1 {
		t.Errorf("%d reports dropped for a report past the bound alone, want 1", dropped)
	}
	if got, want := queued(q), []string{"c@1"}; !slices.Equal(got, want) {
		t.Errorf("queued = %v, want %v", got, want)
	}
}

func TestSBOMQueueSignals(t *testing.T) {
	q := newSBOMQueue(10, usageQueueKeys)
	q.push(report("a", 1))
	q.push(report("b", 1))

	select {
	case <-q.ready:
	default:
		t.Fatalf("no signal for a queued report")
	}
	select {
	case <-q.ready:
		t.Errorf("one signal per push, want one for all the reports waiting")
	default:
	}
}

func TestSBOMStreamsBroadcast(t *testing.T) {
	s := newSBOMStreams(10, usageQueueKeys)
	first, second := s.subscribe(), s.subscribe()
	if dropped := s.push(report("a", 1)); dropped != 0 {
		t.Errorf("push dropped %d reports below the size of the queues", dropped)
	}

	for name, q := range map[string]*sbomQueue{"first": first, "second": second} {
		if got, want := queued(q), []string{"a@1"}; !slices.Equal(got, want) {
			t.Errorf("%s stream: queued = %v, want %v", name, got, want)
		}
	}
}

func TestSBOMStreamsKeepReportsForNextStream(t *testing.T) {
	s := newSBOMStreams(10, usageQueueKeys)
	s.push(report("a", 1))

	if got, want := queued(s.subscribe()), []string{"a@1"}; !slices.Equal(got, want) {
		t.Errorf("queued = %v, want %v", got, want)
	}
	if got := queued(s.subscribe()); len(got) != 0 {
		t.Errorf("second stream: queued = %v, want none", got)
	}
}

// TestSBOMStreamsLeaveReportsForNextStream checks that the reports a stream
// leaves wait for the next stream, another stream open or not, behind the
// newer reports of the same workloads.
func TestSBOMStreamsLeaveReportsForNextStream(t *testing.T) {
	s := newSBOMStreams(10, usageQueueKeys)
	first, second := s.subscribe(), s.subscribe()
	s.push(report("a", 1))
	s.push(report("b", 1))

	if dropped := s.unsubscribe(first, nil); dropped != 0 {
		t.Errorf("unsubscribe dropped %d reports with a stream open", dropped)
	}
	unsent := second.take()
	s.push(report("b", 2))
	if dropped := s.unsubscribe(second, unsent); dropped != 0 {
		t.Errorf("unsubscribe dropped %d reports below the size of the queue", dropped)
	}

	if got, want := queued(s.subscribe()), []string{"a@1", "b@2"}; !slices.Equal(got, want) {
		t.Errorf("next stream: queued = %v, want %v", got, want)
	}
}

// TestSBOMQueueKeysByKind checks that the reports of an image and of a
// container keep their places, whatever their IDs.
func TestSBOMQueueKeysByKind(t *testing.T) {
	q := newSBOMQueue(10, usageQueueKeys)
	q.push(report("x", 1))
	q.push(&usage.Report{ObservedSince: 2, KeyKind: usage.KeyImage, ImageID: "x"})

	if got := q.take(); len(got) != 2 {
		t.Errorf("queued %d reports, want those of the image and of the container", len(got))
	}
}
