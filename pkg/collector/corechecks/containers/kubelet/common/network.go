// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet

package common

import (
	"time"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
)

// PodNetworkRate reports a cumulative byte counter. A pod with its own network
// namespace had zero bytes at the last successful scrape if it started since
// then. Never replay a pod's lifetime on check startup or late discovery.
func PodNetworkRate(s sender.Sender, pod *workloadmeta.KubernetesPod, previous time.Time, metric string, value float64, tags []string) {
	if !previous.IsZero() && !pod.HostNetwork && pod.StartTime != nil &&
		pod.StartTime.After(previous) && !pod.StartTime.After(time.Now()) {
		sender.SeedRate(s, metric, "", tags, float64(previous.UnixNano())/float64(time.Second))
	}
	s.Rate(metric, value, "", tags)
}
