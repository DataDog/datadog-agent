// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package orchestrator

import (
	"context"
	"errors"
	"expvar"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdfake "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/fake"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	metadatafake "k8s.io/client-go/metadata/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	model "github.com/DataDog/agent-payload/v5/process"

	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/k8s"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/sources"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processorstest"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/watcher"
	mockconfig "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	orchcfg "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

func testCRD(group string, established bool, served ...string) *apiextensionsv1.CustomResourceDefinition {
	c := &apiextensionsv1.CustomResourceDefinition{Spec: apiextensionsv1.CustomResourceDefinitionSpec{Group: group}}
	for _, name := range served {
		c.Spec.Versions = append(c.Spec.Versions, apiextensionsv1.CustomResourceDefinitionVersion{Name: name, Served: true})
	}
	status := apiextensionsv1.ConditionFalse
	if established {
		status = apiextensionsv1.ConditionTrue
	}
	c.Status.Conditions = []apiextensionsv1.CustomResourceDefinitionCondition{{Type: apiextensionsv1.Established, Status: status}}
	return c
}

func TestCRDChanged(t *testing.T) {
	groups := map[string]struct{}{"argoproj.io": {}}
	for _, tc := range []struct {
		name           string
		oldCRD, newCRD interface{}
		want           bool
	}{
		{"established on add", nil, testCRD("argoproj.io", true, "v1alpha1"), true},
		{"not yet established", nil, testCRD("argoproj.io", false, "v1alpha1"), false},
		{"becomes established", testCRD("argoproj.io", false, "v1alpha1"), testCRD("argoproj.io", true, "v1alpha1"), true},
		{"new served version", testCRD("argoproj.io", true, "v1alpha1"), testCRD("argoproj.io", true, "v1alpha1", "v1"), true},
		{"version no longer served", testCRD("argoproj.io", true, "v1alpha1", "v1"), testCRD("argoproj.io", true, "v1"), true},
		{"same versions in another order", testCRD("argoproj.io", true, "v1", "v1alpha1"), testCRD("argoproj.io", true, "v1alpha1", "v1"), false},
		{"deleted", testCRD("argoproj.io", true, "v1alpha1"), nil, true},
		{"other group", nil, testCRD("example.com", true, "v1"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, crdChanged(groups, tc.oldCRD, tc.newCRD))
		})
	}
}

func TestIsRetryDue(t *testing.T) {
	now := time.Now()
	forbidden := watcher.NewSkipped(discovery.Target{}, errForbidden, now)
	notSynced := watcher.NewSkipped(discovery.Target{}, assert.AnError, now)
	got := []bool{
		isRetryDue(&watcher.Watcher{}, now.Add(skippedRetryInterval)),
		isRetryDue(forbidden, now.Add(skippedRetryInterval-time.Second)),
		isRetryDue(forbidden, now.Add(skippedRetryInterval)),
		isRetryDue(notSynced, now.Add(skippedRetryInterval)),
	}
	assert.Equal(t, []bool{false, false, true, false}, got, "only a forbidden collector is retried, once the interval passed")
}

// The parity tests below run the existing pipeline and the dedicated manifest pipeline against the same fake API
// server, and compare what they send.

// pipelineMode is how a test check sends the manifests.
type pipelineMode int

const (
	existingPipeline pipelineMode = iota
	bothPipelines
	manifestsOnly
)

// newPipelineTestConfig returns the configuration of a check in a mode.
func newPipelineTestConfig(mode pipelineMode) *orchcfg.OrchestratorConfig {
	cfg := orchcfg.NewDefaultOrchestratorConfig(nil)
	cfg.KubeClusterName = "test-cluster"
	cfg.IsManifestCollectionEnabled = true
	cfg.ManifestPipelineEnabled = mode != existingPipeline
	cfg.ManifestsOnly = mode == manifestsOnly
	cfg.BufferedManifestEnabled = true
	cfg.ManifestBufferFlushInterval = 10 * time.Second
	return cfg
}

// assertPipelinesAgree runs a scenario in each mode: both pipelines send what the existing pipeline sends alone, and
// manifests_only sends the same without the structured payloads, which withoutMetadata removes. It returns what the
// existing pipeline sends.
func assertPipelinesAgree[T any](t *testing.T, send func(*orchcfg.OrchestratorConfig) T, withoutMetadata func(T) T) T {
	t.Helper()
	want := send(newPipelineTestConfig(existingPipeline))
	if diff := cmp.Diff(want, send(newPipelineTestConfig(bothPipelines))); diff != "" {
		t.Errorf("the pipelines send other payloads (-existing pipeline +both pipelines):\n%s", diff)
	}
	if diff := cmp.Diff(withoutMetadata(want), send(newPipelineTestConfig(manifestsOnly))); diff != "" {
		t.Errorf("the pipelines send other payloads (-existing pipeline manifests +manifests only):\n%s", diff)
	}
	return want
}

// datadogMetric returns a DatadogMetric custom resource.
func datadogMetric(name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("datadoghq.com/v1alpha1")
	u.SetKind("DatadogMetric")
	u.SetName(name)
	u.SetNamespace("default")
	u.SetUID(types.UID(name + "-uid"))
	u.SetResourceVersion("1")
	return u
}

// fakeAPIServer is the API server of a test: its clients and the resources that its discovery returns.
type fakeAPIServer struct {
	client    *apiserver.APIClient
	typed     *k8sfake.Clientset
	dynamic   *dynamicfake.FakeDynamicClient
	resources []*metav1.APIResourceList
}

// fakeAPIServerScheme has the Go types of the objects that a fake API server serves.
var fakeAPIServerScheme = func() *runtime.Scheme {
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(apiextensionsv1.AddToScheme(scheme))
	return scheme
}()

