// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2017-present Datadog, Inc.

//go:build kubelet && kubeapiserver && test

package kubeletconfig

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/twmb/murmur3"
	"go.uber.org/fx"

	"github.com/DataDog/agent-payload/v5/process"

	"github.com/DataDog/datadog-agent/comp/core"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggermock "github.com/DataDog/datadog-agent/comp/core/tagger/mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	oconfig "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	stypes "github.com/DataDog/datadog-agent/pkg/serializer/types"
	"github.com/DataDog/datadog-agent/pkg/util/cache"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/kubelet"
)

var (
	testHostName           = "test-host"
	testNodeName           = "node"
	staticRawKubeletConfig = []byte(`{"kubeletconfig":{"staticPodPath":"/etc/kubernetes/manifests","staticPodURL":"https://user:url-secret@example.com/pods","staticPodURLHeader":{"Authorization":["Bearer header-secret"]}}}`)
)

type fakeSender struct {
	mocksender.MockSender
	manifests []process.MessageBody
}

type fakeNodeUIDClient struct{}

func (f *fakeNodeUIDClient) GetNodeUID(_ string) (string, error) {
	return "uid-test-123", nil
}

//nolint:revive // TODO(CAPP) Fix revive linter
func (s *fakeSender) OrchestratorManifest(msgs []stypes.ProcessMessageBody, clusterID string) {
	s.manifests = append(s.manifests, msgs...)
}

type KubeletConfigTestSuite struct {
	suite.Suite
	check  *Check
	sender *fakeSender
	tagger taggermock.Mock
}

func (suite *KubeletConfigTestSuite) SetupSuite() {
	kubelet.ResetGlobalKubeUtil()
	kubelet.ResetCache()
	mockConfig := configmock.New(suite.T())
	mockConfig.SetInTest("cluster_agent.enabled", true)
	mockConfig.SetInTest("kubernetes_kubelet_host", "127.0.0.1")
	mockConfig.SetInTest("kubelet_tls_verify", false)
	mockConfig.SetInTest("orchestrator_explorer.enabled", true)
	mockConfig.SetInTest("orchestrator_explorer.manifest_collection.enabled", true)
	mockConfig.SetInTest("kubernetes_pod_labels_as_tags", `{"tier":"dd_tier","component":"dd_component"}`)
	mockConfig.SetInTest("kubernetes_pod_annotations_as_tags", `{"kubernetes.io/config.source":"config_source","kubernetes.io/config.hash":"config_hash"}`)

	sender := &fakeSender{}
	suite.sender = sender

	mockStore := fxutil.Test[workloadmetamock.Mock](suite.T(), fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	mockStore.Set(&workloadmeta.Kubelet{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubelet,
			ID:   workloadmeta.KubeletID,
		},
		RawConfig: staticRawKubeletConfig,
		NodeName:  testNodeName,
	})

	fakeTagger := taggerfxmock.SetupFakeTagger(suite.T())
	suite.tagger = fakeTagger

	suite.check = &Check{
		hostName: testHostName,
		sender:   sender,
		config:   oconfig.NewDefaultOrchestratorConfig(nil),
		cfg:      mockConfig,
		tagger:   fakeTagger,
		store:    mockStore,
	}

	getClusterAgentClient = func() (nodeUIDClient, error) {
		return &fakeNodeUIDClient{}, nil
	}
}

func (suite *KubeletConfigTestSuite) TearDownSuite() {
}

func TestKubeletConfigTestSuite(t *testing.T) {
	suite.Run(t, new(KubeletConfigTestSuite))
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

func TestResolveManifestTypeMeta(t *testing.T) {
	const realAPIVersion = "kubelet.config.k8s.io/v1beta1"
	const realKind = "KubeletConfiguration"

	tests := []struct {
		name           string
		spec           workloadmeta.KubeletConfigSpec
		wantKind       string
		wantAPIVersion string
	}{
		{
			name:           "apiVersion populated + kind populated (modern kubelet)",
			spec:           workloadmeta.KubeletConfigSpec{APIVersion: realAPIVersion, Kind: realKind},
			wantKind:       realKind,
			wantAPIVersion: realAPIVersion,
		},
		{
			name:           "apiVersion empty + kind empty (legacy kubelet)",
			spec:           workloadmeta.KubeletConfigSpec{},
			wantKind:       kubeletVirtualKind,
			wantAPIVersion: kubeletVirtualAPIVersion,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotKind, gotAPIVersion := resolveManifestTypeMeta(tc.spec)
			require.Equal(t, tc.wantKind, gotKind)
			require.Equal(t, tc.wantAPIVersion, gotAPIVersion)
		})
	}
}

func (suite *KubeletConfigTestSuite) TestKubeletConfigCheck() {
	cacheKey := cache.BuildAgentKey(constants.ClusterIDCacheKey)
	cachedClusterID, found := cache.Cache.Get(cacheKey)
	if !found {
		cache.Cache.Set(cacheKey, strings.Repeat("1", 36), cache.NoExpiration)
	}

	defer func() {
		cache.Cache.Set(cacheKey, cachedClusterID, cache.NoExpiration)
	}()

	err := suite.check.Run()
	require.NoError(suite.T(), err)
	require.Len(suite.T(), suite.sender.manifests, 1)
	manifestMsg, ok := suite.sender.manifests[0].(*process.CollectorManifest)
	manifest := manifestMsg.Manifests[0]

	require.True(suite.T(), ok)
	require.Equal(suite.T(), int32(orchestrator.K8sKubeletConfig), manifest.Type)
	require.Equal(suite.T(), suite.check.config.KubeClusterName, manifestMsg.ClusterName)
	require.Equal(suite.T(), suite.check.clusterID, manifestMsg.ClusterId)
	require.Equal(suite.T(), suite.check.hostName, manifestMsg.HostName)
	require.Len(suite.T(), manifestMsg.Manifests, 1)

	require.Equal(suite.T(), "application/json", manifest.ContentType)
	require.Equal(suite.T(), "v1", manifest.Version)
	require.False(suite.T(), manifest.IsTerminated)
	require.Equal(suite.T(), "KubeletConfiguration", manifest.Kind)
	require.Equal(suite.T(), "virtual.datadoghq.com/v1", manifest.ApiVersion)
	require.Equal(suite.T(), testNodeName, manifest.NodeName)
	require.JSONEq(suite.T(), `{"kubeletconfig":{"staticPodPath":"/etc/kubernetes/manifests","staticPodURL":"********","staticPodURLHeader":{"Authorization":["********"]}}}`, string(manifest.Content))
	require.Equal(suite.T(), strconv.FormatUint(murmur3.Sum64(manifest.Content), 10), manifest.ResourceVersion)
}
