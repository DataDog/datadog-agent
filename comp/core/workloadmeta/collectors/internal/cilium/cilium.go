// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubelet

package cilium

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"time"

	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core/config"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	dderrors "github.com/DataDog/datadog-agent/pkg/errors"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	collectorID   = "cilium"
	componentName = "workloadmeta-cilium"

	ciliumAPITimeout = 10 * time.Second
)

// collector sets the Cilium security identity of the pods of this node, as
// read from the local Cilium agent.
type collector struct {
	id           string
	catalog      workloadmeta.AgentType
	store        workloadmeta.Component
	enabled      bool
	socketPath   string
	pullInterval time.Duration

	cilium *client

	// seen are the pods with an entity from this collector, each with the
	// identity last emitted for it, so that an unchanged pod does not churn
	// the tagger and every downstream event consumer.
	seen map[workloadmeta.EntityID]string
}

// NewCollector returns a CollectorProvider for the Cilium collector.
func NewCollector(cfg config.Component) (workloadmeta.CollectorProvider, error) {
	return workloadmeta.CollectorProvider{Collector: newCollector(cfg)}, nil
}

// GetFxOptions returns the FX framework options for the collector.
func GetFxOptions() fx.Option {
	return fx.Provide(NewCollector)
}

func newCollector(cfg config.Component) *collector {
	return &collector{
		id:           collectorID,
		catalog:      workloadmeta.NodeAgent,
		enabled:      cfg.GetBool("cni.enabled"),
		socketPath:   cfg.GetString("cni.cilium.api_socket_path"),
		pullInterval: time.Duration(cfg.GetInt("cni.cilium.identity_pull_interval")) * time.Second,
		seen:         make(map[workloadmeta.EntityID]string),
	}
}

// Start sets up the collector if CNI telemetry is enabled on Kubernetes.
// Whether Cilium runs on this node is only known from its socket, which the
// pulls look for: Cilium can start after the Agent.
func (c *collector) Start(_ context.Context, store workloadmeta.Component) error {
	if !c.enabled {
		return dderrors.NewDisabled(componentName, "CNI telemetry is disabled")
	}
	if !env.IsFeaturePresent(env.Kubernetes) {
		return dderrors.NewDisabled(componentName, "Agent is not running on Kubernetes")
	}

	c.store = store
	c.cilium = newClient(c.socketPath, ciliumAPITimeout)
	return nil
}

// Pull reads the local Cilium agent and updates the identity of the node's
// pods. It does nothing while the Cilium agent socket does not exist, which
// is the case on a node Cilium does not run on.
func (c *collector) Pull(ctx context.Context) error {
	if _, err := os.Stat(c.socketPath); errors.Is(err, fs.ErrNotExist) {
		log.Debugf("No Cilium agent socket at %s, not setting Cilium identities", c.socketPath)
		return nil
	}

	s, err := c.cilium.fetchSnapshot(ctx)
	if err != nil {
		return fmt.Errorf("reading the Cilium agent API: %w", err)
	}
	c.store.Notify(c.events(c.endpointPods(s)))
	return nil
}

// endpointPod is a local endpoint matched to a Kubernetes pod.
type endpointPod struct {
	identity identityID
	pod      *workloadmeta.KubernetesPod
}

// endpointPods matches the local endpoints to pods: the ipcache gives the pod
// name of an endpoint IP, and the pod must still have that IP, which guards
// against a pod IP being reused by another pod.
func (c *collector) endpointPods(s snapshot) []endpointPod {
	podByIP := make(map[string]ipMetadata, len(s.ips))
	for _, e := range s.ips {
		if e.Metadata.Name != "" {
			podByIP[e.CIDR] = e.Metadata
		}
	}

	var pods []endpointPod
	for _, e := range s.endpoints {
		for _, addr := range e.Status.Networking.Addressing {
			pod := c.podWithIP(podByIP, addr.IPv4, "/32")
			if pod == nil {
				pod = c.podWithIP(podByIP, addr.IPv6, "/128")
			}
			if pod != nil {
				pods = append(pods, endpointPod{identity: e.Status.Identity.ID, pod: pod})
				break
			}
		}
	}
	return pods
}

// podWithIP returns the pod the ipcache maps ip/prefix to, or nil when there
// is none, when it is not in the store, or when it runs on the host network,
// whose IP is the node's and so identifies no pod.
//
// For an IPv4 match the store must agree that the pod holds ip, which guards
// against an ipcache entry left over from a pod that has since been replaced
// at that address. No such check is possible for IPv6: workloadmeta keeps a
// single pod IP, the IPv4 one on a dual-stack cluster, so the ipcache, which
// Cilium keeps current, is trusted for /128 matches.
func (c *collector) podWithIP(podByIP map[string]ipMetadata, ip, prefix string) *workloadmeta.KubernetesPod {
	if ip == "" {
		return nil
	}
	md, ok := podByIP[ip+prefix]
	if !ok {
		return nil
	}
	pod, err := c.store.GetKubernetesPodByName(md.Name, md.Namespace)
	if err != nil || pod.HostNetwork {
		return nil
	}
	if prefix == "/32" && pod.IP != ip {
		return nil
	}
	return pod
}

// events sets the identity of the matched pods, and unsets it for the pods
// this collector no longer sees.
func (c *collector) events(pods []endpointPod) []workloadmeta.CollectorEvent {
	events := make([]workloadmeta.CollectorEvent, 0, len(pods)+len(c.seen))
	seen := make(map[workloadmeta.EntityID]string, len(pods))
	for _, p := range pods {
		identity := strconv.FormatInt(int64(p.identity), 10)
		entityID := p.pod.EntityID
		seen[entityID] = identity
		if previous, ok := c.seen[entityID]; ok && previous == identity {
			continue // unchanged since the last pull
		}
		events = append(events, workloadmeta.CollectorEvent{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceCilium,
			Entity: &workloadmeta.KubernetesPod{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      p.pod.Name,
					Namespace: p.pod.Namespace,
				},
				CiliumIdentity: identity,
			},
		})
	}

	for entityID := range c.seen {
		if _, ok := seen[entityID]; !ok {
			events = append(events, workloadmeta.CollectorEvent{
				Type:   workloadmeta.EventTypeUnset,
				Source: workloadmeta.SourceCilium,
				Entity: &workloadmeta.KubernetesPod{EntityID: entityID},
			})
		}
	}
	c.seen = seen
	return events
}

// GetPullInterval returns how often the collector polls the Cilium agent.
func (c *collector) GetPullInterval() time.Duration {
	return c.pullInterval
}

// GetID returns the collector ID.
func (c *collector) GetID() string {
	return c.id
}

// GetTargetCatalog returns the agents the collector runs in.
func (c *collector) GetTargetCatalog() workloadmeta.AgentType {
	return c.catalog
}
