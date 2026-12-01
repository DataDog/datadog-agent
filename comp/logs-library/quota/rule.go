// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package quota

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/comp/logs-library/tagfilter"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

type snapshot struct {
	Quotas *[]json.RawMessage `json:"quotas"`
}

type entry struct {
	Tags      *[]string `json:"tags"`
	ExpiresAt int64     `json:"expires_at"`
}

// quota drops every log carrying all of its lowercase tags, or matching its expression, ignoring ASCII case, until its deadline.
type quota struct {
	tags     []string
	expr     *expr // nil for quotas made only of plain tags
	key      string
	index    int
	deadline time.Time
	stats    *quotaStats
}

type rejectedQuota struct {
	index int
	key   string
	err   error
}

// parseSnapshot returns the valid quotas and the rejected ones, or an error if the config is unreadable.
func parseSnapshot(raw []byte) ([]*quota, []rejectedQuota, error) {
	var s snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, nil, fmt.Errorf("invalid json: %w", err)
	}
	if s.Quotas == nil {
		return nil, nil, errors.New("missing quotas")
	}
	quotas := make([]*quota, 0, len(*s.Quotas))
	var rejected []rejectedQuota
	for i, raw := range *s.Quotas {
		var e entry
		err := json.Unmarshal(raw, &e)
		var q *quota
		if err == nil {
			q, err = parseEntry(e)
		}
		if err != nil {
			var key string
			if e.Tags != nil {
				key = strings.Join(*e.Tags, ",")
			}
			rejected = append(rejected, rejectedQuota{index: i, key: key, err: fmt.Errorf("quotas[%d]: %w", i, err)})
			continue
		}
		q.index = i
		quotas = append(quotas, q)
	}
	return quotas, rejected, nil
}

func parseEntry(e entry) (*quota, error) {
	if e.ExpiresAt <= 0 {
		return nil, errors.New("missing expires_at")
	}
	if e.Tags == nil {
		return nil, errors.New("missing tags")
	}
	q := &quota{deadline: time.Unix(e.ExpiresAt, 0)}
	if slices.ContainsFunc(*e.Tags, func(t string) bool { return t != "" && !isPlainElement(t) }) {
		x, err := compileExpr(*e.Tags)
		if err != nil {
			return nil, err
		}
		q.expr = x
		q.key = x.root.String()
		return q, nil
	}
	tags := make([]string, len(*e.Tags))
	for j, t := range *e.Tags {
		if t == "" {
			return nil, errors.New("empty tag")
		}
		if strings.ContainsAny(t, "*?") {
			return nil, fmt.Errorf("%q: %s", t, codeUnsupportedWildcard)
		}
		tags[j] = asciiLower(t)
	}
	slices.Sort(tags)
	q.tags = slices.Compact(tags)
	q.key = quotaKey(q.tags)
	return q, nil
}

func (q *quota) expired(now time.Time) bool {
	return !now.Before(q.deadline)
}

func hasTags(o *message.Origin, tags []string) bool {
	for _, t := range tags {
		if !o.HasTag(t) {
			return false
		}
	}
	return true
}

// retainedBy reports whether f keeps every tag, or its payload attribute, so a log carrying them all still matches.
func retainedBy(f sources.TagFilter, tags []string) bool {
	if f == nil {
		return true
	}
	for _, t := range tags {
		if key, value, ok := strings.Cut(t, ":"); ok && !f.RetainsTag(key, value) && !tagfilter.IsPayloadAttributeKey(key) {
			return false
		}
	}
	return true
}

func retainedTag(f sources.TagFilter, t string) bool {
	if f == nil {
		return true
	}
	key, value, ok := strings.Cut(t, ":")
	return !ok || f.RetainsTag(key, value) || tagfilter.IsPayloadAttributeKey(key)
}

// quotaKey identifies a quota in stats and telemetry.
func quotaKey(tags []string) string {
	if len(tags) == 0 {
		return "*"
	}
	return strings.Join(tags, ",")
}
