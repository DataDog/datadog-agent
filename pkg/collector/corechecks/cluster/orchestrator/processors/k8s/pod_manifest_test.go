// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package k8s

import (
	"testing"

	"github.com/benbjohnson/clock"
	corev1 "k8s.io/api/core/v1"

	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	kubetypes "github.com/DataDog/datadog-agent/internal/third_party/kubernetes/pkg/kubelet/types"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/manifest"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processorstest"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/orchestrator/config"
)

// TestPodManifests checks that the pod handlers of the dedicated manifest pipeline send the manifests of the existing
// pod processing: the UID of the static pods, the tagger, status and volume claim tags, the version and the scrubbing.
func TestPodManifests(t *testing.T) {
	tagged := createTestPod("tagged", "default")
	static := createTestPod("static", "kube-system")
	static.Annotations[kubetypes.ConfigSourceAnnotationKey] = kubetypes.FileSource
	static.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "Data-Claim"},
	}}}
	for _, tc := range []struct {
		name       string
		pod        *corev1.Pod
		taggerTags map[taggertypes.EntityID][]string
	}{
		{name: "tagged pod", pod: tagged, taggerTags: map[taggertypes.EntityID][]string{
			taggertypes.NewEntityID(taggertypes.KubernetesPodUID, string(tagged.UID)): {"tagger:tag"},
		}},
		// Without tagger tags, the volume claims give the tags.
		{name: "static pod", pod: static},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.NewDefaultOrchestratorConfig([]string{"extra:tag"})
			cfg.KubeClusterName = "cluster"
			cfg.IsScrubbingEnabled = true
			cfg.IsManifestCollectionEnabled = true
			ctx := &processors.K8sProcessorContext{BaseProcessorContext: processors.BaseProcessorContext{
				Cfg: cfg, ClusterID: "cluster-id", MsgGroupID: 3, CollectorTags: []string{"collector:tag"},
				CollectorGroup: "", CollectorName: "pods", Kind: "Pod", Clock: clock.New(), ManifestProducer: true,
				NodeType: orchestrator.K8sPod,
			}, HostName: "host"}
			tc.pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "DB_PASSWORD", Value: "secret"}}
			fakeTagger := processorstest.NewFakeTagger(tc.taggerTags)
			assertSameManifests(t, ctx, NewPodHandlers(nil, nil, fakeTagger), manifest.NewPodHandlers(nil, nil, fakeTagger), tc.pod)
		})
	}
}
