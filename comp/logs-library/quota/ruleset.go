// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package quota enforces log quotas delivered over Remote Config in the logs pipeline.
package quota

import (
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// ruleSet is the live quotas, their index and the earliest of their deadlines.
type ruleSet struct {
	*index
	quotas     []*quota
	hostname   string
	hostTags   []string
	nextExpiry time.Time
	// gen tells rule sets apart for the tag snapshots that cache their named tags.
	gen uint64
}

var ruleSetGen atomic.Uint64

func newRuleSet(quotas []*quota, now time.Time, hostname string, hostTags []string) *ruleSet {
	rs := &ruleSet{hostname: hostname, hostTags: hostTags, gen: ruleSetGen.Add(1)}
	for _, q := range quotas {
		if q.expired(now) {
			continue
		}
		rs.quotas = append(rs.quotas, q)
		if rs.nextExpiry.IsZero() || q.deadline.Before(rs.nextExpiry) {
			rs.nextExpiry = q.deadline
		}
	}
	rs.index = newIndex(rs.quotas, hostname, hostTags)
	return rs
}

// expire returns rs without the quotas expired by now, or rs itself if none did.
func (rs *ruleSet) expire(now time.Time) *ruleSet {
	if len(rs.quotas) == 0 || now.Before(rs.nextExpiry) {
		return rs
	}
	return newRuleSet(rs.quotas, now, rs.hostname, rs.hostTags)
}

func normalizeHostTags(tags []string) []string {
	norm := make([]string, 0, len(tags))
	for _, t := range tags {
		if t = strings.TrimSpace(t); t != "" {
			norm = append(norm, t)
		}
	}
	slices.Sort(norm)
	return slices.Compact(norm)
}
