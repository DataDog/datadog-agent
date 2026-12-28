// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubelet && kubeapiserver

package flare

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/kubelet"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/kubelet/mock"
)

// The flare redacts the static pod URL and headers of the kubelet config.
func TestGetKubeletConfig(t *testing.T) {
	cfg := configmock.New(t)
	ku := mock.NewKubeletMock()
	ku.MockReplies["/configz"] = &mock.HTTPReplyMock{
		Data:         []byte(`{"kubeletconfig":{"staticPodURL":"https://example.com/pods?sig=url-secret","staticPodURLHeader":{"Proxy-Authorization":["Basic header-secret"]}}}`),
		ResponseCode: http.StatusOK,
	}
	getKubeUtil = func() (kubelet.KubeUtilInterface, error) { return ku, nil }
	t.Cleanup(func() { getKubeUtil = kubelet.GetKubeUtil })

	data, err := getKubeletConfig(cfg)
	require.NoError(t, err)
	assert.JSONEq(t, `{"kubeletconfig":{"staticPodURL":"********","staticPodURLHeader":{"Proxy-Authorization":["********"]}}}`, string(data))
}

// A Cluster Checks Runner has no local Kubelet: the flare must not try to reach one,
// which would only log "Impossible to reach Kubelet through HTTPS".
func TestKubeletFilesSkippedOnCLCRunner(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("clc_runner_enabled", true)
	cfg.SetInTest("config_providers", []map[string]interface{}{{"name": "clusterchecks"}})

	getKubeUtil = func() (kubelet.KubeUtilInterface, error) {
		t.Error("the flare must not create a kubelet client on a Cluster Checks Runner")
		return nil, errors.New("unexpected kubelet client creation")
	}
	t.Cleanup(func() { getKubeUtil = kubelet.GetKubeUtil })

	for name, getFile := range map[string]func(model.Reader) ([]byte, error){
		"kubelet_config.yaml": getKubeletConfig,
		"kubelet_pods.yaml":   getKubeletPods,
	} {
		t.Run(name, func(t *testing.T) {
			data, err := getFile(cfg)
			require.NoError(t, err)
			assert.Nil(t, data)
		})
	}
}