// newFakeAPIServer returns an API server that serves objects, and whose discovery returns resources. The typed clients
// have the built-in objects, which the existing pipeline watches alone, and the dynamic client every object,
// unstructured, which both pipelines watch with the dedicated manifest pipeline.
func newFakeAPIServer(t *testing.T, objects []runtime.Object, resources ...*metav1.APIResourceList) fakeAPIServer {
	var typedObjects, crds, unstructuredObjects []runtime.Object
	for _, obj := range objects {
		switch o := obj.(type) {
		case *unstructured.Unstructured:
			unstructuredObjects = append(unstructuredObjects, o)
		case *apiextensionsv1.CustomResourceDefinition:
			crds = append(crds, o)
			unstructuredObjects = append(unstructuredObjects, toUnstructured(t, o))
		default:
			typedObjects = append(typedObjects, o)
			unstructuredObjects = append(unstructuredObjects, toUnstructured(t, o))
		}
	}
	listKinds := map[schema.GroupVersionResource]string{}
	for _, list := range resources {
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		require.NoError(t, err)
		for _, resource := range list.APIResources {
			listKinds[gv.WithResource(resource.Name)] = resource.Kind + "List"
		}
	}

	typed := k8sfake.NewClientset(typedObjects...)
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds, unstructuredObjects...)
	client := &apiserver.APIClient{
		Cl:                 typed,
		InformerCl:         typed,
		CRDInformerClient:  crdfake.NewSimpleClientset(crds...), //nolint:staticcheck // SA1019 NewClientset has no type schema for CRDs
		DynamicInformerCl:  dynamicClient,
		MetadataInformerCl: metadatafake.NewSimpleMetadataClient(metadatafake.NewTestScheme()),
	}
	return fakeAPIServer{client: client, typed: typed, dynamic: dynamicClient, resources: resources}
}

// toUnstructured returns an object as the API server gives it to a dynamic informer.
func toUnstructured(t *testing.T, obj runtime.Object) *unstructured.Unstructured {
	gvks, _, err := fakeAPIServerScheme.ObjectKinds(obj)
	require.NoError(t, err)
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	require.NoError(t, err)
	u := &unstructured.Unstructured{Object: content}
	u.SetGroupVersionKind(gvks[0])
	return u
}

// delete deletes an object from the clients that serve it.
func (s fakeAPIServer) delete(t *testing.T, gvr schema.GroupVersionResource, namespace, name string) {
	if err := s.typed.Tracker().Delete(gvr, namespace, name); err != nil && !apierrors.IsNotFound(err) {
		require.NoError(t, err)
	}
	require.NoError(t, s.dynamic.Resource(gvr).Namespace(namespace).Delete(context.Background(), name, metav1.DeleteOptions{}))
}

func apiResources(groupVersion string, resources ...metav1.APIResource) *metav1.APIResourceList {
	return &metav1.APIResourceList{GroupVersion: groupVersion, APIResources: resources}
}

// newPipelineTestCheck returns a check wired like Configure: its collector bundle runs collectorList unless
// manifests_only stops it, and its dedicated manifest pipeline, when it is enabled, selects the resources of the
// instance from the discovery of the API server. It also returns the sender of the check.
func newPipelineTestCheck(t *testing.T, cfg *orchcfg.OrchestratorConfig, server fakeAPIServer, instance *OrchestratorInstance, deps registry.Dependencies, collectorList ...k8s.Collector) (*mocksender.MockSender, *OrchestratorCheck) {
	checkBase := core.NewCheckBase("test-orchestrator")
	mockSender := mocksender.NewMockSender(t, checkBase.ID())
	mockSender.On("OrchestratorManifest", mock.Anything, mock.Anything).Return()
	mockSender.On("OrchestratorMetadata", mock.Anything, mock.Anything, mock.Anything).Return()
	chk := &OrchestratorCheck{
		CheckBase:          checkBase,
		orchestratorConfig: cfg,
		instance:           instance,
		clusterID:          "test-cluster",
		groupID:            atomic.NewInt32(0),
		stopCh:             make(chan struct{}),
		apiClient:          server.client,
	}
	require.NoError(t, chk.CommonConfigure(mockSender.GetSenderManager(), nil, nil, "test", "provider"))
	chk.orchestratorInformerFactory = newInformerFactory(cfg, server.client, instance.Namespace)

	if !cfg.ManifestsOnly {
		runCfg := newCollectorRunConfig(chk)
		terminatedResourceRunCfg := *runCfg
		terminatedResourceRunCfg.TerminatedResources = true
		manifestBuffer := NewManifestBuffer(chk)
		collectorDiscovery := discovery.NewDiscoveryCollector(func() ([]*metav1.APIGroup, []*metav1.APIResourceList, error) {
			return nil, server.resources, nil
		})
		_, err := collectorDiscovery.Refresh()
		require.NoError(t, err)
		chk.collectorBundle = &CollectorBundle{
			check:                    chk,
			collectors:               collectorList,
			collectorDiscovery:       collectorDiscovery,
			runCfg:                   runCfg,
			stopCh:                   chk.stopCh,
			extraSyncTimeout:         defaultExtraSyncTimeout,
			initializedCollectors:    map[string]struct{}{},
			startedInformers:         map[cache.Store]struct{}{},
			unsyncedInformers:        map[apiserver.InformerName]cache.SharedInformer{},
			manifestBuffer:           manifestBuffer,
			terminatedResourceBundle: NewTerminatedResourceBundle(chk, &terminatedResourceRunCfg, manifestBuffer),
		}
	}
	if cfg.ManifestPipelineEnabled {
		chk.manifests = newManifestCollection(chk, newCollectorRunConfig(chk), deps)
		chk.manifests.discovery = discovery.New(func() ([]*metav1.APIResourceList, error) { return server.resources, nil })
	}
	t.Cleanup(chk.Cancel)
	return mockSender, chk
}

