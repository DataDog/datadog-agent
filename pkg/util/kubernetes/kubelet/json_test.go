// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubelet

package kubelet

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

// TestNewPodUnmarshallerIsolation guards against a regression where building
// a PodUnmarshaller would silently clobber an earlier one's decoder.
func TestNewPodUnmarshallerIsolation(t *testing.T) {
	mockConfig := configmock.New(t)

	mockConfig.SetInTest("kubernetes_pod_expiration_duration", 15*60)
	pu1 := NewPodUnmarshaller()

	mockConfig.SetInTest("kubernetes_pod_expiration_duration", 0)
	NewPodUnmarshaller()

	data := []byte(`{"items":[{"status":{"phase":"Succeeded","containerStatuses":[{"state":{"terminated":{"finishedAt":"2018-02-14T14:57:17Z"}}}]}}]}`)
	var podList PodList
	require.NoError(t, pu1.Unmarshal(data, &podList))

	assert.Equal(t, 1, podList.ExpiredCount)
}

// TestSpecHostNamespaces checks that hostUsers keeps unset apart from false:
// Kubernetes reads an unset hostUsers as true.
func TestSpecHostNamespaces(t *testing.T) {
	pu := NewPodUnmarshaller()

	data := []byte(`{"items":[
		{"spec":{"hostNetwork":true,"hostPID":true,"hostIPC":true,"hostUsers":false},"status":{"phase":"Running"}},
		{"spec":{},"status":{"phase":"Running"}}
	]}`)
	var podList PodList
	require.NoError(t, pu.Unmarshal(data, &podList))
	require.Len(t, podList.Items, 2)

	withHostNamespaces := podList.Items[0].Spec
	assert.True(t, withHostNamespaces.HostNetwork)
	assert.True(t, withHostNamespaces.HostPID)
	assert.True(t, withHostNamespaces.HostIPC)
	require.NotNil(t, withHostNamespaces.HostUsers)
	assert.False(t, *withHostNamespaces.HostUsers)

	unset := podList.Items[1].Spec
	assert.False(t, unset.HostNetwork)
	assert.False(t, unset.HostPID)
	assert.False(t, unset.HostIPC)
	assert.Nil(t, unset.HostUsers)
}

// metadataJSON returns a JSON object with n entries keyed prefix00000 and up,
// written in descending key order.
func metadataJSON(prefix string, n int) string {
	entries := make([]string, 0, n)
	for i := n - 1; i >= 0; i-- {
		entries = append(entries, fmt.Sprintf(`"%s%05d":"v"`, prefix, i))
	}
	return "{" + strings.Join(entries, ",") + "}"
}

func assertSmallestKeys(t *testing.T, m map[string]string, prefix string, n int) {
	t.Helper()
	require.Len(t, m, n)
	for i := range n {
		assert.Contains(t, m, fmt.Sprintf("%s%05d", prefix, i))
	}
}

func TestPodUnmarshallerLimitsMetadata(t *testing.T) {
	data := fmt.Sprintf(`{"items":[
		{"metadata":{"uid":"big","labels":%s,"annotations":%s},
		 "spec":{"volumes":[{"name":"vol","ephemeral":{"volumeClaimTemplate":{"metadata":{"labels":%s,"annotations":%s}}}}]},
		 "status":{"phase":"Running"}},
		{"metadata":{"uid":"small","labels":{"app":"a","team":"b"},"annotations":{"note":"c"}},"status":{"phase":"Running"}}
	]}`,
		metadataJSON("label-", maxPodMetadataEntries+500),
		metadataJSON("annotation-", maxPodMetadataEntries+1),
		metadataJSON("template-label-", maxPodMetadataEntries+2),
		metadataJSON("template-annotation-", maxPodMetadataEntries+3))

	for _, expiration := range []int{0, 15 * 60} {
		t.Run(fmt.Sprintf("expiration=%d", expiration), func(t *testing.T) {
			configmock.New(t).SetInTest("kubernetes_pod_expiration_duration", expiration)
			var podList PodList
			require.NoError(t, NewPodUnmarshaller().Decode(strings.NewReader(data), &podList))
			require.Len(t, podList.Items, 2)

			big := podList.Items[0]
			assertSmallestKeys(t, big.Metadata.Labels, "label-", maxPodMetadataEntries)
			assertSmallestKeys(t, big.Metadata.Annotations, "annotation-", maxPodMetadataEntries)
			template := big.Spec.Volumes[0].Ephemeral.VolumeClaimTemplate.Metadata
			assertSmallestKeys(t, template.Labels, "template-label-", maxPodMetadataEntries)
			assertSmallestKeys(t, template.Annotations, "template-annotation-", maxPodMetadataEntries)

			small := podList.Items[1]
			assert.Equal(t, map[string]string{"app": "a", "team": "b"}, small.Metadata.Labels)
			assert.Equal(t, map[string]string{"note": "c"}, small.Metadata.Annotations)
		})
	}
}

func TestPodUnmarshallerDecodeDocument(t *testing.T) {
	for _, expiration := range []int{0, 15 * 60} {
		t.Run(fmt.Sprintf("expiration=%d", expiration), func(t *testing.T) {
			configmock.New(t).SetInTest("kubernetes_pod_expiration_duration", expiration)
			decode := func(data string) (PodList, error) {
				var podList PodList
				err := NewPodUnmarshaller().Decode(strings.NewReader(data), &podList)
				return podList, err
			}

			podList, err := decode(`{"items":[null,{"metadata":{"uid":"a"},"status":{"phase":"Running"}}]} `)
			require.NoError(t, err)
			require.Len(t, podList.Items, 1)
			assert.Equal(t, "a", podList.Items[0].Metadata.UID)

			_, err = decode(`{"items":[{"metadata":{"uid":"a"},"status":{"phase":"Running"}}`)
			assert.Error(t, err, "truncated document")

			_, err = decode(`{"items":[]}{}`)
			assert.Error(t, err, "data after the document")

			_, err = decode(`{"items":[]}}`)
			assert.Error(t, err, "closing brace after the document")

			_, err = decode(`{"items":null}`)
			assert.Error(t, err, "null pod list")
		})
	}
}

func TestPodUnmarshallerReplacesPodList(t *testing.T) {
	first := `{"items":[
		{"metadata":{"uid":"old"},"status":{"phase":"Running"}},
		{"metadata":{"uid":"done"},"status":{"phase":"Succeeded","containerStatuses":[{"state":{"terminated":{"finishedAt":"2018-02-14T14:57:17Z"}}}]}}
	]}`
	second := `{"items":[{"metadata":{"uid":"new"},"status":{"phase":"Running"}}]}`

	mockConfig := configmock.New(t)
	for _, expiration := range []int{0, 15 * 60} {
		mockConfig.SetInTest("kubernetes_pod_expiration_duration", expiration)
		pu := NewPodUnmarshaller()
		for name, decode := range map[string]func(string, *PodList) error{
			"Unmarshal": func(data string, v *PodList) error { return pu.Unmarshal([]byte(data), v) },
			"Decode":    func(data string, v *PodList) error { return pu.Decode(strings.NewReader(data), v) },
		} {
			t.Run(fmt.Sprintf("expiration=%d/%s", expiration, name), func(t *testing.T) {
				var podList PodList
				require.NoError(t, decode(first, &podList))
				require.NotEmpty(t, podList.Items)
				require.NoError(t, decode(second, &podList))
				require.Len(t, podList.Items, 1)
				assert.Equal(t, "new", podList.Items[0].Metadata.UID)
				assert.Zero(t, podList.ExpiredCount)
			})
		}
	}
}
