// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet

// Package kubelet implements the kubelet Workloadmeta collector.
package kubelet

import (
	"context"
	"time"

	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/internal/nodefilter"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/config/helper"
	"github.com/DataDog/datadog-agent/pkg/errors"
	"github.com/DataDog/datadog-agent/pkg/util/containers"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/kubelet"
)

const (
	collectorID             = "kubelet"
	componentName           = "workloadmeta-kubelet"
	kubeletConfigExpireFreq = 20 * time.Minute // It's unlikely that the kubelet config would change frequently
)

type dependencies struct {
	fx.In

	Config config.Component
}

type collector struct {
	id                         string
	isCLCRunner                bool
	catalog                    workloadmeta.AgentType
	store                      workloadmeta.Component
	collectEphemeralContainers bool
	pullInterval               time.Duration

	// nodefilterEnabled reports whether the configuration selects the
	// nodefilter collector, in which case this collector steps aside for it:
	// otel-agent running in DDOT standalone mode uses nodefilter unless
	// opted in to this collector.
	nodefilterEnabled func() bool

	kubeUtil             kubelet.KubeUtilInterface
	previousPodUIDs      map[string]struct{}
	previousContainerIDs map[string]struct{}

	// These fields are used to pull the kubelet config
	kubeletConfigLastExpire time.Time
}

// NewCollector returns a kubelet CollectorProvider that instantiates its collector
func NewCollector(deps dependencies) (workloadmeta.CollectorProvider, error) {
	return workloadmeta.CollectorProvider{
		Collector: &collector{
			id:                         collectorID,
			isCLCRunner:                helper.IsCLCRunner(deps.Config),
			catalog:                    workloadmeta.NodeAgent,
			collectEphemeralContainers: deps.Config.GetBool("include_ephemeral_containers"),
			pullInterval:               time.Duration(deps.Config.GetInt("kubelet_collector_pull_interval")) * time.Second,
			nodefilterEnabled:          func() bool { return nodefilter.Enabled(deps.Config) },
		},
	}, nil
}

// GetFxOptions returns the FX framework options for the collector
func GetFxOptions() fx.Option {
	return fx.Provide(NewCollector)
}

func (c *collector) GetPullInterval() time.Duration {
	return c.pullInterval
}

func (c *collector) Start(_ context.Context, store workloadmeta.Component) error {
	if !env.IsFeaturePresent(env.Kubernetes) {
		return errors.NewDisabled(componentName, "Agent is not running on Kubernetes")
	}

	if c.isCLCRunner {
		return errors.NewDisabled(componentName, "Agent is a Cluster Checks Runner and has no reachable local Kubelet")
	}

	if c.nodefilterEnabled() {
		return errors.NewDisabled(componentName, "Agent is running otel-agent in DDOT standalone mode, where the nodefilter collector applies")
	}

	c.store = store

	var err error
	c.kubeUtil, err = kubelet.GetKubeUtil()
	if err != nil {
		return err
	}
	c.previousPodUIDs = make(map[string]struct{})
	c.previousContainerIDs = make(map[string]struct{})

	return nil
}

func (c *collector) Pull(ctx context.Context) error {
	return c.pullFromKubelet(ctx)
}

func (c *collector) pullKubeletConfig(ctx context.Context) (workloadmeta.CollectorEvent, error) {
	rawKubeletConfig, config, err := c.kubeUtil.GetConfig(ctx)
	if err != nil {
		return workloadmeta.CollectorEvent{}, err
	}

	wmetaConfigDocument := workloadmeta.KubeletConfigDocument{
		KubeletConfig: workloadmeta.KubeletConfigSpec{
			APIVersion:       config.KubeletConfig.APIVersion,
			Kind:             config.KubeletConfig.Kind,
			CPUManagerPolicy: config.KubeletConfig.CPUManagerPolicy,
		},
	}

	nodeName, _ := c.kubeUtil.GetNodename(ctx)

	return workloadmeta.CollectorEvent{
		Type:   workloadmeta.EventTypeSet,
		Source: workloadmeta.SourceNodeOrchestrator,
		Entity: &workloadmeta.Kubelet{
			EntityID: workloadmeta.EntityID{
				ID:   workloadmeta.KubeletID,
				Kind: workloadmeta.KindKubelet,
			},
			EntityMeta: workloadmeta.EntityMeta{
				Name: workloadmeta.KubeletName,
			},
			ConfigDocument: wmetaConfigDocument,
			RawConfig:      rawKubeletConfig,
			NodeName:       nodeName,
		},
	}, nil
}

