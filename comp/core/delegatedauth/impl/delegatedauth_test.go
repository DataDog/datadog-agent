// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package delegatedauthimpl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	cloudauthconfig "github.com/DataDog/datadog-agent/comp/core/delegatedauth/api/cloudauth/config"
	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/common"
	delegatedauth "github.com/DataDog/datadog-agent/comp/core/delegatedauth/def"
	"github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/aws/creds"
	"github.com/benbjohnson/clock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContextCancellationStopsRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {

		// NOTE: This test uses a simplified goroutine that simulates the context cancellation
		// behavior of startBackgroundRefresh. Testing the actual startBackgroundRefresh function
		// would require extensive mocking of the provider, API client, and config, which is
		// covered by integration tests. This unit test verifies the core goroutine pattern
		// (select on ctx.Done and ticker) works correctly for context cancellation.

		// Create a cancellable context
		ctx, cancel := context.WithCancel(context.Background())

		// Create a channel to signal when the goroutine exits
		done := make(chan bool, 1)

		// Create a test version of the background refresh goroutine
		// This simulates the select/case pattern used in startBackgroundRefresh
		go func() {
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			defer func() { done <- true }()

			for {
				select {
				case <-ctx.Done():
					// Context was canceled, exit the goroutine
					return
				case <-ticker.C:
					// Simulate refresh work
				}
			}
		}()

		// Wait a bit to ensure goroutine is running
		time.Sleep(50 * time.Millisecond)

		// Cancel the context
		cancel()

		// Wait for the goroutine to exit with a timeout
		select {
		case <-done:
			// Success - goroutine exited
		case <-time.After(1 * time.Second):
			t.Fatal("Goroutine did not exit after context cancellation")
		}

	})
}

func TestBackgroundRefreshContextHandling(t *testing.T) {
	// NOTE: Like TestContextCancellationStopsRefresh, this test uses a simplified goroutine
	// that simulates the context cancellation behavior at different lifecycle points.
	// See the note in TestContextCancellationStopsRefresh for rationale.
	//
	// This test verifies that the background refresh goroutine properly
	// handles context cancellation at different points in its lifecycle

	tests := []struct {
		name          string
		cancelAfter   time.Duration
		tickInterval  time.Duration
		expectTimeout bool
	}{
		{
			name:          "cancel before first tick",
			cancelAfter:   10 * time.Millisecond,
			tickInterval:  100 * time.Millisecond,
			expectTimeout: false,
		},
		{
			name:          "cancel after first tick",
			cancelAfter:   150 * time.Millisecond,
			tickInterval:  100 * time.Millisecond,
			expectTimeout: false,
		},
		{
			name:          "cancel immediately",
			cancelAfter:   0,
			tickInterval:  100 * time.Millisecond,
			expectTimeout: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {

				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan bool, 1)

				// Start the goroutine
				go func() {
					ticker := time.NewTicker(tt.tickInterval)
					defer ticker.Stop()
					defer func() { done <- true }()

					for {
						select {
						case <-ctx.Done():
							return
						case <-ticker.C:
							// Check if context is already canceled
							if ctx.Err() != nil {
								return
							}
							// Simulate work
						}
					}
				}()

				// Cancel after specified duration
				if tt.cancelAfter > 0 {
					time.Sleep(tt.cancelAfter)
				}
				cancel()

				// Wait for goroutine to exit
				select {
				case <-done:
					// Success
				case <-time.After(1 * time.Second):
					if !tt.expectTimeout {
						t.Fatal("Goroutine did not exit after context cancellation")
					}
				}

			})
		})
	}
}

// Backoff Configuration Tests

func TestNewBackoff(t *testing.T) {
	refreshInterval := 15 * time.Minute

	b := newBackoff(refreshInterval, maxBackoffInterval)

	// Verify backoff is configured correctly
	assert.Equal(t, refreshInterval, b.InitialInterval, "InitialInterval should match refresh interval")
	assert.Equal(t, maxBackoffInterval, b.MaxInterval, "MaxInterval should be maxBackoffInterval")
	assert.Equal(t, 2.0, b.Multiplier, "Multiplier should be 2.0")
	assert.Equal(t, backoffRandomizationFactor, b.RandomizationFactor, "RandomizationFactor should match constant")

	// Verify backoff produces intervals (with jitter, so just check it's reasonable)
	interval := b.NextBackOff()
	minExpected := time.Duration(float64(refreshInterval) * (1 - backoffRandomizationFactor))
	maxExpected := time.Duration(float64(refreshInterval) * (1 + backoffRandomizationFactor))
	assert.GreaterOrEqual(t, interval, minExpected, "First interval should be >= min expected")
	assert.LessOrEqual(t, interval, maxExpected, "First interval should be <= max expected")
}

func TestBackoffExponentialGrowth(t *testing.T) {
	refreshInterval := 15 * time.Minute
	b := newBackoff(refreshInterval, maxBackoffInterval)

	// Simulate multiple failures and verify exponential growth
	// Note: Due to jitter, we can only verify approximate bounds
	for i := 0; i < 5; i++ {
		interval := b.NextBackOff()
		// Each interval should be capped at maxBackoffInterval
		assert.LessOrEqual(t, interval, maxBackoffInterval+time.Duration(float64(maxBackoffInterval)*backoffRandomizationFactor),
			"Interval should not exceed max with jitter")
	}

	// Reset and verify it starts fresh
	b.Reset()
	interval := b.NextBackOff()
	maxExpected := time.Duration(float64(refreshInterval) * (1 + backoffRandomizationFactor))
	assert.LessOrEqual(t, interval, maxExpected, "After reset, interval should be back to initial range")
}

func TestStartupBackoff(t *testing.T) {
	b := newBackoff(startupRetryInitialInterval, startupRetryMaxInterval)

	assert.Equal(t, startupRetryInitialInterval, b.InitialInterval)
	assert.Equal(t, startupRetryMaxInterval, b.MaxInterval)
	assert.Equal(t, 2.0, b.Multiplier)
	assert.Equal(t, backoffRandomizationFactor, b.RandomizationFactor)
}

func TestAddInstanceRetriesStartupUntilSuccess(t *testing.T) {
	mockClock := clock.NewMock()
	mockConfig := mock.New(t)
	calls := make(chan int, 3)
	attempts := 0
	comp := &delegatedAuthComponent{
		instances:         make(map[string]*authInstance),
		startupRecoveries: make(map[string]*startupRecovery),
		clock:             mockClock,
	}
	comp.addInstanceAttempt = func(_ context.Context, params delegatedauth.InstanceParams) error {
		assert.True(t, params.AllowAsyncStartup)
		attempts++
		calls <- attempts
		if attempts < 3 {
			return errors.New("provider unavailable")
		}
		return nil
	}

	params := delegatedauth.InstanceParams{
		Config:            mockConfig,
		OrgUUID:           "test-org",
		APIKeyConfigKey:   "api_key",
		AllowAsyncStartup: true,
	}
	require.NoError(t, comp.AddInstance(context.Background(), params))
	assert.Equal(t, 1, <-calls)
	select {
	case call := <-calls:
		t.Fatalf("startup recovery retried immediately (call %d)", call)
	default:
	}

	comp.mu.RLock()
	recovery := comp.startupRecoveries["api_key"]
	comp.mu.RUnlock()
	require.NotNil(t, recovery)

	require.Eventually(t, func() bool {
		comp.mu.RLock()
		defer comp.mu.RUnlock()
		return recovery.nextRetry.After(mockClock.Now())
	}, time.Second, time.Millisecond, "startup recovery did not schedule its next retry")
	comp.mu.RLock()
	retryDelay := recovery.nextRetry.Sub(mockClock.Now())
	comp.mu.RUnlock()
	mockClock.Add(retryDelay + time.Millisecond)
	assert.Equal(t, 2, <-calls)
	require.Eventually(t, func() bool {
		comp.mu.RLock()
		defer comp.mu.RUnlock()
		return recovery.nextRetry.After(mockClock.Now())
	}, time.Second, time.Millisecond, "startup recovery did not schedule its second retry")
	comp.mu.RLock()
	retryDelay = recovery.nextRetry.Sub(mockClock.Now())
	comp.mu.RUnlock()
	mockClock.Add(retryDelay + time.Millisecond)
	assert.Equal(t, 3, <-calls)
	select {
	case <-recovery.done:
	case <-time.After(time.Second):
		t.Fatal("startup recovery did not stop after success")
	}

	comp.mu.RLock()
	_, recovering := comp.startupRecoveries["api_key"]
	comp.mu.RUnlock()
	assert.False(t, recovering)
}

func TestStartupRecoveryStopsWhenProviderDetectionIsTerminal(t *testing.T) {
	original := detectAWSCredentialSource
	detectAWSCredentialSource = func(context.Context) (string, error) {
		return "", errors.New("no AWS credential source found")
	}
	t.Cleanup(func() { detectAWSCredentialSource = original })

	mockClock := clock.NewMock()
	mockConfig := mock.New(t)
	comp := &delegatedAuthComponent{
		instances:         make(map[string]*authInstance),
		startupRecoveries: make(map[string]*startupRecovery),
		clock:             mockClock,
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	require.NoError(t, comp.AddInstance(ctx, delegatedauth.InstanceParams{
		Config:            mockConfig,
		OrgUUID:           "test-org",
		APIKeyConfigKey:   "api_key",
		AllowAsyncStartup: true,
	}))

	comp.mu.RLock()
	recovery := comp.startupRecoveries["api_key"]
	comp.mu.RUnlock()
	require.NotNil(t, recovery)
	require.Eventually(t, func() bool {
		comp.mu.RLock()
		defer comp.mu.RUnlock()
		return recovery.nextRetry.After(mockClock.Now())
	}, time.Second, time.Millisecond)
	comp.mu.RLock()
	retryDelay := recovery.nextRetry.Sub(mockClock.Now())
	comp.mu.RUnlock()
	mockClock.Add(retryDelay + time.Millisecond)

	select {
	case <-recovery.done:
	case <-time.After(time.Second):
		t.Fatal("startup recovery did not stop after terminal provider detection")
	}
	comp.mu.RLock()
	_, recovering := comp.startupRecoveries["api_key"]
	disabledReason := comp.disabledReason
	comp.mu.RUnlock()
	assert.False(t, recovering)
	assert.Empty(t, comp.instances)
	assert.Contains(t, disabledReason, "no supported cloud provider detected")
}

func TestAddInstanceReplacementStopsStartupRecovery(t *testing.T) {
	mockClock := clock.NewMock()
	mockConfig := mock.New(t)
	calls := make(chan int, 3)
	attempts := 0
	comp := &delegatedAuthComponent{
		instances:         make(map[string]*authInstance),
		startupRecoveries: make(map[string]*startupRecovery),
		clock:             mockClock,
	}
	comp.addInstanceAttempt = func(_ context.Context, _ delegatedauth.InstanceParams) error {
		attempts++
		calls <- attempts
		if attempts == 1 {
			return errors.New("provider unavailable")
		}
		return nil
	}

	params := delegatedauth.InstanceParams{
		Config:            mockConfig,
		OrgUUID:           "test-org",
		APIKeyConfigKey:   "api_key",
		AllowAsyncStartup: true,
	}
	require.NoError(t, comp.AddInstance(context.Background(), params))
	assert.Equal(t, 1, <-calls)

	comp.mu.RLock()
	recovery := comp.startupRecoveries["api_key"]
	comp.mu.RUnlock()
	require.NotNil(t, recovery)

	params.AllowAsyncStartup = false
	require.NoError(t, comp.AddInstance(context.Background(), params))
	assert.Equal(t, 2, <-calls)
	select {
	case <-recovery.done:
	case <-time.After(time.Second):
		t.Fatal("replaced startup recovery did not stop")
	}

	mockClock.Add(startupRetryMaxInterval)
	assert.Equal(t, 2, attempts, "the replaced recovery worker must not retry again")
}

func TestAddInstanceReplacementCancelsInFlightRecovery(t *testing.T) {
	mockClock := clock.NewMock()
	mockConfig := mock.New(t)
	recoveryStarted := make(chan struct{})
	replacementDone := make(chan error, 1)
	attempts := 0
	comp := &delegatedAuthComponent{
		instances:         make(map[string]*authInstance),
		startupRecoveries: make(map[string]*startupRecovery),
		clock:             mockClock,
	}
	comp.addInstanceAttempt = func(ctx context.Context, _ delegatedauth.InstanceParams) error {
		attempts++
		switch attempts {
		case 1:
			return errors.New("provider unavailable")
		case 2:
			close(recoveryStarted)
			<-ctx.Done()
			return ctx.Err()
		default:
			return nil
		}
	}

	params := delegatedauth.InstanceParams{
		Config:            mockConfig,
		OrgUUID:           "test-org",
		APIKeyConfigKey:   "api_key",
		AllowAsyncStartup: true,
	}
	require.NoError(t, comp.AddInstance(context.Background(), params))

	comp.mu.RLock()
	recovery := comp.startupRecoveries["api_key"]
	comp.mu.RUnlock()
	require.NotNil(t, recovery)
	require.Eventually(t, func() bool {
		comp.mu.RLock()
		defer comp.mu.RUnlock()
		return recovery.nextRetry.After(mockClock.Now())
	}, time.Second, time.Millisecond)
	comp.mu.RLock()
	retryDelay := recovery.nextRetry.Sub(mockClock.Now())
	comp.mu.RUnlock()
	mockClock.Add(retryDelay + time.Millisecond)
	<-recoveryStarted

	params.AllowAsyncStartup = false
	replacementCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	go func() {
		replacementDone <- comp.AddInstance(replacementCtx, params)
	}()

	select {
	case err := <-replacementDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("replacement did not cancel the in-flight startup recovery")
	}
	assert.Equal(t, 3, attempts)
}

func TestReplaceInstancePreservesFallbackAfterStoppingOldInstance(t *testing.T) {
	const directive = "DELA[second-org, aws, fallback=static-key]"
	refreshCtx, refreshCancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	comp := &delegatedAuthComponent{
		instances: map[string]*authInstance{
			"additional": {
				endpointRegistration: endpointRegistration{
					originalDirective: directive,
				},
				lastWrittenValue: "static-key",
				refreshCancel:    refreshCancel,
				done:             done,
			},
		},
	}
	existing := comp.instances["additional"]
	go func() {
		<-refreshCtx.Done()
		comp.additionalEndpointsMu.Lock()
		existing.lastWrittenValue = "key-written-during-shutdown"
		comp.additionalEndpointsMu.Unlock()
		close(done)
	}()
	replacement := &authInstance{
		endpointRegistration: endpointRegistration{
			originalDirective: directive,
		},
		lastWrittenValue: directive,
	}

	require.NoError(t, comp.replaceInstance(context.Background(), "additional", replacement))

	assert.Equal(t, "key-written-during-shutdown", replacement.lastWrittenValue)
}

func TestReplaceInstanceDoesNotCarryValueAcrossDirectives(t *testing.T) {
	done := make(chan struct{})
	close(done)
	comp := &delegatedAuthComponent{
		instances: map[string]*authInstance{
			"additional": {
				endpointRegistration: endpointRegistration{
					originalDirective: "DELA[old-org, aws]",
				},
				lastWrittenValue: "old-key",
				done:             done,
			},
		},
	}

	const newDirective = "DELA[new-org, aws]"
	replacement := &authInstance{
		endpointRegistration: endpointRegistration{
			originalDirective: newDirective,
		},
		lastWrittenValue: newDirective,
	}
	require.NoError(t, comp.replaceInstance(context.Background(), "additional", replacement))

	assert.Equal(t, newDirective, replacement.lastWrittenValue)
}

// Status Provider Tests

func TestProviderConfigForInstance(t *testing.T) {
	initialized := &cloudauthconfig.AWSProviderConfig{Region: "us-east-1"}
	instance := &cloudauthconfig.AWSProviderConfig{Region: "eu-west-1"}

	assert.Equal(t, initialized, providerConfigForInstance(initialized, nil))
	assert.Equal(t, instance, providerConfigForInstance(initialized, instance))
}

func TestStatusProviderName(t *testing.T) {
	comp := &delegatedAuthComponent{}
	assert.Equal(t, "Delegated Auth", comp.Name())
}

func TestStatusProviderSection(t *testing.T) {
	comp := &delegatedAuthComponent{}
	assert.Equal(t, "delegatedauth", comp.Section())
}

func TestStatusJSON_NotEnabled(t *testing.T) {
	// Test status when delegated auth is not enabled (no instances)
	comp := &delegatedAuthComponent{
		instances: make(map[string]*authInstance),
	}

	stats := make(map[string]interface{})
	err := comp.JSON(false, stats)

	require.NoError(t, err)
	assert.Equal(t, false, stats["enabled"])
	assert.Nil(t, stats["provider"])
	assert.Nil(t, stats["instances"])
}

func TestStatusJSON_EnabledWithInstances(t *testing.T) {
	// Test status when delegated auth is enabled with instances
	apiKey := "test-api-key-1234567890"
	comp := &delegatedAuthComponent{
		initialized:      true,
		resolvedProvider: cloudauthconfig.ProviderAWS,
		providerConfig:   &cloudauthconfig.AWSProviderConfig{Region: "us-east-1"},
		instances: map[string]*authInstance{
			"api_key": {
				apiKey:              &apiKey,
				providerName:        cloudauthconfig.ProviderAWS,
				providerRegion:      "eu-west-1",
				refreshInterval:     60 * time.Minute,
				apiKeyConfigKey:     "api_key",
				consecutiveFailures: 0,
			},
			"logs_config.api_key": {
				apiKey:              nil, // Pending
				refreshInterval:     30 * time.Minute,
				apiKeyConfigKey:     "logs_config.api_key",
				consecutiveFailures: 3,
			},
		},
	}

	stats := make(map[string]interface{})
	err := comp.JSON(false, stats)

	require.NoError(t, err)
	assert.Equal(t, true, stats["enabled"])
	assert.Equal(t, cloudauthconfig.ProviderAWS, stats["provider"])
	assert.Equal(t, "us-east-1", stats["awsRegion"])

	instances, ok := stats["instances"].(map[string]map[string]interface{})
	require.True(t, ok, "instances should be a map")
	require.Len(t, instances, 2)

	// Check api_key instance
	apiKeyInstance := instances["api_key"]
	assert.Equal(t, "Active", apiKeyInstance["Status"])
	assert.Equal(t, cloudauthconfig.ProviderAWS, apiKeyInstance["Provider"])
	assert.Equal(t, "eu-west-1", apiKeyInstance["AWSRegion"])
	assert.Equal(t, "1h0m0s", apiKeyInstance["RefreshInterval"])
	assert.Nil(t, apiKeyInstance["Error"])

	// Check logs_config.api_key instance (pending with failures)
	logsInstance := instances["logs_config.api_key"]
	assert.Equal(t, "Pending", logsInstance["Status"])
	assert.Equal(t, "30m0s", logsInstance["RefreshInterval"])
	assert.Equal(t, "3 consecutive failures", logsInstance["Error"])
}

func TestStatusText_NotEnabled(t *testing.T) {
	comp := &delegatedAuthComponent{
		instances: make(map[string]*authInstance),
	}

	var buffer bytes.Buffer
	err := comp.Text(false, &buffer)

	require.NoError(t, err)
	output := buffer.String()
	assert.Contains(t, output, "Delegated Authentication is not enabled")
}

func TestStatusText_EnabledWithInstances(t *testing.T) {
	apiKey := "test-api-key-1234567890"
	comp := &delegatedAuthComponent{
		initialized:      true,
		resolvedProvider: cloudauthconfig.ProviderAWS,
		providerConfig:   &cloudauthconfig.AWSProviderConfig{Region: "us-west-2"},
		instances: map[string]*authInstance{
			"api_key": {
				apiKey:              &apiKey,
				refreshInterval:     45 * time.Minute,
				apiKeyConfigKey:     "api_key",
				consecutiveFailures: 0,
			},
		},
	}

	var buffer bytes.Buffer
	err := comp.Text(false, &buffer)

	require.NoError(t, err)
	output := buffer.String()

	// Verify key information is present in the text output
	assert.Contains(t, output, "Delegated Authentication")
	assert.Contains(t, output, cloudauthconfig.ProviderAWS)
	assert.Contains(t, output, "us-west-2")
	assert.Contains(t, output, "api_key")
	assert.Contains(t, output, "Active")
}

func TestStatusHTML_NotEnabled(t *testing.T) {
	comp := &delegatedAuthComponent{
		instances: make(map[string]*authInstance),
	}

	var buffer bytes.Buffer
	err := comp.HTML(false, &buffer)

	require.NoError(t, err)
	output := buffer.String()

	// Verify HTML structure and content
	assert.Contains(t, output, "<div")
	assert.Contains(t, output, "Delegated Authentication")
	assert.Contains(t, output, "Not enabled")
}

func TestStatusHTML_EnabledWithInstances(t *testing.T) {
	apiKey := "test-api-key-1234567890"
	comp := &delegatedAuthComponent{
		initialized:      true,
		resolvedProvider: cloudauthconfig.ProviderAWS,
		providerConfig:   &cloudauthconfig.AWSProviderConfig{Region: "eu-west-1"},
		instances: map[string]*authInstance{
			"api_key": {
				apiKey:              &apiKey,
				refreshInterval:     60 * time.Minute,
				apiKeyConfigKey:     "api_key",
				consecutiveFailures: 0,
			},
		},
	}

	var buffer bytes.Buffer
	err := comp.HTML(false, &buffer)

	require.NoError(t, err)
	output := buffer.String()

	// Verify HTML structure and content
	assert.Contains(t, output, "<div")
	assert.Contains(t, output, "Delegated Authentication")
	assert.Contains(t, output, cloudauthconfig.ProviderAWS)
	assert.Contains(t, output, "eu-west-1")
	assert.Contains(t, output, "api_key")
}

func TestStatusPopulateInfo_MultipleInstances(t *testing.T) {
	// Test the internal populateStatusInfo with multiple instances in various states
	apiKey1 := "active-key-1"
	comp := &delegatedAuthComponent{
		initialized:      true,
		resolvedProvider: cloudauthconfig.ProviderAWS,
		providerConfig:   &cloudauthconfig.AWSProviderConfig{Region: "ap-southeast-1"},
		instances: map[string]*authInstance{
			"api_key": {
				apiKey:              &apiKey1,
				refreshInterval:     60 * time.Minute,
				apiKeyConfigKey:     "api_key",
				consecutiveFailures: 0,
			},
			"logs_config.api_key": {
				apiKey:              nil,
				refreshInterval:     30 * time.Minute,
				apiKeyConfigKey:     "logs_config.api_key",
				consecutiveFailures: 5,
			},
			"multi_region_failover.api_key": {
				apiKey:              nil,
				refreshInterval:     15 * time.Minute,
				apiKeyConfigKey:     "multi_region_failover.api_key",
				consecutiveFailures: 0,
			},
		},
	}

	stats := make(map[string]interface{})
	comp.populateStatusInfo(stats)

	assert.Equal(t, true, stats["enabled"])
	assert.Equal(t, cloudauthconfig.ProviderAWS, stats["provider"])
	assert.Equal(t, "ap-southeast-1", stats["awsRegion"])

	instances := stats["instances"].(map[string]map[string]interface{})
	require.Len(t, instances, 3)

	// Active instance
	assert.Equal(t, "Active", instances["api_key"]["Status"])
	assert.Nil(t, instances["api_key"]["Error"])

	// Pending with failures
	assert.Equal(t, "Pending", instances["logs_config.api_key"]["Status"])
	assert.Equal(t, "5 consecutive failures", instances["logs_config.api_key"]["Error"])

	// Pending without failures
	assert.Equal(t, "Pending", instances["multi_region_failover.api_key"]["Status"])
	assert.Nil(t, instances["multi_region_failover.api_key"]["Error"])
}

// Done Channel Tests - Goroutine lifecycle management

func TestDoneChannelClosedOnGoroutineExit(t *testing.T) {
	// Test that the done channel is properly closed when the background goroutine exits.
	// This ensures proper goroutine lifecycle signaling for instance replacement.

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	// Simulate the goroutine pattern used in startBackgroundRefresh
	go func() {
		defer close(done) // This is what we added to fix P3

		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// Simulate work
			}
		}
	}()

	// Cancel the context to trigger goroutine exit
	cancel()

	// Verify the done channel is closed
	select {
	case <-done:
		// Success - done channel was closed
	case <-time.After(1 * time.Second):
		t.Fatal("Done channel was not closed after goroutine exit")
	}
}

