// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"slices"
	"testing"
)

func TestEventSubscriptions(t *testing.T) {
	for _, tt := range []struct {
		name      string
		requested []string
		localOnly bool
		want      []string
	}{
		{name: "rule evaluation", want: []string{"exec", "fork", "exit", "open", "create"}},
		{name: "local capture", localOnly: true, want: []string{"exec", "fork", "exit"}},
		{name: "explicit override", requested: []string{"rename", "unlink"}, want: []string{"rename", "unlink"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := eventSubscriptions(tt.requested, tt.localOnly); !slices.Equal(got, tt.want) {
				t.Fatalf("subscriptions = %v, want %v", got, tt.want)
			}
		})
	}
}