// runPipelines runs the pipelines of a check like a run of the leader, and returns what they sent.
func runPipelines(t *testing.T, chk *OrchestratorCheck, mockSender *mocksender.MockSender) sentPayloads {
	mockSender.Calls = nil
	chk.enableDeletions()
	if chk.collectorBundle != nil {
		chk.collectorBundle.Initialize()
		chk.collectorBundle.Run(mockSender)
	}
	if chk.manifests != nil {
		chk.manifests.Run(mockSender)
	}
	sent := sentPayloadsOf(t, mockSender.Calls)
	// The dedicated manifest pipeline sends the custom resources and their definitions without the envelopes of the
	// existing pipeline, which hold the same manifest payloads.
	if !chk.orchestratorConfig.ManifestPipelineEnabled {
		sent.Manifests = withoutEnvelopes(sent.Manifests)
	}
	return sent
}

// withoutEnvelopes replaces the custom resource and definition envelopes of messages with the manifest payloads that
// they hold.
func withoutEnvelopes(messages []model.MessageBody) []model.MessageBody {
	var plain []model.MessageBody
	for _, message := range messages {
		switch m := message.(type) {
		case *model.CollectorManifestCR:
			plain = append(plain, m.Manifest)
		case *model.CollectorManifestCRD:
			plain = append(plain, m.Manifest)
		default:
			plain = append(plain, m)
		}
	}
	return plain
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
	case *model.CollectorNode:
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

// runPayloads is what a run sent, with the manifests out of their payloads.
type runPayloads struct {
	Metadata  []model.MessageBody
	Manifests []*model.Manifest
}

// withoutGrouping returns what a run sent without the grouping of the manifests into payloads: the dedicated manifest
// pipeline puts the manifests of all its collectors in shared payloads.
func withoutGrouping(s sentPayloads) runPayloads {
	return runPayloads{Metadata: s.Metadata, Manifests: sortedManifests(s.Manifests)}
}

// manifestUIDs returns the UIDs of manifests.
func manifestUIDs(manifests []*model.Manifest) []string {
	var uids []string
	for _, m := range manifests {
		uids = append(uids, m.Uid)
	}
	return uids
}

// sortedManifests returns the manifests of messages sorted by UID, without the grouping into payloads, which the
// pipelines do in their own order.
func sortedManifests(messages []model.MessageBody) []*model.Manifest {
	var manifests []*model.Manifest
	for _, message := range messages {
		switch m := message.(type) {
		case *model.CollectorManifest:
			manifests = append(manifests, m.Manifests...)
		case *model.CollectorManifestCR:
			manifests = append(manifests, m.Manifest.Manifests...)
		case *model.CollectorManifestCRD:
			manifests = append(manifests, m.Manifest.Manifests...)
		}
	}
	slices.SortFunc(manifests, func(a, b *model.Manifest) int { return strings.Compare(a.Uid, b.Uid) })
	return manifests
}

// deletionTime matches the deletion time in the content of a manifest.
var deletionTime = regexp.MustCompile(`"deletionTimestamp":"[^"]*"`)

// TestManifestCollectionSendsLikeExistingPipeline checks that both pipelines together send what the existing pipeline
// sends alone, and that manifests_only sends the same manifests without structured payloads. With the dedicated
// manifest pipeline, it sets the cache statistics per resource, with the values of the existing pipeline.
func TestManifestCollectionSendsLikeExistingPipeline(t *testing.T) {
	server := newFakeAPIServer(t, []runtime.Object{
		&corev1.Namespace{Name: "kube-system", UID: "kube-system-uid", ResourceVersion: "1"},
		// Two nodes, so that the cache statistics count the cluster once and not its nodes.
		&corev1.Node{Name: "node", UID: "node-uid", ResourceVersion: "1"},
		&corev1.Node{Name: "other-node", UID: "other-node-uid", ResourceVersion: "1"},
		&appsv1.Deployment{Name: "deployment", Namespace: "default", UID: "deployment-uid", ResourceVersion: "1"},
	},
		apiResources("v1", metav1.APIResource{Name: "namespaces", Kind: "Namespace"}, metav1.APIResource{Name: "nodes", Kind: "Node"}),
		apiResources("apps/v1", metav1.APIResource{Name: "deployments", Kind: "Deployment", Namespaced: true}),
	)
	deps := registry.Dependencies{Tagger: taggerfxmock.SetupFakeTagger(t)}
	instance := &OrchestratorInstance{Collectors: []string{utilTypes.ClusterName, utilTypes.NamespaceName, utilTypes.DeploymentName}}

	type runs struct {
		Payloads [2]runPayloads
		// Stats are the statistics of the last run, per resource.
		Stats map[string]orchestrator.RunStats
	}
	// resources are the resources of the node types of the existing pipeline.
	resources := map[pkgorchestratormodel.NodeType]string{
		pkgorchestratormodel.K8sCluster:    "clusters",
		pkgorchestratormodel.K8sNamespace:  "namespaces",
		pkgorchestratormodel.K8sDeployment: "deployments.apps",
	}
	// run runs the check twice, and returns what each run sent.
	run := func(cfg *orchcfg.OrchestratorConfig) runs {
		orchestrator.KubernetesResourceCache.Flush()
		orchestrator.KubernetesManifestCache().Flush()
		orchestrator.RecordCollectors(nil)
		mockSender, chk := newPipelineTestCheck(t, cfg, server, instance, deps,
			k8s.MustBuiltinCollector(utilTypes.ClusterName, "", deps),
			k8s.MustBuiltinCollector(utilTypes.NamespaceName, utilTypes.NamespaceVersion, deps),
			k8s.MustBuiltinCollector(utilTypes.DeploymentName, utilTypes.DeploymentVersion, deps),
		)
		var got runs
		for i := range got.Payloads {
			got.Payloads[i] = withoutGrouping(runPipelines(t, chk, mockSender))
		}
		got.Stats = map[string]orchestrator.RunStats{}
		if cfg.ManifestPipelineEnabled {
			for _, stats := range orchestrator.Stats() {
				if stats.LastRun != nil {
					got.Stats[stats.Resource] = *stats.LastRun
				}
			}
			return got
		}
		for nodeType, resource := range resources {
			if value, found := orchestrator.KubernetesResourceCache.Get(pkgorchestratormodel.BuildStatsKey(nodeType)); found {
				stats := value.(pkgorchestratormodel.CheckStats)
				got.Stats[resource] = orchestrator.RunStats{CacheHits: stats.CacheHits, CacheMiss: stats.CacheMiss}
			}
		}
		return got
	}

	existing := assertPipelinesAgree(t, run, func(r runs) runs {
		for i := range r.Payloads {
			r.Payloads[i].Metadata = nil
		}
		return r
	})
	require.Equal(t, []string{"*process.CollectorCluster", "*process.CollectorNamespace", "*process.CollectorDeployment"}, messageTypes(existing.Payloads[0].Metadata))
	require.Len(t, existing.Payloads[0].Manifests, 3)
	require.Equal(t, runPayloads{}, existing.Payloads[1])
	require.Equal(t, map[string]orchestrator.RunStats{
		"clusters":         {CacheHits: 1},
		"namespaces":       {CacheHits: 1},
		"deployments.apps": {CacheHits: 1},
	}, existing.Stats, "the second run sends nothing")
}

// TestManifestCollectionSendsDeletedObjects deletes objects of a fake API server between runs, with and without the
// dedicated manifest pipeline: both pipelines together send what the existing pipeline sends alone, and the dedicated
// manifest pipeline alone, with manifests_only, sends the same manifests.
func TestManifestCollectionSendsDeletedObjects(t *testing.T) {
	mockconfig.New(t).SetInTest("orchestrator_explorer.terminated_resources.enabled", true)
	deletionTimestamp := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	metrics := schema.GroupVersionResource{Group: "datadoghq.com", Version: "v1alpha1", Resource: "datadogmetrics"}
	deps := registry.Dependencies{Tagger: taggerfxmock.SetupFakeTagger(t)}
	instance := &OrchestratorInstance{Collectors: []string{utilTypes.DeploymentName}, CRDCollectors: []string{metrics.GroupVersion().String() + "/" + metrics.Resource}}

	// send runs the check, deletes its objects and runs it until it sent their deletions, which it returns.
	send := func(cfg *orchcfg.OrchestratorConfig) runPayloads {
		orchestrator.KubernetesResourceCache.Flush()
		orchestrator.KubernetesManifestCache().Flush()
		// The objects are being deleted, so that both pipelines send the same deletion time.
		customResource := datadogMetric("deleted-metric")
		customResource.SetDeletionTimestamp(&deletionTimestamp)
		server := newFakeAPIServer(t, []runtime.Object{
			&appsv1.Deployment{Name: "deleted", Namespace: "default", UID: "deleted", ResourceVersion: "1", DeletionTimestamp: &deletionTimestamp},
			customResource,
		},
			apiResources("apps/v1", metav1.APIResource{Name: "deployments", Kind: "Deployment", Namespaced: true}),
			apiResources(metrics.GroupVersion().String(), metav1.APIResource{Name: metrics.Resource, Kind: "DatadogMetric", Namespaced: true}),
		)
		datadogMetrics, err := registry.CustomResource(metrics.Resource, metrics.GroupVersion().String(), "DatadogMetric")
		require.NoError(t, err)
		mockSender, chk := newPipelineTestCheck(t, cfg, server, instance, deps,
			k8s.MustBuiltinCollector(utilTypes.DeploymentName, utilTypes.DeploymentVersion, deps),
			k8s.NewResourceCollector(datadogMetrics, datadogMetrics.Versions[0], deps),
		)
		runPipelines(t, chk, mockSender)

		server.delete(t, appsv1.SchemeGroupVersion.WithResource("deployments"), "default", "deleted")
		server.delete(t, metrics, "default", "deleted-metric")
		// With the dedicated manifest pipeline, the informers are dynamic, not those of the typed factory.
		var stores []cache.Store
		if chk.manifests != nil {
			for _, c := range chk.manifests.sortedCollectors() {
				stores = append(stores, c.Informer().GetStore())
			}
		} else {
			stores = []cache.Store{
				chk.orchestratorInformerFactory.InformerFactory.Apps().V1().Deployments().Informer().GetStore(),
				chk.orchestratorInformerFactory.DynamicInformerFactory.ForResource(metrics).Informer().GetStore(),
			}
		}
		require.Eventually(t, func() bool {
			return !slices.ContainsFunc(stores, func(store cache.Store) bool { return len(store.List()) > 0 })
		}, 10*time.Second, 10*time.Millisecond)
		// The API server gives a deleted object a new resource version, which the fake one does not: the cache of the
		// existing pipeline would skip the deletions as already sent. The dedicated manifest pipeline sends every deletion.
		orchestrator.KubernetesResourceCache.Flush()
		// Each pipeline queues the deletions from its own handler, so a run can send the manifests before the structured
		// deletion of the deployment.
		wantMetadata := 1
		if cfg.ManifestsOnly {
			wantMetadata = 0
		}
		var sent sentPayloads
		require.Eventually(t, func() bool {
			run := runPipelines(t, chk, mockSender)
			sent.Metadata = append(sent.Metadata, run.Metadata...)
			sent.Manifests = append(sent.Manifests, run.Manifests...)
			return len(sortedManifests(sent.Manifests)) == 2 && len(sent.Metadata) == wantMetadata
		}, 10*time.Second, 10*time.Millisecond)

		got := withoutGrouping(sent)
		// The existing processing replaces the deletion time of an unstructured object with its own.
		for _, m := range got.Manifests {
			m.Content = deletionTime.ReplaceAll(m.Content, []byte(`"deletionTimestamp":"deleted"`))
		}
		return got
	}

	want := assertPipelinesAgree(t, send, func(s runPayloads) runPayloads { return runPayloads{Manifests: s.Manifests} })
	require.Equal(t, [][]string{{"*process.CollectorDeployment"}, {"deleted", "deleted-metric-uid"}},
		[][]string{messageTypes(want.Metadata), manifestUIDs(want.Manifests)})
}

// TestManifestCollectionRunsManifestOnlyCollectors runs the collectors of a CRD and a custom resource, which send only
// manifests, against a fake API server, with and without the dedicated manifest pipeline. With it, the existing pipeline
// skips them and the dedicated manifest pipeline sends the same manifests in one payload, and nothing on a run where no
// resource changed.
func TestManifestCollectionRunsManifestOnlyCollectors(t *testing.T) {
	gvr := schema.GroupVersionResource{Group: "datadoghq.com", Version: "v1alpha1", Resource: "datadogmetrics"}
	server := newFakeAPIServer(t, []runtime.Object{
		&apiextensionsv1.CustomResourceDefinition{Name: "datadogmetrics.datadoghq.com", UID: "crd-uid", ResourceVersion: "1"},
		datadogMetric("metric"),
	},
		apiResources("apiextensions.k8s.io/v1", metav1.APIResource{Name: utilTypes.CrdName, Kind: "CustomResourceDefinition"}),
		apiResources(gvr.GroupVersion().String(), metav1.APIResource{Name: gvr.Resource, Kind: "DatadogMetric", Namespaced: true}),
	)
	instance := &OrchestratorInstance{Collectors: []string{utilTypes.CrdName}, CRDCollectors: []string{gvr.GroupVersion().String() + "/" + gvr.Resource}}

	// run runs the check twice, and returns what each run sent.
	run := func(cfg *orchcfg.OrchestratorConfig) [2]sentPayloads {
		orchestrator.KubernetesResourceCache.Flush()
		orchestrator.KubernetesManifestCache().Flush()
		datadogMetrics, err := registry.CustomResource(gvr.Resource, gvr.GroupVersion().String(), "DatadogMetric")
		require.NoError(t, err)
		mockSender, chk := newPipelineTestCheck(t, cfg, server, instance, registry.Dependencies{},
			k8s.MustBuiltinCollector(utilTypes.CrdName, utilTypes.CrdVersion, registry.Dependencies{}),
			k8s.NewResourceCollector(datadogMetrics, datadogMetrics.Versions[0], registry.Dependencies{}),
		)
		var sent [2]sentPayloads
		for i := range sent {
			sent[i] = runPipelines(t, chk, mockSender)
		}
		return sent
	}

	runWithoutGrouping := func(cfg *orchcfg.OrchestratorConfig) [2]runPayloads {
		r := run(cfg)
		return [2]runPayloads{withoutGrouping(r[0]), withoutGrouping(r[1])}
	}

	// These collectors send no structured payloads, so manifests_only sends the same.
	want := assertPipelinesAgree(t, runWithoutGrouping, func(r [2]runPayloads) [2]runPayloads { return r })
	require.Equal(t, [][]string{nil, {"crd-uid", "metric-uid"}}, [][]string{messageTypes(want[0].Metadata), manifestUIDs(want[0].Manifests)})
	require.Equal(t, runPayloads{}, want[1])
	// The existing pipeline sends the CRD and the custom resource apart, and the dedicated manifest pipeline together.
	require.Equal(t, []string{"*process.CollectorManifest"}, messageTypes(run(newPipelineTestConfig(manifestsOnly))[0].Manifests))
}

// TestManifestCollectionReportsSkippedCollectors checks that the check status shows a skipped collector once per run:
// the existing pipeline reports the collectors that it runs, and the dedicated manifest pipeline the others, which are
// all of them with manifests_only.
func TestManifestCollectionReportsSkippedCollectors(t *testing.T) {
	server := newFakeAPIServer(t, nil, apiResources("apps/v1", metav1.APIResource{Name: "deployments", Kind: "Deployment", Namespaced: true}))
	metadataClient := metadatafake.NewSimpleMetadataClient(metadatafake.NewTestScheme())
	metadataClient.PrependReactor("list", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "", nil)
	})
	server.client.MetadataInformerCl = metadataClient
	instance := &OrchestratorInstance{Collectors: []string{utilTypes.DeploymentName}}

	got := map[string][]string{}
	for name, cfg := range map[string]*orchcfg.OrchestratorConfig{
		"existing pipeline": newPipelineTestConfig(existingPipeline),
		"both pipelines":    newPipelineTestConfig(bothPipelines),
		"manifests only":    newPipelineTestConfig(manifestsOnly),
	} {
		deployments := k8s.MustBuiltinCollector(utilTypes.DeploymentName, utilTypes.DeploymentVersion, registry.Dependencies{})
		deployments.Metadata().IsSkipped, deployments.Metadata().SkippedReason = true, "not served"
		mockSender, chk := newPipelineTestCheck(t, cfg, server, instance, registry.Dependencies{}, deployments)
		runPipelines(t, chk, mockSender)
		for _, warning := range chk.GetWarnings() {
			got[name] = append(got[name], warning.Error())
		}
	}

	existing := []string{"Collector apps/v1/deployments is skipped: not served"}
	want := map[string][]string{
		"existing pipeline": existing,
		"both pipelines":    existing,
		"manifests only":    {"Collector apps/v1/deployments is skipped: the check may not list this resource"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("warnings mismatch (-want +got):\n%s", diff)
	}
}

