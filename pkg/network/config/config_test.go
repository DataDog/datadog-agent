// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux || windows

package config

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	schemanoopimpl "github.com/DataDog/datadog-agent/comp/core/schema/noop-impl"
	"github.com/DataDog/datadog-agent/pkg/config/mock"
	sysconfig "github.com/DataDog/datadog-agent/pkg/system-probe/config"
)

func TestDisablingDNSInspection(t *testing.T) {
	t.Run("via YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("system_probe_config.enabled", true)
		mockSystemProbe.SetInTest("system_probe_config.disable_dns_inspection", true)
		cfg := New()

		assert.False(t, cfg.DNSInspection)
	})

	t.Run("via ENV variable", func(t *testing.T) {
		mock.NewSystemProbe(t)
		t.Setenv("DD_DISABLE_DNS_INSPECTION", "true")
		cfg := New()

		_, err := sysconfig.New("", "", &schemanoopimpl.SchemaNoop{})
		require.NoError(t, err)

		assert.False(t, cfg.DNSInspection)
	})
}

func TestDisablingProtocolClassification(t *testing.T) {
	t.Run("via YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("network_config.enable_protocol_classification", false)
		cfg := New()

		assert.False(t, cfg.ProtocolClassificationEnabled)
	})

	t.Run("via ENV variable", func(t *testing.T) {
		mock.NewSystemProbe(t)
		t.Setenv("DD_ENABLE_PROTOCOL_CLASSIFICATION", "false")
		cfg := New()
		_, err := sysconfig.New("", "", &schemanoopimpl.SchemaNoop{})
		require.NoError(t, err)

		assert.False(t, cfg.ProtocolClassificationEnabled)
	})
}

func TestDisableGatewayLookup(t *testing.T) {
	t.Run("via YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		cfg := New()
		// default config
		_, err := sysconfig.New("", "", &schemanoopimpl.SchemaNoop{})
		require.NoError(t, err)

		assert.True(t, cfg.EnableGatewayLookup)

		mockSystemProbe.SetInTest("network_config.enable_gateway_lookup", false)
		cfg = New()

		assert.False(t, cfg.EnableGatewayLookup)
	})

	t.Run("via ENV variable", func(t *testing.T) {
		mock.NewSystemProbe(t)
		t.Setenv("DD_SYSTEM_PROBE_NETWORK_ENABLE_GATEWAY_LOOKUP", "false")
		cfg := New()
		_, err := sysconfig.New("", "", &schemanoopimpl.SchemaNoop{})
		require.NoError(t, err)

		assert.False(t, cfg.EnableGatewayLookup)
	})
}

func TestIgnoreConntrackInitFailure(t *testing.T) {
	t.Run("via YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("network_config.ignore_conntrack_init_failure", true)
		cfg := New()

		assert.True(t, cfg.IgnoreConntrackInitFailure)
	})

	t.Run("via ENV variable", func(t *testing.T) {
		mock.NewSystemProbe(t)
		t.Setenv("DD_SYSTEM_PROBE_NETWORK_IGNORE_CONNTRACK_INIT_FAILURE", "true")
		cfg := New()

		_, err := sysconfig.New("", "", &schemanoopimpl.SchemaNoop{})
		require.NoError(t, err)

		assert.Nil(t, err)
		assert.True(t, cfg.IgnoreConntrackInitFailure)
	})
}

func TestConntrackInitAsync(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		mock.NewSystemProbe(t)
		cfg := New()

		assert.True(t, cfg.ConntrackInitAsync)
		assert.Equal(t, 5*time.Minute, cfg.ConntrackInitAsyncTimeout)
		assert.Equal(t, 10*time.Second, cfg.ConntrackInitTimeout)
	})

	t.Run("via YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("network_config.conntrack_init_async", false)
		mockSystemProbe.SetInTest("network_config.conntrack_init_async_timeout", "90s")
		cfg := New()

		assert.False(t, cfg.ConntrackInitAsync)
		assert.Equal(t, 90*time.Second, cfg.ConntrackInitAsyncTimeout)
	})
}

