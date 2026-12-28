// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

package configsyncimpl

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	configsync "github.com/DataDog/datadog-agent/comp/core/configsync/def"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewConfigSync(t *testing.T) {
	t.Run("enabled", func(t *testing.T) {
		deps := makeDeps(t)
		deps.Config.Set("agent_ipc.port", 1234, pkgconfigmodel.SourceFile)
		deps.Config.Set("agent_ipc.config_refresh_interval", 30, pkgconfigmodel.SourceFile)
		comp, err := NewComponent(deps)
		require.NoError(t, err)
		assert.True(t, comp.(configSync).enabled)
	})

	t.Run("disabled ipc port zero", func(t *testing.T) {
		deps := makeDeps(t)
		deps.Config.Set("agent_ipc.port", 0, pkgconfigmodel.SourceFile)
		comp, err := NewComponent(deps)
		require.NoError(t, err)
		assert.False(t, comp.(configSync).enabled)
	})

	t.Run("disabled config refresh interval zero", func(t *testing.T) {
		deps := makeDeps(t)
		deps.Config.Set("agent_ipc.config_refresh_interval", 0, pkgconfigmodel.SourceFile)
		comp, err := NewComponent(deps)
		require.NoError(t, err)
		assert.False(t, comp.(configSync).enabled)
	})
}

// TestNewConfigSyncOnInit checks that startup sync retries until the core agent answers,
// and that later refreshes still work after the startup deadline is canceled.
func TestNewConfigSyncOnInit(t *testing.T) {
	deps := makeDeps(t)
	ipcComp := ipcmock.New(t)
	var calls atomic.Int32
	server, serverURL := makeServer(t, ipcComp, func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) < 4 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"site":"datadoghq.com"}`))
	})
	t.Cleanup(server.Close)
	host, port, err := net.SplitHostPort(serverURL.Host)
	require.NoError(t, err)
	portNumber, err := strconv.Atoi(port)
	require.NoError(t, err)
	deps.Config.Set("agent_ipc.use_socket", false, pkgconfigmodel.SourceFile)
	deps.Config.Set("agent_ipc.host", host, pkgconfigmodel.SourceFile)
	deps.Config.Set("agent_ipc.port", portNumber, pkgconfigmodel.SourceFile)
	deps.Config.Set("agent_ipc.config_refresh_interval", 30, pkgconfigmodel.SourceFile)
	deps.IPCClient = ipcComp.GetClient()
	deps.SyncParams = configsync.NewParams(time.Second, true, time.Second)
	component, err := NewComponent(deps)
	require.NoError(t, err)
	assert.EqualValues(t, 4, calls.Load())
	assert.Equal(t, "datadoghq.com", deps.Config.GetString("site"))
	// Canceling the startup deadline must not cancel subsequent refreshes.
	cs := component.(configSync)
	require.NoError(t, cs.updater())
	assert.EqualValues(t, 5, calls.Load())
}

// TestSyncOnInit checks the startup retry timing, the deadline, and cancellation.
func TestSyncOnInit(t *testing.T) {
	t.Run("immediate success", func(t *testing.T) {
		calls := 0
		err := syncOnInit(context.Background(), func(context.Context) error {
			calls++
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 1, calls)
	})

	t.Run("zero timeout makes exactly one attempt", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 0)
		defer cancel()

		calls := 0
		err := syncOnInit(ctx, func(fetchCtx context.Context) error {
			calls++
			assert.NoError(t, fetchCtx.Err(), "first attempt must not use the expired context")
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 1, calls)

		calls = 0
		fetchErr := errors.New("connection refused")
		err = syncOnInit(ctx, func(fetchCtx context.Context) error {
			calls++
			assert.NoError(t, fetchCtx.Err(), "first attempt must not use the expired context")
			return fetchErr
		})
		require.ErrorIs(t, err, fetchErr)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 1, calls)
	})

	t.Run("core becomes available", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var attempts []time.Time
			err := syncOnInit(context.Background(), func(context.Context) error {
				attempts = append(attempts, time.Now())
				if len(attempts) < 4 {
					return errors.New("IPC socket does not exist")
				}
				return nil
			})
			require.NoError(t, err)
			require.Len(t, attempts, 4)
			// With jitter, the first wait is between half and 1.5 times the initial interval.
			firstWait := attempts[1].Sub(attempts[0])
			assert.GreaterOrEqual(t, firstWait, syncOnInitInitialInterval/2)
			assert.LessOrEqual(t, firstWait, syncOnInitInitialInterval*3/2)
		})
	})

	t.Run("persistent failure stops at deadline and caps interval", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			start := time.Now()
			var attempts []time.Time
			err := syncOnInit(ctx, func(context.Context) error {
				attempts = append(attempts, time.Now())
				return errors.New("403 Forbidden")
			})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.ErrorContains(t, err, "403 Forbidden")
			assert.Equal(t, 10*time.Second, time.Since(start))
			require.Greater(t, len(attempts), 2)
			// With jitter, no wait is longer than 1.5 times the max interval.
			for i := 1; i < len(attempts); i++ {
				assert.LessOrEqual(t, attempts[i].Sub(attempts[i-1]), syncOnInitMaxInterval*3/2)
			}
		})
	})

	t.Run("cancellation interrupts retry wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				time.Sleep(40 * time.Millisecond)
				cancel()
			}()
			start := time.Now()
			err := syncOnInit(ctx, func(context.Context) error { return errors.New("connection refused") })
			require.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, 40*time.Millisecond, time.Since(start))
		})
	})

	t.Run("deadline reaches in-flight fetch", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			start := time.Now()
			err := syncOnInit(ctx, func(fetchCtx context.Context) error {
				<-fetchCtx.Done()
				return fetchCtx.Err()
			})
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Equal(t, 100*time.Millisecond, time.Since(start))
		})
	})
}