// TestManifestCollectionReportsClusterFailures checks that a cluster that cannot be built is reported in the check
// status, as the existing pipeline does, here because the API server has no kube-system namespace.
func TestManifestCollectionReportsClusterFailures(t *testing.T) {
	server := newFakeAPIServer(t, []runtime.Object{&corev1.Node{Name: "node", UID: "node-uid", ResourceVersion: "1"}},
		apiResources("v1", metav1.APIResource{Name: "nodes", Kind: "Node"}))
	instance := &OrchestratorInstance{Collectors: []string{utilTypes.ClusterName}}

	got := map[string][]string{}
	for name, cfg := range map[string]*orchcfg.OrchestratorConfig{
		"existing pipeline": newPipelineTestConfig(existingPipeline),
		"manifests only":    newPipelineTestConfig(manifestsOnly),
	} {
		// The resource cache keeps the kube-system creation time of earlier tests.
		orchestrator.KubernetesResourceCache.Flush()
		mockSender, chk := newPipelineTestCheck(t, cfg, server, instance, registry.Dependencies{},
			k8s.MustBuiltinCollector(utilTypes.ClusterName, "", registry.Dependencies{}))
		runPipelines(t, chk, mockSender)
		for _, warning := range chk.GetWarnings() {
			got[name] = append(got[name], warning.Error())
		}
	}

	want := map[string][]string{
		"existing pipeline": {`Collector clusters failed to run: unable to process resources: error getting server kube system creation timestamp: namespaces "kube-system" not found`},
		"manifests only":    {`Collector clusters failed to run: failed to get the creation time of the kube-system namespace: namespaces "kube-system" not found`},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("warnings mismatch (-want +got):\n%s", diff)
	}
}