func TestEnablingDNSStatsCollection(t *testing.T) {
	t.Run("via YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("system_probe_config.collect_dns_stats", true)
		cfg := New()

		assert.True(t, cfg.CollectDNSStats)
	})

	t.Run("via ENV variable", func(t *testing.T) {
		mock.NewSystemProbe(t)
		t.Setenv("DD_COLLECT_DNS_STATS", "false")
		cfg := New()

		_, err := sysconfig.New("", "", &schemanoopimpl.SchemaNoop{})
		require.NoError(t, err)

		assert.False(t, cfg.CollectDNSStats)

		t.Setenv("DD_COLLECT_DNS_STATS", "true")
		_, err = sysconfig.New("", "", &schemanoopimpl.SchemaNoop{})
		require.NoError(t, err)
		cfg = New()
		assert.True(t, cfg.CollectDNSStats)
	})
}

func TestDisablingDNSDomainCollection(t *testing.T) {
	t.Run("via YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("system_probe_config.collect_dns_domains", false)
		cfg := New()

		mockSystemProbe.SetInTest("system_probe_config.max_dns_stats", 100)

		assert.False(t, cfg.CollectDNSDomains)
	})

	t.Run("via ENV variable", func(t *testing.T) {
		mock.NewSystemProbe(t)
		t.Setenv("DD_COLLECT_DNS_DOMAINS", "false")
		cfg := New()

		_, err := sysconfig.New("", "", &schemanoopimpl.SchemaNoop{})
		require.NoError(t, err)

		assert.False(t, cfg.CollectDNSDomains)

		mock.NewSystemProbe(t)
		t.Setenv("DD_COLLECT_DNS_DOMAINS", "true")
		_, err = sysconfig.New("", "", &schemanoopimpl.SchemaNoop{})
		require.NoError(t, err)
		cfg = New()

		assert.True(t, cfg.CollectDNSDomains)
	})
}

func TestSettingMaxDNSStats(t *testing.T) {
	t.Run("via YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("system_probe_config.collect_dns_domains", false)
		mockSystemProbe.SetInTest("system_probe_config.max_dns_stats", 100)
		cfg := New()

		assert.Equal(t, 100, cfg.MaxDNSStats)
	})

	t.Run("via ENV variable", func(t *testing.T) {
		mock.NewSystemProbe(t)
		cfg := New()
		os.Unsetenv("DD_SYSTEM_PROBE_CONFIG_MAX_DNS_STATS")
		_, err := sysconfig.New("", "", &schemanoopimpl.SchemaNoop{})
		require.NoError(t, err)

		assert.Equal(t, 20000, cfg.MaxDNSStats) // default value

		t.Setenv("DD_SYSTEM_PROBE_CONFIG_MAX_DNS_STATS", "10000")
		_, err = sysconfig.New("", "", &schemanoopimpl.SchemaNoop{})
		require.NoError(t, err)
		cfg = New()

		assert.Equal(t, 10000, cfg.MaxDNSStats)
	})
}

func TestMaxClosedConnectionsBuffered(t *testing.T) {
	maxTrackedConnections := New().MaxTrackedConnections

	t.Run("value set", func(t *testing.T) {
		mock.NewSystemProbe(t)
		t.Setenv("DD_SYSTEM_PROBE_CONFIG_MAX_CLOSED_CONNECTIONS_BUFFERED", strconv.FormatUint(uint64(maxTrackedConnections-1), 10))
		cfg := New()

		require.Equal(t, maxTrackedConnections-1, cfg.MaxClosedConnectionsBuffered)
	})

	t.Run("value not set", func(t *testing.T) {
		mock.NewSystemProbe(t)
		cfg := New()

		require.Equal(t, cfg.MaxTrackedConnections, cfg.MaxClosedConnectionsBuffered)
	})
}

func TestMaxFailedConnectionsBuffered(t *testing.T) {
	maxTrackedConnections := New().MaxTrackedConnections

	t.Run("value set", func(t *testing.T) {
		mock.NewSystemProbe(t)
		t.Setenv("DD_NETWORK_CONFIG_MAX_FAILED_CONNECTIONS_BUFFERED", strconv.FormatUint(uint64(maxTrackedConnections-1), 10))
		cfg := New()

		require.Equal(t, maxTrackedConnections-1, cfg.MaxFailedConnectionsBuffered)
	})

	t.Run("value not set", func(t *testing.T) {
		mock.NewSystemProbe(t)
		cfg := New()

		require.Equal(t, cfg.MaxTrackedConnections, cfg.MaxFailedConnectionsBuffered)
	})
}

