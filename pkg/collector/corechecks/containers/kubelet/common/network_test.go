// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet

package common

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
)

type networkSender struct {
	sender.Sender
	samples   []float64
	baselines []float64
}

func (s *networkSender) SeedRate(_ string, _ string, _ []string, timestamp float64) {
	s.baselines = append(s.baselines, timestamp)
	s.samples = append(s.samples, 0)
}

func (s *networkSender) Rate(_ string, value float64, _ string, _ []string) {
	s.samples = append(s.samples, value)
}

func TestPodNetworkRate(t *testing.T) {
	previous := time.Unix(100, 500000000)
	start := previous.Add(time.Second)
	future := time.Now().Add(time.Hour)
	next := previous.Add(20 * time.Second)
	for _, tc := range []struct {
		name  string
		last  time.Time
		start *time.Time
		host  bool
	}{
		{"cold check", time.Time{}, &start, false},
		{"missing start", previous, nil, false},
		{"already running", next, &start, false},
		{"on boundary", previous, &previous, false},
		{"future start", previous, &future, false},
		{"host network", previous, &start, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &networkSender{}
			pod := &workloadmeta.KubernetesPod{StartTime: tc.start, HostNetwork: tc.host}
			PodNetworkRate(s, pod, tc.last, "kubernetes.network.rx_bytes", 800, nil)
			assert.Empty(t, s.baselines)
			assert.Equal(t, []float64{800}, s.samples)
		})
	}

	s := &networkSender{}
	pod := &workloadmeta.KubernetesPod{StartTime: &start}
	PodNetworkRate(s, pod, previous, "kubernetes.network.rx_bytes", 800, nil)
	PodNetworkRate(s, pod, previous, "kubernetes.network.tx_bytes", 100, nil)
	PodNetworkRate(s, pod, next, "kubernetes.network.tx_bytes", 100, nil)
	PodNetworkRate(s, pod, next, "kubernetes.network.rx_bytes", 1000, nil)
	assert.Equal(t, []float64{100.5, 100.5}, s.baselines)
	assert.Equal(t, []float64{0, 800, 0, 100, 100, 1000}, s.samples)
}