// TestPipelinesShareTheDynamicInformers checks that with the dedicated manifest pipeline, both pipelines list the same
// dynamic informer, so that the check watches each resource once and not with the typed clients.
func TestPipelinesShareTheDynamicInformers(t *testing.T) {
	deps := registry.Dependencies{Tagger: taggerfxmock.SetupFakeTagger(t)}
	server := newFakeAPIServer(t, []runtime.Object{
		&appsv1.Deployment{Name: "web", Namespace: "default", UID: "web-uid", ResourceVersion: "1"},
	},
		apiResources("apps/v1", metav1.APIResource{Name: "deployments", Kind: "Deployment", Namespaced: true}))
	instance := &OrchestratorInstance{Collectors: []string{utilTypes.DeploymentName}}
	bundleCollector := k8s.MustBuiltinCollector(utilTypes.DeploymentName, utilTypes.DeploymentVersion, deps)
	mockSender, chk := newPipelineTestCheck(t, newPipelineTestConfig(bothPipelines), server, instance, deps, bundleCollector)
	sent := runPipelines(t, chk, mockSender)

	type sharing struct{ Informers, DynamicLists, TypedLists, Metadata, Manifests int }
	informers := map[sources.EventSource]struct{}{bundleCollector.Source(): {}}
	for _, c := range chk.manifests.sortedCollectors() {
		informers[c.Informer()] = struct{}{}
	}
	got := sharing{Informers: len(informers), Metadata: len(sent.Metadata), Manifests: len(sent.Manifests)}
	for _, action := range server.dynamic.Actions() {
		if action.GetVerb() == "list" && action.GetResource().Resource == "deployments" {
			got.DynamicLists++
		}
	}
	for _, action := range server.typed.Actions() {
		if action.GetVerb() == "list" {
			got.TypedLists++
		}
	}

	if diff := cmp.Diff(sharing{Informers: 1, DynamicLists: 1, Metadata: 1, Manifests: 1}, got); diff != "" {
		t.Errorf("informer sharing mismatch (-want +got):\n%s", diff)
	}
}