func TestNetworkConfigEnabled(t *testing.T) {
	ys := true

	for i, tc := range []struct {
		sysIn, npmIn, usmIn    *bool
		npmEnabled, usmEnabled bool
	}{
		{sysIn: nil, npmIn: nil, usmIn: nil, npmEnabled: false, usmEnabled: false},
		{sysIn: nil, npmIn: nil, usmIn: &ys, npmEnabled: false, usmEnabled: true},
		{sysIn: nil, npmIn: &ys, usmIn: nil, npmEnabled: true, usmEnabled: false},
		{sysIn: nil, npmIn: &ys, usmIn: &ys, npmEnabled: true, usmEnabled: true},
		{sysIn: &ys, npmIn: nil, usmIn: nil, npmEnabled: true, usmEnabled: false},
		// only set NPM enabled flag is sysprobe enabled and !USM
		{sysIn: &ys, npmIn: nil, usmIn: &ys, npmEnabled: false, usmEnabled: true},
		{sysIn: &ys, npmIn: &ys, usmIn: nil, npmEnabled: true, usmEnabled: false},
		{sysIn: &ys, npmIn: &ys, usmIn: &ys, npmEnabled: true, usmEnabled: true},
	} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			f, err := os.CreateTemp(t.TempDir(), "emptyconfig*.yaml")
			require.NoError(t, err)
			t.Cleanup(func() { f.Close() })

			if tc.sysIn != nil {
				t.Setenv("DD_SYSTEM_PROBE_ENABLED", strconv.FormatBool(*tc.sysIn))
			}
			if tc.npmIn != nil {
				t.Setenv("DD_SYSTEM_PROBE_NETWORK_ENABLED", strconv.FormatBool(*tc.npmIn))
			}
			if tc.usmIn != nil {
				t.Setenv("DD_SYSTEM_PROBE_SERVICE_MONITORING_ENABLED", strconv.FormatBool(*tc.usmIn))
			}

			mock.NewSystemProbe(t)
			cfg := New()
			_, err = sysconfig.New(f.Name(), "", &schemanoopimpl.SchemaNoop{})
			require.NoError(t, err)

			assert.Equal(t, tc.npmEnabled, cfg.NPMEnabled, "npm state")
			assert.Equal(t, tc.usmEnabled, cfg.ServiceMonitoringEnabled, "usm state")
		})
	}
}

func TestProcessServiceInference(t *testing.T) {
	t.Run("via deprecated YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("service_monitoring_config.enabled", true)
		mockSystemProbe.SetInTest("service_monitoring_config.process_service_inference.enabled", true)
		New()

		require.True(t, mockSystemProbe.GetBool("system_probe_config.process_service_inference.enabled"))
	})
	t.Run("via ENV variable", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		t.Setenv("DD_SYSTEM_PROBE_NETWORK_ENABLED", "true")
		t.Setenv("DD_SYSTEM_PROBE_PROCESS_SERVICE_INFERENCE_ENABLED", "true")
		New()
		sysconfig.Adjust(mockSystemProbe)

		require.True(t, mockSystemProbe.GetBool("system_probe_config.process_service_inference.enabled"))
	})

	t.Run("via YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("network_config.enabled", true)
		mockSystemProbe.SetInTest("system_probe_config.process_service_inference.enabled", true)
		New()

		require.True(t, mockSystemProbe.GetBool("system_probe_config.process_service_inference.enabled"))
	})

	t.Run("Deprecated is enabled, new is disabled", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("service_monitoring_config.enabled", true)
		mockSystemProbe.SetInTest("service_monitoring_config.process_service_inference.enabled", true)
		mockSystemProbe.SetInTest("system_probe_config.process_service_inference.enabled", false)
		New()

		require.False(t, mockSystemProbe.GetBool("system_probe_config.process_service_inference.enabled"))
	})

	t.Run("Deprecated is disabled, new is enabled", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("service_monitoring_config.enabled", true)
		mockSystemProbe.SetInTest("service_monitoring_config.process_service_inference.enabled", false)
		mockSystemProbe.SetInTest("system_probe_config.process_service_inference.enabled", true)

		New()

		require.True(t, mockSystemProbe.GetBool("system_probe_config.process_service_inference.enabled"))
	})

	t.Run("Both enabled", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("service_monitoring_config.enabled", true)
		mockSystemProbe.SetInTest("service_monitoring_config.process_service_inference.enabled", true)
		mockSystemProbe.SetInTest("system_probe_config.process_service_inference.enabled", true)

		New()

		require.True(t, mockSystemProbe.GetBool("system_probe_config.process_service_inference.enabled"))
	})

	t.Run("Not enabled", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		New()
		require.False(t, mockSystemProbe.GetBool("system_probe_config.process_service_inference.enabled"))
	})

	t.Run("Enabled without net, dsm, sm enabled", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("system_probe_config.process_service_inference.enabled", true)
		New()
		require.False(t, mockSystemProbe.GetBool("system_probe_config.process_service_inference.enabled"))
	})

	t.Run("test platform specific defaults", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		// usm or npm must be enabled for the process_service_inference to be enabled
		mockSystemProbe.SetInTest("service_monitoring_config.enabled", true)
		New()
		sysconfig.Adjust(mockSystemProbe)

		var expected bool
		if runtime.GOOS == "windows" {
			expected = true
		} else {
			expected = false
		}

		require.Equal(t, expected, mockSystemProbe.GetBool("system_probe_config.process_service_inference.enabled"))
	})
}

