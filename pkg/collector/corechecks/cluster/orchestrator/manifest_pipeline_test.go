// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package orchestrator

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	model "github.com/DataDog/agent-payload/v5/process"

	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/k8s"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifestpipeline"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	mockconfig "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	orchcfg "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

// newPipelineTestConfig returns the configuration of a check, with or without the dedicated manifest pipeline.
func newPipelineTestConfig(manifestPipeline bool) *orchcfg.OrchestratorConfig {
	cfg := orchcfg.NewDefaultOrchestratorConfig(nil)
	cfg.KubeClusterName = "test-cluster"
	cfg.IsManifestCollectionEnabled = true
	cfg.ManifestPipelineEnabled = manifestPipeline
	cfg.BufferedManifestEnabled = true
	cfg.ManifestBufferFlushInterval = 10 * time.Second
	return cfg
}

// newManifestsOnlyTestConfig returns the configuration of a check that sends only the manifests of the dedicated
// manifest pipeline.
func newManifestsOnlyTestConfig() *orchcfg.OrchestratorConfig {
	cfg := newPipelineTestConfig(true)
	cfg.ManifestsOnly = true
	return cfg
}

// newPipelineTestCheck returns a check with its collector bundle and, when it is enabled, its dedicated manifest
// pipeline, wired like Configure, and the sender of the check.
func newPipelineTestCheck(t *testing.T, cfg *orchcfg.OrchestratorConfig, k8sCfg collectors.K8sCollectorRunConfig, collectorList ...k8s.Collector) (*mocksender.MockSender, *OrchestratorCheck) {
	checkBase := core.NewCheckBase("test-orchestrator")
	mockSender := mocksender.NewMockSender(t, checkBase.ID())
	mockSender.On("OrchestratorManifest", mock.Anything, mock.Anything).Return()
	mockSender.On("OrchestratorMetadata", mock.Anything, mock.Anything, mock.Anything).Return()
	chk := &OrchestratorCheck{
		CheckBase:          checkBase,
		orchestratorConfig: cfg,
		clusterID:          "test-cluster",
		groupID:            atomic.NewInt32(0),
		stopCh:             make(chan struct{}),
	}
	require.NoError(t, chk.CommonConfigure(mockSender.GetSenderManager(), nil, nil, "test", "provider"))

	runCfg := &collectors.CollectorRunConfig{K8sCollectorRunConfig: k8sCfg, ClusterID: chk.clusterID, Config: cfg, MsgGroupRef: chk.groupID}
	terminatedResourceRunCfg := *runCfg
	terminatedResourceRunCfg.TerminatedResources = true
	manifestBuffer := NewManifestBuffer(chk)
	chk.collectorBundle = &CollectorBundle{
		check:                    chk,
		collectors:               collectorList,
		runCfg:                   runCfg,
		stopCh:                   chk.stopCh,
		extraSyncTimeout:         defaultExtraSyncTimeout,
		initializedCollectors:    map[string]struct{}{},
		startedInformers:         map[cache.Store]struct{}{},
		manifestBuffer:           manifestBuffer,
		terminatedResourceBundle: NewTerminatedResourceBundle(chk, &terminatedResourceRunCfg, manifestBuffer),
	}
	if cfg.ManifestPipelineEnabled {
		chk.manifestPipeline = manifestpipeline.New(chk, runCfg, setManifestStats)
		chk.collectorBundle.manifestPipeline = chk.manifestPipeline
	}
	return mockSender, chk
}

// sentPayloads are the messages that a sender received.
type sentPayloads struct {
	Metadata  []model.MessageBody
	Manifests []model.MessageBody
}

// sentPayloadsOf returns the messages of the calls of a sender in their order, without their group IDs, which depend on
// how many collector runs took one.
func sentPayloadsOf(t *testing.T, calls []mock.Call) sentPayloads {
	var sent sentPayloads
	for _, call := range calls {
		messages := call.Arguments.Get(0).([]model.MessageBody)
		for _, message := range messages {
			clearGroupID(t, message)
		}
		switch call.Method {
		case "OrchestratorMetadata":
			sent.Metadata = append(sent.Metadata, messages...)
		case "OrchestratorManifest":
			sent.Manifests = append(sent.Manifests, messages...)
		default:
			t.Fatalf("unexpected call %s", call.Method)
		}
	}
	return sent
}