// TestPipelinesShareTheNodesInformer checks that the cluster and the nodes collectors of both pipelines list one
// informer of the nodes, in every namespace although the check has one. The existing pipeline waits for the API
// discovery to know the scope of the nodes.
func TestPipelinesShareTheNodesInformer(t *testing.T) {
	deps := registry.Dependencies{Tagger: taggerfxmock.SetupFakeTagger(t)}
	server := newFakeAPIServer(t, []runtime.Object{
		&corev1.Namespace{Name: "kube-system", UID: "kube-system-uid", ResourceVersion: "1"},
		&corev1.Node{Name: "node", UID: "node-uid", ResourceVersion: "1"},
	},
		apiResources("v1", metav1.APIResource{Name: "nodes", Kind: "Node"}))
	instance := &OrchestratorInstance{Collectors: []string{utilTypes.ClusterName, utilTypes.NodeName}, Namespace: "default"}
	bundleCollectors := []k8s.Collector{
		k8s.MustBuiltinCollector(utilTypes.ClusterName, "", deps),
		k8s.MustBuiltinCollector(utilTypes.NodeName, utilTypes.NodeVersion, deps),
	}
	mockSender, chk := newPipelineTestCheck(t, newPipelineTestConfig(bothPipelines), server, instance, deps, bundleCollectors...)
	discoveryFails := true
	chk.collectorBundle.collectorDiscovery = discovery.NewDiscoveryCollector(func() ([]*metav1.APIGroup, []*metav1.APIResourceList, error) {
		if discoveryFails {
			return nil, nil, errors.New("service unavailable")
		}
		return nil, server.resources, nil
	})
	_, _ = chk.collectorBundle.collectorDiscovery.Refresh()
	chk.collectorBundle.Initialize()
	discoveryFails = false
	_, err := chk.collectorBundle.collectorDiscovery.Refresh()
	require.NoError(t, err)
	runPipelines(t, chk, mockSender)

	type sharing struct {
		Collectors, Informers int
		NodeListNamespaces    []string
	}
	informers := map[sources.EventSource]struct{}{}
	for _, c := range bundleCollectors {
		informers[c.Source()] = struct{}{}
	}
	manifestCollectors := chk.manifests.sortedCollectors()
	for _, c := range manifestCollectors {
		informers[c.Informer()] = struct{}{}
	}
	got := sharing{Collectors: len(bundleCollectors) + len(manifestCollectors), Informers: len(informers)}
	for _, action := range server.dynamic.Actions() {
		if action.GetVerb() == "list" && action.GetResource().Resource == "nodes" {
			got.NodeListNamespaces = append(got.NodeListNamespaces, action.GetNamespace())
		}
	}

	if diff := cmp.Diff(sharing{Collectors: 4, Informers: 1, NodeListNamespaces: []string{""}}, got); diff != "" {
		t.Errorf("nodes informer sharing mismatch (-want +got):\n%s", diff)
	}
}

