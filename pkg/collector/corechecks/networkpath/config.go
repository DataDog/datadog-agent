// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package networkpath

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/networkpath/payload"
)

const (
	defaultCheckInterval time.Duration = 1 * time.Minute
)

// Number is a type that is used to make a generic version
// of the firstNonZero function
type Number interface {
	~int | ~int64 | ~uint8
}

// InitConfig is used to deserialize integration init config
type InitConfig struct {
	MinCollectionInterval           int64 `yaml:"min_collection_interval"`
	TimeoutMs                       int64 `yaml:"timeout"`
	MaxTTL                          uint8 `yaml:"max_ttl"`
	TracerouteQueries               int   `yaml:"traceroute_queries"`
	E2eQueries                      int   `yaml:"e2e_queries"`
	DisableSourcePublicIPCollection bool  `yaml:"disable_source_public_ip_collection"`
}

// InstanceConfig is used to deserialize integration instance config
type InstanceConfig struct {
	// TestConfigID identifies the scheduled Network Path test config that produced this instance.
	TestConfigID string `yaml:"test_config_id"`
	// TestConfigName is the user-facing name of the scheduled Network Path test config.
	TestConfigName string `yaml:"test_config_name"`

	DestHostname string `yaml:"hostname"`

	DestPort uint16 `yaml:"port"`

	Protocol  string `yaml:"protocol"`
	TCPMethod string `yaml:"tcp_method"`
	// TCPSynParisTracerouteMode makes TCP SYN traceroute act like paris traceroute (fixed packet ID, randomized seq)
	TCPSynParisTracerouteMode bool `yaml:"tcp_syn_paris_traceroute_mode"`
	// DisableWindowsDriver disables the use of Windows driver for traceroute
	DisableWindowsDriver bool `yaml:"disable_windows_driver"`
	// DisableSourcePublicIPCollection disables collection of the source public IP address
	DisableSourcePublicIPCollection bool `yaml:"disable_source_public_ip_collection"`

	SourceService      string `yaml:"source_service"`
	DestinationService string `yaml:"destination_service"`

	MaxTTL uint8 `yaml:"max_ttl"`

	TimeoutMs int64 `yaml:"timeout"`

	MinCollectionInterval int `yaml:"min_collection_interval"`

	TracerouteQueries int `yaml:"traceroute_queries"`
	E2eQueries        int `yaml:"e2e_queries"`

	Tags []string `yaml:"tags"`
}

// CheckConfig defines the configuration of the
// Network Path integration
type CheckConfig struct {
	TestConfigID       string
	TestConfigName     string
	DestHostname       string
	DestPort           uint16
	SourceService      string
	DestinationService string
	MaxTTL             uint8
	Protocol           payload.Protocol
	TCPMethod          payload.TCPMethod
	// TCPSynParisTracerouteMode makes TCP SYN traceroute act like paris traceroute (fixed packet ID, randomized seq)
	TCPSynParisTracerouteMode bool
	// DisableWindowsDriver disables the use of Windows driver for traceroute
	DisableWindowsDriver bool
	// DisableSourcePublicIPCollection disables collection of the source public IP address
	DisableSourcePublicIPCollection bool
	Timeout                         time.Duration
	MinCollectionInterval           time.Duration
	TracerouteQueries               int
	E2eQueries                      int
	Tags                            []string
	Namespace                       string
}

// NewCheckConfig builds a new check config
func NewCheckConfig(rawInstance integration.Data, rawInitConfig integration.Data) (*CheckConfig, error) {
	instance := InstanceConfig{}
	initConfig := InitConfig{}

	err := yaml.Unmarshal(rawInitConfig, &initConfig)
	if err != nil {
		return nil, fmt.Errorf("invalid init_config: %s", err)
	}

	err = yaml.Unmarshal(rawInstance, &instance)
	if err != nil {
		return nil, fmt.Errorf("invalid instance config: %s", err)
	}

	// hostname validation is done by the datadog-traceroute library but an empty hostname results in querying system-probe with an invalid URL
	if instance.DestHostname == "" {
		return nil, errors.New("invalid instance config, hostname must be provided")
	}

	c := &CheckConfig{}

	c.TestConfigID = instance.TestConfigID
	c.TestConfigName = instance.TestConfigName
	c.DestHostname = instance.DestHostname
	c.DestPort = instance.DestPort
	c.SourceService = instance.SourceService
	c.DestinationService = instance.DestinationService
	c.Protocol = payload.Protocol(strings.ToUpper(instance.Protocol))
	c.TCPMethod = payload.MakeTCPMethod(instance.TCPMethod)
	c.TCPSynParisTracerouteMode = instance.TCPSynParisTracerouteMode
	c.DisableWindowsDriver = instance.DisableWindowsDriver
	// The datadog.yaml setting also covers instances without init_config, such as tests from Remote Configuration.
	c.DisableSourcePublicIPCollection = initConfig.DisableSourcePublicIPCollection || instance.DisableSourcePublicIPCollection ||
		setup.Datadog().GetBool("network_path.collector.disable_source_public_ip_collection")

	c.MinCollectionInterval = firstNonZero(
		time.Duration(instance.MinCollectionInterval)*time.Second,
		time.Duration(initConfig.MinCollectionInterval)*time.Second,
		defaultCheckInterval,
	)
	if c.MinCollectionInterval <= 0 {
		return nil, errors.New("min collection interval must be > 0")
	}

	c.Timeout = firstNonZero(
		time.Duration(instance.TimeoutMs)*time.Millisecond,
		time.Duration(initConfig.TimeoutMs)*time.Millisecond,
		constants.DefaultNetworkPathTimeout*time.Millisecond,
	)
	if c.Timeout <= 0 {
		return nil, errors.New("timeout must be > 0")
	}

	c.MaxTTL = firstNonZero(
		instance.MaxTTL,
		initConfig.MaxTTL,
		constants.DefaultNetworkPathMaxTTL,
	)

	c.TracerouteQueries = firstNonZero(
		instance.TracerouteQueries,
		initConfig.TracerouteQueries,
		constants.DefaultNetworkPathStaticPathTracerouteQueries,
	)

	c.E2eQueries = firstNonZero(
		instance.E2eQueries,
		initConfig.E2eQueries,
		constants.DefaultNetworkPathStaticPathE2eQueries,
	)

	c.Tags = instance.Tags
	c.Namespace = setup.Datadog().GetString("network_devices.namespace")

	return c, nil
}

func firstNonZero[T Number](values ...T) T {
	for _, value := range values {
		if value != 0 {
			return value
		}
	}
	return 0
}