func clearGroupID(t *testing.T, message model.MessageBody) {
	switch m := message.(type) {
	case *model.CollectorCluster:
		m.GroupId = 0
	case *model.CollectorNamespace:
		m.GroupId = 0
	case *model.CollectorDeployment:
		m.GroupId = 0
	case *model.CollectorManifest:
		m.GroupId = 0
	case *model.CollectorManifestCR:
		m.Manifest.GroupId = 0
	case *model.CollectorManifestCRD:
		m.Manifest.GroupId = 0
	default:
		t.Fatalf("unexpected message %T", message)
	}
}

// messageTypes returns the types of the messages, which shows what a test compares.
func messageTypes(messages []model.MessageBody) []string {
	var messageTypes []string
	for _, message := range messages {
		messageTypes = append(messageTypes, fmt.Sprintf("%T", message))
	}
	return messageTypes
}

// deletionTime matches the deletion time in the content of a manifest.
var deletionTime = regexp.MustCompile(`"deletionTimestamp":"[^"]*"`)

// TestManifestPipelineSendsDeletedResources sends deleted objects through real collectors of the registry, with and
// without the dedicated manifest pipeline: both pipelines together send what the existing pipeline sends alone, and
// the dedicated manifest pipeline alone, with manifests_only, sends the same manifests.
func TestManifestPipelineSendsDeletedResources(t *testing.T) {
	mockconfig.New(t).SetInTest("orchestrator_explorer.terminated_resources.enabled", true)
	deletionTimestamp := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "deleted", Namespace: "default", UID: types.UID("deleted"), ResourceVersion: "1", DeletionTimestamp: &deletionTimestamp}}
	customResource := &unstructured.Unstructured{}
	customResource.SetAPIVersion("datadoghq.com/v1alpha1")
	customResource.SetKind("DatadogMetric")
	customResource.SetName("deleted-metric")
	customResource.SetNamespace("default")
	customResource.SetUID("deleted-metric")
	customResource.SetResourceVersion("1")
	customResource.SetDeletionTimestamp(&deletionTimestamp)

	send := func(cfg *orchcfg.OrchestratorConfig) sentPayloads {
		orchestrator.KubernetesResourceCache.Flush()
		orchestrator.KubernetesManifestCache().Flush()
		deployments := k8s.MustBuiltinCollector(utilTypes.DeploymentName, utilTypes.DeploymentVersion, registry.Dependencies{Tagger: taggerfxmock.SetupFakeTagger(t)})
		datadogMetrics, err := registry.CustomResource("datadogmetrics", "datadoghq.com/v1alpha1", "DatadogMetric")
		require.NoError(t, err)
		customResources := k8s.NewResourceCollector(datadogMetrics, datadogMetrics.Versions[0], registry.Dependencies{})
		mockSender, chk := newPipelineTestCheck(t, cfg, collectors.K8sCollectorRunConfig{}, deployments, customResources)

		chk.enableDeletions()
		chk.collectorBundle.terminatedResourceHandler(deployments)(deployment)
		chk.collectorBundle.terminatedResourceHandler(customResources)(customResource)
		chk.disableDeletions()

		sent := sentPayloadsOf(t, mockSender.Calls)
		// The deleted resources of the collectors are sent in no fixed order.
		slices.SortFunc(sent.Manifests, func(a, b model.MessageBody) int { return strings.Compare(fmt.Sprintf("%T", a), fmt.Sprintf("%T", b)) })
		// The existing processing replaces the deletion time of an unstructured object with its own, unlike the dedicated
		// manifest pipeline.
		for _, message := range sent.Manifests {
			if cr, ok := message.(*model.CollectorManifestCR); ok {
				for _, m := range cr.Manifest.Manifests {
					m.Content = deletionTime.ReplaceAll(m.Content, []byte(`"deletionTimestamp":"deleted"`))
				}
			}
		}
		return sent
	}

	want := send(newPipelineTestConfig(false))
	require.Equal(t, [][]string{{"*process.CollectorDeployment"}, {"*process.CollectorManifest", "*process.CollectorManifestCR"}},
		[][]string{messageTypes(want.Metadata), messageTypes(want.Manifests)})
	if diff := cmp.Diff(want, send(newPipelineTestConfig(true))); diff != "" {
		t.Errorf("the pipelines send other payloads (-existing pipeline +both pipelines):\n%s", diff)
	}
	if diff := cmp.Diff(sentPayloads{Manifests: want.Manifests}, send(newManifestsOnlyTestConfig())); diff != "" {
		t.Errorf("the pipelines send other payloads (-existing pipeline manifests +manifests only):\n%s", diff)
	}
}