func TestProcessServiceInferenceWindows(t *testing.T) {
	t.Run("via deprecated YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("service_monitoring_config.enabled", true)
		mockSystemProbe.SetInTest("service_monitoring_config.process_service_inference.use_windows_service_name", true)
		New()

		require.True(t, mockSystemProbe.GetBool("system_probe_config.process_service_inference.use_windows_service_name"))
	})
	t.Run("via ENV variable", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		t.Setenv("DD_SYSTEM_PROBE_NETWORK_ENABLED", "true")
		t.Setenv("DD_SYSTEM_PROBE_PROCESS_SERVICE_INFERENCE_USE_WINDOWS_SERVICE_NAME", "true")
		New()

		require.True(t, mockSystemProbe.GetBool("system_probe_config.process_service_inference.use_windows_service_name"))
	})

	t.Run("via YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("service_monitoring_config.enabled", true)
		mockSystemProbe.SetInTest("service_monitoring_config.process_service_inference.use_windows_service_name", true)
		New()

		require.True(t, mockSystemProbe.GetBool("system_probe_config.process_service_inference.use_windows_service_name"))
	})

	t.Run("Deprecated is enabled, new is disabled", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)

		mockSystemProbe.SetInTest("service_monitoring_config.enabled", true)
		mockSystemProbe.SetInTest("service_monitoring_config.process_service_inference.use_windows_service_name", true)
		mockSystemProbe.SetInTest("system_probe_config.process_service_inference.use_windows_service_name", false)
		New()

		require.False(t, mockSystemProbe.GetBool("system_probe_config.process_service_inference.use_windows_service_name"))
	})

	t.Run("Deprecated is disabled, new is enabled", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("service_monitoring_config.enabled", true)
		mockSystemProbe.SetInTest("service_monitoring_config.process_service_inference.use_windows_service_name", false)
		mockSystemProbe.SetInTest("system_probe_config.process_service_inference.use_windows_service_name", true)
		New()

		require.True(t, mockSystemProbe.GetBool("system_probe_config.process_service_inference.use_windows_service_name"))
	})

	t.Run("Both enabled", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("service_monitoring_config.enabled", true)
		mockSystemProbe.SetInTest("service_monitoring_config.process_service_inference.use_windows_service_name", true)
		mockSystemProbe.SetInTest("system_probe_config.process_service_inference.use_windows_service_name", true)

		require.True(t, mockSystemProbe.GetBool("system_probe_config.process_service_inference.use_windows_service_name"))
	})

	t.Run("Not enabled", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("system_probe_config.process_service_inference.use_windows_service_name", false)

		require.False(t, mockSystemProbe.GetBool("system_probe_config.process_service_inference.use_windows_service_name"))
	})
}