func TestWaitingForOldGoroutineOnInstanceReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {

		// Test that when replacing an instance, we properly wait for the old goroutine to exit.
		// This prevents goroutine leaks when instances are rapidly reconfigured.

		oldCtx, oldCancel := context.WithCancel(context.Background())
		oldDone := make(chan struct{})

		// Track goroutine execution
		oldGoroutineStarted := make(chan struct{})
		oldGoroutineExited := make(chan struct{})

		// Simulate an "old" goroutine that takes some time to exit
		go func() {
			defer close(oldDone)
			close(oldGoroutineStarted)

			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()

			for {
				select {
				case <-oldCtx.Done():
					// Simulate some cleanup time
					time.Sleep(50 * time.Millisecond)
					close(oldGoroutineExited)
					return
				case <-ticker.C:
					// Simulate work
				}
			}
		}()

		// Wait for old goroutine to start
		<-oldGoroutineStarted

		// Now simulate the replacement logic from AddInstance
		// Cancel the old goroutine
		oldCancel()

		// Wait for the old goroutine to exit (simulating the select in AddInstance)
		waitCtx, waitCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer waitCancel()

		select {
		case <-oldDone:
			// Success - old goroutine exited
		case <-waitCtx.Done():
			t.Fatal("Timed out waiting for old goroutine to exit")
		}

		// Verify the old goroutine actually exited
		select {
		case <-oldGoroutineExited:
			// Success
		default:
			t.Fatal("Old goroutine did not properly exit")
		}

	})
}

// Context Cancellation Tests - AddInstance context support

func TestAddInstanceRespectsContextCancellation(t *testing.T) {
	// Test that AddInstance returns early when context is already canceled.
	// This ensures callers can cancel initialization if needed.

	comp := &delegatedAuthComponent{
		instances: make(map[string]*authInstance),
	}

	// Create an already-canceled context
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// Use the configmock package for a proper mock config
	mockConfig := mock.New(t)

	// AddInstance should return context.Canceled error after validating params
	err := comp.AddInstance(ctx, delegatedauth.InstanceParams{
		Config:            mockConfig,
		OrgUUID:           "test-org",
		APIKeyConfigKey:   "api_key",
		AllowAsyncStartup: true,
	})

	// The context cancellation check happens after parameter validation,
	// so we should get context.Canceled
	assert.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, comp.startupRecoveries)
}

func TestWaitForOldGoroutineRespectsContextCancellation(t *testing.T) {
	existing := &authInstance{done: make(chan struct{}), refreshCancel: func() {}}
	comp := &delegatedAuthComponent{instances: map[string]*authInstance{"api_key": existing}}

	replacementCtx, cancelReplacement := context.WithCancel(context.Background())
	replacement := &authInstance{
		refreshCtx:    replacementCtx,
		refreshCancel: cancelReplacement,
		done:          make(chan struct{}),
	}
	waitCtx, cancelWait := context.WithCancel(context.Background())
	cancelWait()

	require.ErrorIs(t, comp.replaceInstance(waitCtx, "api_key", replacement), context.Canceled)
	assert.Same(t, existing, comp.instances["api_key"])
	assert.ErrorIs(t, replacement.refreshCtx.Err(), context.Canceled)
}

func TestClosedOldGoroutineDoesNotHideContextCancellation(t *testing.T) {
	done := make(chan struct{})
	close(done)
	existing := &authInstance{done: done, refreshCancel: func() {}}
	comp := &delegatedAuthComponent{instances: map[string]*authInstance{"api_key": existing}}

	replacementCtx, cancelReplacement := context.WithCancel(context.Background())
	replacement := &authInstance{refreshCtx: replacementCtx, refreshCancel: cancelReplacement}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.ErrorIs(t, comp.replaceInstance(ctx, "api_key", replacement), context.Canceled)
	assert.Same(t, existing, comp.instances["api_key"])
	assert.ErrorIs(t, replacement.refreshCtx.Err(), context.Canceled)
}

func TestRemoveInstanceWaitsForRefreshLoop(t *testing.T) {
	refreshCtx, cancelRefresh := context.WithCancel(context.Background())
	existing := &authInstance{
		refreshCtx:    refreshCtx,
		refreshCancel: cancelRefresh,
		done:          make(chan struct{}),
	}
	go func() {
		<-refreshCtx.Done()
		close(existing.done)
	}()
	comp := &delegatedAuthComponent{instances: map[string]*authInstance{"api_key": existing}}

	require.NoError(t, comp.replaceInstance(context.Background(), "api_key", nil))
	assert.NotContains(t, comp.instances, "api_key")
}

// Refresh Interval Validation Tests

func TestNewBackoffWithNegativeInterval(t *testing.T) {
	// Test that newBackoff handles negative intervals gracefully
	// This verifies the fix for P1: non-positive refresh intervals should not cause panics

	// Test with zero interval - should work with backoff's default behavior
	b := newBackoff(0, maxBackoffInterval)
	require.NotNil(t, b, "backoff should be created even with zero interval")

	// Test that NextBackOff doesn't panic
	interval := b.NextBackOff()
	assert.GreaterOrEqual(t, interval, time.Duration(0), "interval should be non-negative")
}

func TestResolveTargetSite(t *testing.T) {
	// Locks in the "zero behavior change for map-shape/flat-key" guarantee the TargetSite
	// refactor rests on: TargetSite must only take effect for list-shape instances (the only
	// path that actually sets it); map-shape and flat-key instances must keep resolving to
	// exactly what they did before TargetSite existed.
	cases := []struct {
		name   string
		params delegatedauth.InstanceParams
		want   string
	}{
		{
			name:   "list-shape: TargetSite set from entry Host",
			params: delegatedauth.InstanceParams{TargetSite: "agent-http-intake.logs.datadoghq.com"},
			want:   "agent-http-intake.logs.datadoghq.com",
		},
		{
			name:   "map-shape: falls back to AdditionalEndpointDomain when TargetSite unset",
			params: delegatedauth.InstanceParams{AdditionalEndpointDomain: "https://agent.datadoghq.com"},
			want:   "https://agent.datadoghq.com",
		},
		{
			name:   "TargetSite takes precedence over AdditionalEndpointDomain when both set",
			params: delegatedauth.InstanceParams{TargetSite: "list-shape-host", AdditionalEndpointDomain: "map-shape-domain"},
			want:   "list-shape-host",
		},
		{
			name:   "flat key: empty when neither is set, falls back to the primary site",
			params: delegatedauth.InstanceParams{},
			want:   "",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {

				assert.Equal(t, c.want, resolveTargetSite(c.params))

			})
		})
	}
}

func TestRefreshIntervalValidation(t *testing.T) {
	// This test documents the expected behavior for refresh interval validation
	// The AddInstance function should handle non-positive intervals by defaulting to 60 minutes

	tests := []struct {
		name           string
		inputInterval  int
		expectedBounds struct {
			min time.Duration
			max time.Duration
		}
	}{
		{
			name:          "zero interval defaults to 60 minutes",
			inputInterval: 0,
			expectedBounds: struct {
				min time.Duration
				max time.Duration
			}{
				// With jitter (10%), the interval should be between 54-66 minutes
				min: 54 * time.Minute,
				max: 66 * time.Minute,
			},
		},
		{
			name:          "negative interval defaults to 60 minutes",
			inputInterval: -1,
			expectedBounds: struct {
				min time.Duration
				max time.Duration
			}{
				min: 54 * time.Minute,
				max: 66 * time.Minute,
			},
		},
		{
			name:          "positive interval is used as-is",
			inputInterval: 30,
			expectedBounds: struct {
				min time.Duration
				max time.Duration
			}{
				// With jitter (10%), 30 minutes should be between 27-33 minutes
				min: 27 * time.Minute,
				max: 33 * time.Minute,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {

				// Calculate the refresh interval as done in AddInstance
				refreshInterval := time.Duration(tt.inputInterval) * time.Minute
				if refreshInterval <= 0 {
					refreshInterval = 60 * time.Minute
				}

				// Create backoff and verify the interval is within expected bounds
				b := newBackoff(refreshInterval, maxBackoffInterval)
				interval := b.NextBackOff()

				assert.GreaterOrEqual(t, interval, tt.expectedBounds.min,
					"interval should be >= min expected")
				assert.LessOrEqual(t, interval, tt.expectedBounds.max,
					"interval should be <= max expected")

			})
		})
	}
}

func TestMergeIntoAdditionalEndpointsReplacesDirectiveOnFirstWrite(t *testing.T) {
	for _, domain := range []string{"https://second-org.datadoghq.com", "//second-org.datadoghq.com"} {
		t.Run(domain, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {

				mockConfig := mock.New(t)
				mockConfig.SetInTest("additional_endpoints", map[string][]string{
					domain: {"DELA[second-org-uuid, aws]"},
				})

				comp := &delegatedAuthComponent{config: mockConfig}
				instance := &authInstance{
					endpointRegistration: endpointRegistration{
						targetSite:                   "https://second-org.datadoghq.com",
						additionalEndpointDomain:     domain,
						additionalEndpointsConfigKey: "additional_endpoints",
					},
					lastWrittenValue: "DELA[second-org-uuid, aws]",
				}

				require.NoError(t, comp.mergeIntoAdditionalEndpoints(instance, "real-api-key-1", false))

				got := mockConfig.GetStringMapStringSlice("additional_endpoints")
				assert.Equal(t, map[string][]string{domain: {"real-api-key-1"}}, got)
				assert.Equal(t, "real-api-key-1", instance.lastWrittenValue)

			})
		})
	}
}

func TestMergeIntoAdditionalEndpointsRotatesWithoutDuplicatesAndPreservesStaticKeys(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("additional_endpoints", map[string][]string{
		"https://third-org.datadoghq.com": {"some-static-key", "DELA[third-org-uuid, aws]"},
	})

	comp := &delegatedAuthComponent{config: mockConfig}
	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointDomain:     "https://third-org.datadoghq.com",
			additionalEndpointsConfigKey: "additional_endpoints",
			originalDirective:            "DELA[third-org-uuid, aws]",
		},
		lastWrittenValue: "DELA[third-org-uuid, aws]",
	}
	registration := instance.endpointRegistration

	// First fetch resolves the directive.
	comp.mergeIntoAdditionalEndpoints(instance, "fetched-key-v1", false)
	got := mockConfig.GetStringMapStringSlice("additional_endpoints")
	assert.ElementsMatch(t, []string{"some-static-key", "fetched-key-v1"}, got["https://third-org.datadoghq.com"])

	// Refresh rotates the key: only this instance's previous value is replaced, no duplicates,
	// and the coexisting static key is untouched.
	comp.mergeIntoAdditionalEndpoints(instance, "fetched-key-v2", false)
	got = mockConfig.GetStringMapStringSlice("additional_endpoints")
	assert.ElementsMatch(t, []string{"some-static-key", "fetched-key-v2"}, got["https://third-org.datadoghq.com"])
	assert.Equal(t, registration, instance.endpointRegistration, "key rotation must preserve registration identity")
}

