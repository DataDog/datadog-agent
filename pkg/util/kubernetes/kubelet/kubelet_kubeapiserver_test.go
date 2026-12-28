// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet && kubeapiserver

package kubelet

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientsetscheme "k8s.io/client-go/kubernetes/scheme"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkglogsetup "github.com/DataDog/datadog-agent/pkg/util/log/setup"
)

type KubeletOrchestratorTestSuite struct {
	suite.Suite
}

// Make sure globalKubeUtil is deleted before each test
func (suite *KubeletOrchestratorTestSuite) SetupTest() {
	mockConfig := configmock.New(suite.T())

	ResetGlobalKubeUtil()
	ResetCache()

	mockConfig.SetInTest("kubelet_client_crt", "")
	mockConfig.SetInTest("kubelet_client_key", "")
	mockConfig.SetInTest("kubelet_client_ca", "")
	mockConfig.SetInTest("kubelet_tls_verify", true)
	mockConfig.SetInTest("kubelet_auth_token_path", "")
	mockConfig.SetInTest("kubernetes_kubelet_host", "")
	mockConfig.SetInTest("kubernetes_http_kubelet_port", 10250)
	mockConfig.SetInTest("kubernetes_https_kubelet_port", 10255)
	mockConfig.SetInTest("kubernetes_pod_expiration_duration", 15*60)
}

func (suite *KubeletOrchestratorTestSuite) TestGetRawLocalPodList() {
	ctx := context.Background()
	mockConfig := configmock.New(suite.T())

	kubelet, err := newDummyKubelet("./testdata/podlist_1.8-2.json", "", "")
	require.Nil(suite.T(), err)
	ts, kubeletPort, err := kubelet.Start()
	require.Nil(suite.T(), err)
	defer ts.Close()

	mockConfig.SetInTest("kubernetes_kubelet_host", "localhost")
	mockConfig.SetInTest("kubernetes_http_kubelet_port", kubeletPort)
	mockConfig.SetInTest("kubelet_tls_verify", false)
	mockConfig.SetInTest("kubelet_auth_token_path", "")

	kubeutil, err := GetKubeUtil()
	require.Nil(suite.T(), err)
	require.NotNil(suite.T(), kubeutil)
	kubelet.dropRequests() // Throwing away first GETs

	pods, err := kubeutil.GetRawLocalPodList(ctx)
	require.Nil(suite.T(), err)
	require.Len(suite.T(), pods, 7)

	expectedUIDs := []string{
		"0a8863810b43d4d891fab0af80e28e4c",
		"e2fdcecc-0749-11e8-a2b8-000c29dea4f6",
		"e42b42ec-0749-11e8-a2b8-000c29dea4f6",
		"e42e5adc-0749-11e8-a2b8-000c29dea4f6",
		"7979cfcd-0751-11e8-a2b8-000c29dea4f6",
		"d91aa43c-0769-11e8-afcc-000c29dea4f6",
		"260c2b1d43b094af6d6b4ccba082c2db",
	}
	actualUIDs := make([]string, 0, len(expectedUIDs))
	for _, p := range pods {
		actualUIDs = append(actualUIDs, string(p.UID))
	}
	require.ElementsMatch(suite.T(), expectedUIDs, actualUIDs)
}

func (suite *KubeletOrchestratorTestSuite) TestGetRawLocalPodListDoesNotBufferBody() {
	podList := paddedPodList(32 << 20)
	kubeutil := startKubeletWithPodList(suite.T(), podList)

	var pods []*v1.Pod
	var err error
	allocated := allocatedBytes(func() {
		pods, err = kubeutil.GetRawLocalPodList(context.Background())
	})
	require.NoError(suite.T(), err)
	require.Len(suite.T(), pods, 1)
	assert.Equal(suite.T(), "pod-uid", string(pods[0].UID))
	assert.Less(suite.T(), allocated, uint64(len(podList)/4))
}

