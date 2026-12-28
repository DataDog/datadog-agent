// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

package configsyncimpl

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/pkg/config/create"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
)

func TestRunWithChan(t *testing.T) {
	// Windows CI runners can stall for more than a second, so allow plenty of time.
	// The checks return as soon as they pass.
	const maxWait = 5 * time.Second

	t.Run("success", func(t *testing.T) {
		var called bool
		handler := func(w http.ResponseWriter, _ *http.Request) {
			called = true
			w.Write([]byte(`{"key1": "value1", "key2": "value2", "key3": "value3", "key4": "value4"}`))
		}

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		cs := makeConfigSyncWithServer(t, ctx, handler)

		cs.Config.Set("key0", "value0", pkgconfigmodel.SourceFile)
		cs.Config.Set("key1", "value1", pkgconfigmodel.SourceFile)
		cs.Config.Set("key2", "not-value2", pkgconfigmodel.SourceFile)
		cs.Config.Set("key4", "set-with-cli", pkgconfigmodel.SourceCLI)

		ch := make(chan time.Time, 1)
		ch <- time.Now()
		done := make(chan struct{})
		go func() {
			defer close(done)
			cs.runWithChan(ch)
		}()

		require.EventuallyWithT(t, func(t *assert.CollectT) {
			assertConfigIsSet(t, cs.Config, "key1", "value1")
			assertConfigIsSet(t, cs.Config, "key2", "value2")
			assertConfigIsSet(t, cs.Config, "key3", "value3")
		}, maxWait, 10*time.Millisecond)

		// Wait for runWithChan to return so that the whole update has been applied.
		cancel()
		<-done

		require.True(t, called)

		assert.Equal(t, "value0", cs.Config.GetString("key0"))
		assertConfigIsSet(t, cs.Config, "key1", "value1")
		assertConfigIsSet(t, cs.Config, "key2", "value2")
		assertConfigIsSet(t, cs.Config, "key3", "value3")
		assert.Equal(t, "set-with-cli", cs.Config.GetString("key4"))
	})

	t.Run("eventual success", func(t *testing.T) {
		const errnums = 3
		callnb := atomic.NewInt32(0)
		handler := func(w http.ResponseWriter, _ *http.Request) {
			nb := callnb.Inc()
			if nb <= errnums {
				w.WriteHeader(http.StatusInternalServerError)
			} else {
				w.Write([]byte(`{"key1": "value1"}`))
			}
		}

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		cs := makeConfigSyncWithServer(t, ctx, handler)

		cs.Config.Set("key1", "not-value1", pkgconfigmodel.SourceFile)

		ch := make(chan time.Time, 1)
		go cs.runWithChan(ch)

		for i := 1; i <= errnums; i++ {
			ch <- time.Now()
			require.EventuallyWithT(t, func(t *assert.CollectT) {
				assert.EqualValues(t, i, callnb.Load())
				assert.Equal(t, "not-value1", cs.Config.GetString("key1"))
			}, maxWait, 10*time.Millisecond)
		}

		ch <- time.Now()
		require.EventuallyWithT(t, func(t *assert.CollectT) {
			assert.EqualValues(t, errnums+1, callnb.Load())
			assertConfigIsSet(t, cs.Config, "key1", "value1")
		}, maxWait, 10*time.Millisecond)
	})
}

func TestRunWithInterval(t *testing.T) {
	// Legitimate use for NewConfig case where we want to have 2 independent config object mimicing 2 process communicating
	configCore := create.NewConfig("test")
	configCore.SetTestOnlyDynamicSchema(true)
	configCore.Set("api_key", "api_key_core1", pkgconfigmodel.SourceFile)

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		key := configCore.GetString("api_key")
		w.Write([]byte(fmt.Sprintf(`{"api_key": "%s"}`, key)))
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs := makeConfigSyncWithServer(t, ctx, handler)
	t.Setenv("api_key", "api_key_remote")

	refreshInterval := time.Millisecond * 200
	maxWaitInterval := 5 * refreshInterval

	t.Log("Starting config server")
	go cs.runWithInterval(refreshInterval)

	t.Log("Waiting for the first config sync")
	require.EventuallyWithT(t, func(t *assert.CollectT) {
		assertConfigIsSet(t, cs.Config, "api_key", "api_key_core1")
	}, maxWaitInterval, refreshInterval)

	t.Log("Updating api_key in the core config")
	configCore.Set("api_key", "api_key_core2", pkgconfigmodel.SourceAgentRuntime)
	t.Log("Waiting for the next config sync")
	require.EventuallyWithT(t, func(t *assert.CollectT) {
		assertConfigIsSet(t, cs.Config, "api_key", "api_key_core2")
	}, maxWaitInterval, refreshInterval)
}

// TestRunWithIntervalFiresOnUpdateForAPIKey pins the contract the Datadog OTel
// extension's API-key bridge depends on: when configsync pulls a rotated api_key from
// the core Agent, the write must reach subscribers registered through Config.OnUpdate.
//
// The forwarder's domain resolver already relies on this (see
// comp/forwarder/defaultforwarder/resolver.OnUpdateConfig), but nothing asserted it, so a
// change to how configsync writes could silently break rotation for every subscriber.
func TestRunWithIntervalFiresOnUpdateForAPIKey(t *testing.T) {
	// Two independent config objects, mimicking the core Agent and the otel-agent.
	configCore := create.NewConfig("test")
	configCore.SetTestOnlyDynamicSchema(true)
	configCore.Set("api_key", "api_key_core1", pkgconfigmodel.SourceFile)

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(fmt.Sprintf(`{"api_key": "%s"}`, configCore.GetString("api_key"))))
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cs := makeConfigSyncWithServer(t, ctx, handler)

	var (
		mu       sync.Mutex
		observed []string
	)
	cs.Config.OnUpdate(func(setting string, _ pkgconfigmodel.Source, _, newValue any, _ uint64, _ pkgconfigmodel.Source) {
		if setting != "api_key" {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		observed = append(observed, fmt.Sprintf("%v", newValue))
	})

	refreshInterval := time.Millisecond * 200
	maxWaitInterval := 5 * refreshInterval

	go cs.runWithInterval(refreshInterval)

	require.EventuallyWithT(t, func(t *assert.CollectT) {
		assertConfigIsSet(t, cs.Config, "api_key", "api_key_core1")
	}, maxWaitInterval, refreshInterval)

	configCore.Set("api_key", "api_key_core2", pkgconfigmodel.SourceAgentRuntime)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		mu.Lock()
		defer mu.Unlock()
		assert.Contains(c, observed, "api_key_core2",
			"configsync must notify OnUpdate subscribers when it rotates api_key")
	}, maxWaitInterval, refreshInterval)

	// And the notification must carry the value that actually landed in the config.
	assertConfigIsSet(t, cs.Config, "api_key", "api_key_core2")
}
