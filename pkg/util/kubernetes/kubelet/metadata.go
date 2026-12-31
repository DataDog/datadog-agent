// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet

package kubelet

import (
	"context"
	"errors"
	"regexp"

	"github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/config/helper"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
)

var kubeletVersionRe = regexp.MustCompile("(?:gitVersion|git_version)=\"(.*?)\"")

// errCLCRunner is returned instead of reaching the Kubelet when the Agent runs as a
// Cluster Checks Runner: it is a Deployment replica, so it never has a local Kubelet.
var errCLCRunner = errors.New("the Agent is a Cluster Checks Runner and has no reachable local Kubelet")

func isCLCRunner() bool {
	return helper.IsCLCRunner(pkgconfigsetup.Datadog())
}

// GetMetadata returns metadata about the kubelet runtime such as the kubelet_version.
func GetMetadata() (map[string]string, error) {
	if !env.IsFeaturePresent(env.Kubernetes) {
		return nil, errors.New("kubelet feature deactivated")
	}

	if isCLCRunner() {
		return nil, errCLCRunner
	}

	ku, err := GetKubeUtil()
	if err != nil {
		return nil, err
	}

	data, err := ku.GetRawMetrics(context.TODO())
	if err != nil {
		return nil, err
	}

	metric, err := ParseMetricFromRaw(data, "kubernetes_build_info")
	if err != nil {
		return nil, err
	}

	matches := kubeletVersionRe.FindStringSubmatch(metric)
	if len(matches) < 1 {
		return nil, errors.New("couldn't find kubelet git version")
	}
	return map[string]string{
		"kubelet_version": matches[1],
	}, nil
}
