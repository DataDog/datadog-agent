// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package rules holds rules related files
package rules

import (
	"strconv"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/parser"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

func TestIteratorCache(t *testing.T) {
	event := model.NewFakeEvent()

	event.Exec = model.ExecEvent{
		Process: &model.Process{
			FileEvent: model.FileEvent{
				FileFields: model.FileFields{
					UID: 22,
				},
			},
		},
	}
	event.ProcessContext = &model.ProcessContext{
		Ancestor: &model.ProcessCacheEntry{
			ProcessContext: model.ProcessContext{
				Process: model.Process{
					PIDContext: model.PIDContext{
						Pid:  111,
						PPid: 111,
					},
				},
			},
		},
	}

	evalRule, err := eval.NewRule("test", `exec.file.uid == 22 && process.ancestors.pid == 111 && process.ancestors.ppid == 111`, parser.NewParsingContext(false), &eval.Opts{})
	if err != nil {
		t.Error(err)
	}

	rule := &Rule{
		Rule: evalRule,
	}

	err = rule.GenEvaluator(&model.Model{})
	if err != nil {
		t.Error(err)
	}

	ctx := eval.NewContext(event)

	rule.Eval(ctx)

	if len(ctx.IteratorCountCache) != 1 || ctx.IteratorCountCache["BaseEvent.ProcessContext.Ancestor"] != 1 {
		t.Errorf("wrong iterator cache entries: %+v", ctx.IteratorCountCache)
	}
}

// newAncestorChain returns a chain of depth entries; entry i has pid 1000+i and ppid 1000+i+1
func newAncestorChain(depth int) []*model.ProcessCacheEntry {
	entries := make([]*model.ProcessCacheEntry, depth)
	for i := range entries {
		entries[i] = &model.ProcessCacheEntry{}
		entries[i].Pid = uint32(1000 + i)
		entries[i].PPid = uint32(1000 + i + 1)
		if i > 0 {
			entries[i-1].Ancestor = entries[i]
		}
	}
	return entries
}

func newRegisterTestEvent(chain []*model.ProcessCacheEntry) *model.Event {
	event := model.NewFakeEvent()
	event.Exec = model.ExecEvent{Process: &model.Process{}}
	event.ProcessContext = &model.ProcessContext{Ancestor: chain[0]}
	return event
}

func newRegisterTestRule(t testing.TB, expr string) *Rule {
	evalRule, err := eval.NewRule("test", expr, parser.NewParsingContext(false), &eval.Opts{})
	if err != nil {
		t.Fatal(err)
	}
	rule := &Rule{Rule: evalRule}
	if err := rule.GenEvaluator(&model.Model{}); err != nil {
		t.Fatal(err)
	}
	return rule
}

func TestIteratorRegisterDeepAncestors(t *testing.T) {
	chain := newAncestorChain(250)
	chain[180].Pid = 5000
	chain[190].PPid = 6000
	chain[200].Pid, chain[200].PPid = 7000, 7001

	tests := []struct {
		name     string
		expr     string
		expected bool
	}{
		{"match at depth 200", `exec.file.uid == 0 && process.ancestors[A].pid == 7000`, true},
		{"match at last entry", `exec.file.uid == 0 && process.ancestors[A].pid == 1249`, true},
		{"two fields on the same entry", `exec.file.uid == 0 && process.ancestors[A].pid == 7000 && process.ancestors[A].ppid == 7001`, true},
		{"two fields on different entries", `exec.file.uid == 0 && process.ancestors[A].pid == 5000 && process.ancestors[A].ppid == 6000`, false},
		{"no match", `exec.file.uid == 0 && process.ancestors[A].pid == 1250`, false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rule := newRegisterTestRule(t, test.expr)
			ctx := eval.NewContext(newRegisterTestEvent(chain))
			if got := rule.Eval(ctx); got != test.expected {
				t.Errorf("expected %t, got %t", test.expected, got)
			}
		})
	}
}

func TestIteratorRegisterCacheScope(t *testing.T) {
	rule := newRegisterTestRule(t, `exec.file.uid == 0 && process.ancestors[A].pid == 1003`)

	t.Run("cleared after evaluation", func(t *testing.T) {
		ctx := eval.NewContext(newRegisterTestEvent(newAncestorChain(10)))
		if !rule.Eval(ctx) {
			t.Fatal("expected a match")
		}
		if len(ctx.RegisterCache) != 0 {
			t.Errorf("register cache not cleared: %+v", ctx.RegisterCache)
		}
	})

	t.Run("prior entry ignored", func(t *testing.T) {
		other := newAncestorChain(10)
		for _, entry := range other {
			entry.Pid += 100
		}

		ctx := eval.NewContext(newRegisterTestEvent(newAncestorChain(10)))
		ctx.RegisterCache["A"] = &eval.RegisterCacheEntry{Pos: 0, Value: other[0]}
		if !rule.Eval(ctx) {
			t.Error("expected a match")
		}
	})
}

func BenchmarkIteratorRegisterAncestors(b *testing.B) {
	rule := newRegisterTestRule(b, `exec.file.uid == 0 && process.ancestors[A].pid == 1`)
	for _, depth := range []int{100, 1000} {
		b.Run(strconv.Itoa(depth), func(b *testing.B) {
			event := newRegisterTestEvent(newAncestorChain(depth))
			ctx := eval.NewContext(event)
			b.ReportAllocs()
			for b.Loop() {
				ctx.Reset()
				ctx.SetEvent(event)
				if rule.Eval(ctx) {
					b.Fatal("unexpected match")
				}
			}
		})
	}
}
