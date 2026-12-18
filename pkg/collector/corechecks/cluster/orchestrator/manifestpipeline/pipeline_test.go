// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package manifestpipeline

import (
	"errors"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	model "github.com/DataDog/agent-payload/v5/process"

	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/k8s"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	orchcfg "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
)

// newTestPipeline returns a pipeline of a check with a configuration, and the sender of the check.
func newTestPipeline(t *testing.T, cfg *orchcfg.OrchestratorConfig) (*Pipeline, *core.CheckBase, *mocksender.MockSender) {
	checkBase := core.NewCheckBase("test-orchestrator")
	mockSender := mocksender.NewMockSender(t, checkBase.ID())
	mockSender.On("OrchestratorManifest", mock.Anything, mock.Anything).Return()
	require.NoError(t, checkBase.CommonConfigure(mockSender.GetSenderManager(), nil, nil, "test", "provider"))
	runCfg := &collectors.CollectorRunConfig{ClusterID: "test-cluster", Config: cfg, MsgGroupRef: atomic.NewInt32(0)}
	return New(&checkBase, runCfg, nil), &checkBase, mockSender
}

// sentManifests returns the manifests that a sender received, with their UID and whether they are deleted.
func sentManifests(calls []mock.Call) []string {
	var sent []string
	for _, call := range calls {
		for _, message := range call.Arguments.Get(0).([]model.MessageBody) {
			for _, m := range message.(*model.CollectorManifest).Manifests {
				if m.IsTerminated {
					sent = append(sent, m.Uid+" deleted")
				} else {
					sent = append(sent, m.Uid)
				}
			}
		}
	}
	return sent
}

// TestPipelineDeletions checks that the pipeline queues deleted resources only while deletions are enabled, whatever
// the setting of terminated resources, and sends them when the check loses its leadership.
func TestPipelineDeletions(t *testing.T) {
	orchestrator.KubernetesManifestCache().Flush()
	p, _, mockSender := newTestPipeline(t, orchcfg.NewDefaultOrchestratorConfig(nil))
	deployments := k8s.MustBuiltinCollector(utilTypes.DeploymentName, utilTypes.DeploymentVersion, registry.Dependencies{Tagger: taggerfxmock.SetupFakeTagger(t)})
	deployment := func(name string) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: apitypes.UID("uid-default-" + name), ResourceVersion: "1"}}
	}

	p.AddDeleted(deployments, deployment("before"))
	p.EnableDeletions()
	p.AddDeleted(deployments, deployment("while-enabled"))
	p.AddDeleted(deployments, cache.DeletedFinalStateUnknown{Key: "default/missed", Obj: deployment("missed")})
	p.DisableDeletions()
	p.AddDeleted(deployments, deployment("after"))
	p.DisableDeletions()

	if diff := cmp.Diff([]string{"uid-default-while-enabled deleted", "uid-default-missed deleted"}, sentManifests(mockSender.Calls)); diff != "" {
		t.Errorf("sent manifests mismatch (-want +got):\n%s", diff)
	}
}

// TestPipelineSendsDeletionsOfRemovedCollectors checks that the pipeline still sends the queued deleted resources of a
// collector that the check no longer runs, like the custom resources of a removed CRD, and then forgets the collector.
func TestPipelineSendsDeletionsOfRemovedCollectors(t *testing.T) {
	orchestrator.KubernetesManifestCache().Flush()
	p, _, mockSender := newTestPipeline(t, orchcfg.NewDefaultOrchestratorConfig(nil))
	deployments := k8s.MustBuiltinCollector(utilTypes.DeploymentName, utilTypes.DeploymentVersion, registry.Dependencies{Tagger: taggerfxmock.SetupFakeTagger(t)})
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "removed", Namespace: "default", UID: apitypes.UID("uid-removed"), ResourceVersion: "1"}}

	p.EnableDeletions()
	p.AddDeleted(deployments, deployment)
	// The check no longer runs the collector.
	p.Run(mockSender, nil)
	p.Run(mockSender, nil)

	type result struct {
		Sent  []string
		Known int
	}
	if diff := cmp.Diff(result{Sent: []string{"uid-removed deleted"}}, result{Sent: sentManifests(mockSender.Calls), Known: len(p.collectors)}); diff != "" {
		t.Errorf("pipeline mismatch (-want +got):\n%s", diff)
	}
}

// listingCollector is a collector whose listing fails.
type listingCollector struct {
	*k8s.ResourceCollector
	metadata *collectors.CollectorMetadata
}

