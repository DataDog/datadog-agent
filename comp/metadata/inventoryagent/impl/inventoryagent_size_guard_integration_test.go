// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package inventoryagentimpl

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnamemock "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	forwarderimpl "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/impl"
	metricscompressionimpl "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/impl"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	"github.com/DataDog/datadog-agent/test/fakeintake/api"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
	fakeintakeserver "github.com/DataDog/datadog-agent/test/fakeintake/server"
)

const metadataRoute = "/api/v1/metadata"

// rawMetadataPayloads returns the decompressed bodies the fakeintake stored on the metadata route.
func rawMetadataPayloads(t require.TestingT, url string) [][]byte {
	resp, err := http.Get(url + "/fakeintake/payloads?endpoint=" + metadataRoute)
	require.NoError(t, err)
	defer resp.Body.Close()
	var raw api.APIFakeIntakePayloadsRawGETResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&raw))
	bodies := make([][]byte, 0, len(raw.Payloads))
	for _, p := range raw.Payloads {
		b, err := aggregator.Inflate(p.Data, p.Encoding)
		require.NoError(t, err)
		bodies = append(bodies, b)
	}
	return bodies
}

const sizeGuardLimit = 1 << 20

// payloadBuildTimeout bounds a wait that includes building a metadata payload over sizeGuardLimit:
// marshalling and scrubbing its configuration layers takes tens of seconds on slow CI runners.
const payloadBuildTimeout = 2 * time.Minute

// sizeGuardFixture is an inventoryagent component sending to an in-process fakeintake that
// advertises a metadata limit, with a configuration whose metadata payload exceeds it.
type sizeGuardFixture struct {
	component Provides
	client    *fakeintakeclient.Client
	url       string
}

func newSizeGuardFixture(t *testing.T, mode string) *sizeGuardFixture {
	ready := make(chan bool, 1)
	intake := fakeintakeserver.NewServer(
		fakeintakeserver.WithAddress("127.0.0.1:0"),
		fakeintakeserver.WithReadyChannel(ready),
	)
	intake.Start()
	require.True(t, <-ready, "fakeintake did not start")
	t.Cleanup(func() { require.NoError(t, intake.Stop()) })
	client := fakeintakeclient.NewClient(intake.URL())
	require.NoError(t, client.ConfigureMetadataLimit(api.MetadataLimit{
		Endpoint: metadataRoute, Uncompressed: sizeGuardLimit, Mode: mode,
	}))

	cfg := config.NewMockWithOverrides(t, map[string]any{
		"dd_url":                            intake.URL(),
		"api_key":                           "test-api-key",
		"inventories_first_run_delay":       0,
		"inventories_configuration_enabled": true,
		"serializer_compressor_kind":        "gzip",
	})
	// A Metric Control policy delivered by Remote Config: it is in the remote_configuration and
	// provided_configuration layers, which together exceed the limit, while each one alone fits.
	var names []string
	for i := 0; len(names)*40 < sizeGuardLimit*2/3; i++ {
		names = append(names, fmt.Sprintf("custom.app.request.latency.bucket_%06d", i))
	}
	cfg.Set("metric_filterlist", names, model.SourceRC)

	logger := logmock.New(t)
	endpoints, err := configutils.GetMultipleEndpoints(cfg)
	require.NoError(t, err)
	options, err := forwarderimpl.NewOptionsWithOPW(cfg, logger, endpoints)
	require.NoError(t, err)
	options.DisableAPIKeyChecking = true
	forwarder := forwarderimpl.NewDefaultForwarder(cfg, logger, options)
	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: cfg}).Comp
	hostname, _ := hostnamemock.NewMock("size-guard-test")
	component := NewComponent(Requires{
		Config:     cfg,
		Log:        logger,
		Hostname:   hostname,
		IPCClient:  ipcmock.New(t).GetClient(),
		Serializer: serializer.NewSerializer(forwarder, nil, compressor, cfg, logger, "size-guard-test"),
	})
	require.NoError(t, forwarder.Start())
	t.Cleanup(forwarder.Stop)
	return &sizeGuardFixture{component: component, client: client, url: intake.URL()}
}

