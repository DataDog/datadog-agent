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
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/DataDog/agent-payload/v5/process"

	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggermock "github.com/DataDog/datadog-agent/comp/core/tagger/mock"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	oconfig "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	"github.com/DataDog/datadog-agent/pkg/serializer/types"
	"github.com/DataDog/datadog-agent/pkg/util/cache"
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
	manifests []process.MessageBody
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
	tagger       taggermock.Mock
	kubeUtil     kubelet.KubeUtilInterface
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

	kubeutil, _ := kubelet.GetKubeUtilWithRetrier()
	require.NotNil(suite.T(), kubeutil)
	suite.kubeUtil = kubeutil

	sender := &fakeSender{}
	suite.sender = sender

	suite.tagger = taggerfxmock.SetupFakeTagger(suite.T())
	suite.check = &Check{
		sender:   sender,
		builder:  manifest.NewBuilder(manifest.NewTagger(suite.tagger), nil),
		hostName: testHostName,
		config:   oconfig.NewDefaultOrchestratorConfig(nil),
		kind:     podKind(),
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

// TestPodCheck checks that the check sends the manifests of the pods of the kubelet once, until they change.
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
	defer func() {
		restoreClusterID(cacheKey, cachedClusterID, found)
		orchestrator.KubernetesResourceCache.Flush()
		orchestrator.RecordCollectors(nil)
	}()
	// The recorder keeps the statistics of the listed resources only.
	orchestrator.RecordCollectors(map[string]error{"pods": nil})

	// sent describes what a manifest says about its pod, without its content.
	type sent struct {
		Kind, APIVersion, NodeName string
		IsTerminated, IsMetadata   bool
	}
	run := func() (payloads int, manifests []sent, stats *orchestrator.RunStats) {
		suite.sender.manifests = nil
		require.NoError(suite.T(), suite.check.Run())
		for _, message := range suite.sender.manifests {
			for _, m := range message.(*process.CollectorManifest).Manifests {
				manifests = append(manifests, sent{Kind: m.Kind, APIVersion: m.ApiVersion, NodeName: m.NodeName, IsTerminated: m.IsTerminated, IsMetadata: m.IsMetadata})
			}
		}
		stats = orchestrator.Stats()[0].LastRun
		return len(suite.sender.manifests), manifests, stats
	}

	orchestrator.KubernetesResourceCache.Flush()
	payloads, manifests, stats := run()
	var want []sent
	for _, node := range []string{
		"gke-haissam-default-pool-be5066f1-wnvn", "gke-haissam-default-pool-be5066f1-wnvn",
		"gke-haissam-default-pool-be5066f1-wnvn", "gke-haissam-default-pool-be5066f1-wnvn",
		"gke-haissam-default-pool-be5066f1-wnvn", "gke-haissam-default-pool-be5066f1-wnvn",
		"chk", "gke-haissam-default-pool-9c7c1fbf-tbv9",
		"gke-haissam-default-pool-be5066f1-wnvn", "gke-haissam-default-pool-be5066f1-wnvn",
	} {
		want = append(want, sent{Kind: "Pod", APIVersion: "v1", NodeName: node})
	}
	require.Equal(suite.T(), 1, payloads)
	require.Empty(suite.T(), cmp.Diff(want, manifests))
	require.Equal(suite.T(), &orchestrator.RunStats{CacheMiss: 10}, stats)

	uid := suite.sender.manifests[0].(*process.CollectorManifest).Manifests[0].Uid

	payloads, manifests, stats = run()
	require.Zero(suite.T(), payloads)
	require.Empty(suite.T(), manifests)
	require.Equal(suite.T(), &orchestrator.RunStats{CacheHits: 10}, stats)

	suite.tagger.SetTags(taggertypes.NewEntityID(taggertypes.KubernetesPodUID, uid), "test", []string{"kube_autoscaler_kind:horizontalpodautoscaler"}, nil, nil, nil)
	_, manifests, stats = run()
	require.Empty(suite.T(), cmp.Diff(want[:1], manifests), "a pod whose tags change is sent again")
	require.Equal(suite.T(), &orchestrator.RunStats{CacheHits: 9, CacheMiss: 1}, stats)
}