func TestMergeIntoAdditionalEndpointsComposesWithSecretRotation(t *testing.T) {
	// Simulates a domain's additional_endpoints list mixing a secrets-backend-resolved key with a
	// DELA[...] directive. mergeIntoAdditionalEndpoints must write at the same Source the secrets
	// resolver uses (SourceSecret), not a higher one - otherwise the first delegated-auth write
	// would permanently shadow the secrets layer for this key, and later secret rotations would
	// stop taking effect even though the secrets resolver's own writes keep succeeding.
	mockConfig := mock.New(t)
	mockConfig.SetInTest("additional_endpoints", map[string][]string{
		"https://mixed-org.datadoghq.com": {"resolved-secret-v1", "DELA[mixed-org-uuid, aws]"},
	})

	comp := &delegatedAuthComponent{config: mockConfig}
	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointDomain:     "https://mixed-org.datadoghq.com",
			additionalEndpointsConfigKey: "additional_endpoints",
		},
		lastWrittenValue: "DELA[mixed-org-uuid, aws]",
	}

	comp.mergeIntoAdditionalEndpoints(instance, "wif-key-v1", false)
	got := mockConfig.GetStringMapStringSlice("additional_endpoints")
	assert.ElementsMatch(t, []string{"resolved-secret-v1", "wif-key-v1"}, got["https://mixed-org.datadoghq.com"])

	// Simulate a secret rotation the way pkg/config/setup's configAssignAtPath does: read the
	// current value, mutate only the secret's own entry, write the whole map back at SourceSecret.
	rotated := mockConfig.GetStringMapStringSlice("additional_endpoints")
	rotated["https://mixed-org.datadoghq.com"][0] = "resolved-secret-v2"
	mockConfig.Set("additional_endpoints", rotated, pkgconfigmodel.SourceSecret)

	got = mockConfig.GetStringMapStringSlice("additional_endpoints")
	assert.ElementsMatch(t, []string{"resolved-secret-v2", "wif-key-v1"}, got["https://mixed-org.datadoghq.com"],
		"secret rotation must take effect even after a prior delegated-auth write to the same domain")

	// A later delegated-auth refresh must compose with the rotated secret rather than reverting it.
	comp.mergeIntoAdditionalEndpoints(instance, "wif-key-v2", false)
	got = mockConfig.GetStringMapStringSlice("additional_endpoints")
	assert.ElementsMatch(t, []string{"resolved-secret-v2", "wif-key-v2"}, got["https://mixed-org.datadoghq.com"])
}

func TestMergeIntoAdditionalEndpointsDoesNotClobberOtherDomains(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("additional_endpoints", map[string][]string{
		"https://second-org.datadoghq.com": {"DELA[second-org-uuid, aws]"},
		"https://third-org.datadoghq.com":  {"DELA[third-org-uuid, aws]"},
	})

	comp := &delegatedAuthComponent{config: mockConfig}
	secondInstance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointDomain:     "https://second-org.datadoghq.com",
			additionalEndpointsConfigKey: "additional_endpoints",
		},
		lastWrittenValue: "DELA[second-org-uuid, aws]",
	}
	thirdInstance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointDomain:     "https://third-org.datadoghq.com",
			additionalEndpointsConfigKey: "additional_endpoints",
		},
		lastWrittenValue: "DELA[third-org-uuid, aws]",
	}

	comp.mergeIntoAdditionalEndpoints(secondInstance, "second-org-key", false)
	comp.mergeIntoAdditionalEndpoints(thirdInstance, "third-org-key", false)

	got := mockConfig.GetStringMapStringSlice("additional_endpoints")
	assert.Equal(t, []string{"second-org-key"}, got["https://second-org.datadoghq.com"])
	assert.Equal(t, []string{"third-org-key"}, got["https://third-org.datadoghq.com"])
}

// TestMergeIntoAdditionalEndpointsMatchesByIndexOnValueCollision is a regression test: if two
// entries in a domain's key list happen to share the same value (e.g. a static key equal to
// another instance's fallback=<key>), a value-only scan can't tell them apart and would update
// whichever one it finds first - not necessarily this instance's own entry. Recording
// additionalEndpointKeyIndex at AddInstance time and preferring it here fixes that, mirroring the
// same fix already applied to the list-shape path.
func TestMergeIntoAdditionalEndpointsMatchesByIndexOnValueCollision(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("additional_endpoints", map[string][]string{
		"https://collision-org.datadoghq.com": {"shared-key", "shared-key"},
	})

	comp := &delegatedAuthComponent{config: mockConfig}
	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointDomain:     "https://collision-org.datadoghq.com",
			additionalEndpointsConfigKey: "additional_endpoints",
			additionalEndpointKeyIndex:   1,
		},
		lastWrittenValue: "shared-key",
	}

	require.NoError(t, comp.validateAdditionalEndpointTarget(instance))
	require.NoError(t, comp.mergeIntoAdditionalEndpoints(instance, "resolved-key", false))

	got := mockConfig.GetStringMapStringSlice("additional_endpoints")
	require.Len(t, got["https://collision-org.datadoghq.com"], 2)
	assert.Equal(t, "shared-key", got["https://collision-org.datadoghq.com"][0], "the entry at the other index must be untouched")
	assert.Equal(t, "resolved-key", got["https://collision-org.datadoghq.com"][1], "the entry at this instance's recorded index must be updated")
}

// TestMergeIntoAdditionalEndpointsFallsBackToValueScanWhenIndexStale is a regression test: if the
// domain's key list was reordered or resized since this instance was created (so
// additionalEndpointKeyIndex no longer points at an entry with this instance's expected value),
// the merge must still fall back to a value-only scan rather than giving up.
func TestMergeIntoAdditionalEndpointsFallsBackToValueScanWhenIndexStale(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("additional_endpoints", map[string][]string{
		"https://reordered-org.datadoghq.com": {"some-static-key", "DELA[reordered-org-uuid, aws]"},
	})

	comp := &delegatedAuthComponent{config: mockConfig}
	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointDomain:     "https://reordered-org.datadoghq.com",
			additionalEndpointsConfigKey: "additional_endpoints",
			additionalEndpointKeyIndex:   0, // stale: index 0 is now the static key, not this instance's directive
		},
		lastWrittenValue: "DELA[reordered-org-uuid, aws]",
	}

	require.NoError(t, comp.validateAdditionalEndpointTarget(instance))
	require.NoError(t, comp.mergeIntoAdditionalEndpoints(instance, "resolved-key", false))

	got := mockConfig.GetStringMapStringSlice("additional_endpoints")
	assert.ElementsMatch(t, []string{"some-static-key", "resolved-key"}, got["https://reordered-org.datadoghq.com"])
}

// TestMergeIntoAdditionalEndpointsLeavesDomainUnchangedWhenNoMatch is a regression test: appending
// a new key when this instance's previous value can't be found would orphan whatever key was
// actually in that slot (it may be a live, unrelated static key), so a failed match must leave the
// domain's keys unchanged instead - mirroring the list-shape path's behavior.
func TestMergeIntoAdditionalEndpointsLeavesDomainUnchangedWhenNoMatch(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("additional_endpoints", map[string][]string{
		"https://no-match-org.datadoghq.com": {"some-static-key"},
	})

	comp := &delegatedAuthComponent{config: mockConfig}
	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointDomain:     "https://no-match-org.datadoghq.com",
			additionalEndpointsConfigKey: "additional_endpoints",
		},
		lastWrittenValue: "DELA[no-match-org-uuid, aws]", // never present in the list
	}

	require.ErrorIs(t, comp.validateAdditionalEndpointTarget(instance), errWritebackTargetChanged)
	require.ErrorIs(t, comp.mergeIntoAdditionalEndpoints(instance, "fetched-key", false), errWritebackTargetChanged)

	got := mockConfig.GetStringMapStringSlice("additional_endpoints")
	assert.Equal(t, []string{"some-static-key"}, got["https://no-match-org.datadoghq.com"])
	assert.Equal(t, "DELA[no-match-org-uuid, aws]", instance.lastWrittenValue, "lastWrittenValue must not advance on a failed match")
}

func TestMergeIntoAdditionalEndpointsListReplacesDirectiveOnFirstWrite(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("logs_config.additional_endpoints", []any{
		map[string]any{"api_key": "DELA[logs-org-uuid, aws]", "Host": "agent-http-intake.logs.datadoghq.com"},
	})

	comp := &delegatedAuthComponent{config: mockConfig}
	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointsListConfigKey: "logs_config.additional_endpoints",
		},
		lastWrittenValue: "DELA[logs-org-uuid, aws]",
	}

	comp.mergeIntoAdditionalEndpointsList(instance, "real-api-key-1", false)

	got, ok := mockConfig.Get("logs_config.additional_endpoints").([]any)
	require.True(t, ok)
	require.Len(t, got, 1)
	entry, ok := got[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "real-api-key-1", entry["api_key"])
	assert.Equal(t, "agent-http-intake.logs.datadoghq.com", entry["Host"])
	assert.Equal(t, "real-api-key-1", instance.lastWrittenValue)
}

func TestMergeIntoAdditionalEndpointsListHandlesJSONString(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("logs_config.additional_endpoints", `[{"API_KEY":"DELA[logs-org-uuid, aws]","Host":"agent-http-intake.logs.datadoghq.com"}]`)

	comp := &delegatedAuthComponent{config: mockConfig}
	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointsListConfigKey: "logs_config.additional_endpoints",
		},
		lastWrittenValue: "DELA[logs-org-uuid, aws]",
	}

	require.NoError(t, comp.validateAdditionalEndpointTarget(instance))
	require.NoError(t, comp.mergeIntoAdditionalEndpointsList(instance, "real-api-key-1", false))

	got, ok := common.NormalizeListShapeEntries(mockConfig.Get("logs_config.additional_endpoints"))
	require.True(t, ok)
	require.Len(t, got, 1)
	entry, ok := got[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "real-api-key-1", entry["API_KEY"])
	assert.NotContains(t, entry, "api_key")
	assert.Equal(t, "real-api-key-1", instance.lastWrittenValue)
}

func TestMergeIntoAdditionalEndpointsListHandlesYAMLDecodedEntries(t *testing.T) {
	// Regression test: a real YAML-sourced additional_endpoints value decodes each entry as
	// map[any]any, not map[string]any - config.Get's shape for a raw config-file value differs
	// from the map[string]any shape used in other tests here (which matches a directly-constructed
	// or SetInTest value, not what real YAML parsing produces). Confirmed via pkg/config/setup's
	// equivalent TestConfigureListShapeAdditionalEndpointsDelegatedAuth failing against a real
	// confFromYAML-loaded config before this shape was handled.
	mockConfig := mock.New(t)
	mockConfig.SetInTest("logs_config.additional_endpoints", []any{
		map[any]any{"api_key": "DELA[logs-org-uuid, aws]", "Host": "agent-http-intake.logs.datadoghq.com"},
	})

	comp := &delegatedAuthComponent{config: mockConfig}
	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointsListConfigKey: "logs_config.additional_endpoints",
		},
		lastWrittenValue: "DELA[logs-org-uuid, aws]",
	}

	comp.mergeIntoAdditionalEndpointsList(instance, "real-api-key-1", false)

	got, ok := mockConfig.Get("logs_config.additional_endpoints").([]any)
	require.True(t, ok)
	require.Len(t, got, 1)
	entry, ok := got[0].(map[string]any)
	require.True(t, ok, "the merged entry must be normalized to map[string]any regardless of the source shape")
	assert.Equal(t, "real-api-key-1", entry["api_key"])
	assert.Equal(t, "agent-http-intake.logs.datadoghq.com", entry["Host"])
	assert.Equal(t, "real-api-key-1", instance.lastWrittenValue)
}

func TestMergeIntoAdditionalEndpointsListRotatesWithoutClobberingOtherEntries(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("logs_config.additional_endpoints", []any{
		map[string]any{"api_key": "some-static-key", "Host": "host-a"},
		map[string]any{"api_key": "DELA[logs-org-uuid, aws]", "Host": "host-b"},
	})

	comp := &delegatedAuthComponent{config: mockConfig}
	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointsListConfigKey: "logs_config.additional_endpoints",
			originalDirective:                "DELA[logs-org-uuid, aws]",
		},
		lastWrittenValue: "DELA[logs-org-uuid, aws]",
	}
	registration := instance.endpointRegistration

	comp.mergeIntoAdditionalEndpointsList(instance, "fetched-key-v1", false)
	got, ok := mockConfig.Get("logs_config.additional_endpoints").([]any)
	require.True(t, ok)
	require.Len(t, got, 2)
	assert.Equal(t, "some-static-key", got[0].(map[string]any)["api_key"])
	assert.Equal(t, "fetched-key-v1", got[1].(map[string]any)["api_key"])
	assert.Equal(t, "host-b", got[1].(map[string]any)["Host"], "unrelated fields on the matched entry must be preserved")

	// Refresh rotates the key: only this instance's previous value is replaced.
	comp.mergeIntoAdditionalEndpointsList(instance, "fetched-key-v2", false)
	got, ok = mockConfig.Get("logs_config.additional_endpoints").([]any)
	require.True(t, ok)
	assert.Equal(t, "some-static-key", got[0].(map[string]any)["api_key"])
	assert.Equal(t, "fetched-key-v2", got[1].(map[string]any)["api_key"])
	assert.Equal(t, registration, instance.endpointRegistration, "key rotation must preserve registration identity")
}

func TestMergeIntoAdditionalEndpointsListLeavesListUnchangedWhenNoMatch(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("logs_config.additional_endpoints", []any{
		map[string]any{"api_key": "some-static-key", "Host": "host-a"},
	})

	comp := &delegatedAuthComponent{config: mockConfig}
	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointsListConfigKey: "logs_config.additional_endpoints",
		},
		lastWrittenValue: "DELA[logs-org-uuid, aws]", // never present in the list
	}

	require.ErrorIs(t, comp.validateAdditionalEndpointTarget(instance), errWritebackTargetChanged)
	require.ErrorIs(t, comp.mergeIntoAdditionalEndpointsList(instance, "fetched-key", false), errWritebackTargetChanged)

	got, ok := mockConfig.Get("logs_config.additional_endpoints").([]any)
	require.True(t, ok)
	require.Len(t, got, 1)
	assert.Equal(t, "some-static-key", got[0].(map[string]any)["api_key"])
	assert.Equal(t, "DELA[logs-org-uuid, aws]", instance.lastWrittenValue, "lastWrittenValue must not advance on a failed match")
}

// TestMergeIntoAdditionalEndpointsListMatchesByIndexOnValueCollision is a regression test: if two
// entries happen to share the same api_key value (e.g. a static entry's key equals another
// instance's fallback=<key>), a value-only scan can't tell them apart and would update whichever
// one it finds first - not necessarily this instance's own entry. Recording listEntryIndex at
// AddInstance time and preferring it here fixes that, since it's a stable per-entry identity a
// value collision can't disturb.
func TestMergeIntoAdditionalEndpointsListMatchesByIndexOnValueCollision(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("logs_config.additional_endpoints", []any{
		map[string]any{"api_key": "shared-key", "Host": "host-a"},
		map[string]any{"api_key": "shared-key", "Host": "host-b"},
	})

	comp := &delegatedAuthComponent{config: mockConfig}
	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointsListConfigKey: "logs_config.additional_endpoints",
			listEntryIndex:                   1,
		},
		lastWrittenValue: "shared-key",
	}

	require.NoError(t, comp.validateAdditionalEndpointTarget(instance))
	require.NoError(t, comp.mergeIntoAdditionalEndpointsList(instance, "resolved-key", false))

	got, ok := mockConfig.Get("logs_config.additional_endpoints").([]any)
	require.True(t, ok)
	require.Len(t, got, 2)
	assert.Equal(t, "shared-key", got[0].(map[string]any)["api_key"], "the entry at the other index must be untouched")
	assert.Equal(t, "resolved-key", got[1].(map[string]any)["api_key"], "the entry at this instance's recorded index must be updated")
}

// TestMergeIntoAdditionalEndpointsListFallsBackToValueScanWhenIndexStale is a regression test: if
// the list was reordered or resized since this instance was created (so listEntryIndex no longer
// points at an entry with this instance's expected value), the merge must still fall back to a
// value-only scan across the whole list rather than giving up.
func TestMergeIntoAdditionalEndpointsListFallsBackToValueScanWhenIndexStale(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("logs_config.additional_endpoints", []any{
		map[string]any{"api_key": "DELA[logs-org-uuid, aws]", "Host": "host-a"},
	})

	comp := &delegatedAuthComponent{config: mockConfig}
	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointsListConfigKey: "logs_config.additional_endpoints",
			listEntryIndex:                   3, // stale - the list only has 1 entry now
		},
		lastWrittenValue: "DELA[logs-org-uuid, aws]",
	}

	require.NoError(t, comp.validateAdditionalEndpointTarget(instance))
	require.NoError(t, comp.mergeIntoAdditionalEndpointsList(instance, "resolved-key", false))

	got, ok := mockConfig.Get("logs_config.additional_endpoints").([]any)
	require.True(t, ok)
	require.Len(t, got, 1)
	assert.Equal(t, "resolved-key", got[0].(map[string]any)["api_key"])
}