func (suite *KubeletOrchestratorTestSuite) TestGetRawLocalPodListLimitsMetadata() {
	podList := fmt.Sprintf(`{"kind":"PodList","apiVersion":"v1","items":[
		{"metadata":{"uid":"big","labels":%s,"annotations":%s},
		 "spec":{"volumes":[{"name":"vol","ephemeral":{"volumeClaimTemplate":{"metadata":{"labels":%s,"annotations":%s},"spec":{}}}}]}},
		{"metadata":{"uid":"small","labels":{"app":"a"}}}
	]}`,
		metadataJSON("label-", maxPodMetadataEntries+500),
		metadataJSON("annotation-", maxPodMetadataEntries+1),
		metadataJSON("template-label-", maxPodMetadataEntries+2),
		metadataJSON("template-annotation-", maxPodMetadataEntries+3))
	kubeutil := startKubeletWithPodList(suite.T(), []byte(podList))

	pods, err := kubeutil.GetRawLocalPodList(context.Background())
	require.NoError(suite.T(), err)
	require.Len(suite.T(), pods, 2)

	big := pods[0]
	assertSmallestKeys(suite.T(), big.Labels, "label-", maxPodMetadataEntries)
	assertSmallestKeys(suite.T(), big.Annotations, "annotation-", maxPodMetadataEntries)
	template := big.Spec.Volumes[0].Ephemeral.VolumeClaimTemplate
	assertSmallestKeys(suite.T(), template.Labels, "template-label-", maxPodMetadataEntries)
	assertSmallestKeys(suite.T(), template.Annotations, "template-annotation-", maxPodMetadataEntries)

	assert.Equal(suite.T(), map[string]string{"app": "a"}, pods[1].Labels)
}

// TestGetRawLocalPodListMatchesListDecoding checks that decoding pods one at a
// time gives the same result as decoding the whole list at once.
func (suite *KubeletOrchestratorTestSuite) TestGetRawLocalPodListMatchesListDecoding() {
	for _, fixture := range []string{
		"podlist_1.8-1.json",
		"podlist_1.8-2.json",
		"podlist_expired.json",
		"podlist_null_pod.json",
		"podlist_persistent_volume_claim.json",
		"podlist_empty.json",
	} {
		suite.Run(fixture, func() {
			podList, err := os.ReadFile("./testdata/" + fixture)
			require.NoError(suite.T(), err)
			decoded, err := runtime.Decode(clientsetscheme.Codecs.UniversalDecoder(v1.SchemeGroupVersion), podList)
			require.NoError(suite.T(), err)
			expected := []*v1.Pod{}
			for i := range decoded.(*v1.PodList).Items {
				expected = append(expected, &decoded.(*v1.PodList).Items[i])
			}

			ResetGlobalKubeUtil()
			kubeutil := startKubeletWithPodList(suite.T(), podList)
			pods, err := kubeutil.GetRawLocalPodList(context.Background())
			require.NoError(suite.T(), err)
			assert.Equal(suite.T(), expected, pods)
		})
	}
}

func (suite *KubeletOrchestratorTestSuite) TestGetRawLocalPodListRejectsInvalidDocument() {
	for name, podList := range map[string]string{
		"wrong kind":     `{"kind":"Pod","apiVersion":"v1","items":[]}`,
		"missing kind":   `{"items":[]}`,
		"truncated":      `{"kind":"PodList","apiVersion":"v1","items":[{"metadata":{"uid":"a"}}`,
		"trailing data":  `{"kind":"PodList","apiVersion":"v1","items":[]}{}`,
		"invalid pod":    `{"kind":"PodList","apiVersion":"v1","items":[{"metadata":"a"}]}`,
		"not a pod list": `invalid file`,
	} {
		suite.Run(name, func() {
			ResetGlobalKubeUtil()
			kubeutil := startKubeletWithPodList(suite.T(), []byte(podList))
			_, err := kubeutil.GetRawLocalPodList(context.Background())
			assert.Error(suite.T(), err)
		})
	}
}

func TestKubeletOrchestratorTestSuite(t *testing.T) {
	cfg := configmock.New(t)
	pkglogsetup.SetupLogger(
		pkglogsetup.LoggerName("test"),
		"trace",
		"",
		"",
		false,
		true,
		false,
		cfg,
	)
	suite.Run(t, new(KubeletOrchestratorTestSuite))
}
