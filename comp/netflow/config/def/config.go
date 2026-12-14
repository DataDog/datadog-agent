// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2020-present Datadog, Inc.

package config

import (
	"fmt"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	"github.com/DataDog/datadog-agent/comp/netflow/common"
	"github.com/DataDog/datadog-agent/pkg/config/structure"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/namespace"
)

// NetflowConfig contains configuration for NetFlow collector.
type NetflowConfig struct {
	Enabled                       bool             `mapstructure:"enabled"`
	Listeners                     []ListenerConfig `mapstructure:"listeners"`
	StopTimeout                   int              `mapstructure:"stop_timeout"`
	AggregatorBufferSize          int              `mapstructure:"aggregator_buffer_size"`
	AggregatorFlushInterval       int              `mapstructure:"aggregator_flush_interval"`
	AggregatorFlowContextTTL      int              `mapstructure:"aggregator_flow_context_ttl"`
	AggregatorPortRollupThreshold int              `mapstructure:"aggregator_port_rollup_threshold"`
	AggregatorPortRollupDisabled  bool             `mapstructure:"aggregator_port_rollup_disabled"`
	AggregatorMaxFlowsPerPeriod   int              `mapstructure:"aggregator_max_flows_per_flush_interval"`
	TemplateCacheMaxSize          int              `mapstructure:"template_cache_max_size"`

	// AggregatorRollupTrackerRefreshInterval is useful to speed up testing to avoid wait for 1h default
	AggregatorRollupTrackerRefreshInterval uint `mapstructure:"aggregator_rollup_tracker_refresh_interval"`

	PrometheusListenerAddress string `mapstructure:"prometheus_listener_address"` // Example `localhost:9090`
	PrometheusListenerEnabled bool   `mapstructure:"prometheus_listener_enabled"`

	ReverseDNSEnrichmentEnabled bool `mapstructure:"reverse_dns_enrichment_enabled"`

	Entropy EntropyConfig `mapstructure:"entropy"`
}

// EntropyConfig contains configuration for the per-interface entropy computation.
type EntropyConfig struct {
	Enabled                  bool   `mapstructure:"enabled"`
	Interval                 int    `mapstructure:"interval"`
	MinRecords               uint64 `mapstructure:"min_records"`
	MinBytes                 uint64 `mapstructure:"min_bytes"`
	MaxExporters             int    `mapstructure:"max_exporters"`
	MaxInterfacesPerExporter int    `mapstructure:"max_interfaces_per_exporter"`
	MaxPeersPerInterface     int    `mapstructure:"max_peers_per_interface"`
	MaxTotalEntries          int    `mapstructure:"max_total_entries"`
}

// ListenerConfig contains configuration for a single flow listener
type ListenerConfig struct {
	FlowType            common.FlowType `mapstructure:"flow_type"`
	Port                uint16          `mapstructure:"port"`
	BindHost            string          `mapstructure:"bind_host"`
	Workers             int             `mapstructure:"workers"`
	Namespace           string          `mapstructure:"namespace"`
	Mapping             []Mapping       `mapstructure:"mapping"`
	EnableBiflowParsing bool            `mapstructure:"enable_biflow_parsing"`
	EnableDPI           bool            `mapstructure:"enable_dpi"`
}

// Mapping contains configuration for a Netflow/IPFIX field mapping
type Mapping struct {
	Field       uint16            `mapstructure:"field"`
	Destination string            `mapstructure:"destination"`
	Endian      common.EndianType `mapstructure:"endianness"`
	Type        common.FieldType  `mapstructure:"type"`
}

// ReadConfig builds and returns configuration from Agent configuration.
func ReadConfig(conf coreconfig.Component, logger log.Component) (*NetflowConfig, error) {
	var mainConfig NetflowConfig

	err := structure.UnmarshalKey(conf, "network_devices.netflow", &mainConfig)
	if err != nil {
		return nil, err
	}
	if err = mainConfig.SetDefaults(conf.GetString("network_devices.namespace"), logger); err != nil {
		return nil, err
	}
	return &mainConfig, nil
}

// SetDefaults sets default values wherever possible, returning an error if
// any values are malformed.
func (mainConfig *NetflowConfig) SetDefaults(defaultNamespace string, logger log.Component) error {
	for i := range mainConfig.Listeners {
		listenerConfig := &mainConfig.Listeners[i]

		flowType, err := common.GetFlowTypeByName(listenerConfig.FlowType)
		if err != nil {
			return fmt.Errorf("the provided flow type `%s` is not valid (valid flow types: %v)", listenerConfig.FlowType, common.GetAllFlowTypes())
		}

		if listenerConfig.Port == 0 {
			listenerConfig.Port = flowType.DefaultPort()
			if listenerConfig.Port == 0 {
				return fmt.Errorf("no default port found for `%s`, a valid port must be set", listenerConfig.FlowType)
			}
		}
		if listenerConfig.BindHost == "" {
			listenerConfig.BindHost = common.DefaultBindHost
		}
		if listenerConfig.Workers == 0 {
			listenerConfig.Workers = 1
		}
		if listenerConfig.Namespace == "" {
			listenerConfig.Namespace = defaultNamespace
		}
		normalizedNamespace, err := namespace.NormalizeNamespace(listenerConfig.Namespace)
		if err != nil {
			return fmt.Errorf("invalid namespace `%s` error: %s", listenerConfig.Namespace, err)
		}
		listenerConfig.Namespace = normalizedNamespace

		for i := range listenerConfig.Mapping {
			mapping := &listenerConfig.Mapping[i]
			fieldType, ok := common.DefaultFieldTypes[mapping.Destination]

			if ok && mapping.Type != fieldType {
				logger.Warnf("ignoring invalid mapping type %s for netflow field %s, type %s must be used for %s", mapping.Type, mapping.Destination, fieldType, mapping.Destination)
				mapping.Type = fieldType
			}
		}
	}

	if mainConfig.StopTimeout == 0 {
		mainConfig.StopTimeout = common.DefaultStopTimeout
	}
	if mainConfig.TemplateCacheMaxSize <= 0 {
		mainConfig.TemplateCacheMaxSize = common.DefaultTemplateCacheMaxSize
	}
	if mainConfig.AggregatorFlushInterval == 0 {
		mainConfig.AggregatorFlushInterval = common.DefaultAggregatorFlushInterval
	}
	if mainConfig.AggregatorFlowContextTTL == 0 {
		// Set AggregatorFlowContextTTL to AggregatorFlushInterval to keep flow context around
		// for 1 flush-interval time after a flush.
		mainConfig.AggregatorFlowContextTTL = mainConfig.AggregatorFlushInterval
	}
	if mainConfig.AggregatorBufferSize == 0 {
		mainConfig.AggregatorBufferSize = common.DefaultAggregatorBufferSize
	}
	if mainConfig.AggregatorPortRollupThreshold == 0 {
		mainConfig.AggregatorPortRollupThreshold = common.DefaultAggregatorPortRollupThreshold
	}
	if mainConfig.AggregatorRollupTrackerRefreshInterval == 0 {
		mainConfig.AggregatorRollupTrackerRefreshInterval = common.DefaultAggregatorRollupTrackerRefreshInterval
	}

	if mainConfig.PrometheusListenerAddress == "" {
		mainConfig.PrometheusListenerAddress = common.DefaultPrometheusListenerAddress
	}

	return nil
}

// Addr returns the host:port address to listen on.
func (c *ListenerConfig) Addr() string {
	return fmt.Sprintf("%s:%d", c.BindHost, c.Port)
}