// TestManifestPipelineRunsRealCollectors runs real collectors of the registry against a fake API server, with and
// without the dedicated manifest pipeline. Both pipelines together send what the existing pipeline sends alone, and
// nothing on a run where no resource changed. With manifests_only, the check sends the same manifests and no
// structured payload, and the dedicated manifest pipeline sets the same cache statistics.
func TestManifestPipelineRunsRealCollectors(t *testing.T) {
	client := k8sfake.NewClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "kube-system-uid", ResourceVersion: "1"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node", UID: "node-uid", ResourceVersion: "1"}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "deployment", Namespace: "default", UID: "deployment-uid", ResourceVersion: "1"}},
	)
	apiClient := &apiserver.APIClient{Cl: client, InformerCl: client}
	deps := registry.Dependencies{Tagger: taggerfxmock.SetupFakeTagger(t)}

	// run runs the check twice, and returns what each run sent.
	// stats are the cache statistics of the kinds that the runs set last, of their second run.
	var stats map[pkgorchestratormodel.NodeType]interface{}
	run := func(cfg *orchcfg.OrchestratorConfig) [2]sentPayloads {
		orchestrator.KubernetesResourceCache.Flush()
		orchestrator.KubernetesManifestCache().Flush()
		mockSender, chk := newPipelineTestCheck(t, cfg,
			collectors.K8sCollectorRunConfig{APIClient: apiClient, OrchestratorInformerFactory: getOrchestratorInformerFactory(apiClient, "")},
			k8s.MustBuiltinCollector(utilTypes.ClusterName, "", deps),
			k8s.MustBuiltinCollector(utilTypes.NamespaceName, utilTypes.NamespaceVersion, deps),
			k8s.MustBuiltinCollector(utilTypes.DeploymentName, utilTypes.DeploymentVersion, deps),
		)
		defer close(chk.stopCh)
		// Initialize waits until the informers list the objects.
		chk.collectorBundle.Initialize()

		var sent [2]sentPayloads
		for i := range sent {
			mockSender.Calls = nil
			chk.runPipelines(mockSender)
			sent[i] = sentPayloadsOf(t, mockSender.Calls)
		}
		stats = map[pkgorchestratormodel.NodeType]interface{}{}
		for _, nodeType := range []pkgorchestratormodel.NodeType{pkgorchestratormodel.K8sCluster, pkgorchestratormodel.K8sNamespace, pkgorchestratormodel.K8sDeployment} {
			stats[nodeType], _ = orchestrator.KubernetesResourceCache.Get(pkgorchestratormodel.BuildStatsKey(nodeType))
		}
		return sent
	}

	// manifestsOf returns the metadata and the manifests of runs, without the grouping of the manifests into payloads,
	// which differs: the dedicated manifest pipeline sends the cluster in its own payload.
	type runPayloads struct {
		Metadata  []model.MessageBody
		Manifests []*model.Manifest
	}
	manifestsOf := func(runs [2]sentPayloads) [2]runPayloads {
		var got [2]runPayloads
		for i, sent := range runs {
			got[i].Metadata = sent.Metadata
			for _, message := range sent.Manifests {
				got[i].Manifests = append(got[i].Manifests, message.(*model.CollectorManifest).Manifests...)
			}
			slices.SortFunc(got[i].Manifests, func(a, b *model.Manifest) int { return strings.Compare(a.Uid, b.Uid) })
		}
		return got
	}

	want := run(newPipelineTestConfig(false))
	wantStats := stats
	require.Equal(t, [][]string{{"*process.CollectorCluster", "*process.CollectorNamespace", "*process.CollectorDeployment"}, {"*process.CollectorManifest"}},
		[][]string{messageTypes(want[0].Metadata), messageTypes(want[0].Manifests)})
	require.Equal(t, sentPayloads{}, want[1])
	if diff := cmp.Diff(manifestsOf(want), manifestsOf(run(newPipelineTestConfig(true)))); diff != "" {
		t.Errorf("the pipelines send other payloads (-existing pipeline +both pipelines):\n%s", diff)
	}
	wantManifests := manifestsOf(want)
	for i := range wantManifests {
		wantManifests[i].Metadata = nil
	}
	if diff := cmp.Diff(wantManifests, manifestsOf(run(newManifestsOnlyTestConfig()))); diff != "" {
		t.Errorf("the pipelines send other payloads (-existing pipeline manifests +manifests only):\n%s", diff)
	}
	if diff := cmp.Diff(wantStats, stats); diff != "" {
		t.Errorf("cache statistics mismatch (-existing pipeline +manifests only):\n%s", diff)
	}
}

