// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package dogtelextensionimpl

import (
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
)

// containerIndexTTL bounds how stale the address index gets.
const containerIndexTTL = 10 * time.Second

// ContainerForEndpoint implements dogtelextension.Component.
func (e *dogtelExtension) ContainerForEndpoint(ep netip.AddrPort) (string, bool) {
	if e.workloadmeta == nil {
		return "", false
	}
	e.containersOnce.Do(func() { e.containers = newContainerIndex(e.workloadmeta) })
	return e.containers.lookup(ep)
}

// ContainerTags implements dogtelextension.Component.
func (e *dogtelExtension) ContainerTags(containerID string) []string {
	if e.tagger == nil {
		return nil
	}
	tags, err := e.tagger.Tag(types.NewEntityID(types.ContainerID, containerID), types.HighCardinality)
	if err != nil {
		return nil
	}
	return tags
}

// containerIndex maps local addresses to the containers that own them, from workloadmeta:
// pod IPs and container network IPs. Host-network pods share the node's IP, and the cluster
// reuses the IPs of completed pods, which workloadmeta keeps listing, so neither is indexed.
type containerIndex struct {
	wmeta workloadmeta.Component
	now   func() time.Time

	mu      sync.Mutex
	builtAt time.Time
	byAddr  map[netip.Addr][]addrOwner
}

type addrOwner struct {
	containerID string
	ports       []int // declared container ports
}

func newContainerIndex(wmeta workloadmeta.Component) *containerIndex {
	return &containerIndex{wmeta: wmeta, now: time.Now}
}

// lookup returns the container that owns a local endpoint. A pod's containers share its IP,
// so in a pod with several, the endpoint's port must be one container's declared port.
func (x *containerIndex) lookup(ep netip.AddrPort) (string, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.byAddr == nil || x.now().Sub(x.builtAt) >= containerIndexTTL {
		x.rebuild()
	}
	owners := x.byAddr[ep.Addr().Unmap()]
	if len(owners) == 1 {
		return owners[0].containerID, true
	}
	var found string
	for _, o := range owners {
		if slices.Contains(o.ports, int(ep.Port())) {
			if found != "" {
				return "", false
			}
			found = o.containerID
		}
	}
	return found, found != ""
}

func (x *containerIndex) rebuild() {
	byAddr := make(map[netip.Addr][]addrOwner)
	for _, pod := range x.wmeta.ListKubernetesPods() {
		addr, err := netip.ParseAddr(pod.IP)
		if pod.HostNetwork || pod.Phase == "Succeeded" || pod.Phase == "Failed" || err != nil {
			continue
		}
		for _, c := range pod.Containers {
			if c.ID != "" {
				byAddr[addr] = append(byAddr[addr], addrOwner{containerID: c.ID, ports: x.declaredPorts(c.ID)})
			}
		}
	}
	for _, c := range x.wmeta.ListContainers() {
		if c.Owner != nil && c.Owner.Kind == workloadmeta.KindKubernetesPod {
			continue // indexed by its pod's IP
		}
		for _, ip := range c.NetworkIPs {
			if addr, err := netip.ParseAddr(ip); err == nil {
				byAddr[addr] = append(byAddr[addr], addrOwner{containerID: c.ID, ports: containerPorts(c)})
			}
		}
	}
	x.byAddr, x.builtAt = byAddr, x.now()
}

func (x *containerIndex) declaredPorts(containerID string) []int {
	c, err := x.wmeta.GetContainer(containerID)
	if err != nil {
		return nil
	}
	return containerPorts(c)
}

func containerPorts(c *workloadmeta.Container) []int {
	ports := make([]int, 0, len(c.Ports))
	for _, p := range c.Ports {
		ports = append(ports, p.Port)
	}
	return ports
}