// TestManifestCollectionFlushesOnlyDeletions checks that the check sends the queued deletions when it stops leading
// without running the collectors again: the cluster does not ask the API server for its version.
func TestManifestCollectionFlushesOnlyDeletions(t *testing.T) {
	server := newFakeAPIServer(t, []runtime.Object{
		&corev1.Namespace{Name: "kube-system", UID: "kube-system-uid", ResourceVersion: "1"},
		&corev1.Node{Name: "node", UID: "node-uid", ResourceVersion: "1"},
	},
		apiResources("v1", metav1.APIResource{Name: "nodes", Kind: "Node"}))
	instance := &OrchestratorInstance{Collectors: []string{utilTypes.ClusterName}}
	mockSender, chk := newPipelineTestCheck(t, newPipelineTestConfig(manifestsOnly), server, instance, registry.Dependencies{},
		k8s.MustBuiltinCollector(utilTypes.ClusterName, "", registry.Dependencies{}))
	versionLookups := func() int {
		return len(slices.DeleteFunc(slices.Clone(server.typed.Actions()), func(action k8stesting.Action) bool {
			return action.GetVerb() != "get" || action.GetResource().Resource != "version"
		}))
	}
	runPipelines(t, chk, mockSender)
	require.Equal(t, 1, versionLookups())

	chk.disableDeletions()
	require.Equal(t, 1, versionLookups())
}

// TestPipelinesCollectAfterLateSync lists a resource only after the sync timeout: each pipeline skips its collector
// until the informer syncs, and then sends the objects.
func TestPipelinesCollectAfterLateSync(t *testing.T) {
	mockconfig.New(t).SetInTest("kube_cache_sync_timeout_seconds", 0)
	type result struct {
		Metadata, Manifests int
		// Skipped are the warnings of the check status, without the duration of the wait.
		Skipped []string
		// Reasons are the skip reasons that the dedicated manifest pipeline records, without the duration of the wait.
		Reasons []string
		// Status are the skip reasons that the existing pipeline records for the Agent status, without the duration.
		Status map[string]string
	}
	type runs struct{ BeforeSync, AfterSync result }
	withoutDuration := func(message string) string { return strings.Split(message, " in ")[0] }

	// This fake tagger runs no goroutine, which would share the global health catalog with the bubbles.
	deps := registry.Dependencies{Tagger: processorstest.NewEmptyFakeTagger()}

	// runMode runs the check before and after the API server serves the deployments.
	runMode := func(t *testing.T, mode pipelineMode) runs {
		server := newFakeAPIServer(t,
			[]runtime.Object{&appsv1.Deployment{Name: "deployment", Namespace: "default", UID: "deployment-uid", ResourceVersion: "1"}},
			apiResources("apps/v1", metav1.APIResource{Name: "deployments", Kind: "Deployment", Namespaced: true}))
		serving := make(chan struct{})
		waitForServing := func(k8stesting.Action) (bool, runtime.Object, error) {
			<-serving
			return false, nil, nil
		}
		server.typed.PrependReactor("list", "deployments", waitForServing)
		server.dynamic.PrependReactor("list", "deployments", waitForServing)

		instance := &OrchestratorInstance{Collectors: []string{utilTypes.DeploymentName}, ExtraSyncTimeoutSeconds: 1}
		mockSender, chk := newPipelineTestCheck(t, newPipelineTestConfig(mode), server, instance, deps,
			k8s.MustBuiltinCollector(utilTypes.DeploymentName, utilTypes.DeploymentVersion, deps))
		if chk.collectorBundle != nil {
			chk.collectorBundle.prepareExtraSyncTimeout()
		}
		run := func() result {
			sent := runPipelines(t, chk, mockSender)
			r := result{Metadata: len(sent.Metadata), Manifests: len(sortedManifests(sent.Manifests))}
			for _, warning := range chk.GetWarnings() {
				r.Skipped = append(r.Skipped, withoutDuration(warning.Error()))
			}
			for _, stats := range orchestrator.Stats() {
				if stats.SkippedReason != "" {
					r.Reasons = append(r.Reasons, withoutDuration(stats.SkippedReason))
				}
			}
			skippedResourcesExpVars.Do(func(kv expvar.KeyValue) {
				if reason := kv.Value.(*expvar.String).Value(); reason != "" {
					if r.Status == nil {
						r.Status = map[string]string{}
					}
					r.Status[kv.Key] = withoutDuration(reason)
				}
			})
			return r
		}

		var r runs
		r.BeforeSync = run()
		close(serving)
		synctest.Wait()
		r.AfterSync = run()
		return r
	}

	got := map[string]runs{}
	for name, mode := range map[string]pipelineMode{
		"existing pipeline": existingPipeline,
		"both pipelines":    bothPipelines,
		"manifests only":    manifestsOnly,
	} {
		// Outside the bubble, because the first use of the manifest cache starts its cleanup goroutine.
		orchestrator.KubernetesResourceCache.Flush()
		orchestrator.KubernetesManifestCache().Flush()
		orchestrator.RecordCollectors(nil)
		skippedResourcesExpVars.Init()
		synctest.Test(t, func(t *testing.T) { got[name] = runMode(t, mode) })
	}

	bundleSkips := []string{"Collector apps/v1/deployments is skipped: couldn't sync informer apps/v1/deployments"}
	bundleStatus := map[string]string{"apps/v1/deployments": "couldn't sync informer apps/v1/deployments"}
	reasons := []string{"couldn't sync informer deployments.apps"}
	want := map[string]runs{
		"existing pipeline": {BeforeSync: result{Skipped: bundleSkips, Status: bundleStatus}, AfterSync: result{Metadata: 1, Manifests: 1}},
		"both pipelines":    {BeforeSync: result{Skipped: bundleSkips, Reasons: reasons, Status: bundleStatus}, AfterSync: result{Metadata: 1, Manifests: 1}},
		"manifests only": {
			BeforeSync: result{Skipped: []string{"Collector apps/v1/deployments is skipped: couldn't sync informer deployments.apps"}, Reasons: reasons},
			AfterSync:  result{Manifests: 1},
		},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("runs mismatch (-want +got):\n%s", diff)
	}
}