func TestExpectedTagsDuration(t *testing.T) {
	t.Run("default value", func(t *testing.T) {
		mock.NewSystemProbe(t)
		cfg := New()

		assert.Equal(t, 30*time.Minute, cfg.ExpectedTagsDuration)
	})

	t.Run("via YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("system_probe_config.expected_tags_duration", 20*time.Second)
		cfg := New()

		assert.Equal(t, 20*time.Second, cfg.ExpectedTagsDuration)
	})

	t.Run("via ENV variable", func(t *testing.T) {
		mock.NewSystemProbe(t)
		t.Setenv("DD_SYSTEM_PROBE_EXPECTED_TAGS_DURATION", "30s")
		cfg := New()

		assert.Equal(t, 30*time.Second, cfg.ExpectedTagsDuration)
	})
}

func TestEnableCertCollection(t *testing.T) {
	t.Run("default value", func(t *testing.T) {
		mock.NewSystemProbe(t)
		cfg := New()

		assert.Equal(t, false, cfg.EnableCertCollection)
	})

	t.Run("via YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("network_config.enable_cert_collection", true)
		cfg := New()

		assert.Equal(t, true, cfg.EnableCertCollection)
	})

	t.Run("via ENV variable", func(t *testing.T) {
		mock.NewSystemProbe(t)
		t.Setenv("DD_NETWORK_CONFIG_ENABLE_CERT_COLLECTION", "true")
		cfg := New()

		assert.Equal(t, true, cfg.EnableCertCollection)
	})
}

func TestEnableCertCollectionMapCleanerInterval(t *testing.T) {
	t.Run("default value", func(t *testing.T) {
		mock.NewSystemProbe(t)
		cfg := New()

		assert.Equal(t, 30*time.Second, cfg.CertCollectionMapCleanerInterval)
	})

	t.Run("via YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("network_config.cert_collection_map_cleaner_interval", 60*time.Second)
		cfg := New()

		assert.Equal(t, 60*time.Second, cfg.CertCollectionMapCleanerInterval)
	})

	t.Run("via ENV variable", func(t *testing.T) {
		mock.NewSystemProbe(t)
		t.Setenv("DD_NETWORK_CONFIG_CERT_COLLECTION_MAP_CLEANER_INTERVAL", "42s")
		cfg := New()

		assert.Equal(t, 42*time.Second, cfg.CertCollectionMapCleanerInterval)
	})
}

func TestCertCollectionMaxTrackedCerts(t *testing.T) {
	t.Run("default value", func(t *testing.T) {
		mock.NewSystemProbe(t)
		cfg := New()

		assert.Equal(t, uint32(4096), cfg.CertCollectionMaxTrackedCerts)
	})

	t.Run("unset, scaled from max_tracked_connections", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("system_probe_config.max_tracked_connections", 524288)
		cfg := New()

		assert.Equal(t, uint32(16384), cfg.CertCollectionMaxTrackedCerts)
	})

	t.Run("unset, scaled past the cap for explicit values", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("system_probe_config.max_tracked_connections", 4194304)
		cfg := New()

		assert.Equal(t, uint32(131072), cfg.CertCollectionMaxTrackedCerts)
	})

	t.Run("set below max_tracked_connections/32", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("system_probe_config.max_tracked_connections", 524288)
		mockSystemProbe.SetInTest("network_config.cert_collection_max_tracked_certs", 1024)
		cfg := New()

		assert.Equal(t, uint32(1024), cfg.CertCollectionMaxTrackedCerts)
	})

	t.Run("via YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("network_config.cert_collection_max_tracked_certs", 1024)
		cfg := New()

		assert.Equal(t, uint32(1024), cfg.CertCollectionMaxTrackedCerts)
	})

	t.Run("via ENV variable", func(t *testing.T) {
		mock.NewSystemProbe(t)
		t.Setenv("DD_NETWORK_CONFIG_CERT_COLLECTION_MAX_TRACKED_CERTS", "2048")
		cfg := New()

		assert.Equal(t, uint32(2048), cfg.CertCollectionMaxTrackedCerts)
	})

	for _, tc := range []struct {
		value      int
		maxTracked int
		expected   uint32
	}{
		{0, 0, 4096},
		{-1, 0, 4096},
		{1 << 30, 0, 1 << 16},
		// with many tracked connections, out of range values never give less than leaving it unset
		{0, 4194304, 131072},
		{200000, 4194304, 131072},
		{1 << 30, 4194304, 131072},
		{100000, 4194304, 100000},
	} {
		t.Run(fmt.Sprintf("value %d with %d connections", tc.value, tc.maxTracked), func(t *testing.T) {
			mockSystemProbe := mock.NewSystemProbe(t)
			mockSystemProbe.SetInTest("network_config.cert_collection_max_tracked_certs", tc.value)
			if tc.maxTracked != 0 {
				mockSystemProbe.SetInTest("system_probe_config.max_tracked_connections", tc.maxTracked)
			}
			cfg := New()

			assert.Equal(t, tc.expected, cfg.CertCollectionMaxTrackedCerts)
		})
	}
}