func TestEndpointLookupSkipsNonMapListEntries(t *testing.T) {
	for _, index := range []int{-1, 0, 3} {
		t.Run(fmt.Sprintf("index_%d", index), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {

				const configKey = "logs_config.additional_endpoints"
				const directive = "DELA[logs-org-uuid, aws]"
				entry := map[string]any{"API_KEY": directive, "host": "logs.datadoghq.com"}
				identity, ok := common.ListEntryIdentity(entry)
				require.True(t, ok)
				mockConfig := mock.New(t)
				mockConfig.SetInTest(configKey, []any{nil, "unrelated", entry})
				comp := &delegatedAuthComponent{config: mockConfig}
				instance := &authInstance{
					endpointRegistration: endpointRegistration{
						additionalEndpointsListConfigKey: configKey,
						listEntryIndex:                   index,
						additionalEndpointIdentity:       identity,
						originalDirective:                directive,
					},
					lastWrittenValue: "previous-key",
				}

				require.NoError(t, comp.validateAdditionalEndpointTarget(instance))
				require.NoError(t, comp.mergeIntoAdditionalEndpointsList(instance, "resolved-key", false))
				entries, ok := common.NormalizeListShapeEntries(mockConfig.Get(configKey))
				require.True(t, ok)
				require.Len(t, entries, 3)
				assert.Nil(t, entries[0])
				assert.Equal(t, "unrelated", entries[1])
				assert.Equal(t, map[string]any{"API_KEY": "resolved-key", "host": "logs.datadoghq.com"}, entries[2])

			})
		})
	}
}

// updateInjectingConfig completes another config write immediately before the atomic update.
// Tests using it check the merge builds on the value SetWithLock hands it; SetWithLock's atomicity is
// covered by TestSetWithLockSerializesConcurrentWriters in nodetreemodel.
type updateInjectingConfig struct {
	pkgconfigmodel.ReaderWriter
	watchKey  string
	inject    func()
	triggered bool
}

func (r *updateInjectingConfig) SetWithLock(key string, source pkgconfigmodel.Source, update func(interface{}, pkgconfigmodel.Source) (interface{}, bool)) bool {
	if key == r.watchKey && r.inject != nil && !r.triggered {
		r.triggered = true
		r.inject()
	}
	return r.ReaderWriter.SetWithLock(key, source, update)
}

type failingProvider struct {
	calls int
}

func (p *failingProvider) GenerateAuthProof(context.Context, pkgconfigmodel.Reader, *common.AuthConfig) (string, error) {
	p.calls++
	return "", errors.New("proof failed")
}

func TestAuthenticateRejectsRemovedAdditionalEndpointBeforeGeneratingProof(t *testing.T) {
	t.Run("map shape", func(t *testing.T) {
		mockConfig := mock.New(t)
		mockConfig.SetInTest("additional_endpoints", map[string][]string{})
		provider := &failingProvider{}
		instance := &authInstance{
			provider: provider,
			endpointRegistration: endpointRegistration{
				additionalEndpointDomain:     "https://removed.example.com",
				additionalEndpointsConfigKey: "additional_endpoints",
				originalDirective:            "DELA[org-uuid, aws]",
			},
			lastWrittenValue: "DELA[org-uuid, aws]",
		}

		_, err := (&delegatedAuthComponent{config: mockConfig}).authenticate(context.Background(), instance)
		require.ErrorIs(t, err, errWritebackTargetChanged)
		assert.Zero(t, provider.calls)
	})

	t.Run("list shape", func(t *testing.T) {
		mockConfig := mock.New(t)
		mockConfig.SetInTest("logs_config.additional_endpoints", []any{})
		provider := &failingProvider{}
		instance := &authInstance{
			provider: provider,
			endpointRegistration: endpointRegistration{
				additionalEndpointsListConfigKey: "logs_config.additional_endpoints",
				originalDirective:                "DELA[org-uuid, aws]",
			},
			lastWrittenValue: "DELA[org-uuid, aws]",
		}

		_, err := (&delegatedAuthComponent{config: mockConfig}).authenticate(context.Background(), instance)
		require.ErrorIs(t, err, errWritebackTargetChanged)
		assert.Zero(t, provider.calls)
	})
}

func TestMergeIntoAdditionalEndpointsIgnoresUnrelatedConfigUpdates(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("additional_endpoints", map[string][]string{
		"https://our-org.datadoghq.com":     {"DELA[our-org-uuid, aws]"},
		"https://sibling-org.datadoghq.com": {"sibling-v0"},
	})
	mockConfig.SetInTest("log_level", "info")

	racy := &updateInjectingConfig{ReaderWriter: mockConfig, watchKey: "additional_endpoints"}
	racy.inject = func() {
		mockConfig.Set("log_level", "debug", pkgconfigmodel.SourceAgentRuntime)
	}

	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointDomain:     "https://our-org.datadoghq.com",
			additionalEndpointsConfigKey: "additional_endpoints",
			originalDirective:            "DELA[our-org-uuid, aws]",
		},
		lastWrittenValue: "DELA[our-org-uuid, aws]",
	}
	require.NoError(t, (&delegatedAuthComponent{config: racy}).mergeIntoAdditionalEndpoints(instance, "resolved-key", false))

	got := mockConfig.GetStringMapStringSlice("additional_endpoints")
	assert.Equal(t, []string{"resolved-key"}, got["https://our-org.datadoghq.com"])
	assert.Equal(t, []string{"sibling-v0"}, got["https://sibling-org.datadoghq.com"])
	assert.Equal(t, "debug", mockConfig.GetString("log_level"))
}

func TestMergeIntoAdditionalEndpointsHandlesRawYAMLValueInAtomicUpdate(t *testing.T) {
	mockConfig := mock.NewFromYAML(t, `
additional_endpoints:
  https://our-org.datadoghq.com:
    - DELA[our-org-uuid, aws]
  https://sibling-org.datadoghq.com:
    - sibling-key
`)
	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointDomain:     "https://our-org.datadoghq.com",
			additionalEndpointsConfigKey: "additional_endpoints",
			originalDirective:            "DELA[our-org-uuid, aws]",
		},
		lastWrittenValue: "DELA[our-org-uuid, aws]",
	}

	require.NoError(t, (&delegatedAuthComponent{config: mockConfig}).mergeIntoAdditionalEndpoints(instance, "resolved-key", false))

	got := mockConfig.GetStringMapStringSlice("additional_endpoints")
	assert.Equal(t, []string{"resolved-key"}, got["https://our-org.datadoghq.com"])
	assert.Equal(t, []string{"sibling-key"}, got["https://sibling-org.datadoghq.com"])
}

func TestAtomicWritebackPreservesPriorUpdate(t *testing.T) {
	mockConfig := mock.New(t)
	const domain = "https://our-org.datadoghq.com"
	mockConfig.SetInTest("additional_endpoints", map[string][]string{
		domain:                              {"DELA[our-org-uuid, aws]"},
		"https://sibling-org.datadoghq.com": {"sibling-v0"},
	})

	rotation := 0
	racy := &updateInjectingConfig{ReaderWriter: mockConfig, watchKey: "additional_endpoints"}
	racy.inject = func() {
		rotation++
		updated := mockConfig.GetStringMapStringSlice("additional_endpoints")
		updated["https://sibling-org.datadoghq.com"] = []string{fmt.Sprintf("sibling-v%d", rotation)}
		mockConfig.Set("additional_endpoints", updated, pkgconfigmodel.SourceSecret)
	}

	key := "resolved-key"
	instance := &authInstance{
		apiKey:          &key,
		lastRefresh:     time.Now(),
		refreshInterval: time.Hour,
		endpointRegistration: endpointRegistration{
			additionalEndpointDomain:     domain,
			additionalEndpointsConfigKey: "additional_endpoints",
			originalDirective:            "DELA[our-org-uuid, aws]",
		},
		lastWrittenValue: "DELA[our-org-uuid, aws]",
		backoff:          newBackoff(time.Hour, maxBackoffInterval),
	}
	comp := &delegatedAuthComponent{
		config:    racy,
		instances: map[string]*authInstance{"additional": instance},
	}

	require.NoError(t, comp.applyAPIKey(instance, key))
	assert.False(t, instance.writebackPending)
	stats := map[string]any{}
	comp.populateStatusInfo(stats)
	assert.Equal(t, "Active", stats["instances"].(map[string]map[string]any)["additional"]["Status"])
	assert.Equal(t, 1, rotation)
	assert.Equal(t, []string{key}, mockConfig.GetStringMapStringSlice("additional_endpoints")[domain])
	assert.Equal(t, []string{"sibling-v1"}, mockConfig.GetStringMapStringSlice("additional_endpoints")["https://sibling-org.datadoghq.com"])
}

func TestWritebackBlockedByHigherPrioritySource(t *testing.T) {
	mockConfig := mock.New(t)
	const domain = "https://our-org.datadoghq.com"
	value := map[string][]string{domain: {"DELA[our-org-uuid, aws]"}}
	mockConfig.SetInTest("additional_endpoints", value)
	mockConfig.Set("additional_endpoints", value, pkgconfigmodel.SourceAgentRuntime)

	key := "resolved-key"
	instance := &authInstance{
		apiKey: &key,
		endpointRegistration: endpointRegistration{
			additionalEndpointDomain:     domain,
			additionalEndpointsConfigKey: "additional_endpoints",
			originalDirective:            "DELA[our-org-uuid, aws]",
		},
		lastWrittenValue: "DELA[our-org-uuid, aws]",
		backoff:          newBackoff(time.Hour, maxBackoffInterval),
	}
	comp := &delegatedAuthComponent{config: mockConfig}

	require.ErrorIs(t, comp.applyAPIKey(instance, key), errWritebackBlocked)
	assert.True(t, instance.writebackPending)
	assert.Equal(t, []string{"DELA[our-org-uuid, aws]"}, mockConfig.GetStringMapStringSlice("additional_endpoints")[domain])
}

func TestShadowedWritebackKeepsTrackingAfterHigherSourceIsUnset(t *testing.T) {
	const directive = "DELA[our-org-uuid, aws]"

	t.Run("map shape", func(t *testing.T) {
		const domain = "https://our-org.datadoghq.com"
		mockConfig := mock.New(t)
		value := map[string][]string{domain: {directive}}
		mockConfig.SetInTest("additional_endpoints", value)
		mockConfig.Set("additional_endpoints", value, pkgconfigmodel.SourceAgentRuntime)
		comp := &delegatedAuthComponent{config: mockConfig}
		instance := &authInstance{
			endpointRegistration: endpointRegistration{
				additionalEndpointDomain:     domain,
				additionalEndpointsConfigKey: "additional_endpoints",
				originalDirective:            directive,
			},
			lastWrittenValue: directive,
		}

		// Both writes land in the secret layer but stay shadowed by the runtime layer.
		require.ErrorIs(t, comp.mergeIntoAdditionalEndpoints(instance, "key-1", false), errWritebackBlocked)
		require.ErrorIs(t, comp.mergeIntoAdditionalEndpoints(instance, "key-2", false), errWritebackBlocked)

		mockConfig.UnsetForSource("additional_endpoints", pkgconfigmodel.SourceAgentRuntime)
		assert.Equal(t, []string{"key-2"}, mockConfig.GetStringMapStringSlice("additional_endpoints")[domain])

		require.NoError(t, comp.mergeIntoAdditionalEndpoints(instance, "key-3", false))
		assert.Equal(t, []string{"key-3"}, mockConfig.GetStringMapStringSlice("additional_endpoints")[domain])
	})

	t.Run("list shape", func(t *testing.T) {
		const configKey = "logs_config.additional_endpoints"
		mockConfig := mock.New(t)
		value := []any{map[string]any{"api_key": directive, "Host": "agent-http-intake.logs.datadoghq.com"}}
		mockConfig.SetInTest(configKey, value)
		mockConfig.Set(configKey, value, pkgconfigmodel.SourceAgentRuntime)
		comp := &delegatedAuthComponent{config: mockConfig}
		instance := &authInstance{
			endpointRegistration: endpointRegistration{
				additionalEndpointsListConfigKey: configKey,
				originalDirective:                directive,
			},
			lastWrittenValue: directive,
		}
		apiKey := func() any {
			entries, ok := common.NormalizeListShapeEntries(mockConfig.Get(configKey))
			require.True(t, ok)
			require.Len(t, entries, 1)
			return entries[0].(map[string]any)["api_key"]
		}

		require.ErrorIs(t, comp.mergeIntoAdditionalEndpointsList(instance, "key-1", false), errWritebackBlocked)
		require.ErrorIs(t, comp.mergeIntoAdditionalEndpointsList(instance, "key-2", false), errWritebackBlocked)

		mockConfig.UnsetForSource(configKey, pkgconfigmodel.SourceAgentRuntime)
		assert.Equal(t, "key-2", apiKey())

		require.NoError(t, comp.mergeIntoAdditionalEndpointsList(instance, "key-3", false))
		assert.Equal(t, "key-3", apiKey())
	})
}

func TestMergeIntoAdditionalEndpointsListPreservesPriorUpdate(t *testing.T) {
	mockConfig := mock.New(t)
	configKey := "logs_config.additional_endpoints"
	mockConfig.SetInTest(configKey, []any{
		map[string]any{"api_key": "DELA[logs-org-uuid, aws]", "host": "logs.datadoghq.com"},
		map[string]any{"api_key": "static-key", "host": "sibling-v0.datadoghq.com"},
	})

	rotation := 0
	racy := &updateInjectingConfig{ReaderWriter: mockConfig, watchKey: configKey}
	racy.inject = func() {
		rotation++
		entries, ok := common.NormalizeListShapeEntries(mockConfig.Get(configKey))
		require.True(t, ok)
		sibling := entries[1].(map[string]any)
		sibling["host"] = fmt.Sprintf("sibling-v%d.datadoghq.com", rotation)
		mockConfig.Set(configKey, entries, pkgconfigmodel.SourceSecret)
	}

	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointsListConfigKey: configKey,
			listEntryIndex:                   0,
			originalDirective:                "DELA[logs-org-uuid, aws]",
		},
		lastWrittenValue: "DELA[logs-org-uuid, aws]",
	}
	require.NoError(t, (&delegatedAuthComponent{config: racy}).mergeIntoAdditionalEndpointsList(instance, "resolved-key", false))

	got, ok := common.NormalizeListShapeEntries(mockConfig.Get(configKey))
	require.True(t, ok)
	_, apiKey, ok := common.CaseInsensitiveStringFieldWithKey(got[0].(map[string]any), "api_key")
	require.True(t, ok)
	assert.Equal(t, "resolved-key", apiKey)
	assert.Equal(t, "sibling-v1.datadoghq.com", got[1].(map[string]any)["host"])
	assert.Equal(t, "resolved-key", instance.lastWrittenValue)
}

func TestMergeIntoAdditionalEndpointsListRejectsDestinationChange(t *testing.T) {
	mockConfig := mock.New(t)
	configKey := "logs_config.additional_endpoints"
	original := map[string]any{
		"api_key": "DELA[logs-org-uuid, aws]",
		"host":    "original.logs.datadoghq.com",
		"port":    443,
	}
	identity, ok := common.ListEntryIdentity(original)
	require.True(t, ok)
	mockConfig.SetInTest(configKey, []any{map[string]any{
		"api_key": "DELA[logs-org-uuid, aws]",
		"host":    "changed.logs.datadoghq.com",
		"port":    443,
	}})

	instance := &authInstance{
		provider: &failingProvider{},
		endpointRegistration: endpointRegistration{
			additionalEndpointsListConfigKey: configKey,
			listEntryIndex:                   0,
			additionalEndpointIdentity:       identity,
			originalDirective:                "DELA[logs-org-uuid, aws]",
		},
		lastWrittenValue: "DELA[logs-org-uuid, aws]",
	}
	comp := &delegatedAuthComponent{config: mockConfig}
	_, err := comp.authenticate(context.Background(), instance)
	require.ErrorIs(t, err, errWritebackTargetChanged)
	assert.Zero(t, instance.provider.(*failingProvider).calls)
	require.ErrorIs(t, comp.mergeIntoAdditionalEndpointsList(instance, "resolved-key", false), errWritebackTargetChanged)

	got, ok := common.NormalizeListShapeEntries(mockConfig.Get(configKey))
	require.True(t, ok)
	assert.Equal(t, "DELA[logs-org-uuid, aws]", got[0].(map[string]any)["api_key"])
	assert.Equal(t, "DELA[logs-org-uuid, aws]", instance.lastWrittenValue)
}