// storedMetadataPayloads waits until the fakeintake stored n metadata payloads, and returns them.
// Its stats count a payload before it is stored.
func storedMetadataPayloads(t *testing.T, url string, n int) [][]byte {
	var bodies [][]byte
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		bodies = rawMetadataPayloads(c, url)
		require.Len(c, bodies, n)
	}, 10*time.Second, 10*time.Millisecond)
	return bodies
}

// TestSizeGuardReportMode checks that an intake reporting its limit gets the payloads unchanged,
// including those sent once the Agent knows the limit.
func TestSizeGuardReportMode(t *testing.T) {
	f := newSizeGuardFixture(t, api.MetadataLimitModeReport)
	// The first payload is sent before the Agent knows the limit, and its response teaches it. The
	// next ones are each sent once the previous one was accepted, so the last ones go through the
	// guard with the limit known.
	const payloads = 3
	for i := 1; i <= payloads; i++ {
		f.component.Comp.Set("size_guard_test_payload", i) // forces a new payload
		f.component.Provider.Callback(t.Context())
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			stats, err := f.client.GetMetadataLimitStats(metadataRoute)
			require.NoError(c, err)
			require.Equal(c, i, stats.Accepted)
			require.Equal(c, i, stats.OverLimit)
		}, 10*time.Second, 10*time.Millisecond)
	}

	for _, body := range storedMetadataPayloads(t, f.url, payloads) {
		assert.Greater(t, len(body), sizeGuardLimit)
		assert.NotContains(t, string(body), `"_trimmed"`)
	}
}

// TestSizeGuardTrimsAfterRejection checks the whole loop against an intake enforcing a limit:
// the first payload is rejected with HTTP 413 and teaches the Agent the limit, the Agent asks for
// a new payload, and the new payload is trimmed under the limit and accepted.
func TestSizeGuardTrimsAfterRejection(t *testing.T) {
	f := newSizeGuardFixture(t, api.MetadataLimitModeEnforce)
	component, client := f.component, f.client

	component.Provider.Callback(t.Context())
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		stats, err := client.GetMetadataLimitStats(metadataRoute)
		require.NoError(c, err)
		require.Equal(c, 1, stats.Rejected)
	}, 10*time.Second, 10*time.Millisecond)

	// The new payload is sent only once the Agent has handled the rejection and asked for it: before
	// that, the next payload isn't due.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		component.Provider.Callback(t.Context())
		stats, err := client.GetMetadataLimitStats(metadataRoute)
		require.NoError(c, err)
		require.Equal(c, 1, stats.Accepted)
	}, payloadBuildTimeout, 50*time.Millisecond)

	stats, err := client.GetMetadataLimitStats(metadataRoute)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Rejected, "the trimmed payload is not rejected")

	bodies := storedMetadataPayloads(t, f.url, 1) // the rejected payload is not stored
	assert.LessOrEqual(t, len(bodies[0]), sizeGuardLimit)

	var got struct {
		Metadata map[string]interface{} `json:"agent_metadata"`
		Trimmed  []struct {
			Step   string `json:"step"`
			Action string `json:"action"`
			Items  int    `json:"items"`
			Reason string `json:"reason"`
		} `json:"_trimmed"`
	}
	require.NoError(t, json.Unmarshal(bodies[0], &got))
	require.Len(t, got.Trimmed, 1)
	assert.Equal(t, "metric_filters_merged_layers", got.Trimmed[0].Step)
	assert.Equal(t, "remove", got.Trimmed[0].Action)
	assert.Equal(t, "size", got.Trimmed[0].Reason)
	assert.Contains(t, got.Metadata["remote_configuration"], "custom.app.request.latency.bucket_000000",
		"the source layer keeps the policy")
	assert.NotContains(t, got.Metadata["provided_configuration"], "custom.app.request.latency.bucket_000000")
}