func (c *listingCollector) Metadata() *collectors.CollectorMetadata { return c.metadata }
func (c *listingCollector) List() ([]interface{}, error)            { return nil, errors.New("listing failed") }

// TestPipelineReportsRunErrors checks that the check status shows the errors of the collectors that only this pipeline
// runs, and not those that the existing pipeline reports. With manifests_only, the existing pipeline does not run, so
// this pipeline reports all errors.
func TestPipelineReportsRunErrors(t *testing.T) {
	deployments := k8s.MustBuiltinCollector(utilTypes.DeploymentName, utilTypes.DeploymentVersion, registry.Dependencies{}).(*k8s.ResourceCollector)
	got := map[string][]string{}
	for name, manifestsOnly := range map[string]bool{"with structured payloads": false, "with manifests only": true} {
		cfg := orchcfg.NewDefaultOrchestratorConfig(nil)
		cfg.ManifestsOnly = manifestsOnly
		p, chk, mockSender := newTestPipeline(t, cfg)
		p.Run(mockSender, []k8s.Collector{
			&listingCollector{ResourceCollector: deployments, metadata: &collectors.CollectorMetadata{Name: "deployments", IsMetadataProducer: true}},
			&listingCollector{ResourceCollector: deployments, metadata: &collectors.CollectorMetadata{Name: "customresources"}},
		})
		for _, warning := range chk.GetWarnings() {
			got[name] = append(got[name], warning.Error())
		}
	}

	want := map[string][]string{
		"with structured payloads": {"Collector customresources failed to run: listing failed"},
		"with manifests only":      {"Collector deployments failed to run: listing failed", "Collector customresources failed to run: listing failed"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("warnings mismatch (-want +got):\n%s", diff)
	}
}

// TestBatch checks that a batch groups manifests into payloads of up to MaxPerMessage manifests, sends a payload when
// it is full and the rest when it flushes, and sends nothing when empty.
func TestBatch(t *testing.T) {
	cfg := orchcfg.NewDefaultOrchestratorConfig(nil)
	cfg.MaxPerMessage = 2
	p, _, mockSender := newTestPipeline(t, cfg)
	b := p.newBatch(mockSender)
	manifests := func(uids ...string) []interface{} {
		var m []interface{}
		for _, uid := range uids {
			m = append(m, &model.Manifest{Uid: uid})
		}
		return m
	}

	b.add(manifests("deployment-a", "deployment-b"))
	b.add(manifests("service-a"))
	b.flush()
	b.flush()

	var sent []model.MessageBody
	for _, call := range mockSender.Calls {
		sent = append(sent, call.Arguments.Get(0).([]model.MessageBody)...)
	}
	payload := func(groupID int32, uids ...string) model.MessageBody {
		var m []*model.Manifest
		for _, manifest := range manifests(uids...) {
			m = append(m, manifest.(*model.Manifest))
		}
		return &model.CollectorManifest{
			ClusterName:     cfg.KubeClusterName,
			ClusterId:       "test-cluster",
			Manifests:       m,
			GroupId:         groupID,
			GroupSize:       1,
			Tags:            cfg.ExtraTags,
			OriginCollector: model.OriginCollector_datadogAgent,
		}
	}
	if diff := cmp.Diff([]model.MessageBody{payload(1, "deployment-a", "deployment-b"), payload(2, "service-a")}, sent); diff != "" {
		t.Errorf("payloads mismatch (-want +got):\n%s", diff)
	}
}

// TestWithDeletionTimestamp checks the deletion time that the pipeline sends for a deleted resource.
func TestWithDeletionTimestamp(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	deleted := metav1.NewTime(now)
	earlier := metav1.NewTime(now.Add(-time.Minute))
	pod := func(deletionTimestamp *metav1.Time) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "default", DeletionTimestamp: deletionTimestamp}}
	}
	unstamped := pod(nil)
	custom := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{"metadata": map[string]interface{}{"name": "cr"}}}
	}
	stampedCustom := custom()
	stampedCustom.SetDeletionTimestamp(&deleted)

	got := []interface{}{
		withDeletionTimestamp(unstamped, now),
		withDeletionTimestamp(pod(&earlier), now),
		withDeletionTimestamp(custom(), now),
		withDeletionTimestamp("not an object", now),
		unstamped,
	}
	require.Equal(t, []interface{}{
		// A copy gets the deletion time, so the informer cache keeps its object.
		pod(&deleted),
		// The deletion time that the API server set stays.
		pod(&earlier),
		stampedCustom,
		"not an object",
		pod(nil),
	}, got)
}