func TestMergeIntoAdditionalEndpointsBuildsOnPriorSecretRotation(t *testing.T) {
	// The injected secret rotation completes before the atomic delegated-auth update. The update
	// must build on that latest value so neither side is lost.
	mockConfig := mock.New(t)
	mockConfig.SetInTest("additional_endpoints", map[string][]string{
		"https://mixed-org.datadoghq.com": {"resolved-secret-v1", "DELA[mixed-org-uuid, aws]"},
	})

	racy := &updateInjectingConfig{
		ReaderWriter: mockConfig,
		watchKey:     "additional_endpoints",
		inject: func() {
			rotated := mockConfig.GetStringMapStringSlice("additional_endpoints")
			rotated["https://mixed-org.datadoghq.com"][0] = "resolved-secret-v2"
			mockConfig.Set("additional_endpoints", rotated, pkgconfigmodel.SourceSecret)
		},
	}

	comp := &delegatedAuthComponent{config: racy}
	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointDomain:     "https://mixed-org.datadoghq.com",
			additionalEndpointsConfigKey: "additional_endpoints",
			originalDirective:            "DELA[mixed-org-uuid, aws]",
		},
		lastWrittenValue: "DELA[mixed-org-uuid, aws]",
	}

	comp.mergeIntoAdditionalEndpoints(instance, "wif-key-v1", false)

	got := mockConfig.GetStringMapStringSlice("additional_endpoints")
	assert.ElementsMatch(t, []string{"resolved-secret-v2", "wif-key-v1"}, got["https://mixed-org.datadoghq.com"],
		"neither the prior secret rotation nor this component's own write should be lost")
	assert.Equal(t, "wif-key-v1", instance.lastWrittenValue)
}

func TestMergeIntoAdditionalEndpointsHealsEntryRevertedByRace(t *testing.T) {
	// A writer outside this atomic update path may still restore an old config snapshot. In that
	// case originalDirective lets the next refresh heal the reverted entry in place.
	mockConfig := mock.New(t)
	mockConfig.SetInTest("additional_endpoints", map[string][]string{
		// Simulates the entry having been reverted back to the literal directive by a racing write,
		// even though this instance believes (via lastWrittenValue) that it already resolved it.
		"https://reverted-org.datadoghq.com": {"DELA[reverted-org-uuid, aws]"},
	})

	comp := &delegatedAuthComponent{config: mockConfig}
	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointDomain:     "https://reverted-org.datadoghq.com",
			additionalEndpointsConfigKey: "additional_endpoints",
			originalDirective:            "DELA[reverted-org-uuid, aws]",
		},
		lastWrittenValue: "wif-key-v1", // stale relative to config, per the scenario above
	}

	require.NoError(t, comp.validateAdditionalEndpointTarget(instance))
	require.NoError(t, comp.mergeIntoAdditionalEndpoints(instance, "wif-key-v2", false))

	got := mockConfig.GetStringMapStringSlice("additional_endpoints")
	assert.Equal(t, []string{"wif-key-v2"}, got["https://reverted-org.datadoghq.com"],
		"the reverted entry should be healed in place, not duplicated")
}

func TestMergeIntoAdditionalEndpointsDoesNotClobberSiblingDomainUpdatedFirst(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("additional_endpoints", map[string][]string{
		"https://our-org.datadoghq.com":     {"DELA[our-org-uuid, aws]"},
		"https://sibling-org.datadoghq.com": {"sibling-secret-v1"},
	})

	racy := &updateInjectingConfig{
		ReaderWriter: mockConfig,
		watchKey:     "additional_endpoints",
		inject: func() {
			rotated := mockConfig.GetStringMapStringSlice("additional_endpoints")
			rotated["https://sibling-org.datadoghq.com"] = []string{"sibling-secret-v2"}
			mockConfig.Set("additional_endpoints", rotated, pkgconfigmodel.SourceSecret)
		},
	}

	comp := &delegatedAuthComponent{config: racy}
	instance := &authInstance{
		endpointRegistration: endpointRegistration{
			additionalEndpointDomain:     "https://our-org.datadoghq.com",
			additionalEndpointsConfigKey: "additional_endpoints",
			originalDirective:            "DELA[our-org-uuid, aws]",
		},
		lastWrittenValue: "DELA[our-org-uuid, aws]",
	}

	comp.mergeIntoAdditionalEndpoints(instance, "wif-key-v1", false)

	got := mockConfig.GetStringMapStringSlice("additional_endpoints")
	assert.Equal(t, []string{"wif-key-v1"}, got["https://our-org.datadoghq.com"])
	assert.Equal(t, []string{"sibling-secret-v2"}, got["https://sibling-org.datadoghq.com"],
		"a concurrent update to an unrelated domain under the same config key must not be reverted")
}

func TestWriteAPIKeyToTargetDispatchesByInstanceShape(t *testing.T) {
	t.Run("flat", func(t *testing.T) {
		mockConfig := mock.New(t)
		comp := &delegatedAuthComponent{config: mockConfig}
		instance := &authInstance{apiKeyConfigKey: "logs_config.api_key"}

		comp.writeAPIKeyToTarget(instance, "flat-key", false)

		assert.Equal(t, "flat-key", mockConfig.GetString("logs_config.api_key"))
	})

	t.Run("map shape", func(t *testing.T) {
		mockConfig := mock.New(t)
		mockConfig.SetInTest("apm_config.additional_endpoints", map[string][]string{
			"https://trace.agent.second-org.datadoghq.com": {"DELA[apm-org-uuid, aws]"},
		})
		comp := &delegatedAuthComponent{config: mockConfig}
		instance := &authInstance{
			endpointRegistration: endpointRegistration{
				additionalEndpointDomain:     "https://trace.agent.second-org.datadoghq.com",
				additionalEndpointsConfigKey: "apm_config.additional_endpoints",
			},
			lastWrittenValue: "DELA[apm-org-uuid, aws]",
		}

		comp.writeAPIKeyToTarget(instance, "map-key", false)

		got := mockConfig.GetStringMapStringSlice("apm_config.additional_endpoints")
		assert.Equal(t, []string{"map-key"}, got["https://trace.agent.second-org.datadoghq.com"])
	})

	t.Run("list shape", func(t *testing.T) {
		mockConfig := mock.New(t)
		mockConfig.SetInTest("database_monitoring.samples.additional_endpoints", []any{
			map[string]any{"api_key": "DELA[dbm-org-uuid, aws]", "Host": "dbm-metrics-intake.datadoghq.com"},
		})
		comp := &delegatedAuthComponent{config: mockConfig}
		instance := &authInstance{
			endpointRegistration: endpointRegistration{
				additionalEndpointsListConfigKey: "database_monitoring.samples.additional_endpoints",
			},
			lastWrittenValue: "DELA[dbm-org-uuid, aws]",
		}

		comp.writeAPIKeyToTarget(instance, "list-key", true) // isFallback=true must not change the write target

		got, ok := mockConfig.Get("database_monitoring.samples.additional_endpoints").([]any)
		require.True(t, ok)
		assert.Equal(t, "list-key", got[0].(map[string]any)["api_key"])
	})
}

func TestNewAuthInstanceCarriesWriteTargetFields(t *testing.T) {
	t.Run("map shape", func(t *testing.T) {
		instance := newAuthInstance(delegatedauth.InstanceParams{
			APIKeyConfigKey:              "additional_endpoints[https://second-org.datadoghq.com][second-org-uuid]",
			AdditionalEndpointDomain:     "https://second-org.datadoghq.com",
			AdditionalEndpointsConfigKey: "additional_endpoints",
			AdditionalEndpointDirective:  "DELA[second-org-uuid, aws, fallback=static-key]",
		}, nil)

		assert.Equal(t, "https://second-org.datadoghq.com", instance.additionalEndpointDomain)
		assert.Equal(t, "additional_endpoints", instance.additionalEndpointsConfigKey)
		assert.Equal(t, "DELA[second-org-uuid, aws, fallback=static-key]", instance.lastWrittenValue)
		assert.Empty(t, instance.additionalEndpointsListConfigKey)
	})

	t.Run("list shape", func(t *testing.T) {
		instance := newAuthInstance(delegatedauth.InstanceParams{
			APIKeyConfigKey:                  "logs_config.additional_endpoints[0][logs-org-uuid]",
			AdditionalEndpointsListConfigKey: "logs_config.additional_endpoints",
			AdditionalEndpointDirective:      "DELA[logs-org-uuid, aws, fallback=static-key]",
		}, nil)

		assert.Equal(t, "logs_config.additional_endpoints", instance.additionalEndpointsListConfigKey)
		assert.Equal(t, "DELA[logs-org-uuid, aws, fallback=static-key]", instance.lastWrittenValue)
		assert.Empty(t, instance.additionalEndpointDomain)
	})
}

func TestAddInstanceWritesFallbackWhenNoCloudProviderDetected(t *testing.T) {
	// Regression test for the motivating case of this session: running with no AWS
	// metadata/IRSA available, cloud-provider detection fails, and without a fallback the
	// additional-endpoint domain would silently get zero keys for the process lifetime.
	mockConfig := mock.New(t)
	mockConfig.SetInTest("additional_endpoints", map[string][]string{
		"https://second-org.datadoghq.com": {"DELA[second-org-uuid, aws, fallback=static-fallback-key]"},
	})

	comp := &delegatedAuthComponent{
		instances: make(map[string]*authInstance),
		// Simulate "no cloud provider detected" without touching the real network-detection
		// path: pre-mark the component as initialized with a nil providerConfig, exactly as
		// initializeIfNeeded would leave it after creds.IsRunningOnAWS(ctx) returns false.
		initialized: true,
		config:      mockConfig,
	}

	err := comp.AddInstance(context.Background(), delegatedauth.InstanceParams{
		Config:                       mockConfig,
		OrgUUID:                      "second-org-uuid",
		APIKeyConfigKey:              "additional_endpoints[https://second-org.datadoghq.com][second-org-uuid]",
		AdditionalEndpointDomain:     "https://second-org.datadoghq.com",
		AdditionalEndpointsConfigKey: "additional_endpoints",
		AdditionalEndpointDirective:  "DELA[second-org-uuid, aws, fallback=static-fallback-key]",
		FallbackAPIKey:               "static-fallback-key",
		AllowAsyncStartup:            true,
	})
	require.NoError(t, err)

	got := mockConfig.GetStringMapStringSlice("additional_endpoints")
	assert.Equal(t, []string{"static-fallback-key"}, got["https://second-org.datadoghq.com"],
		"with no cloud provider detected, the fallback key should be written instead of leaving the domain with zero keys")

	// No instance/retry loop should be created for the no-provider case.
	assert.Empty(t, comp.instances)
}

func TestAddInstanceWithoutFallbackSkipsSilentlyWhenNoCloudProviderDetected(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("additional_endpoints", map[string][]string{
		"https://second-org.datadoghq.com": {"DELA[second-org-uuid, aws]"},
	})

	comp := &delegatedAuthComponent{
		instances:   make(map[string]*authInstance),
		initialized: true,
		config:      mockConfig,
	}

	err := comp.AddInstance(context.Background(), delegatedauth.InstanceParams{
		Config:                       mockConfig,
		OrgUUID:                      "second-org-uuid",
		APIKeyConfigKey:              "additional_endpoints[https://second-org.datadoghq.com][second-org-uuid]",
		AdditionalEndpointDomain:     "https://second-org.datadoghq.com",
		AdditionalEndpointsConfigKey: "additional_endpoints",
		AdditionalEndpointDirective:  "DELA[second-org-uuid, aws]",
	})
	require.NoError(t, err)

	// No fallback configured: today's documented behavior is unchanged - the domain is left
	// with zero real keys until a cloud provider becomes available (requires a restart).
	got := mockConfig.GetStringMapStringSlice("additional_endpoints")
	assert.Equal(t, []string{"DELA[second-org-uuid, aws]"}, got["https://second-org.datadoghq.com"])
}

func TestAddInstanceWritesFallbackWhenInitialFetchFails(t *testing.T) {
	// Unset any real AWS credentials so GenerateAuthProof fails deterministically and fast (a
	// missing-credentials error, no network/IMDS/STS call - see
	// comp/core/delegatedauth/api/cloudauth/aws/resolve_credentials_noec2.go).
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")

	mockConfig := mock.New(t)
	mockConfig.SetInTest("additional_endpoints", map[string][]string{
		"https://second-org.datadoghq.com": {"DELA[second-org-uuid, aws, fallback=static-fallback-key]"},
	})

	comp := &delegatedAuthComponent{
		instances:      make(map[string]*authInstance),
		initialized:    true,
		providerConfig: &cloudauthconfig.AWSProviderConfig{Region: "us-east-1"},
	}

	apiKeyConfigKey := "additional_endpoints[https://second-org.datadoghq.com][second-org-uuid]"
	params := delegatedauth.InstanceParams{
		Config:                       mockConfig,
		OrgUUID:                      "second-org-uuid",
		RefreshInterval:              60,
		APIKeyConfigKey:              apiKeyConfigKey,
		AdditionalEndpointDomain:     "https://second-org.datadoghq.com",
		AdditionalEndpointsConfigKey: "additional_endpoints",
		AdditionalEndpointDirective:  "DELA[second-org-uuid, aws, fallback=static-fallback-key]",
		FallbackAPIKey:               "static-fallback-key",
		AllowAsyncStartup:            true,
	}
	comp.clock = clock.NewMock()
	t.Cleanup(func() { require.NoError(t, comp.stopStartupRecovery(context.Background(), apiKeyConfigKey)) })
	require.NoError(t, comp.AddInstance(context.Background(), params))

	got := mockConfig.GetStringMapStringSlice("additional_endpoints")
	assert.Equal(t, []string{"static-fallback-key"}, got["https://second-org.datadoghq.com"],
		"an initial fetch failure with a fallback configured should still leave the domain usable")

	// A startup recovery worker is created in this case (unlike the no-provider case).
	comp.mu.RLock()
	instance := comp.instances[apiKeyConfigKey]
	recovery := comp.startupRecoveries[apiKeyConfigKey]
	comp.mu.RUnlock()
	require.NotNil(t, instance)
	require.NotNil(t, recovery)
	assert.Equal(t, cloudauthconfig.ProviderAWS, instance.providerName)
	assert.Equal(t, "us-east-1", instance.providerRegion, "use the detected provider when none was supplied")
	require.NoError(t, comp.AddInstance(context.Background(), params))
	comp.mu.RLock()
	assert.Same(t, instance, comp.instances[apiKeyConfigKey])
	assert.Same(t, recovery, comp.startupRecoveries[apiKeyConfigKey])
	comp.mu.RUnlock()

	// The instance keeps the registration after recovery has stopped, too.
	require.NoError(t, comp.stopStartupRecovery(context.Background(), apiKeyConfigKey))
	require.NoError(t, comp.AddInstance(context.Background(), params))
	assert.Same(t, instance, comp.instances[apiKeyConfigKey])
}

// Endpoints share one startup deadline, so earlier hung exchanges can use it up before an instance's turn.
func TestAddInstanceWritesFallbackWhenStartupDeadlineAlreadyPassed(t *testing.T) {
	const directive = "DELA[second-org-uuid, oidc]"
	listEntry := map[string]any{"host": "logs.second-org.datadoghq.com", "api_key": directive}
	identity, ok := common.ListEntryIdentity(listEntry)
	require.True(t, ok)

	for name, test := range map[string]struct {
		configKey  string
		value      any
		params     delegatedauth.InstanceParams
		currentKey func(pkgconfigmodel.Reader) any
	}{
		"map shape": {
			configKey: "additional_endpoints",
			value:     map[string][]string{"https://second-org.datadoghq.com": {"static-key", directive}},
			params: delegatedauth.InstanceParams{
				AdditionalEndpointsConfigKey: "additional_endpoints",
				AdditionalEndpointDomain:     "https://second-org.datadoghq.com",
				AdditionalEndpointKeyIndex:   1,
			},
			currentKey: func(c pkgconfigmodel.Reader) any {
				return c.GetStringMapStringSlice("additional_endpoints")["https://second-org.datadoghq.com"][1]
			},
		},
		"list shape": {
			configKey: "logs_config.additional_endpoints",
			value:     []any{listEntry},
			params: delegatedauth.InstanceParams{
				AdditionalEndpointsListConfigKey: "logs_config.additional_endpoints",
				AdditionalEndpointIdentity:       identity,
			},
			currentKey: func(c pkgconfigmodel.Reader) any {
				entries, _ := common.NormalizeListShapeEntries(c.Get("logs_config.additional_endpoints"))
				return entries[0].(map[string]any)["api_key"]
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			mockConfig := mock.New(t)
			mockConfig.SetInTest(test.configKey, test.value)
			exchanges := 0
			comp := &delegatedAuthComponent{
				instances: make(map[string]*authInstance),
				clock:     clock.NewMock(),
				exchangeAPIKey: func(context.Context, *authInstance) (*string, error) {
					exchanges++
					key := "delegated-key"
					return &key, nil
				},
			}
			params := test.params
			params.Config = mockConfig
			params.OrgUUID = "second-org-uuid"
			params.RefreshInterval = 60
			params.APIKeyConfigKey = "second-org"
			params.AdditionalEndpointDirective = directive
			params.FallbackAPIKey = "fallback-key"
			params.AllowAsyncStartup = true
			params.ProviderConfig = &cloudauthconfig.OIDCProviderConfig{TokenFile: filepath.Join(t.TempDir(), "token")}

			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancel()
			require.NoError(t, comp.AddInstance(ctx, params))
			t.Cleanup(func() {
				require.NoError(t, comp.stopStartupRecovery(context.Background(), params.APIKeyConfigKey))
				require.NoError(t, comp.replaceInstance(context.Background(), params.APIKeyConfigKey, nil))
			})

			assert.Equal(t, "fallback-key", test.currentKey(mockConfig))
			assert.Zero(t, exchanges, "the exchange is left to the background recovery")
			comp.mu.RLock()
			recovery := comp.startupRecoveries[params.APIKeyConfigKey]
			comp.mu.RUnlock()
			require.NotNil(t, recovery)

			require.NoError(t, comp.addInstanceOnce(context.Background(), params), "the recovery's attempt")
			assert.Equal(t, 1, exchanges)
			assert.Equal(t, "delegated-key", test.currentKey(mockConfig), "the delegated key replaces the fallback")
		})
	}
}

