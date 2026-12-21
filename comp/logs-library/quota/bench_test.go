// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package quota

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/logs/message"
)

// BenchmarkCheck measures Check on a tailer with 26 tags and the message tag stream:stdout, through the tag snapshot
// and the fallback path. The agent's host tag is env:prod.
func BenchmarkCheck(b *testing.B) {
	static := make([]string, 26)
	for i := range static {
		static[i] = "key" + strconv.Itoa(i) + ":value"
	}
	many := func(n int, scope func(i string) string) [][]string {
		lists := make([][]string, n)
		for i := range lists {
			lists[i] = []string{scope(strconv.Itoa(i))}
		}
		return lists
	}
	for _, c := range []struct {
		name     string
		quotas   [][]string
		hostname string
	}{
		{"no quotas", nil, ""},
		{"plain hit", [][]string{{"key0:value", "stream:stdout"}}, ""},
		{"plain miss", [][]string{{"key0:value", "team:x"}}, ""},
		{"expression", [][]string{{"key0:value AND (team:x OR key1:value) AND NOT env:dev"}}, ""},
		// Every quota names the message's leaf: cover files them under team:qN instead.
		{"shared message leaf x1000", many(1000, func(i string) string { return "stream:stdout AND team:q" + i }), ""},
		{"host tag local", [][]string{{"env:prod", "key0:value"}}, ""},
		{"host tag remote", [][]string{{"env:prod", "key0:value"}}, "other"},
		{"500 quotas", many(500, func(i string) string { return "key0:value AND team:t" + i }), ""},
	} {
		now := time.Now()
		e := newTestEnforcer(&now)
		e.SetHostTags([]string{"env:prod"}, "h")
		if c.quotas != nil {
			require.NoError(b, e.Update(map[string][]byte{"c": snap(now.Add(time.Hour), c.quotas...)})["c"])
		}
		src := newTailer(nil, static, "")
		msgTags := []string{"stream:stdout"}
		msgs := []*message.Message{withHostname(src.msg(nil, msgTags), c.hostname), withHostname(src.fallbackMsg(nil, msgTags), c.hostname)}
		for i, msg := range msgs {
			b.Run(c.name+"/"+[]string{"snapshot", "fallback"}[i], func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					e.Check(msg)
				}
			})
		}
	}
}