// TestManifestPipelineReportsSkippedCollectors checks that the check status shows a skipped collector once per run,
// with and without the dedicated manifest pipeline, and with manifests_only.
func TestManifestPipelineReportsSkippedCollectors(t *testing.T) {
	got := map[string][]string{}
	for name, cfg := range map[string]*orchcfg.OrchestratorConfig{
		"existing pipeline": newPipelineTestConfig(false),
		"both pipelines":    newPipelineTestConfig(true),
		"manifests only":    newManifestsOnlyTestConfig(),
	} {
		deployments := k8s.MustBuiltinCollector(utilTypes.DeploymentName, utilTypes.DeploymentVersion, registry.Dependencies{})
		deployments.Metadata().IsSkipped, deployments.Metadata().SkippedReason = true, "not served"
		mockSender, chk := newPipelineTestCheck(t, cfg, collectors.K8sCollectorRunConfig{}, deployments)
		chk.runPipelines(mockSender)
		for _, warning := range chk.GetWarnings() {
			got[name] = append(got[name], warning.Error())
		}
	}

	want := []string{"Collector apps/v1/deployments is skipped: not served"}
	if diff := cmp.Diff(map[string][]string{"existing pipeline": want, "both pipelines": want, "manifests only": want}, got); diff != "" {
		t.Errorf("warnings mismatch (-want +got):\n%s", diff)
	}
}

// TestManifestPipelineRunsManifestOnlyCollectors runs collectors that send only manifests, of a CRD and a custom
// resource, against a fake API server, with and without the dedicated manifest pipeline. With it, the existing pipeline
// skips them and the dedicated manifest pipeline sends the same payloads, and nothing on a run where no resource changed.
func TestManifestPipelineRunsManifestOnlyCollectors(t *testing.T) {
	client := k8sfake.NewClientset()
	crdClient := crdfake.NewSimpleClientset(&apiextensionsv1.CustomResourceDefinition{ //nolint:staticcheck // SA1019 NewClientset has no type schema for CRDs
		ObjectMeta: metav1.ObjectMeta{Name: "datadogmetrics.datadoghq.com", UID: "crd-uid", ResourceVersion: "1"},
	})
	customResource := &unstructured.Unstructured{}
	customResource.SetAPIVersion("datadoghq.com/v1alpha1")
	customResource.SetKind("DatadogMetric")
	customResource.SetName("metric")
	customResource.SetNamespace("default")
	customResource.SetUID("metric-uid")
	customResource.SetResourceVersion("1")
	gvr := schema.GroupVersionResource{Group: "datadoghq.com", Version: "v1alpha1", Resource: "datadogmetrics"}
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "DatadogMetricList"}, customResource)
	apiClient := &apiserver.APIClient{Cl: client, InformerCl: client, CRDInformerClient: crdClient, DynamicInformerCl: dynamicClient}

	// run runs the check twice, and returns what each run sent.
	run := func(manifestPipeline bool) [2]sentPayloads {
		orchestrator.KubernetesResourceCache.Flush()
		orchestrator.KubernetesManifestCache().Flush()
		datadogMetrics, err := registry.CustomResource(gvr.Resource, gvr.GroupVersion().String(), "DatadogMetric")
		require.NoError(t, err)
		mockSender, chk := newPipelineTestCheck(t, newPipelineTestConfig(manifestPipeline),
			collectors.K8sCollectorRunConfig{APIClient: apiClient, OrchestratorInformerFactory: getOrchestratorInformerFactory(apiClient, "")},
			k8s.MustBuiltinCollector(utilTypes.CrdName, utilTypes.CrdVersion, registry.Dependencies{}),
			k8s.NewResourceCollector(datadogMetrics, datadogMetrics.Versions[0], registry.Dependencies{}),
		)
		defer close(chk.stopCh)
		// Initialize waits until the informers list the objects.
		chk.collectorBundle.Initialize()

		var sent [2]sentPayloads
		for i := range sent {
			mockSender.Calls = nil
			chk.runPipelines(mockSender)
			sent[i] = sentPayloadsOf(t, mockSender.Calls)
		}
		return sent
	}

	want := run(false)
	require.Equal(t, [][]string{nil, {"*process.CollectorManifestCRD", "*process.CollectorManifestCR"}},
		[][]string{messageTypes(want[0].Metadata), messageTypes(want[0].Manifests)})
	require.Equal(t, sentPayloads{}, want[1])
	if diff := cmp.Diff(want, run(true)); diff != "" {
		t.Errorf("the pipelines send other payloads (-existing pipeline +both pipelines):\n%s", diff)
	}
}
