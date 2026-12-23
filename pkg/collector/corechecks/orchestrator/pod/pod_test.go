// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2017-present Datadog, Inc.

//go:build kubelet && kubeapiserver && test

package pod

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.uber.org/fx"

	"github.com/DataDog/agent-payload/v5/process"

	"github.com/DataDog/datadog-agent/comp/core"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggermock "github.com/DataDog/datadog-agent/comp/core/tagger/mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	k8sProcessors "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/k8s"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	oconfig "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	"github.com/DataDog/datadog-agent/pkg/serializer/types"
	"github.com/DataDog/datadog-agent/pkg/util/cache"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/kubelet"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

var testHostName = "test-host"

// dummyKubelet allows tests to mock a kubelet's responses
type dummyKubelet struct {
	sync.Mutex
	PodsBody []byte
}

func newDummyKubelet() *dummyKubelet {
	return &dummyKubelet{}
}

func (d *dummyKubelet) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.Lock()
	defer d.Unlock()
	switch r.URL.Path {
	case "/pods":
		podList, err := os.ReadFile("../testdata/pods.json")
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		s, err := w.Write(podList)
		log.Debugf("dummyKubelet wrote %d bytes, err: %v", s, err)

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (d *dummyKubelet) parsePort(ts *httptest.Server) (*httptest.Server, int, error) {
	kubeletURL, err := url.Parse(ts.URL)
	if err != nil {
		return nil, 0, err
	}
	kubeletPort, err := strconv.Atoi(kubeletURL.Port())
	if err != nil {
		return nil, 0, err
	}
	log.Debugf("Starting on port %d", kubeletPort)
	return ts, kubeletPort, nil
}

func (d *dummyKubelet) Start() (*httptest.Server, int, error) {
	ts := httptest.NewServer(d)
	return d.parsePort(ts)
}

type fakeSender struct {
	mocksender.MockSender
	pods      []process.MessageBody
	manifests []process.MessageBody
}

//nolint:revive // TODO(CAPP) Fix revive linter
func (s *fakeSender) OrchestratorMetadata(msgs []types.ProcessMessageBody, clusterID string, nodeType int) {
	s.pods = append(s.pods, msgs...)
}

//nolint:revive // TODO(CAPP) Fix revive linter
func (s *fakeSender) OrchestratorManifest(msgs []types.ProcessMessageBody, clusterID string) {
	s.manifests = append(s.manifests, msgs...)
}

type PodTestSuite struct {
	suite.Suite
	check        *Check
	dummyKubelet *dummyKubelet
	testServer   *httptest.Server
	sender       *fakeSender
	kubeUtil     kubelet.KubeUtilInterface
	tagger       taggermock.Mock
}

func (suite *PodTestSuite) SetupSuite() {
	kubelet.ResetGlobalKubeUtil()
	kubelet.ResetCache()

	suite.dummyKubelet = newDummyKubelet()
	ts, kubeletPort, err := suite.dummyKubelet.Start()
	require.NoError(suite.T(), err)
	suite.testServer = ts

	mockConfig := configmock.New(suite.T())
	mockConfig.SetInTest("kubernetes_kubelet_host", "127.0.0.1")
	mockConfig.SetInTest("kubernetes_http_kubelet_port", kubeletPort)
	mockConfig.SetInTest("kubernetes_https_kubelet_port", kubeletPort)
	mockConfig.SetInTest("kubelet_tls_verify", false)
	mockConfig.SetInTest("orchestrator_explorer.enabled", true)
	mockConfig.SetInTest("orchestrator_explorer.manifest_collection.enabled", true)
	mockConfig.SetInTest("kubernetes_pod_labels_as_tags", `{"tier":"dd_tier","component":"dd_component"}`)
	mockConfig.SetInTest("kubernetes_pod_annotations_as_tags", `{"kubernetes.io/config.source":"config_source","kubernetes.io/config.hash":"config_hash"}`)

	kubeutil, _ := kubelet.GetKubeUtilWithRetrier()
	require.NotNil(suite.T(), kubeutil)
	suite.kubeUtil = kubeutil

	sender := &fakeSender{}
	suite.sender = sender

	mockStore := fxutil.Test[workloadmetamock.Mock](suite.T(), fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	fakeTagger := taggerfxmock.SetupFakeTagger(suite.T())
	suite.tagger = fakeTagger

	suite.check = &Check{
		cfg:       mockConfig,
		sender:    sender,
		processor: processors.NewProcessor(k8sProcessors.NewPodHandlers(mockConfig, mockStore, fakeTagger)),
		hostName:  testHostName,
		config:    oconfig.NewDefaultOrchestratorConfig(nil),
		tagger:    fakeTagger,
	}
}

func (suite *PodTestSuite) TearDownSuite() {
	suite.testServer.Close()
}

func TestPodTestSuite(t *testing.T) {
	suite.Run(t, new(PodTestSuite))
}

func TestNewCheckInfraTags(t *testing.T) {
	tests := []struct {
		name      string
		infraMode string
		extraTags []string
		expected  []string
	}{
		{
			name:      "cloud_cost_only marks the payload",
			infraMode: "cloud_cost_only",
			expected:  []string{"infra_mode:cloud_cost_only"},
		},
		{
			name:      "full leaves the payload unmarked",
			infraMode: "full",
			expected:  nil,
		},
		{
			name:      "the legacy extra_tags workaround is not duplicated",
			infraMode: "cloud_cost_only",
			extraTags: []string{"infra_mode:cloud_cost_only"},
			expected:  []string{"infra_mode:cloud_cost_only"},
		},
		{
			name:      "configured extra tags are preserved",
			infraMode: "cloud_cost_only",
			extraTags: []string{"team:container-platform"},
			expected:  []string{"team:container-platform", "infra_mode:cloud_cost_only"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("orchestrator_explorer.extra_tags", tc.extraTags)

			fakeTagger := taggerfxmock.SetupFakeTaggerWithOverrides(t, map[string]interface{}{
				"infrastructure_mode": tc.infraMode,
			})

			check := newCheck(nil, mockConfig, fakeTagger).(*Check)
			require.Equal(t, tc.expected, check.config.ExtraTags)
		})
	}
}

// TestPodCheckManifestPipeline checks that, with the dedicated manifest pipeline, the pod check sends the same pods and
// manifests as without it, and only the same manifests with manifests_only. The cache statistics of the pods stay the
// same.
func (suite *PodTestSuite) TestPodCheckManifestPipeline() {
	cacheKey := cache.BuildAgentKey(constants.ClusterIDCacheKey)
	cachedClusterID, found := cache.Cache.Get(cacheKey)
	if !found {
		cache.Cache.Set(cacheKey, strings.Repeat("1", 36), cache.NoExpiration)
	}
	config := suite.check.config
	defer func() {
		restoreClusterID(cacheKey, cachedClusterID, found)
		suite.check.config, suite.check.manifestBuilder = config, nil
		orchestrator.KubernetesResourceCache.Flush()
		orchestrator.KubernetesManifestCache().Flush()
	}()

	type sent struct {
		Pods, Manifests []process.MessageBody
		Stats           interface{}
	}
	// run runs the check with empty caches, and returns what it sent without the group IDs, which each run changes, and
	// the cache statistics of the pods.
	run := func(manifestPipeline, manifestsOnly bool) sent {
		orchestrator.KubernetesResourceCache.Flush()
		orchestrator.KubernetesManifestCache().Flush()
		suite.sender.pods, suite.sender.manifests = nil, nil
		pipelineConfig := *config
		pipelineConfig.IsManifestCollectionEnabled = true
		pipelineConfig.ManifestPipelineEnabled = manifestPipeline
		pipelineConfig.ManifestsOnly = manifestsOnly
		suite.check.config, suite.check.manifestBuilder = &pipelineConfig, nil
		if manifestPipeline {
			suite.check.manifestBuilder = manifest.NewBuilder(suite.check.cfg, nil, suite.tagger)
		}
		require.NoError(suite.T(), suite.check.Run())
		for _, message := range append(slices.Clone(suite.sender.pods), suite.sender.manifests...) {
			switch m := message.(type) {
			case *process.CollectorPod:
				m.GroupId = 0
			case *process.CollectorManifest:
				m.GroupId = 0
			}
		}
		stats, _ := orchestrator.KubernetesResourceCache.Get(orchestrator.BuildStatsKey(orchestrator.K8sPod))
		return sent{Pods: suite.sender.pods, Manifests: suite.sender.manifests, Stats: stats}
	}

	want := run(false, false)
	require.NotNil(suite.T(), want.Stats)
	require.Equal(suite.T(), want, run(true, false))
	require.Equal(suite.T(), sent{Manifests: want.Manifests, Stats: want.Stats}, run(true, true))
}

// restoreClusterID restores the cached cluster ID that a test replaced, and removes it when there was none, so that a
// later lookup does not read a nil ID.
func restoreClusterID(cacheKey string, clusterID interface{}, found bool) {
	if found {
		cache.Cache.Set(cacheKey, clusterID, cache.NoExpiration)
		return
	}
	cache.Cache.Delete(cacheKey)
}

func (suite *PodTestSuite) TestPodCheck() {
	cacheKey := cache.BuildAgentKey(constants.ClusterIDCacheKey)
	cachedClusterID, found := cache.Cache.Get(cacheKey)
	if !found {
		cache.Cache.Set(cacheKey, strings.Repeat("1", 36), cache.NoExpiration)
	}

	defer restoreClusterID(cacheKey, cachedClusterID, found)

	err := suite.check.Run()
	require.NoError(suite.T(), err)

	require.Len(suite.T(), suite.sender.pods, 1)
	require.Len(suite.T(), suite.sender.manifests, 1)

	require.Len(suite.T(), suite.sender.pods[0].(*process.CollectorPod).Pods, 10)
	require.Len(suite.T(), suite.sender.manifests[0].(*process.CollectorManifest).Manifests, 10)

	require.Equal(suite.T(),
		sorted(suite.sender.pods[0].(*process.CollectorPod).Tags...),
		sorted("kube_api_version:v1"))
	require.Equal(suite.T(),
		sorted(suite.sender.pods[0].(*process.CollectorPod).Pods[0].Tags...),
		sorted("kube_condition_podscheduled:true", "pod_status:pending"))

	require.Equal(suite.T(),
		sorted(suite.sender.manifests[0].(*process.CollectorManifest).Tags...),
		sorted())
	require.Equal(suite.T(),
		sorted(suite.sender.manifests[0].(*process.CollectorManifest).Manifests[0].Tags...),
		sorted("kube_api_version:v1", "kube_condition_podscheduled:true", "pod_status:pending"))
}

func sorted(l ...string) []string {
	var s []string
	s = append(s, l...)
	sort.Strings(s)
	return s
}