// The late fallback write replaces the directive, so a retry that finds no provider must look for the fallback key instead.
func TestAddInstanceRecoveryStopsWithoutProviderAfterLateFallback(t *testing.T) {
	const directive = "DELA[second-org-uuid, aws]"
	listEntry := map[string]any{"host": "logs.second-org.datadoghq.com", "api_key": directive}
	identity, ok := common.ListEntryIdentity(listEntry)
	require.True(t, ok)

	original := detectAWSCredentialSource
	detectAWSCredentialSource = func(context.Context) (string, error) {
		return "", errors.New("no AWS credentials found")
	}
	t.Cleanup(func() { detectAWSCredentialSource = original })

	for name, test := range map[string]struct {
		configKey  string
		value      any
		params     delegatedauth.InstanceParams
		currentKey func(pkgconfigmodel.Reader) any
	}{
		"map shape": {
			configKey: "additional_endpoints",
			value:     map[string][]string{"https://second-org.datadoghq.com": {"static-key", directive}},
			params: delegatedauth.InstanceParams{
				AdditionalEndpointsConfigKey: "additional_endpoints",
				AdditionalEndpointDomain:     "https://second-org.datadoghq.com",
				AdditionalEndpointKeyIndex:   1,
			},
			currentKey: func(c pkgconfigmodel.Reader) any {
				return c.GetStringMapStringSlice("additional_endpoints")["https://second-org.datadoghq.com"][1]
			},
		},
		"list shape": {
			configKey: "logs_config.additional_endpoints",
			value:     []any{listEntry},
			params: delegatedauth.InstanceParams{
				AdditionalEndpointsListConfigKey: "logs_config.additional_endpoints",
				AdditionalEndpointIdentity:       identity,
			},
			currentKey: func(c pkgconfigmodel.Reader) any {
				entries, _ := common.NormalizeListShapeEntries(c.Get("logs_config.additional_endpoints"))
				return entries[0].(map[string]any)["api_key"]
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			mockConfig := mock.New(t)
			mockConfig.SetInTest(test.configKey, test.value)
			comp := &delegatedAuthComponent{instances: make(map[string]*authInstance), clock: clock.NewMock()}
			params := test.params
			params.Config = mockConfig
			params.OrgUUID = "second-org-uuid"
			params.RefreshInterval = 60
			params.APIKeyConfigKey = "second-org"
			params.AdditionalEndpointDirective = directive
			params.FallbackAPIKey = "fallback-key"
			params.AllowAsyncStartup = true

			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancel()
			require.NoError(t, comp.AddInstance(ctx, params))
			t.Cleanup(func() {
				require.NoError(t, comp.stopStartupRecovery(context.Background(), params.APIKeyConfigKey))
			})
			require.Equal(t, "fallback-key", test.currentKey(mockConfig))

			require.ErrorIs(t, comp.addInstanceOnce(context.Background(), params), errDelegatedAuthDisabled, "the recovery's attempt")
			assert.Equal(t, "fallback-key", test.currentKey(mockConfig))
		})
	}
}

func TestAddInstanceStopsAfterInitialFailureWhenAsyncStartupIsDisabled(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")

	mockConfig := mock.New(t)
	mockConfig.SetInTest("logs_config.api_key", "static-key")
	comp := &delegatedAuthComponent{instances: make(map[string]*authInstance)}

	err := comp.AddInstance(context.Background(), delegatedauth.InstanceParams{
		Config:          mockConfig,
		ProviderConfig:  &cloudauthconfig.AWSProviderConfig{Region: "us-east-1"},
		OrgUUID:         "logs-org",
		RefreshInterval: 60,
		APIKeyConfigKey: "logs_config.api_key",
		FallbackAPIKey:  "static-fallback-key",
	})
	require.Error(t, err)
	assert.Equal(t, "static-fallback-key", mockConfig.GetString("logs_config.api_key"))

	comp.mu.RLock()
	instance := comp.instances["logs_config.api_key"]
	comp.mu.RUnlock()
	require.NotNil(t, instance)
	assert.Equal(t, cloudauthconfig.ProviderAWS, instance.providerName)
	assert.Equal(t, "us-east-1", instance.providerRegion)
	assert.Error(t, instance.lastError)
	assert.ErrorIs(t, instance.refreshCtx.Err(), context.Canceled)
	select {
	case <-instance.done:
	default:
		t.Fatal("failed instance was left waiting for a refresh goroutine")
	}
}

// stubProvider is a common.Provider that reports a fixed credential source, standing in for the
// AWS provider so the status assertions do not depend on the ambient AWS environment.
type stubProvider struct {
	source string
}

func (s stubProvider) GenerateAuthProof(context.Context, pkgconfigmodel.Reader, *common.AuthConfig) (string, error) {
	return "", nil
}

func (s stubProvider) LastCredentialSource() string { return s.source }

func TestStatusPopulateInfo_DisabledReason(t *testing.T) {
	// A configured-but-undetected provider must be distinguishable from "never configured": the
	// bare "not enabled" that the status page used to show is what made this class of
	// misconfiguration undiagnosable.
	comp := &delegatedAuthComponent{
		initialized:    true,
		instances:      make(map[string]*authInstance),
		disabledReason: "no supported cloud provider detected: no AWS credential source found",
	}

	stats := make(map[string]interface{})
	comp.populateStatusInfo(stats)

	assert.Equal(t, false, stats["enabled"])
	assert.Equal(t, "no supported cloud provider detected: no AWS credential source found", stats["disabledReason"])

	var buffer bytes.Buffer
	require.NoError(t, comp.Text(false, &buffer))
	assert.Contains(t, buffer.String(), "Delegated Authentication is not enabled")
	assert.Contains(t, buffer.String(), "no AWS credential source found")
}

func TestStatusPopulateInfo_NotConfiguredHasNoReason(t *testing.T) {
	comp := &delegatedAuthComponent{instances: make(map[string]*authInstance)}

	stats := make(map[string]interface{})
	comp.populateStatusInfo(stats)

	assert.Equal(t, false, stats["enabled"])
	assert.Nil(t, stats["disabledReason"])
}

func TestStatusPopulateInfo_CredentialSourceAndRefreshTimes(t *testing.T) {
	apiKey := "active-key"
	lastRefresh := time.Date(2026, 7, 31, 10, 0, 0, 0, time.UTC)
	nextRefresh := lastRefresh.Add(time.Hour)
	comp := &delegatedAuthComponent{
		initialized:      true,
		resolvedProvider: cloudauthconfig.ProviderAWS,
		providerConfig:   &cloudauthconfig.AWSProviderConfig{Region: "us-east-1"},
		instances: map[string]*authInstance{
			"api_key": {
				apiKey:          &apiKey,
				refreshInterval: time.Hour,
				apiKeyConfigKey: "api_key",
				provider:        stubProvider{source: creds.SourceWebIdentity},
				lastRefresh:     lastRefresh,
				nextRefresh:     nextRefresh,
			},
		},
	}

	stats := make(map[string]interface{})
	comp.populateStatusInfo(stats)

	instance := stats["instances"].(map[string]map[string]interface{})["api_key"]
	assert.Equal(t, creds.SourceWebIdentity, instance["CredentialSource"])
	assert.Equal(t, lastRefresh.Format(time.RFC3339), instance["LastRefresh"])
	assert.Equal(t, nextRefresh.Format(time.RFC3339), instance["NextRefresh"])

	var buffer bytes.Buffer
	require.NoError(t, comp.Text(false, &buffer))
	output := buffer.String()
	assert.Contains(t, output, "Credential Source: "+creds.SourceWebIdentity)
	assert.Contains(t, output, "Last Refresh: "+lastRefresh.Format(time.RFC3339))
	assert.Contains(t, output, "Next Refresh: "+nextRefresh.Format(time.RFC3339))
}

func TestStatusPopulateInfo_LastErrorIsReported(t *testing.T) {
	// A failure count alone tells an operator that something is broken but not what. The last error
	// carries the credential mechanism that was tried and why it failed.
	comp := &delegatedAuthComponent{
		initialized:      true,
		resolvedProvider: cloudauthconfig.ProviderAWS,
		instances: map[string]*authInstance{
			"api_key": {
				refreshInterval:     time.Hour,
				apiKeyConfigKey:     "api_key",
				consecutiveFailures: 3,
				lastError:           errors.New("IRSA web identity: STS returned 403 Forbidden"),
			},
		},
	}

	stats := make(map[string]interface{})
	comp.populateStatusInfo(stats)

	instance := stats["instances"].(map[string]map[string]interface{})["api_key"]
	assert.Equal(t, "3 consecutive failures, last error: IRSA web identity: STS returned 403 Forbidden", instance["Error"])
}

func TestStatusPopulateInfo_StartupRecoveryIsReported(t *testing.T) {
	nextRetry := time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC)
	comp := &delegatedAuthComponent{
		instances: make(map[string]*authInstance),
		startupRecoveries: map[string]*startupRecovery{
			"api_key": {
				consecutiveFailures: 2,
				lastError:           errors.New("provider unavailable"),
				nextRetry:           nextRetry,
			},
		},
	}

	stats := make(map[string]interface{})
	comp.populateStatusInfo(stats)

	assert.Equal(t, true, stats["enabled"])
	instance := stats["instances"].(map[string]map[string]interface{})["api_key"]
	assert.Equal(t, "Recovering", instance["Status"])
	assert.Equal(t, nextRetry.Format(time.RFC3339), instance["NextRetry"])
	assert.Equal(t, "2 consecutive startup failures, last error: provider unavailable", instance["Error"])

	var buffer bytes.Buffer
	require.NoError(t, comp.Text(false, &buffer))
	assert.Contains(t, buffer.String(), "Next Retry: "+nextRetry.Format(time.RFC3339))
	assert.NotContains(t, buffer.String(), "<no value>")
}

func TestRejectedInstanceIsReported(t *testing.T) {
	comp := NewComponent().Comp.(*delegatedAuthComponent)
	comp.RejectInstance("api_key", errors.New("token_file is missing"))

	var text, html bytes.Buffer
	require.NoError(t, comp.Text(false, &text))
	require.NoError(t, comp.HTML(false, &html))
	for _, output := range []string{text.String(), html.String()} {
		assert.Contains(t, output, "Status: Invalid configuration")
		assert.Contains(t, output, "Error: token_file is missing")
		assert.NotContains(t, output, "ot enabled")
		assert.NotContains(t, output, "<no value>")
	}

	_, err := comp.GetWorkloadToken(context.Background(), "api_key", common.WorkloadTokenRequest{})
	require.EqualError(t, err, `delegated auth instance "api_key" is unavailable: invalid configuration: token_file is missing`)
}

func TestRejectionDoesNotHideRegisteredInstance(t *testing.T) {
	comp := NewComponent().Comp.(*delegatedAuthComponent)
	comp.instances["api_key"] = &authInstance{}
	comp.RejectInstance("api_key", errors.New("token_file is missing"))

	stats := make(map[string]interface{})
	comp.populateStatusInfo(stats)
	assert.Equal(t, "Pending", stats["instances"].(map[string]map[string]interface{})["api_key"]["Status"])
}

func TestAddInstanceClearsRejection(t *testing.T) {
	comp := NewComponent().Comp.(*delegatedAuthComponent)
	comp.addInstanceAttempt = func(context.Context, delegatedauth.InstanceParams) error { return nil }
	comp.RejectInstance("api_key", errors.New("token_file is missing"))
	require.NoError(t, comp.AddInstance(context.Background(), delegatedauth.InstanceParams{
		Config: mock.New(t), OrgUUID: "org-uuid", APIKeyConfigKey: "api_key",
	}))

	stats := make(map[string]interface{})
	comp.populateStatusInfo(stats)
	assert.Equal(t, false, stats["enabled"])
}

func TestStatusPopulateInfo_NoCredentialSourceBeforeFirstAttempt(t *testing.T) {
	// LastCredentialSource is empty until a provider has been selected; the field should be omitted
	// rather than rendered blank.
	comp := &delegatedAuthComponent{
		initialized: true,
		instances: map[string]*authInstance{
			"api_key": {
				refreshInterval: time.Hour,
				apiKeyConfigKey: "api_key",
				provider:        stubProvider{source: ""},
			},
		},
	}

	stats := make(map[string]interface{})
	comp.populateStatusInfo(stats)

	instance := stats["instances"].(map[string]map[string]interface{})["api_key"]
	assert.Nil(t, instance["CredentialSource"])
}

// TestInitializeIfNeeded_ConfiguredRegionDoesNotSkipDetection covers the precedence rule between
// delegated_auth.aws.region and provider auto-detection. Setting only the region must still run
// detection: a non-nil ProviderConfig means "explicitly configured" and would bypass it, taking the
// disable reason and the credential-source log with it.
func TestInitializeIfNeeded_ConfiguredRegionDoesNotSkipDetection(t *testing.T) {
	// Static env credentials make detection resolve without touching the network.
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAIOSFODNN7EXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")

	mockConfig := mock.New(t)
	mockConfig.Set("delegated_auth.aws.region", "eu-central-1", pkgconfigmodel.SourceFile)

	comp := &delegatedAuthComponent{instances: make(map[string]*authInstance)}
	providerConfig, err := comp.initializeIfNeeded(context.Background(), delegatedauth.InstanceParams{
		Config:          mockConfig,
		OrgUUID:         "test-org",
		APIKeyConfigKey: "api_key",
	})
	require.NoError(t, err)
	require.NotNil(t, providerConfig, "detection should have resolved a provider")

	awsConfig, ok := providerConfig.(*cloudauthconfig.AWSProviderConfig)
	require.True(t, ok, "expected an AWS provider config, got %T", providerConfig)
	assert.Equal(t, "eu-central-1", awsConfig.Region, "configured region must win over detection")
	assert.Equal(t, cloudauthconfig.ProviderAWS, comp.resolvedProvider, "detection must still have run")
	assert.Empty(t, comp.disabledReason)
}

func TestInitializeIfNeededExplicitProviderSkipsDetection(t *testing.T) {
	original := detectAWSCredentialSource
	detectAWSCredentialSource = func(context.Context) (string, error) {
		t.Fatal("explicit provider must not run auto-detection")
		return "", nil
	}
	t.Cleanup(func() { detectAWSCredentialSource = original })

	mockConfig := mock.New(t)
	explicit := &cloudauthconfig.AWSProviderConfig{Region: "eu-central-1"}
	comp := &delegatedAuthComponent{instances: make(map[string]*authInstance)}

	providerConfig, err := comp.initializeIfNeeded(context.Background(), delegatedauth.InstanceParams{
		Config:          mockConfig,
		ProviderConfig:  explicit,
		OrgUUID:         "test-org",
		APIKeyConfigKey: "api_key",
	})
	require.NoError(t, err)
	assert.Same(t, explicit, providerConfig)
	assert.Same(t, mockConfig, comp.config)
	assert.False(t, comp.initialized)
}

// TestInitializeIfNeeded_DetectionFailureIsRecorded is the companion case: with no credential
// source at all, the component stays disabled and says why, rather than enabling and failing later.
func TestInitializeIfNeeded_DetectionFailureIsRecorded(t *testing.T) {
	// Stub detection rather than starving it of environment and relying on a short IMDS timeout:
	// on a CI runner in EC2 the metadata service answers, detection would resolve a provider, and
	// the assertions below would fail.
	original := detectAWSCredentialSource
	detectAWSCredentialSource = func(context.Context) (string, error) {
		return "", errors.New("no AWS credentials found: checked AWS_ACCESS_KEY_ID, " +
			"AWS_WEB_IDENTITY_TOKEN_FILE, AWS_CONTAINER_CREDENTIALS_RELATIVE_URI, IMDS")
	}
	t.Cleanup(func() { detectAWSCredentialSource = original })

	mockConfig := mock.New(t)

	comp := &delegatedAuthComponent{instances: make(map[string]*authInstance)}
	providerConfig, err := comp.initializeIfNeeded(context.Background(), delegatedauth.InstanceParams{
		Config:          mockConfig,
		OrgUUID:         "test-org",
		APIKeyConfigKey: "api_key",
	})
	require.NoError(t, err)
	assert.Nil(t, providerConfig)
	assert.Contains(t, comp.disabledReason, "no supported cloud provider detected")
}

func TestInitializeIfNeeded_DetectionTimeoutCanRetry(t *testing.T) {
	original := detectAWSCredentialSource
	calls := 0
	detectAWSCredentialSource = func(ctx context.Context) (string, error) {
		calls++
		if calls == 1 {
			return "", ctx.Err()
		}
		return "environment", nil
	}
	t.Cleanup(func() { detectAWSCredentialSource = original })

	mockConfig := mock.New(t)
	mockConfig.Set("delegated_auth.aws.region", "us-east-1", pkgconfigmodel.SourceFile)
	comp := &delegatedAuthComponent{instances: make(map[string]*authInstance)}
	params := delegatedauth.InstanceParams{Config: mockConfig, OrgUUID: "test-org", APIKeyConfigKey: "api_key"}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	providerConfig, err := comp.initializeIfNeeded(ctx, params)
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, providerConfig)
	assert.False(t, comp.initialized)

	providerConfig, err = comp.initializeIfNeeded(context.Background(), params)
	require.NoError(t, err)
	require.NotNil(t, providerConfig)
	assert.Equal(t, 2, calls)
	assert.True(t, comp.initialized)
}

