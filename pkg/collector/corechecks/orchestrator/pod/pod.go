// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.
//go:build kubelet && kubeapiserver

// Package pod is used for the orchestrator pod check
package pod

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"

	jsoniter "github.com/json-iterator/go"
	"github.com/twmb/murmur3"
	"go.uber.org/atomic"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/config"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggerutils "github.com/DataDog/datadog-agent/comp/core/tagger/utils"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	kubetypes "github.com/DataDog/datadog-agent/internal/third_party/kubernetes/pkg/kubelet/types"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	oconfig "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	"github.com/DataDog/datadog-agent/pkg/process/checks"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clustername"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/kubelet"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/retry"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// CheckName is the name of the check
const CheckName = "orchestrator_pod"

var groupID atomic.Int32

// Check sends the manifests of the pods of the node, which the Cluster Agent does not collect.
type Check struct {
	core.CheckBase
	hostName     string
	clusterID    string
	sender       sender.Sender
	config       *oconfig.OrchestratorConfig
	systemInfo   *model.SystemInfo
	agentVersion *model.AgentVersion
	tagger       tagger.Component
	builder      *manifest.Builder
	kind         manifest.Kind
}

// Factory creates a new check factory
func Factory(store workloadmeta.Component, cfg config.Component, tagger tagger.Component) option.Option[func() check.Check] {
	return option.New(
		func() check.Check {
			return newCheck(store, cfg, tagger)
		},
	)
}

func newCheck(_ workloadmeta.Component, cfg config.Component, tagger tagger.Component) check.Check {
	extraTags := cfg.GetStringSlice(oconfig.OrchestratorNSKey("extra_tags"))
	// A deployment that still sets the mark through orchestrator_explorer.extra_tags
	// must not emit it twice.
	extraTags = taggerutils.AppendUniqueTags(extraTags, tagger.GetInfraTags()...)
	return &Check{
		CheckBase: core.NewCheckBase(CheckName),
		config:    oconfig.NewDefaultOrchestratorConfig(extraTags),
		tagger:    tagger,
		kind:      podKind(),
	}
}

// podKind returns the kind of the pods, as the Cluster Agent collects them.
func podKind() manifest.Kind {
	entry, _ := registry.Lookup("", "pods")
	return manifest.KindOf(discovery.Target{
		Resource:   entry,
		GVR:        schema.GroupVersionResource{Version: "v1", Resource: "pods"},
		Kind:       "Pod",
		Namespaced: true,
	})
}

// Configure configures the check.
func (c *Check) Configure(
	senderManager sender.SenderManager,
	integrationConfigDigest uint64,
	data integration.Data,
	initConfig integration.Data,
	source string,
	provider string,
) error {
	c.BuildID(integrationConfigDigest, data, initConfig)

	err := c.CommonConfigure(senderManager, initConfig, data, source, provider)
	if err != nil {
		return err
	}

	err = c.config.Load()
	if err != nil {
		return err
	}
	if !c.config.OrchestrationCollectionEnabled {
		log.Warn("orchestrator pod check is configured but the feature is disabled")
		return nil
	}
	if c.config.KubeClusterName == "" {
		return errors.New("orchestrator check is configured but the cluster name is empty")
	}

	if c.builder == nil {
		scrubber := c.config.Scrubber
		if !c.config.IsScrubbingEnabled {
			scrubber = nil
		}
		c.builder = manifest.NewBuilder(manifest.NewTagger(c.tagger), scrubber)
	}

	if c.sender == nil {
		sender, err := c.GetSender()
		if err != nil {
			return err
		}
		c.sender = sender
	}

	if c.hostName == "" {
		hname, _ := hostname.Get(context.TODO())
		c.hostName = hname
	}

	c.systemInfo, err = checks.CollectSystemInfo()
	if err != nil {
		log.Warnf("Failed to collect system info: %s", err)
	}

	agentVersion, err := version.Agent()
	if err != nil {
		log.Warnf("Failed to get agent version: %s", err)
	}
	c.agentVersion = &model.AgentVersion{
		Major:  agentVersion.Major,
		Minor:  agentVersion.Minor,
		Patch:  agentVersion.Patch,
		Pre:    agentVersion.Pre,
		Commit: agentVersion.Commit,
	}

	return nil
}

// Run sends the manifests of the pods that changed.
func (c *Check) Run() error {
	if c.clusterID == "" {
		clusterID, err := clustername.GetClusterID()
		if err != nil {
			// Check if this is a temporary retry error from cluster agent client
			if retry.IsErrWillRetry(err) {
				log.Warnf("Cluster Agent not ready yet, skipping orchestrator_pod check run: %s", err)
				return nil
			}
			return err
		}
		c.clusterID = clusterID
	}

	kubeUtil, err := kubelet.GetKubeUtil()
	if err != nil {
		return err
	}
	pods, err := kubeUtil.GetRawLocalPodList(context.TODO())
	if err != nil {
		return err
	}

	envelope := manifest.Envelope{
		ClusterName:  c.config.KubeClusterName,
		ClusterID:    c.clusterID,
		HostName:     c.hostName,
		Tags:         c.config.ExtraTags,
		SystemInfo:   c.systemInfo,
		AgentVersion: c.agentVersion,
	}
	limits := manifest.Limits{MaxCount: c.config.MaxPerMessage, MaxBytes: c.config.MaxWeightPerMessageBytes}
	batch := manifest.NewBatch(envelope, limits, groupID.Inc, func(body model.MessageBody) {
		c.sender.OrchestratorManifest([]model.MessageBody{body}, c.clusterID)
	})

	var sent int
	for _, pod := range pods {
		obj, err := c.podObject(pod)
		if err != nil {
			log.Warnc(fmt.Sprintf("Failed to read pod %s/%s: %s", pod.Namespace, pod.Name, err), orchestrator.ExtraLogContext...)
			continue
		}
		if m, ok := c.builder.Build(c.kind, obj, false); ok {
			batch.Add(m, 0)
			sent++
		}
	}
	batch.Flush()
	orchestrator.RecordRun(c.kind.Key, len(pods), sent)
	return nil
}

// podObject returns a pod of the kubelet as the Cluster Agent watches it, with a unique UID for a static pod, and a
// version that hashes its content because the kubelet does not update the resource version. The builder adds the tags to it.
func (c *Check) podObject(pod *corev1.Pod) (*unstructured.Unstructured, error) {
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pod)
	if err != nil {
		return nil, err
	}
	obj := &unstructured.Unstructured{Object: content}
	obj.SetAPIVersion(c.kind.APIVersion)
	obj.SetKind(c.kind.Kind)
	_, _ = manifest.Trim(obj)
	// The UIDs of the static pods are not unique across nodes.
	if kubetypes.IsStaticPod(pod) {
		obj.SetUID(types.UID(staticPodUID(c.hostName, pod.Name, pod.Namespace, c.config.KubeClusterName)))
	}

	data, err := jsoniter.ConfigCompatibleWithStandardLibrary.Marshal(obj.Object)
	if err != nil {
		return nil, err
	}
	obj.SetResourceVersion(strconv.FormatUint(murmur3.Sum64(data), 10))
	return obj, nil
}

// staticPodUID returns a UID for a static pod that is unique in the cluster.
func staticPodUID(host, podName, namespace, clusterName string) string {
	h := fnv.New64()
	_, _ = h.Write([]byte(host))
	_, _ = h.Write([]byte(podName))
	_, _ = h.Write([]byte(namespace))
	_, _ = h.Write([]byte(clusterName))
	return strconv.FormatUint(h.Sum64(), 16)
}
