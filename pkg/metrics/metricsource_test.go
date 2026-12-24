// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package metrics

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMetricSourceAWSMicroVMString(t *testing.T) {
	tests := []struct {
		source   MetricSource
		expected string
	}{
		{MetricSourceAWSMicroVMCustom, "aws_microvm_custom"},
		{MetricSourceAWSMicroVMEnhanced, "aws_microvm_enhanced"},
		{MetricSourceAWSMicroVMRuntime, "aws_microvm_runtime"},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.expected, tc.source.String())
	}
}

// The GPU checks report GPU metrics, whose origin GPU billing relies on.
func TestCheckNameToMetricSourceGPUChecks(t *testing.T) {
	for _, name := range []string{"gpu", "amd_gpu", "tpu", "gpu_topology", "job_scheduler_goodput"} {
		assert.Equal(t, MetricSourceGPU, CheckNameToMetricSource(name), name)
	}
}

func TestMetricSourceIsDogstatsd(t *testing.T) {
	assert.True(t, MetricSourceDogstatsd.IsDogstatsd())

	// JMXFetch reports over Dogstatsd, and its check names must not be
	// mistaken for check sources.
	jmxChecks := []string{
		"activemq", "cassandra", "confluent_platform", "hazelcast", "hive", "hivemq", "hudi", "ignite",
		"jboss_wildfly", "kafka", "presto", "solr", "sonarqube", "tomcat", "weblogic", "custom_jmx_check",
	}
	for _, name := range jmxChecks {
		assert.True(t, JMXCheckNameToMetricSource(name).IsDogstatsd(), name)
		assert.False(t, CheckNameToMetricSource(name).IsDogstatsd(), name)
	}

	for _, source := range []MetricSource{
		MetricSourceUnknown,
		MetricSourceInternal,
		MetricSourceDocker,
		MetricSourceGPU,
		MetricSourceServerless,
		MetricSourceOpenTelemetryCollectorUnknown,
	} {
		assert.False(t, source.IsDogstatsd(), source.String())
	}
}