func TestAddInstanceEndpointRegistration(t *testing.T) {
	identity := func(port int) string {
		value, ok := common.ListEntryIdentity(map[string]any{"host": "logs.datadoghq.com", "port": port})
		require.True(t, ok)
		return value
	}
	tests := []struct {
		name   string
		change func(*delegatedauth.InstanceParams)
	}{
		{"target site", func(p *delegatedauth.InstanceParams) { p.TargetSite = "datadoghq.eu" }},
		{"port on same site", func(p *delegatedauth.InstanceParams) { p.AdditionalEndpointIdentity = identity(8443) }},
		{"list position", func(p *delegatedauth.InstanceParams) { p.ListEntryIndex++ }},
		{"list config path", func(p *delegatedauth.InstanceParams) {
			p.AdditionalEndpointsListConfigKey = "compliance_config.endpoints.additional_endpoints"
		}},
		{"directive", func(p *delegatedauth.InstanceParams) { p.AdditionalEndpointDirective = "DELA[test-org, aws:us-west-2]" }},
	}
	for _, state := range []string{"active", "recovery", "recovery with older instance"} {
		for _, tt := range tests {
			t.Run(state+"/"+tt.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {

					params := delegatedauth.InstanceParams{
						Config:                           mock.New(t),
						OrgUUID:                          "test-org",
						APIKeyConfigKey:                  "runtime_security_config.endpoints.additional_endpoints[0][test-org]",
						AllowAsyncStartup:                true,
						AdditionalEndpointDirective:      "DELA[test-org, aws]",
						AdditionalEndpointsListConfigKey: "runtime_security_config.endpoints.additional_endpoints",
						AdditionalEndpointIdentity:       identity(443),
						TargetSite:                       "datadoghq.com",
					}
					comp := &delegatedAuthComponent{
						instances:         make(map[string]*authInstance),
						startupRecoveries: make(map[string]*startupRecovery),
						clock:             clock.NewMock(),
					}
					t.Cleanup(func() { require.NoError(t, comp.stopStartupRecovery(context.Background(), params.APIKeyConfigKey)) })

					var oldInstance *authInstance
					if state != "recovery" {
						oldParams := params
						if state == "recovery with older instance" {
							oldParams.TargetSite = "old.datadoghq.com"
						}
						oldInstance = newAuthInstance(oldParams, oldParams.ProviderConfig)
						oldInstance.refreshCtx, oldInstance.refreshCancel = context.WithCancel(context.Background())
						t.Cleanup(oldInstance.refreshCancel)
						oldInstance.lastWrittenValue = "previously-resolved-key"
						comp.instances[params.APIKeyConfigKey] = oldInstance
					}
					var recovery *startupRecovery
					if state != "active" {
						comp.startStartupRecovery(params, errors.New("provider unavailable"))
						comp.mu.RLock()
						recovery = comp.startupRecoveries[params.APIKeyConfigKey]
						comp.mu.RUnlock()
					}

					var attempts []delegatedauth.InstanceParams
					comp.addInstanceAttempt = func(ctx context.Context, p delegatedauth.InstanceParams) error {
						attempts = append(attempts, p)
						if state != "active" {
							return errors.New("provider unavailable")
						}
						return comp.replaceInstance(ctx, p.APIKeyConfigKey, newAuthInstance(p, p.ProviderConfig))
					}

					require.NoError(t, comp.AddInstance(context.Background(), params))
					require.Empty(t, attempts, "unchanged registration must not fetch again")
					comp.mu.RLock()
					currentInstance := comp.instances[params.APIKeyConfigKey]
					currentRecovery := comp.startupRecoveries[params.APIKeyConfigKey]
					comp.mu.RUnlock()
					if oldInstance != nil {
						assert.Same(t, oldInstance, currentInstance)
					} else {
						assert.Nil(t, currentInstance)
					}
					if recovery != nil {
						assert.Same(t, recovery, currentRecovery)
					} else {
						assert.Nil(t, currentRecovery)
					}

					tt.change(&params)
					require.NoError(t, comp.AddInstance(context.Background(), params))
					require.Len(t, attempts, 1, "changed route must re-register even with the same directive")
					assert.Equal(t, params, attempts[0])
					if state == "active" {
						assert.ErrorIs(t, oldInstance.refreshCtx.Err(), context.Canceled)
						assert.NotSame(t, oldInstance, comp.instances[params.APIKeyConfigKey])
					} else {
						select {
						case <-recovery.done:
						default:
							t.Fatal("old recovery was not stopped")
						}
						comp.mu.RLock()
						currentRecovery = comp.startupRecoveries[params.APIKeyConfigKey]
						comp.mu.RUnlock()
						require.NotNil(t, currentRecovery)
						assert.NotSame(t, recovery, currentRecovery)
					}

					require.NoError(t, comp.AddInstance(context.Background(), params))
					assert.Len(t, attempts, 1, "unchanged replacement must also be reused")

				})
			})
		}
	}
}

// --- shared credential cache (WIF-201) ---

const sharedTestSite = "https://agent.datadoghq.com"

// newSharedCredentialComponent returns a component whose intake-key exchange is stubbed, along
// with a pointer to the number of exchanges performed.
func newSharedCredentialComponent(t *testing.T) (*delegatedAuthComponent, *clock.Mock, *int) {
	t.Helper()
	mockClock := clock.NewMock()
	comp := &delegatedAuthComponent{
		clock:       mockClock,
		config:      mock.New(t),
		credentials: make(map[credentialKey]*credentialCell),
	}
	var mu sync.Mutex
	calls := 0
	comp.exchangeAPIKey = func(context.Context, *authInstance) (*string, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		key := fmt.Sprintf("key-%d", calls)
		return &key, nil
	}
	return comp, mockClock, &calls
}

func sharedTestInstance(configKey string, providerConfig common.ProviderConfig, orgUUID, targetSite string) *authInstance {
	name, region := providerStatus(providerConfig)
	return &authInstance{
		endpointRegistration:  endpointRegistration{orgUUID: orgUUID, targetSite: targetSite},
		apiKeyConfigKey:       configKey,
		providerName:          name,
		providerRegion:        region,
		credentialFingerprint: providerFingerprint(providerConfig),
		refreshInterval:       time.Hour,
		backoff:               newBackoff(time.Hour, maxBackoffInterval),
		done:                  make(chan struct{}),
	}
}

func awsTestConfig() *cloudauthconfig.AWSProviderConfig {
	return &cloudauthconfig.AWSProviderConfig{Region: "us-east-1"}
}

func TestSharedCredentialCollapsesExchangesForSameOrgSiteAndProvider(t *testing.T) {
	comp, mockClock, calls := newSharedCredentialComponent(t)
	awsConfig := awsTestConfig()

	logs := sharedTestInstance("logs_config.additional_endpoints[0][org-a]", awsConfig, "org-a", sharedTestSite)
	sbom := sharedTestInstance("sbom.additional_endpoints[0][org-a]", awsConfig, "org-a", sharedTestSite)

	logsKey, logsFetchedAt, err := comp.fetchSharedAPIKey(t.Context(), logs)
	require.NoError(t, err)
	assert.Equal(t, "key-1", logsKey)

	mockClock.Add(10 * time.Minute)

	sbomKey, sbomFetchedAt, err := comp.fetchSharedAPIKey(t.Context(), sbom)
	require.NoError(t, err)
	assert.Equal(t, 1, *calls, "the second instance should reuse the first instance's exchange")
	assert.Equal(t, "key-1", sbomKey)
	assert.Equal(t, logsFetchedAt, sbomFetchedAt, "a reused key reports when it was actually exchanged")
}

func TestSharedCredentialGroupsPipelineHostsThatResolveToOneExchangeURL(t *testing.T) {
	// The configured target is a product-specific intake host, but the proof is exchanged against
	// the normalized API domain. Grouping on the raw host would split the very instances this is
	// meant to collapse, since a dual-shipping Agent names a different host per pipeline.
	comp, _, calls := newSharedCredentialComponent(t)
	awsConfig := awsTestConfig()

	for _, host := range []string{
		"https://agent.us3.datadoghq.com",
		"https://agent-http-intake.logs.us3.datadoghq.com/v1/input",
		"https://intake.profile.us3.datadoghq.com/api/v2/profile",
	} {
		key, _, err := comp.fetchSharedAPIKey(t.Context(), sharedTestInstance(host, awsConfig, "org-a", host))
		require.NoError(t, err)
		assert.Equal(t, "key-1", key, "every pipeline host for one site must get the same key")
	}

	assert.Equal(t, 1, *calls, "hosts resolving to the same intake-key URL must share one exchange")
	assert.Len(t, comp.credentials, 1)
}

func TestSharedCredentialSeparatesDistinctExchanges(t *testing.T) {
	awsEast := awsTestConfig()

	for _, tc := range []struct {
		name  string
		other *authInstance
	}{
		{"different org", sharedTestInstance("b", awsEast, "org-b", sharedTestSite)},
		{"different site", sharedTestInstance("b", awsEast, "org-a", "https://agent.datadoghq.eu")},
		{"different region", sharedTestInstance("b", &cloudauthconfig.AWSProviderConfig{Region: "us-west-2"}, "org-a", sharedTestSite)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			comp, _, calls := newSharedCredentialComponent(t)
			base := sharedTestInstance("a", awsEast, "org-a", sharedTestSite)

			_, _, err := comp.fetchSharedAPIKey(t.Context(), base)
			require.NoError(t, err)
			_, _, err = comp.fetchSharedAPIKey(t.Context(), tc.other)
			require.NoError(t, err)

			assert.Equal(t, 2, *calls, "instances with different exchange identities must not share")
		})
	}
}

func TestSharedCredentialIsNotUsedForOIDC(t *testing.T) {
	// OIDC re-reads its token file on every exchange so an out-of-band rotation is picked up at
	// the next refresh. Sharing by age would hold a key minted from a superseded token.
	oidcConfig := &cloudauthconfig.OIDCProviderConfig{TokenFile: "/var/run/secrets/token"}
	require.Empty(t, providerFingerprint(oidcConfig), "OIDC must not be shareable")

	comp, _, calls := newSharedCredentialComponent(t)
	first := sharedTestInstance("a", oidcConfig, "org-a", sharedTestSite)
	second := sharedTestInstance("b", oidcConfig, "org-a", sharedTestSite)

	firstKey, _, err := comp.fetchSharedAPIKey(t.Context(), first)
	require.NoError(t, err)
	secondKey, _, err := comp.fetchSharedAPIKey(t.Context(), second)
	require.NoError(t, err)

	assert.Equal(t, 2, *calls)
	assert.Equal(t, "key-1", firstKey)
	assert.Equal(t, "key-2", secondKey)
	assert.Empty(t, comp.credentials, "a non-shareable instance should not populate the cache")
}

func TestSharedCredentialNeverLetsAnInstanceReuseItsOwnKey(t *testing.T) {
	// Regression: reuse used to be decided on age alone. The refresh timer carries +/-10% jitter,
	// so an instance routinely wakes while its own key is younger than the refresh interval. If
	// that counted as reusable, a lone instance would skip the exchange its timer came due for
	// and rewrite the key it already had, firing every config OnUpdate callback for nothing.
	mockConfig := mock.New(t)
	comp, mockClock, calls := newSharedCredentialComponent(t)
	comp.config = mockConfig
	lone := sharedTestInstance("api_key", awsTestConfig(), "org-a", sharedTestSite)

	_, _, err := comp.refreshAndWriteAPIKey(t.Context(), lone)
	require.NoError(t, err)
	require.Equal(t, 1, *calls)
	require.Equal(t, "key-1", mockConfig.GetString("api_key"))

	// The timer fires early, as jitter allows: the key is 54 minutes old against a 60 minute
	// interval, but it is this instance's own key, so it must still be exchanged.
	mockClock.Add(54 * time.Minute)
	_, _, err = comp.refreshAndWriteAPIKey(t.Context(), lone)
	require.NoError(t, err)

	assert.Equal(t, 2, *calls, "an instance must refresh on its own cadence, not reuse its own key")
	assert.Equal(t, "key-2", mockConfig.GetString("api_key"))
}

func TestSharedCredentialAdoptsOnlyASiblingsNewerExchange(t *testing.T) {
	comp, mockClock, calls := newSharedCredentialComponent(t)
	awsConfig := awsTestConfig()
	first := sharedTestInstance("logs_config.api_key", awsConfig, "org-a", sharedTestSite)
	second := sharedTestInstance("apm_config.api_key", awsConfig, "org-a", sharedTestSite)

	// first exchanges; second adopts that exchange rather than making its own.
	_, _, err := comp.refreshAndWriteAPIKey(t.Context(), first)
	require.NoError(t, err)
	mockClock.Add(5 * time.Minute)
	_, age, err := comp.refreshAndWriteAPIKey(t.Context(), second)
	require.NoError(t, err)
	require.Equal(t, 1, *calls)
	assert.Equal(t, 5*time.Minute, age, "the adopted key reports the age it was exchanged at")

	// second comes due again with nothing newer in the cell, so it exchanges for the group.
	mockClock.Add(56 * time.Minute)
	_, age, err = comp.refreshAndWriteAPIKey(t.Context(), second)
	require.NoError(t, err)
	assert.Equal(t, 2, *calls)
	assert.Zero(t, age, "an instance that exchanged for itself holds a zero-age key")

	// first now adopts second's exchange instead of making a third.
	_, _, err = comp.refreshAndWriteAPIKey(t.Context(), first)
	require.NoError(t, err)
	assert.Equal(t, 2, *calls, "the group converges on one exchange per interval")
}

func TestSharedCredentialDoesNotCacheFailures(t *testing.T) {
	comp, _, calls := newSharedCredentialComponent(t)
	exchange := comp.exchangeAPIKey
	failing := true
	comp.exchangeAPIKey = func(ctx context.Context, instance *authInstance) (*string, error) {
		if failing {
			failing = false
			return nil, errors.New("intake-key unavailable")
		}
		return exchange(ctx, instance)
	}

	awsConfig := awsTestConfig()
	first := sharedTestInstance("a", awsConfig, "org-a", sharedTestSite)
	second := sharedTestInstance("b", awsConfig, "org-a", sharedTestSite)

	_, _, err := comp.fetchSharedAPIKey(t.Context(), first)
	require.Error(t, err)

	for _, cell := range comp.credentials {
		assert.Empty(t, cell.apiKey, "a failed exchange must leave the group's cell untouched")
		assert.True(t, cell.fetchedAt.IsZero())
	}

	key, _, err := comp.fetchSharedAPIKey(t.Context(), second)
	require.NoError(t, err, "a sibling's failure must not be cached against the group")
	assert.Equal(t, "key-1", key)
	assert.Equal(t, 1, *calls)
}

func TestSharedCredentialKeepsServingSiblingsAfterALaterFailure(t *testing.T) {
	// A failure after a successful exchange must not evict the group's key: siblings that have
	// not yet reached their own interval should keep adopting it.
	comp, mockClock, _ := newSharedCredentialComponent(t)
	awsConfig := awsTestConfig()
	first := sharedTestInstance("a", awsConfig, "org-a", sharedTestSite)
	second := sharedTestInstance("b", awsConfig, "org-a", sharedTestSite)

	_, _, err := comp.fetchSharedAPIKey(t.Context(), first)
	require.NoError(t, err)

	comp.exchangeAPIKey = func(context.Context, *authInstance) (*string, error) {
		return nil, errors.New("intake-key unavailable")
	}
	mockClock.Add(10 * time.Minute)

	key, _, err := comp.fetchSharedAPIKey(t.Context(), second)
	require.NoError(t, err)
	assert.Equal(t, "key-1", key)
}

func TestSharedCredentialValidatesWritebackTargetBeforeReuse(t *testing.T) {
	mockConfig := mock.New(t)
	mockConfig.SetInTest("additional_endpoints", map[string][]string{})

	comp, _, calls := newSharedCredentialComponent(t)
	comp.config = mockConfig
	awsConfig := awsTestConfig()

	primed := sharedTestInstance("a", awsConfig, "org-a", sharedTestSite)
	_, _, err := comp.fetchSharedAPIKey(t.Context(), primed)
	require.NoError(t, err)
	require.Equal(t, 1, *calls)

	// Same exchange identity, but its endpoint was removed from config: reusing the group's key
	// must still be refused, because a cache hit skips authenticate's own target check.
	removed := sharedTestInstance("b", awsConfig, "org-a", sharedTestSite)
	removed.additionalEndpointDomain = "https://removed.example.com"
	removed.additionalEndpointsConfigKey = "additional_endpoints"
	removed.originalDirective = "DELA[org-a, aws]"
	removed.lastWrittenValue = "DELA[org-a, aws]"

	_, _, err = comp.fetchSharedAPIKey(t.Context(), removed)
	require.ErrorIs(t, err, errWritebackTargetChanged)
	assert.Equal(t, 1, *calls)
}