func TestEnableContainerStore(t *testing.T) {
	t.Run("default value", func(t *testing.T) {
		mock.NewSystemProbe(t)
		cfg := New()

		assert.Equal(t, true, cfg.EnableContainerStore)
	})
	t.Run("via YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("event_monitoring_config.network_process.container_store.enabled", true)
		cfg := New()

		assert.Equal(t, true, cfg.EnableContainerStore)
	})
	t.Run("via ENV variable", func(t *testing.T) {
		mock.NewSystemProbe(t)
		t.Setenv("DD_EVENT_MONITORING_CONFIG_NETWORK_PROCESS_CONTAINER_STORE_ENABLED", "true")
		cfg := New()

		assert.Equal(t, true, cfg.EnableContainerStore)
	})
}

func TestMaxContainersTracked(t *testing.T) {
	t.Run("default value", func(t *testing.T) {
		mock.NewSystemProbe(t)
		cfg := New()

		assert.Equal(t, 1024, cfg.MaxContainersTracked)
	})
	t.Run("via YAML", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("event_monitoring_config.network_process.container_store.max_containers_tracked", 42)
		cfg := New()

		assert.Equal(t, 42, cfg.MaxContainersTracked)
	})
	t.Run("via ENV variable", func(t *testing.T) {
		mock.NewSystemProbe(t)
		t.Setenv("DD_EVENT_MONITORING_CONFIG_NETWORK_PROCESS_CONTAINER_STORE_MAX_CONTAINERS_TRACKED", "42")
		cfg := New()

		assert.Equal(t, 42, cfg.MaxContainersTracked)
	})
}

