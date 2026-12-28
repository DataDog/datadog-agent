// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package config // import "github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/datadogconfig"

import (
	"errors"
	"fmt"
	"time"
)

const (
	// DefaultCNMInterval is the snapshot interval used when cnm::interval is unset.
	DefaultCNMInterval = 30 * time.Second
	// DefaultCNMMaxConnsPerMessage is the per-message connection cap used when cnm::max_conns_per_message is unset.
	DefaultCNMMaxConnsPerMessage = 600
	// MaxCNMConnsPerMessage is the hard per-message cap, matching system-probe.
	MaxCNMConnsPerMessage = 1000
)

// CNMConfig configures Cloud Network Monitoring (CNM) payload assembly. When enabled,
// connection metrics from OpenTelemetry eBPF Instrumentation (OBI) are sent as CNM
// connection payloads instead of as metrics. Only standalone DDOT supports it; with a
// Datadog Agent, the Agent provides CNM.
//
// OBI must export delta temporality (OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE=delta):
// DDOT's cumulative-to-delta conversion drops each new connection's first point. TCP bytes
// come from OBI's stats feature (obi.stat.tcp.io). OBI must also report attributes it leaves
// out by default (obi.ip, transport, addresses, ports, and the TCP handshake role, failure
// reason and I/O direction); selecting all attributes covers them.
type CNMConfig struct {
	// Enabled turns on CNM payload assembly.
	Enabled bool `mapstructure:"enabled"`
	// Interval is the connection snapshot interval. Zero means DefaultCNMInterval.
	Interval time.Duration `mapstructure:"interval"`
	// MaxConnsPerMessage caps connections per payload message. Zero means DefaultCNMMaxConnsPerMessage.
	MaxConnsPerMessage int `mapstructure:"max_conns_per_message"`
}

// EffectiveInterval returns the snapshot interval, applying the default.
func (c CNMConfig) EffectiveInterval() time.Duration {
	if c.Interval == 0 {
		return DefaultCNMInterval
	}
	return c.Interval
}

// EffectiveMaxConnsPerMessage returns the per-message connection cap, applying the default.
func (c CNMConfig) EffectiveMaxConnsPerMessage() int {
	if c.MaxConnsPerMessage == 0 {
		return DefaultCNMMaxConnsPerMessage
	}
	return c.MaxConnsPerMessage
}

func (c CNMConfig) validate() error {
	if c.Interval < 0 {
		return errors.New("cnm::interval must not be negative")
	}
	if c.MaxConnsPerMessage < 0 || c.MaxConnsPerMessage > MaxCNMConnsPerMessage {
		return fmt.Errorf("cnm::max_conns_per_message must be between 0 and %d", MaxCNMConnsPerMessage)
	}
	return nil
}
