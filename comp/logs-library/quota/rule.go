// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package quota

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

type snapshot struct {
	Quotas *[]json.RawMessage `json:"quotas"`
}

type entry struct {
	ID            string  `json:"id"`
	TagScopeQuery *string `json:"tag_scope_query"`
	ExpiresAt     int64   `json:"expires_at"`
}

// quota drops every log matching its expression until its deadline.
type quota struct {
	id       string
	expr     *expr // nil for the empty scope, which matches every log
	scope    string
	index    int
	deadline time.Time
	stats    *quotaStats
}

type rejectedQuota struct {
	index int
	id    string
	scope string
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
			r := rejectedQuota{index: i, id: e.ID, err: fmt.Errorf("quotas[%d]: %w", i, err)}
			if e.TagScopeQuery != nil {
				r.scope = *e.TagScopeQuery
			}
			rejected = append(rejected, r)
			continue
		}
		q.index = i
		quotas = append(quotas, q)
	}
	return quotas, rejected, nil
}

func parseEntry(e entry) (*quota, error) {
	if e.ID == "" {
		return nil, errors.New("missing id")
	}
	if e.ExpiresAt <= 0 {
		return nil, errors.New("missing expires_at")
	}
	if e.TagScopeQuery == nil {
		return nil, errors.New("missing tag_scope_query")
	}
	q := &quota{id: e.ID, deadline: time.Unix(e.ExpiresAt, 0)}
	if *e.TagScopeQuery == "" {
		q.scope = "*"
		return q, nil
	}
	filters, err := parseScope(*e.TagScopeQuery)
	if err != nil {
		return nil, fmt.Errorf("%q: %w", *e.TagScopeQuery, err)
	}
	q.scope = strings.Join(filters, " AND ")
	q.expr = newExpr(filters)
	return q, nil
}

func (q *quota) expired(now time.Time) bool {
	return !now.Before(q.deadline)
}

// retainedTag reports whether f keeps t in the transport tags. Payload attributes are matched separately.
func retainedTag(f sources.TagFilter, t string) bool {
	if f == nil {
		return true
	}
	key, value, ok := strings.Cut(t, ":")
	return !ok || f.RetainsTag(key, value)
}