func TestDNSMonitoringPorts(t *testing.T) {
	t.Run("default value", func(t *testing.T) {
		mock.NewSystemProbe(t)
		cfg := New()
		assert.Equal(t, []int{53}, cfg.DNSMonitoringPortList)
	})

	t.Run("via YAML - single port 53", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("network_config.dns_monitoring_ports", []int{53})
		cfg := New()
		assert.Equal(t, []int{53}, cfg.DNSMonitoringPortList)
	})

	t.Run("via YAML - single port non-53", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("network_config.dns_monitoring_ports", []int{5353})
		cfg := New()
		assert.Equal(t, []int{5353}, cfg.DNSMonitoringPortList)
	})

	t.Run("via YAML - multiple ports including 53", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("network_config.dns_monitoring_ports", []int{53, 5353})
		cfg := New()
		assert.Equal(t, []int{53, 5353}, cfg.DNSMonitoringPortList)
	})

	t.Run("via YAML - multiple ports excluding 53", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("network_config.dns_monitoring_ports", []int{8053, 5353})
		cfg := New()
		assert.Equal(t, []int{5353, 8053}, cfg.DNSMonitoringPortList)
	})

	t.Run("via YAML - http ports should be removed", func(t *testing.T) {
		mockSystemProbe := mock.NewSystemProbe(t)
		// HTTP ports would capture an enormous amount of traffic and cause issues.
		// network config prevents the user from accidentally enabling these ports
		mockSystemProbe.SetInTest("network_config.dns_monitoring_ports", []int{53, 443, 5353, 80})
		cfg := New()
		assert.Equal(t, []int{53, 5353}, cfg.DNSMonitoringPortList)
	})

	t.Run("via YAML - invalid ports should be removed", func(t *testing.T) {
		// Ports outside 1-65535 are soft-dropped at config load.
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("network_config.dns_monitoring_ports", []int{53, 0, -1, 65536, 99999, 5353})
		cfg := New()
		assert.Equal(t, []int{53, 5353}, cfg.DNSMonitoringPortList)
	})

	t.Run("via YAML - all-invalid list falls back to default", func(t *testing.T) {
		// Every entry is removed by sanitization. The result must not be empty:
		// an empty list would zero every BPF port slot and disable the filter.
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("network_config.dns_monitoring_ports", []int{0, 80, 443, 99999})
		cfg := New()
		assert.Equal(t, []int{53}, cfg.DNSMonitoringPortList)
	})

	t.Run("via YAML - duplicates deduplicated", func(t *testing.T) {
		// Repeat entries are deduplicated.
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("network_config.dns_monitoring_ports", []int{5353, 53, 53, 5353, 53})
		cfg := New()
		assert.Equal(t, []int{53, 5353}, cfg.DNSMonitoringPortList)
	})

	t.Run("via YAML - more than DNSPortsMax distinct ports truncates", func(t *testing.T) {
		// 9 distinct ports exceeds DNSPortsMax = 8. After sort-ascending,
		// the highest port (1008) is dropped.
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("network_config.dns_monitoring_ports", []int{53, 1001, 1002, 1003, 1004, 1005, 1006, 1007, 1008})
		cfg := New()
		assert.Equal(t, []int{53, 1001, 1002, 1003, 1004, 1005, 1006, 1007}, cfg.DNSMonitoringPortList)
	})

	t.Run("via YAML - dedup applies before truncation cap", func(t *testing.T) {
		// 33 raw entries but only 2 distinct (32×53 + 5353).
		ports := make([]int, 0, 33)
		for i := 0; i < 32; i++ {
			ports = append(ports, 53)
		}
		ports = append(ports, 5353)
		mockSystemProbe := mock.NewSystemProbe(t)
		mockSystemProbe.SetInTest("network_config.dns_monitoring_ports", ports)
		cfg := New()
		assert.Equal(t, []int{53, 5353}, cfg.DNSMonitoringPortList)
	})

	t.Run("via env var - single port 53", func(t *testing.T) {
		t.Setenv("DD_NETWORK_CONFIG_DNS_MONITORING_PORTS", "53")
		mock.NewSystemProbe(t)
		cfg := New()
		assert.Equal(t, []int{53}, cfg.DNSMonitoringPortList)
	})

	t.Run("via env var - single port non-53", func(t *testing.T) {
		t.Setenv("DD_NETWORK_CONFIG_DNS_MONITORING_PORTS", "5353")
		mock.NewSystemProbe(t)
		cfg := New()
		assert.Equal(t, []int{5353}, cfg.DNSMonitoringPortList)
	})

	t.Run("via env var - multiple ports including 53", func(t *testing.T) {
		t.Setenv("DD_NETWORK_CONFIG_DNS_MONITORING_PORTS", "53 5353")
		mock.NewSystemProbe(t)
		cfg := New()
		assert.Equal(t, []int{53, 5353}, cfg.DNSMonitoringPortList)
	})

	t.Run("via env var - multiple ports excluding 53", func(t *testing.T) {
		t.Setenv("DD_NETWORK_CONFIG_DNS_MONITORING_PORTS", "8053 5353")
		mock.NewSystemProbe(t)
		cfg := New()
		assert.Equal(t, []int{5353, 8053}, cfg.DNSMonitoringPortList)
	})

	t.Run("via env var - http ports should be removed", func(t *testing.T) {
		// HTTP ports would capture an enormous amount of traffic and cause issues.
		// network config prevents the user from accidentally enabling these ports
		t.Setenv("DD_NETWORK_CONFIG_DNS_MONITORING_PORTS", "53 443 5353 80")
		mock.NewSystemProbe(t)
		cfg := New()
		assert.Equal(t, []int{53, 5353}, cfg.DNSMonitoringPortList)
	})

	t.Run("via env var - invalid ports should be removed", func(t *testing.T) {
		// Ports outside 1-65535 are soft-dropped at config load.
		t.Setenv("DD_NETWORK_CONFIG_DNS_MONITORING_PORTS", "53 0 -1 65536 99999 5353")
		mock.NewSystemProbe(t)
		cfg := New()
		assert.Equal(t, []int{53, 5353}, cfg.DNSMonitoringPortList)
	})

	t.Run("via env var - all-invalid list falls back to default", func(t *testing.T) {
		// Every entry is removed by sanitization. The result must not be empty:
		// an empty list would zero every BPF port slot and disable the filter.
		t.Setenv("DD_NETWORK_CONFIG_DNS_MONITORING_PORTS", "0 80 443 99999")
		mock.NewSystemProbe(t)
		cfg := New()
		assert.Equal(t, []int{53}, cfg.DNSMonitoringPortList)
	})

	t.Run("via env var - duplicates deduplicated", func(t *testing.T) {
		// Repeat entries are deduplicated.
		t.Setenv("DD_NETWORK_CONFIG_DNS_MONITORING_PORTS", "5353 53 53 5353 53")
		mock.NewSystemProbe(t)
		cfg := New()
		assert.Equal(t, []int{53, 5353}, cfg.DNSMonitoringPortList)
	})

	t.Run("via env var - more than DNSPortsMax distinct ports truncates", func(t *testing.T) {
		// 9 distinct ports exceeds DNSPortsMax = 8. After sort-ascending,
		// the highest port (1008) is dropped.
		t.Setenv("DD_NETWORK_CONFIG_DNS_MONITORING_PORTS", "53 1001 1002 1003 1004 1005 1006 1007 1008")
		mock.NewSystemProbe(t)
		cfg := New()
		assert.Equal(t, []int{53, 1001, 1002, 1003, 1004, 1005, 1006, 1007}, cfg.DNSMonitoringPortList)
	})

	t.Run("via env var - dedup applies before truncation cap", func(t *testing.T) {
		// 33 raw entries but only 2 distinct (32×53 + 5353).
		ports := strings.Repeat("53 ", 32) + "5353"
		t.Setenv("DD_NETWORK_CONFIG_DNS_MONITORING_PORTS", ports)
		mock.NewSystemProbe(t)
		cfg := New()
		assert.Equal(t, []int{53, 5353}, cfg.DNSMonitoringPortList)
	})

	t.Run("via env var - JSON array form", func(t *testing.T) {
		t.Setenv("DD_NETWORK_CONFIG_DNS_MONITORING_PORTS", "[53,5353]")
		mock.NewSystemProbe(t)
		cfg := New()
		assert.Equal(t, []int{53, 5353}, cfg.DNSMonitoringPortList)
	})

	t.Run("via env var - empty string falls back to default", func(t *testing.T) {
		t.Setenv("DD_NETWORK_CONFIG_DNS_MONITORING_PORTS", "")
		mock.NewSystemProbe(t)
		cfg := New()
		assert.Equal(t, []int{53}, cfg.DNSMonitoringPortList)
	})

	t.Run("via env var - a malformed token is dropped, valid ports kept", func(t *testing.T) {
		t.Setenv("DD_NETWORK_CONFIG_DNS_MONITORING_PORTS", "53 not-a-port 5353")
		mock.NewSystemProbe(t)
		cfg := New()
		assert.Equal(t, []int{53, 5353}, cfg.DNSMonitoringPortList)
	})
}

