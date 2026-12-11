// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package flare runs a remote agent's fx graph flare providers when the core
// agent requests flare data through the remote-agent registry.
package flare

import (
	"context"
	"reflect"
	"runtime"
	"sync"
	"time"

	flarebuilder "github.com/DataDog/datadog-agent/comp/core/flare/builder"
	flarehelpers "github.com/DataDog/datadog-agent/comp/core/flare/helpers"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
)

// RunProviders runs the given flare providers in parallel, each with at least
// providerTimeout. Provider errors and timeouts are logged but don't stop the
// others; ctx bounds the whole collection and propagates to every provider.
func RunProviders(ctx context.Context, logger log.Component, fb flarebuilder.FlareBuilder, providers []*flaretypes.FlareFiller, providerTimeout time.Duration) {
	var wg sync.WaitGroup

	for _, p := range providers {
		if p == nil {
			continue
		}
		timeout := max(providerTimeout, p.Timeout(fb))
		providerName := runtime.FuncForPC(reflect.ValueOf(p.Callback).Pointer()).Name()
		logger.Infof("Running flare provider %s with timeout %s", providerName, timeout)
		_ = fb.Logf("Running flare provider %s with timeout %s", providerName, timeout)

		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			done := make(chan struct{})
			go func() {
				startTime := time.Now()
				err := p.Callback(ctx, fb)
				duration := time.Since(startTime)

				if err == nil {
					logger.Debugf("flare provider '%s' completed in %s", providerName, duration)
				} else {
					errMsg := logger.Errorf("flare provider '%s' failed after %s: %s", providerName, duration, err)
					_ = fb.Logf("%s", errMsg.Error())
				}

				close(done)
			}()

			select {
			case <-done:
			case <-ctx.Done():
				err := logger.Warnf("flare provider '%s' timedout after %s", providerName, timeout)
				_ = fb.Logf("%s", err.Error())
			}
		})
	}

	wg.Wait()

	logger.Info("All flare providers have been run, returning flare data...")
}

// Collect runs the flare providers of a remote agent against an in-memory
// flare builder and returns the files they produced. providerTimeout is the
// per-provider timeout (the core agent's flare_provider_timeout); the caller
// is expected to allow more for the whole query (the core agent uses double).
func Collect(ctx context.Context, logger log.Component, providers []*flaretypes.FlareFiller, providerTimeout time.Duration) (map[string][]byte, error) {
	fb, err := flarehelpers.NewMemoryFlareBuilder(flarebuilder.FlareArgs{})
	if err != nil {
		return nil, err
	}
	_ = fb.Logf("Flare collection time: %s", time.Now().Format(time.RFC3339))

	RunProviders(ctx, logger, fb, providers, providerTimeout)

	return fb.Files(), nil
}
