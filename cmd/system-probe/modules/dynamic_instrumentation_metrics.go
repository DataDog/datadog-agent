// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package modules

import (
	"net"
	"os"
	"strconv"

	ddgostatsd "github.com/DataDog/datadog-go/v5/statsd"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
)

// newMetricProbeStatsdClient reports metrics about other processes without
// inheriting system-probe's container, pod, or service identity. Unlike the
// general-purpose component client, this low-volume client needs neither large
// queues nor another aggregation stage: probe counters are aggregated in BPF.
// Keep construction independent of BPF so packet behavior can be tested natively.
func newMetricProbeStatsdClient(cfg coreconfig.Component) (ddgostatsd.ClientInterface, error) {
	addr := net.JoinHostPort(configutils.GetBindHost(cfg), strconv.Itoa(cfg.GetInt("dogstatsd_port")))
	if envAddr, ok := os.LookupEnv("STATSD_URL"); ok {
		addr = envAddr
	}
	if addr == "" {
		addr = "127.0.0.1:8125"
	}
	return ddgostatsd.New(addr,
		ddgostatsd.WithMutexMode(),
		ddgostatsd.WithWorkersCount(1),
		ddgostatsd.WithBufferPoolSize(16),
		ddgostatsd.WithSenderQueueSize(16),
		ddgostatsd.WithoutClientSideAggregation(),
		ddgostatsd.WithoutTelemetry(),
		ddgostatsd.WithoutOriginDetection(),
		ddgostatsd.WithoutEntityID(),
		ddgostatsd.WithoutEnvTags(),
	)
}