func TestNetNSContainerAttributionDefaults(t *testing.T) {
	mock.NewSystemProbe(t)
	cfg := New()

	assert.False(t, cfg.EnableNetNSContainerAttribution)
	assert.Equal(t, []string{"ztunnel"}, cfg.NetNSContainerAttributionOwnerImages)
	assert.Equal(t, []string{"vault-agent", "vault-agent-init", "cloud-sql-proxy"}, cfg.NetNSContainerAttributionIgnoredContainers)
	assert.Equal(t, []int{15008}, cfg.NetNSContainerAttributionPorts)
}

func TestNetNSContainerAttributionPorts(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  any
		want []int
	}{
		{"custom ports", []int{15008, 15009}, []int{15008, 15009}},
		{"invalid ports are dropped", []int{0, 15008, 70000}, []int{15008}},
		{"empty falls back to the default", []int{}, []int{15008}},
		{"only invalid ports fall back to the default", []int{-1, 70000}, []int{15008}},
		{"unparseable falls back to the default", "not-a-port-list", []int{15008}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockSystemProbe := mock.NewSystemProbe(t)
			mockSystemProbe.SetInTest("network_config.netns_container_attribution_ports", tc.set)
			assert.Equal(t, tc.want, New().NetNSContainerAttributionPorts)
		})
	}
}
