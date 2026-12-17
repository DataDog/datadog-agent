// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubelet && kubeapiserver

package flare

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/kubelet"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/kubelet/mock"
)

// The flare redacts the static pod URL and headers of the kubelet config.
func TestGetKubeletConfig(t *testing.T) {
	ku := mock.NewKubeletMock()
	ku.MockReplies["/configz"] = &mock.HTTPReplyMock{
		Data:         []byte(`{"kubeletconfig":{"staticPodURL":"https://example.com/pods?sig=url-secret","staticPodURLHeader":{"Proxy-Authorization":["Basic header-secret"]}}}`),
		ResponseCode: http.StatusOK,
	}
	getKubeUtil = func() (kubelet.KubeUtilInterface, error) { return ku, nil }
	t.Cleanup(func() { getKubeUtil = kubelet.GetKubeUtil })

	data, err := getKubeletConfig()
	require.NoError(t, err)
	assert.JSONEq(t, `{"kubeletconfig":{"staticPodURL":"********","staticPodURLHeader":{"Proxy-Authorization":["********"]}}}`, string(data))
}
