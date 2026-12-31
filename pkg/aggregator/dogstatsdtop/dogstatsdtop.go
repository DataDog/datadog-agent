// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package dogstatsdtop summarizes a DogStatsD context dump by metric and tag cardinality.
package dogstatsdtop

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
)

// Counts holds per-metric context counts and unique tags.
type Counts struct {
	metrics map[string]*metric
	total   uint64
}

type metric struct {
	contexts uint64
	tags     map[string]struct{}
}

// record holds the fields of aggregator.ContextDebugRepr that the summary uses.
type record struct {
	Name       string
	MetricTags []string
}

// Read counts contexts and unique tags per metric from a JSON context dump.
func Read(r io.Reader) (*Counts, error) {
	c := &Counts{metrics: make(map[string]*metric)}
	dec := json.NewDecoder(r)
	for {
		var rec record
		if err := dec.Decode(&rec); err == io.EOF {
			return c, nil
		} else if err != nil {
			return nil, err
		}

		m := c.metrics[rec.Name]
		if m == nil {
			m = &metric{tags: make(map[string]struct{}, len(rec.MetricTags))}
			c.metrics[rec.Name] = m
		}
		m.contexts++
		c.total++
		for _, tag := range rec.MetricTags {
			m.tags[tag] = struct{}{}
		}
	}
}

// Options bounds a summary.
type Options struct {
	NumMetrics int
	NumTags    int
	// Strict truncates at exactly the limits instead of showing a single overflow item.
	Strict bool
}

// Summary lists the metrics with the most contexts.
type Summary struct {
	TotalContexts uint64     `json:"total_contexts"`
	TotalMetrics  int        `json:"total_metrics"`
	Metrics       []Metric   `json:"metrics"`
	OtherMetrics  *Remainder `json:"other_metrics,omitempty"`
}

// Metric is one metric name with its context count and tag key cardinalities.
type Metric struct {
	Name      string     `json:"name"`
	Contexts  uint64     `json:"contexts"`
	Tags      []Tag      `json:"tags"`
	OtherTags *Remainder `json:"other_tags,omitempty"`
}

// Tag is a tag key and its number of unique values.
type Tag struct {
	Key    string `json:"key"`
	Values uint64 `json:"values"`
}

// Remainder counts the items left out of a summary and their summed values.
type Remainder struct {
	Count int    `json:"count"`
	Total uint64 `json:"total"`
}

// Summarize orders metrics by context count and tag keys by unique values, descending.
func (c *Counts) Summarize(opts Options) Summary {
	names := sortedKeys(c.metrics, func(m *metric) uint64 { return m.contexts })
	top, rest := split(names, opts.NumMetrics, opts.Strict)

	s := Summary{
		TotalContexts: c.total,
		TotalMetrics:  len(names),
		Metrics:       make([]Metric, 0, len(top)),
	}
	for _, name := range top {
		s.Metrics = append(s.Metrics, summarizeMetric(name, c.metrics[name], opts))
	}
	if len(rest) > 0 {
		r := &Remainder{Count: len(rest)}
		for _, name := range rest {
			r.Total += c.metrics[name].contexts
		}
		s.OtherMetrics = r
	}
	return s
}

func summarizeMetric(name string, m *metric, opts Options) Metric {
	values := make(map[string]uint64)
	for tag := range m.tags {
		k, _, _ := strings.Cut(tag, ":")
		values[k]++
	}

	keys := sortedKeys(values, func(n uint64) uint64 { return n })
	top, rest := split(keys, opts.NumTags, opts.Strict)

	out := Metric{Name: name, Contexts: m.contexts, Tags: make([]Tag, 0, len(top))}
	for _, k := range top {
		out.Tags = append(out.Tags, Tag{Key: k, Values: values[k]})
	}
	if len(rest) > 0 {
		r := &Remainder{Count: len(rest)}
		for _, k := range rest {
			r.Total += values[k]
		}
		out.OtherTags = r
	}
	return out
}

func sortedKeys[V any](m map[string]V, count func(V) uint64) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := count(m[keys[i]]), count(m[keys[j]])
		if a == b {
			return keys[i] < keys[j]
		}
		return a > b
	})
	return keys
}

func split(keys []string, limit int, strict bool) (top, rest []string) {
	over := limit + 1
	if strict {
		over = limit
	}
	if len(keys) > over {
		return keys[:limit], keys[limit:]
	}
	return keys, nil
}

// WriteText writes the summary in the `agent dogstatsd top` table format.
func (s Summary) WriteText(w io.Writer) {
	fmt.Fprintf(w, " % 10s\t%s\t(%s)\n", "Contexts", "Metric name", "number of unique values for each tag")
	for _, m := range s.Metrics {
		fmt.Fprintf(w, " % 10d\t%s\t(", m.Contexts, m.Name)
		for i, t := range m.Tags {
			if i > 0 {
				fmt.Fprint(w, ", ")
			}
			fmt.Fprintf(w, "%d %s", t.Values, t.Key)
		}
		if m.OtherTags != nil {
			if len(m.Tags) > 0 {
				fmt.Fprint(w, ", ")
			}
			fmt.Fprintf(w, "%d values in %d other tags", m.OtherTags.Total, m.OtherTags.Count)
		}
		fmt.Fprintln(w, ")")
	}
	if s.OtherMetrics != nil {
		fmt.Fprintf(w, " % 10d\t(other %d metrics)\n", s.OtherMetrics.Total, s.OtherMetrics.Count)
	}
}