func (c *collector) pullFromKubelet(ctx context.Context) error {
	events := []workloadmeta.CollectorEvent{}

	podList, err := c.kubeUtil.GetLocalPodListWithMetadata(ctx)
	if err != nil {
		return err
	}

	// Pull the kubelet config every kubeletConfigExpireFreq
	// This needs to be before the pod list
	if time.Since(c.kubeletConfigLastExpire) > kubeletConfigExpireFreq {
		configEvent, err := c.pullKubeletConfig(ctx)
		if err == nil {
			events = append(events, configEvent)
			// only update last expiry if the config was successfully retrieved
			c.kubeletConfigLastExpire = time.Now()
		}
	}

	if podList == nil {
		c.store.Notify(events)
		return nil
	}

	events = append(events, util.ParseKubeletPods(podList.Items, c.collectEphemeralContainers, c.store)...)

	// Collect the IDs of pods and containers returned by this pull, and unset
	// those that were present in the previous pull but are gone now.
	podUIDs := make(map[string]struct{}, len(podList.Items))
	containerIDs := make(map[string]struct{})
	for _, pod := range podList.Items {
		if pod.Metadata.UID != "" {
			podUIDs[pod.Metadata.UID] = struct{}{}
		}
		for _, container := range pod.Status.GetAllContainers() {
			if container.ID != "" {
				containerIDs[container.ID] = struct{}{}
			}
		}
	}

	expireEvents := c.eventsForGoneEntities(podUIDs, containerIDs)
	events = append(events, expireEvents...)

	// Report expired pod count. This is needed by the Kubelet check
	events = append(events, eventForKubeletMetrics(podList.ExpiredCount))

	c.store.Notify(events)

	return nil
}

// eventsForGoneEntities returns Unset events for the pods and containers that
// were in the previous pull but are missing from the given IDs, and records
// the given IDs as the new previous pull. It is only called after a successful
// pod list fetch, so a failed poll never unsets anything.
func (c *collector) eventsForGoneEntities(podUIDs, containerIDs map[string]struct{}) []workloadmeta.CollectorEvent {
	var expiredPodUIDs []string
	for uid := range c.previousPodUIDs {
		if _, found := podUIDs[uid]; !found {
			expiredPodUIDs = append(expiredPodUIDs, uid)
		}
	}

	var expiredContainerIDs []string
	for containerID := range c.previousContainerIDs {
		if _, found := containerIDs[containerID]; !found {
			expiredContainerIDs = append(expiredContainerIDs, containerID)
		}
	}

	c.previousPodUIDs = podUIDs
	c.previousContainerIDs = containerIDs

	events := append(parseExpiredPods(expiredPodUIDs), parseExpiredContainers(expiredContainerIDs)...)

	return events
}

func parseExpiredPods(expiredPodUIDs []string) []workloadmeta.CollectorEvent {
	events := make([]workloadmeta.CollectorEvent, 0, len(expiredPodUIDs))

	for _, uid := range expiredPodUIDs {
		entity := &workloadmeta.KubernetesPod{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindKubernetesPod,
				ID:   uid,
			},
			FinishedAt: time.Now(),
		}

		events = append(events, workloadmeta.CollectorEvent{
			Source: workloadmeta.SourceNodeOrchestrator,
			Type:   workloadmeta.EventTypeUnset,
			Entity: entity,
		})
	}

	return events
}

func parseExpiredContainers(expiredContainerIDs []string) []workloadmeta.CollectorEvent {
	events := make([]workloadmeta.CollectorEvent, 0, len(expiredContainerIDs))

	for _, containerID := range expiredContainerIDs {
		// Split the container ID to get just the ID part (remove runtime prefix like "docker://")
		_, id := containers.SplitEntityName(containerID)

		entity := &workloadmeta.Container{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindContainer,
				ID:   id,
			},
		}

		events = append(events, workloadmeta.CollectorEvent{
			Source: workloadmeta.SourceNodeOrchestrator,
			Type:   workloadmeta.EventTypeUnset,
			Entity: entity,
		})
	}

	return events
}

func (c *collector) GetID() string {
	return c.id
}

func (c *collector) GetTargetCatalog() workloadmeta.AgentType {
	return c.catalog
}

func eventForKubeletMetrics(expiredPodCount int) workloadmeta.CollectorEvent {
	kubeletMetrics := &workloadmeta.KubeletMetrics{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubeletMetrics,
			ID:   workloadmeta.KubeletMetricsID,
		},
		ExpiredPodCount: expiredPodCount,
	}

	return workloadmeta.CollectorEvent{
		Type:   workloadmeta.EventTypeSet,
		Entity: kubeletMetrics,
	}
}