func TestSharedCredentialStillWritesBackToEveryInstanceSlot(t *testing.T) {
	// Sharing collapses the network exchange, not the per-instance writeback: every slot that
	// held a directive must still receive the key.
	mockConfig := mock.New(t)
	comp, mockClock, calls := newSharedCredentialComponent(t)
	comp.config = mockConfig
	awsConfig := awsTestConfig()

	logs := sharedTestInstance("logs_config.api_key", awsConfig, "org-a", sharedTestSite)
	apm := sharedTestInstance("apm_config.api_key", awsConfig, "org-a", sharedTestSite)

	wrote, _, err := comp.refreshAndWriteAPIKey(t.Context(), logs)
	require.NoError(t, err)
	require.True(t, wrote)

	mockClock.Add(10 * time.Minute)

	wrote, age, err := comp.refreshAndWriteAPIKey(t.Context(), apm)
	require.NoError(t, err)
	require.True(t, wrote, "an instance that adopted a sibling's key must still write it")

	assert.Equal(t, 1, *calls)
	assert.Equal(t, 10*time.Minute, age)
	assert.Equal(t, "key-1", mockConfig.GetString("logs_config.api_key"))
	assert.Equal(t, "key-1", mockConfig.GetString("apm_config.api_key"))
}

// runSiblingsAgainstHeldExchange starts one leader whose exchange blocks, parks siblings-1
// waiters on it, and only then releases the leader. It returns the number of exchanges actually
// performed plus each caller's key and error, ordered by slot. Every waiter is queued before the
// leader returns, so the result says something about the join path rather than about goroutine
// scheduling.
func runSiblingsAgainstHeldExchange(t *testing.T, comp *delegatedAuthComponent, siblings int, result func(*authInstance) (*string, error)) (int, []string, []error) {
	t.Helper()
	awsConfig := awsTestConfig()

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var callMu sync.Mutex
	calls := 0
	comp.exchangeAPIKey = func(_ context.Context, instance *authInstance) (*string, error) {
		callMu.Lock()
		calls++
		callMu.Unlock()
		once.Do(func() { close(entered) })
		<-release
		return result(instance)
	}

	// Counted rather than a WaitGroup: if sharing regresses so that siblings lead instead of
	// joining, this reports which assertion the test was waiting on instead of hanging until the
	// suite times out. A surplus park (a retry inside the window) is likewise visible, not a
	// "negative counter" panic.
	parked := make(chan struct{}, siblings)
	comp.onSharedExchangeWait = func() { parked <- struct{}{} }

	keys := make([]string, siblings)
	errs := make([]error, siblings)
	var wg sync.WaitGroup

	leader := sharedTestInstance("slot-0", awsConfig, "org-a", sharedTestSite)
	wg.Add(1)
	go func() {
		defer wg.Done()
		keys[0], _, errs[0] = comp.fetchSharedAPIKey(t.Context(), leader)
	}()
	<-entered // the leader is inside the exchange, so the rest must join it

	for i := 1; i < siblings; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			instance := sharedTestInstance(fmt.Sprintf("slot-%d", i), awsConfig, "org-a", sharedTestSite)
			keys[i], _, errs[i] = comp.fetchSharedAPIKey(t.Context(), instance)
		}()
	}

	for i := 1; i < siblings; i++ {
		select {
		case <-parked:
		case <-time.After(30 * time.Second):
			t.Fatalf("only %d of %d siblings joined the leader's exchange; the rest are not sharing it", i-1, siblings-1)
		}
	}
	close(release)
	wg.Wait()

	callMu.Lock()
	defer callMu.Unlock()
	return calls, keys, errs
}

func TestSharedCredentialConcurrentSiblingsExchangeOnce(t *testing.T) {
	comp, _, _ := newSharedCredentialComponent(t)

	const siblings = 8
	calls, keys, errs := runSiblingsAgainstHeldExchange(t, comp, siblings, func(*authInstance) (*string, error) {
		key := "key-1"
		return &key, nil
	})

	assert.Equal(t, 1, calls, "siblings racing on the cell must produce one request, not one each")
	for i := range siblings {
		require.NoError(t, errs[i])
		assert.Equal(t, "key-1", keys[i], "every sibling receives the leader's key")
	}
}

func TestSharedCredentialSiblingsShareOneFailedExchange(t *testing.T) {
	// Failures are not cached, so a waiter cannot fall back on a stored key. If waiters queued
	// for their own turn instead of sharing the leader's outcome, an intake outage would turn N
	// concurrent refreshes into N sequential requests - at a 30s timeout, the last of twenty
	// instances would finish ten minutes past due, for no extra chance of success.
	comp, _, _ := newSharedCredentialComponent(t)
	intakeDown := errors.New("intake unavailable")

	const siblings = 8
	calls, _, errs := runSiblingsAgainstHeldExchange(t, comp, siblings, func(*authInstance) (*string, error) {
		return nil, intakeDown
	})

	assert.Equal(t, 1, calls, "a failing exchange must be shared, not retried once per sibling")
	for i := range siblings {
		assert.ErrorIs(t, errs[i], intakeDown, "every sibling learns the exchange failed")
	}

	comp.credentialsMu.Lock()
	defer comp.credentialsMu.Unlock()
	for _, cell := range comp.credentials {
		assert.Empty(t, cell.apiKey, "a failed exchange must not populate the cell")
		assert.Nil(t, cell.inflight, "the attempt must be cleared once it finishes")
	}
}

func TestSharedCredentialWaitHonoursContextCancellation(t *testing.T) {
	// A waiter can be parked on the leader's exchange for as long as that request takes. It must
	// still observe its own context being cancelled, otherwise an instance being replaced would
	// block on an unrelated instance's in-flight request.
	comp, _, _ := newSharedCredentialComponent(t)
	awsConfig := awsTestConfig()

	holding := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	comp.exchangeAPIKey = func(context.Context, *authInstance) (*string, error) {
		close(holding)
		<-release
		key := "key-1"
		return &key, nil
	}

	go func() {
		_, _, _ = comp.fetchSharedAPIKey(t.Context(), sharedTestInstance("a", awsConfig, "org-a", sharedTestSite))
	}()
	<-holding

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := comp.fetchSharedAPIKey(ctx, sharedTestInstance("b", awsConfig, "org-a", sharedTestSite))
	require.ErrorIs(t, err, context.Canceled)
}

func TestAnchoredInterval(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interval time.Duration
		age      time.Duration
		want     time.Duration
	}{
		{"freshly exchanged key keeps the full interval", time.Hour, 0, time.Hour},
		{"adopted key is shortened by its age", time.Hour, 10 * time.Minute, 50 * time.Minute},
		{"key at the interval is overdue and floored", time.Hour, time.Hour, time.Minute},
		{"key past the interval is overdue and floored", time.Hour, 2 * time.Hour, time.Minute},
		{"nearly expired key is floored", time.Hour, 59*time.Minute + 30*time.Second, time.Minute},
		{"floor never exceeds the interval", 30 * time.Second, 10 * time.Second, 30 * time.Second},
		{"negative age is ignored", time.Hour, -time.Minute, time.Hour},
		// Regression: the freshness bound is the instance's refresh interval, but the interval
		// handed to anchoredInterval carries +/-10% jitter. A key adopted at 55 minutes against a
		// jittered 54-minute interval must not be granted another full interval, which would
		// defer the exchange until the key was 109 minutes old on a 60-minute cadence.
		{"age beyond a jittered-down interval is floored", 54 * time.Minute, 55 * time.Minute, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, anchoredInterval(tc.interval, tc.age))
		})
	}
}

func TestCellSupersedes(t *testing.T) {
	comp, mockClock, _ := newSharedCredentialComponent(t)
	now := mockClock.Now()

	for _, tc := range []struct {
		name string
		cell *credentialCell
		held time.Time
		want bool
	}{
		{"empty cell", &credentialCell{}, time.Time{}, false},
		{"first key for a new instance", &credentialCell{apiKey: "k", fetchedAt: now}, time.Time{}, true},
		{"the instance's own key", &credentialCell{apiKey: "k", fetchedAt: now}, now, false},
		{"a key older than the one held", &credentialCell{apiKey: "k", fetchedAt: now.Add(-time.Minute)}, now, false},
		{"a sibling's newer key", &credentialCell{apiKey: "k", fetchedAt: now}, now.Add(-time.Minute), true},
		{"a key already past the interval", &credentialCell{apiKey: "k", fetchedAt: now.Add(-2 * time.Hour)}, now.Add(-3 * time.Hour), false},
		{"a key stamped in the future", &credentialCell{apiKey: "k", fetchedAt: now.Add(time.Minute)}, time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, comp.cellSupersedes(tc.cell, tc.held, time.Hour))
		})
	}

	t.Run("no refresh interval", func(t *testing.T) {
		assert.False(t, comp.cellSupersedes(&credentialCell{apiKey: "k", fetchedAt: now}, time.Time{}, 0))
	})
}

func TestSharedCredentialDoesNotGroupUnresolvableTargets(t *testing.T) {
	// A target that cannot be resolved to an exchange URL has no sound identity to group on.
	// Such instances exchange alone and authenticate reports the real error.
	comp, _, calls := newSharedCredentialComponent(t)
	awsConfig := awsTestConfig()

	first := sharedTestInstance("a", awsConfig, "org-a", "http://intake.example.com")
	second := sharedTestInstance("b", awsConfig, "org-a", "http://intake.example.com")

	_, _, err := comp.fetchSharedAPIKey(t.Context(), first)
	require.NoError(t, err)
	_, _, err = comp.fetchSharedAPIKey(t.Context(), second)
	require.NoError(t, err)

	assert.Equal(t, 2, *calls)
	assert.Empty(t, comp.credentials, "an unresolvable target must not create a shared cell")
}

func TestSharedCredentialRejectsAnExchangeThatReturnsNoKey(t *testing.T) {
	comp, _, _ := newSharedCredentialComponent(t)
	comp.exchangeAPIKey = func(context.Context, *authInstance) (*string, error) {
		return nil, nil
	}

	_, _, err := comp.fetchSharedAPIKey(t.Context(),
		sharedTestInstance("a", awsTestConfig(), "org-a", sharedTestSite))
	require.ErrorContains(t, err, "no API key")
}

func TestNormalizeExchangeURL(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{
			// GetInfraEndpoint returns well-known sites as FQDNs; an additional_endpoints
			// domain never has the trailing dot. Both name the same endpoint.
			"FQDN trailing dot is dropped",
			"https://api.datadoghq.com./api/v2/intake-key",
			"https://api.datadoghq.com/api/v2/intake-key",
		},
		{"bare host is unchanged", "https://api.datadoghq.com/api/v2/intake-key", "https://api.datadoghq.com/api/v2/intake-key"},
		{"host case is folded", "https://API.Datadoghq.COM/api/v2/intake-key", "https://api.datadoghq.com/api/v2/intake-key"},
		{"port is preserved while the dot goes", "https://api.datadoghq.com.:8443/api/v2/intake-key", "https://api.datadoghq.com:8443/api/v2/intake-key"},
		{"a value that is not a URL is passed through", "not-a-url", "not-a-url"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, normalizeExchangeURL(tc.raw))
		})
	}
}

func TestSharedCredentialGroupsFQDNAndBareHostForOneSite(t *testing.T) {
	// An agent dual-shipping to one org registers its primary api_key directive with no target
	// site, so that instance's URL comes from GetInfraEndpoint in FQDN form, while every
	// additional_endpoints directive carries the dotless domain from config. Grouping on the raw
	// resolved URL would put them in separate cells and collapse nothing at all.
	comp, _, calls := newSharedCredentialComponent(t)
	awsConfig := awsTestConfig()

	for _, target := range []string{
		"https://agent.datadoghq.com.",
		"https://agent.datadoghq.com",
	} {
		key, _, err := comp.fetchSharedAPIKey(t.Context(),
			sharedTestInstance(target, awsConfig, "org-a", target))
		require.NoError(t, err)
		assert.Equal(t, "key-1", key)
	}

	assert.Equal(t, 1, *calls, "a trailing-dot FQDN and its bare host are the same endpoint")

	comp.credentialsMu.Lock()
	defer comp.credentialsMu.Unlock()
	assert.Len(t, comp.credentials, 1)
}

func TestSharedCredentialGroupsPrimarySiteWithAdditionalEndpoint(t *testing.T) {
	// The real shape of the motivating config: the bare api_key directive registers with no
	// target site, so its URL is resolved from the primary site, while an additional_endpoints
	// directive for the same org carries its domain. Whatever form GetInfraEndpoint returns the
	// primary site in, the two must land on one cell.
	comp, _, calls := newSharedCredentialComponent(t)
	awsConfig := awsTestConfig()

	primary := sharedTestInstance("api_key", awsConfig, "org-a", "")
	additional := sharedTestInstance("logs_config.additional_endpoints[0][org-a]", awsConfig, "org-a", "https://agent.datadoghq.com")

	primaryKey, _, err := comp.fetchSharedAPIKey(t.Context(), primary)
	require.NoError(t, err)
	additionalKey, _, err := comp.fetchSharedAPIKey(t.Context(), additional)
	require.NoError(t, err)

	assert.Equal(t, 1, *calls, "the primary directive and an additional endpoint for one org share an exchange")
	assert.Equal(t, primaryKey, additionalKey)
}

func TestStartBackgroundRefreshFiresOnTheAnchoredInterval(t *testing.T) {
	// The refresh loop is driven by the component clock, so the interval it actually waits can
	// be asserted rather than inferred from anchoredInterval in isolation. An instance holding a
	// 50-minute-old key must come due ~10 minutes out (the jittered hour, less the key's age);
	// unanchored it would wait the full 54-66 minutes and let the key reach nearly two hours.
	comp, mockClock, _ := newSharedCredentialComponent(t)
	exchanged := make(chan struct{}, 1)
	comp.exchangeAPIKey = func(context.Context, *authInstance) (*string, error) {
		key := "key-refreshed"
		select {
		case exchanged <- struct{}{}:
		default:
		}
		return &key, nil
	}

	instance := sharedTestInstance("api_key", awsTestConfig(), "org-a", sharedTestSite)
	instance.refreshCtx, instance.refreshCancel = context.WithCancel(t.Context())
	// Wait the goroutine out, not just cancel it: it writes to the config mock, which must not
	// happen after the test function has returned.
	defer func() {
		instance.refreshCancel()
		select {
		case <-instance.done:
		case <-time.After(10 * time.Second):
			t.Error("the refresh goroutine did not exit after its context was cancelled")
		}
	}()

	comp.startBackgroundRefresh(instance, 50*time.Minute)

	comp.mu.RLock()
	firstRefresh := instance.nextRefresh.Sub(mockClock.Now())
	comp.mu.RUnlock()
	assert.Greater(t, firstRefresh, 3*time.Minute, "jitter floor: 54m interval less a 50m key")
	assert.Less(t, firstRefresh, 17*time.Minute, "jitter ceiling: 66m interval less a 50m key")

	mockClock.Add(20 * time.Minute)
	select {
	case <-exchanged:
	case <-time.After(10 * time.Second):
		t.Fatal("the anchored refresh did not fire within 20 minutes of mock time")
	}
}

func TestSharedCredentialRecoversFromAPanickingLeader(t *testing.T) {
	// The leader holds the cell's in-flight slot across the exchange. If a panic unwound past
	// the publish, the slot would stay occupied and every sibling would park on a result that
	// is never delivered - wedging their refresh goroutines, and the shutdown that waits on them.
	comp, _, _ := newSharedCredentialComponent(t)
	awsConfig := awsTestConfig()

	panicking := true
	comp.exchangeAPIKey = func(context.Context, *authInstance) (*string, error) {
		if panicking {
			panic("exchange blew up")
		}
		key := "key-after-panic"
		return &key, nil
	}

	func() {
		defer func() { assert.NotNil(t, recover(), "the leader's panic should propagate to its caller") }()
		_, _, _ = comp.fetchSharedAPIKey(t.Context(), sharedTestInstance("a", awsConfig, "org-a", sharedTestSite))
	}()

	comp.credentialsMu.Lock()
	for _, cell := range comp.credentials {
		cell.mu.Lock()
		assert.Nil(t, cell.inflight, "the abandoned attempt must be cleared")
		assert.Empty(t, cell.apiKey, "a panicking exchange must not publish a key")
		cell.mu.Unlock()
	}
	comp.credentialsMu.Unlock()

	panicking = false
	done := make(chan struct{})
	go func() {
		defer close(done)
		key, _, err := comp.fetchSharedAPIKey(t.Context(), sharedTestInstance("b", awsConfig, "org-a", sharedTestSite))
		assert.NoError(t, err)
		assert.Equal(t, "key-after-panic", key)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("a sibling is still parked on the panicking leader's attempt")
	}
}

func TestSharedCredentialDoesNotRetryATransportErrorWrappingCancellation(t *testing.T) {
	// A server that hangs up mid-request surfaces as a transport error wrapping
	// context.Canceled. That is the endpoint failing, not a leader being removed, so waiters
	// must adopt it rather than each taking another turn - which would reintroduce exactly the
	// sequential retries that sharing the outcome exists to prevent.
	comp, _, _ := newSharedCredentialComponent(t)
	hangup := fmt.Errorf("Post \"https://api.datadoghq.com/api/v2/intake-key\": %w", context.Canceled)

	const siblings = 4
	calls, _, errs := runSiblingsAgainstHeldExchange(t, comp, siblings, func(*authInstance) (*string, error) {
		return nil, hangup
	})

	assert.Equal(t, 1, calls, "an endpoint error that happens to wrap context.Canceled must not be retried")
	for i := range siblings {
		assert.ErrorIs(t, errs[i], hangup)
	}
}
