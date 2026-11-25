// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package module

import (
	"slices"
	"sync"

	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
)

// sbomQueue holds the latest unsent usage report of each workload, as each
// report is a full snapshot.
type sbomQueue struct {
	mu      sync.Mutex
	reports map[sbom.UsageKey]*usage.Report
	order   []sbom.UsageKey // workloads of reports, least recently pushed first
	size    int

	// ready holds a token while reports wait.
	ready chan struct{}
}

func newSBOMQueue(size int) *sbomQueue {
	return &sbomQueue{
		reports: make(map[sbom.UsageKey]*usage.Report),
		size:    size,
		ready:   make(chan struct{}, 1),
	}
}

// push queues report last, as the core agent keeps the last report of a
// workload, and reports whether it dropped the oldest report of another
// workload.
func (q *sbomQueue) push(report *usage.Report) bool {
	q.mu.Lock()
	dropped := q.add(report)
	q.mu.Unlock()
	q.signal()
	return dropped
}

// take returns the queued reports, oldest first, and empties the queue.
func (q *sbomQueue) take() []*usage.Report {
	q.mu.Lock()
	defer q.mu.Unlock()

	reports := make([]*usage.Report, 0, len(q.order))
	for _, key := range q.order {
		reports = append(reports, q.reports[key])
	}
	clear(q.reports)
	q.order = nil
	return reports
}

func (q *sbomQueue) add(report *usage.Report) (dropped bool) {
	key := sbom.UsageKeyOf(report)
	if _, ok := q.reports[key]; ok {
		q.reports[key] = report
		q.order = append(slices.DeleteFunc(q.order, func(o sbom.UsageKey) bool { return o == key }), key)
		return false
	}

	if len(q.order) >= q.size {
		delete(q.reports, q.order[0])
		q.order = q.order[1:]
		dropped = true
	}
	q.reports[key] = report
	q.order = append(q.order, key)
	return dropped
}

func (q *sbomQueue) signal() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

// sbomStreams hands each report to the queue of every open stream, as the
// core agent and a command that collects workloads, such as agent check, can
// stream at once. The reports that no stream got wait for the next one.
type sbomStreams struct {
	size int

	mu      sync.Mutex
	open    map[*sbomQueue]struct{} // the queue of each open stream
	pending *sbomQueue              // the reports for the next stream
}

func newSBOMStreams(size int) *sbomStreams {
	return &sbomStreams{
		size:    size,
		open:    make(map[*sbomQueue]struct{}),
		pending: newSBOMQueue(size),
	}
}

// push queues report for every open stream, or for the next one while none is
// open, and returns how many reports it dropped to make room.
func (s *sbomStreams) push(report *usage.Report) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.open) == 0 {
		return s.keep(report)
	}
	dropped := 0
	for q := range s.open {
		if q.push(report) {
			dropped++
		}
	}
	return dropped
}

// subscribe returns the queue of a stream that opens, with the reports that
// waited for it.
func (s *sbomStreams) subscribe() *sbomQueue {
	s.mu.Lock()
	defer s.mu.Unlock()
	q := newSBOMQueue(s.size)
	for _, report := range s.pending.take() {
		q.push(report)
	}
	s.open[q] = struct{}{}
	return q
}

// unsubscribe closes q, the queue of a stream that ended, which took unsent and
// failed to send them. The last stream to close leaves the reports it did not
// send for the next one. It returns how many reports it dropped to make room.
func (s *sbomStreams) unsubscribe(q *sbomQueue, unsent []*usage.Report) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.open, q)
	if len(s.open) > 0 {
		return 0
	}
	return s.keep(slices.Concat(unsent, q.take())...)
}

// keep queues reports, oldest first, for the next stream, and returns how many
// reports it dropped to make room. s.mu must be held.
func (s *sbomStreams) keep(reports ...*usage.Report) int {
	dropped := 0
	for _, report := range reports {
		if s.pending.push(report) {
			dropped++
		}
	}
	return dropped
}
