// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sources

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
)

func TestReplaceableSourceOnReplace(t *testing.T) {
	t.Run("nil callback returns no-op unsubscribe", func(t *testing.T) {
		src := NewReplaceableSource(NewLogSource("app", &config.LogsConfig{Service: "a"}))
		unsub := src.OnReplace(nil)
		unsub()
		unsub()
		src.Replace(NewLogSource("app", &config.LogsConfig{Service: "b"}))
		assert.Equal(t, "b", src.Config().Service)
	})

	t.Run("callbacks observe updated source and idempotent unsubscribe stops delivery", func(t *testing.T) {
		initial := NewLogSource("app", &config.LogsConfig{Service: "a"})
		next1 := NewLogSource("app", &config.LogsConfig{Service: "b"})
		next2 := NewLogSource("app", &config.LogsConfig{Service: "c"})
		src := NewReplaceableSource(initial)

		var seen1 []string
		var seen2 []string
		unsub1 := src.OnReplace(func() {
			seen1 = append(seen1, src.Config().Service)
			assert.Same(t, src.UnderlyingSource(), next1)
		})
		unsub2 := src.OnReplace(func() {
			seen2 = append(seen2, src.UnderlyingSource().Config.Service)
		})

		src.Replace(next1)
		assert.Equal(t, []string{"b"}, seen1)
		assert.Equal(t, []string{"b"}, seen2)

		unsub1()
		unsub1()
		src.Replace(next2)
		assert.Equal(t, []string{"b"}, seen1)
		assert.Equal(t, []string{"b", "c"}, seen2)

		unsub2()
		src.Replace(initial)
		assert.Equal(t, []string{"b"}, seen1)
		assert.Equal(t, []string{"b", "c"}, seen2)
	})

	t.Run("callback can register or unsubscribe during Replace without deadlock", func(t *testing.T) {
		src := NewReplaceableSource(NewLogSource("app", &config.LogsConfig{Service: "a"}))
		var count int
		var unsub func()
		unsub = src.OnReplace(func() {
			count++
			unsub()
		})

		src.Replace(NewLogSource("app", &config.LogsConfig{Service: "b"}))
		src.Replace(NewLogSource("app", &config.LogsConfig{Service: "c"}))
		assert.Equal(t, 1, count)
	})

	t.Run("concurrent Replace, OnReplace, and unsubscribe", func(t *testing.T) {
		src := NewReplaceableSource(NewLogSource("app", &config.LogsConfig{Service: "init"}))
		var calls atomic.Int64
		var wg sync.WaitGroup

		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 100 {
					s := NewLogSource("app", &config.LogsConfig{Service: "svc"})
					src.Replace(s)
				}
			}()
		}

		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 100 {
					unsub := src.OnReplace(func() {
						_ = src.Config()
						_ = src.UnderlyingSource()
						calls.Add(1)
					})
					unsub()
					unsub()
				}
			}()
		}

		wg.Wait()

		// All temporary callbacks were unsubscribed, so a final Replace invokes none.
		before := calls.Load()
		src.Replace(NewLogSource("app", &config.LogsConfig{Service: "final"}))
		assert.Equal(t, before, calls.Load())
		assert.Equal(t, "final", src.Config().Service)
	})
}