// TestManifestCollectionSendsDeletedPodsWhileLoading deletes a pod while the pods are still loading: the next run
// sends the deletion, and the one after it nothing.
func TestManifestCollectionSendsDeletedPodsWhileLoading(t *testing.T) {
	mockconfig.New(t).SetInTest("orchestrator_explorer.terminated_resources.enabled", true)
	// This fake tagger runs no goroutine, which would share the global health catalog with the bubble.
	deps := registry.Dependencies{Tagger: processorstest.NewEmptyFakeTagger()}
	orchestrator.KubernetesManifestCache().Flush()

	synctest.Test(t, func(t *testing.T) {
		server := newFakeAPIServer(t,
			[]runtime.Object{&corev1.Pod{Name: "pod", Namespace: "default", UID: "pod-uid", ResourceVersion: "1"}},
			apiResources("v1", metav1.APIResource{Name: "pods", Kind: "Pod", Namespaced: true}))
		// The deletion watch starts from the resource version of a list, which the fake API server does not set.
		server.typed.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, &corev1.PodList{ListMeta: metav1.ListMeta{ResourceVersion: "1"}}, nil
		})
		loaded := make(chan struct{})
		server.dynamic.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			<-loaded
			return false, nil, nil
		})

		mockSender, chk := newPipelineTestCheck(t, newPipelineTestConfig(manifestsOnly), server, &OrchestratorInstance{Collectors: []string{utilTypes.PodName}}, deps)
		t.Cleanup(func() { close(loaded) })
		run := func() []string {
			return manifestUIDs(sortedManifests(runPipelines(t, chk, mockSender).Manifests))
		}

		loading := run()
		synctest.Wait()
		require.NoError(t, server.typed.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), "default", "pod"))
		synctest.Wait()
		require.Equal(t, [][]string{nil, {"pod-uid"}, nil}, [][]string{loading, run(), run()})
	})
}

// TestManifestCollectionReaddsCollectors removes a custom resource from the discovery and serves it again: the
// collector watches the shared informer again and sends the new objects. Losing the leadership sends the deletions.
func TestManifestCollectionReaddsCollectors(t *testing.T) {
	orchestrator.KubernetesManifestCache().Flush()
	gvr := schema.GroupVersionResource{Group: "datadoghq.com", Version: "v1alpha1", Resource: "datadogmetrics"}
	served := apiResources(gvr.GroupVersion().String(), metav1.APIResource{Name: gvr.Resource, Kind: "DatadogMetric", Namespaced: true})
	server := newFakeAPIServer(t, []runtime.Object{datadogMetric("first")}, served)
	dynamicClient := server.dynamic
	instance := &OrchestratorInstance{Collectors: []string{}, CRDCollectors: []string{gvr.GroupVersion().String() + "/" + gvr.Resource}}
	mockSender, chk := newPipelineTestCheck(t, newPipelineTestConfig(manifestsOnly), server, instance, registry.Dependencies{})
	resources := server.resources
	chk.manifests.discovery = discovery.New(func() ([]*metav1.APIResourceList, error) { return resources, nil })

	// serve sets the served resources, and runs the check until it sent the manifests of want, which it returns.
	serve := func(served []*metav1.APIResourceList, want int) []string {
		resources = served
		chk.manifests.crdsChanged.Store(true)
		var uids []string
		require.Eventually(t, func() bool {
			for _, m := range sortedManifests(runPipelines(t, chk, mockSender).Manifests) {
				uids = append(uids, m.Uid)
			}
			return len(uids) >= want
		}, 10*time.Second, 10*time.Millisecond)
		return uids
	}

	require.Equal(t, []string{"first-uid"}, serve(resources, 1))
	require.Empty(t, serve([]*metav1.APIResourceList{apiResources("v1", metav1.APIResource{Name: "pods", Kind: "Pod", Namespaced: true})}, 0))
	require.Empty(t, chk.manifests.sortedCollectors(), "the collector stops when its resource is no longer served")
	_, err := dynamicClient.Resource(gvr).Namespace("default").Create(context.Background(), datadogMetric("second"), metav1.CreateOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"second-uid"}, serve([]*metav1.APIResourceList{served}, 1), "the sent cache skips the unchanged object")

	collectors := chk.manifests.sortedCollectors()
	require.Len(t, collectors, 1)
	metricsWatcher := collectors[0].(*watcher.Watcher)
	require.NoError(t, dynamicClient.Resource(gvr).Namespace("default").Delete(context.Background(), "second", metav1.DeleteOptions{}))
	require.Eventually(t, func() bool { return metricsWatcher.QueuedDeletions() == 1 }, 10*time.Second, 10*time.Millisecond)
	// The fake API server keeps the sent resource version of the deleted object, which the deletion bypasses.
	mockSender.Calls = nil
	chk.disableDeletions()
	var uids []string
	for _, m := range sortedManifests(sentPayloadsOf(t, mockSender.Calls).Manifests) {
		uids = append(uids, m.Uid)
	}
	require.Equal(t, []string{"second-uid"}, uids)
}
