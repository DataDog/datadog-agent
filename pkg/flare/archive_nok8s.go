// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build !kubelet || !kubeapiserver

package flare

import "github.com/DataDog/datadog-agent/pkg/config/model"

func getKubeletConfig(_ model.Reader) (data []byte, err error) {
	return nil, nil
}

func getKubeletPods(_ model.Reader) (data []byte, err error) {
	return nil, nil
}
