// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package inventoryagentimpl

import (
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
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
	fakeintakeserver "github.com/DataDog/datadog-agent/test/fakeintake/server"
)

func TestRemoteConfigurationDisabledReachesFakeIntake(t *testing.T) {
	for _, tt := range []struct {
		name string
		site string
		fips bool
	}{
		{name: "gov", site: "ddog-gov.com"},
		{name: "fips", site: "datadoghq.com", fips: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ready := make(chan bool, 1)
			intake := fakeintakeserver.NewServer(
				fakeintakeserver.WithAddress("127.0.0.1:0"),
				fakeintakeserver.WithReadyChannel(ready),
			)
			intake.Start()
			require.True(t, <-ready, "fakeintake did not start")
			t.Cleanup(func() { require.NoError(t, intake.Stop()) })

			cfg := config.NewMockWithOverrides(t, map[string]any{
				"site":                        tt.site,
				"fips.enabled":                tt.fips,
				"dd_url":                      intake.URL(),
				"api_key":                     "test-api-key",
				"inventories_first_run_delay": 0,
				"serializer_compressor_kind":  "gzip",
			})
			require.False(t, cfg.IsConfigured("remote_configuration.enabled"))
			logger := logmock.New(t)
			endpoints, err := configutils.GetMultipleEndpoints(cfg)
			require.NoError(t, err)
			options, err := forwarderimpl.NewOptionsWithOPW(cfg, logger, endpoints)
			require.NoError(t, err)
			options.DisableAPIKeyChecking = true
			forwarder := forwarderimpl.NewDefaultForwarder(cfg, logger, options)
			compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: cfg}).Comp
			hostname, _ := hostnamemock.NewMock("rc-inventory-test")
			component := NewComponent(Requires{
				Config:     cfg,
				Log:        logger,
				Hostname:   hostname,
				IPCClient:  ipcmock.New(t).GetClient(),
				Serializer: serializer.NewSerializer(forwarder, nil, compressor, cfg, logger, "rc-inventory-test"),
			})
			require.NotNil(t, component.Provider.Callback)

			require.NoError(t, forwarder.Start())
			t.Cleanup(forwarder.Stop)
			component.Provider.Callback(t.Context())

			client := fakeintakeclient.NewClient(intake.URL())
			var received *aggregator.MetadataPayload
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				payloads, err := client.GetMetadata()
				require.NoError(c, err)
				require.Len(c, payloads, 1)
				received = payloads[0]
			}, 5*time.Second, 10*time.Millisecond)

			assert.Equal(t, "rc-inventory-test", received.Hostname)
			require.Contains(t, received.Metadata, "feature_remote_configuration_enabled")
			assert.Equal(t, false, received.Metadata["feature_remote_configuration_enabled"])
		})
	}
}
