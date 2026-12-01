// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"errors"
	"fmt"
	"unsafe"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/features"
	"golang.org/x/sys/unix"

	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/maps"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

// numaNodesOverride, when set by tests, replaces the host's NUMA nodes with CPUs, so single-node test VMs can lay out
// several node maps. numaAllocNode gives the node each node map is allocated on; tests allocate them all on node 0.
var (
	numaNodesOverride []int
	numaAllocNode     = func(node int) int { return node }
)

// conntrackNUMAMaps are the per-NUMA-node conntrack maps: an ARRAY_OF_MAPS indexed by node ID, holding an LRU hash per
// node allocated on that node's memory.
type conntrackNUMAMaps struct {
	outer *ebpf.Map
	// nodes are the node IDs with a map, in the order of nodeMaps
	nodes    []int
	nodeMaps []*maps.GenericMap[netebpf.ConntrackTuple, netebpf.ConntrackTuple]
}

// newConntrackNUMAMaps creates the per-node maps when the host and kernel support them. It returns an error when the
// conntracker should keep its single map.
func newConntrackNUMAMaps(maxStateSize int) (*conntrackNUMAMaps, error) {
	nodes := numaNodesOverride
	if nodes == nil {
		var err error
		if nodes, err = numaNodesWithCPUs(kernel.HostSys()); err != nil {
			return nil, fmt.Errorf("could not list NUMA nodes: %w", err)
		}
	}
	layout, err := planNUMAMaps(nodes, maxStateSize)
	if err != nil {
		return nil, err
	}
	if err := conntrackNUMAMapsSupported(); err != nil {
		return nil, err
	}

	tupleSize := uint32(unsafe.Sizeof(netebpf.ConntrackTuple{}))
	innerSpec := func(node int) *ebpf.MapSpec {
		return &ebpf.MapSpec{
			Name:       fmt.Sprintf("conntrack_n%d", node),
			Type:       ebpf.LRUHash,
			KeySize:    tupleSize,
			ValueSize:  tupleSize,
			MaxEntries: layout.perNode,
			// the kernel requires every inner map to have the template's flags; the node itself may differ
			Flags:    unix.BPF_F_NUMA_NODE,
			NumaNode: uint32(numaAllocNode(node)),
		}
	}

	nm := &conntrackNUMAMaps{nodes: layout.nodes}
	outer, err := ebpf.NewMap(&ebpf.MapSpec{
		Name:       string(probes.ConntrackNUMAMap),
		Type:       ebpf.ArrayOfMaps,
		KeySize:    4,
		ValueSize:  4,
		MaxEntries: layout.outerSize(),
		InnerMap:   innerSpec(layout.nodes[0]),
	})
	if err != nil {
		return nil, fmt.Errorf("could not create the outer conntrack map: %w", err)
	}
	nm.outer = outer

	for _, node := range layout.nodes {
		inner, err := ebpf.NewMap(innerSpec(node))
		if err != nil {
			nm.Close()
			return nil, fmt.Errorf("could not create the conntrack map for NUMA node %d: %w", node, err)
		}
		gm, err := maps.Map[netebpf.ConntrackTuple, netebpf.ConntrackTuple](inner)
		if err != nil {
			inner.Close()
			nm.Close()
			return nil, err
		}
		nm.nodeMaps = append(nm.nodeMaps, gm)
		if err := outer.Put(uint32(node), inner); err != nil {
			nm.Close()
			return nil, fmt.Errorf("could not add the conntrack map for NUMA node %d: %w", node, err)
		}
	}
	return nm, nil
}

// conntrackNUMAMapsSupported checks the kernel features the per-node maps use: ARRAY_OF_MAPS (4.12) with LRU hash
// inner maps, BPF_F_NUMA_NODE (4.14) and bpf_get_numa_node_id (4.10). The BPF side leaves the per-node code out
// before 4.14 (conntrack/numa.h), so this requires 4.14 too: RHEL 7's 3.10 backports map-in-map, and maps created
// there would go unused, with the single map left at one entry.
func conntrackNUMAMapsSupported() error {
	kv, err := kernel.HostVersion()
	if err != nil {
		return fmt.Errorf("could not get the kernel version: %w", err)
	}
	if kv < kernel.VersionCode(4, 14, 0) {
		return fmt.Errorf("kernel %s is older than 4.14", kv)
	}
	if err := features.HaveMapType(ebpf.ArrayOfMaps); err != nil {
		return fmt.Errorf("map-in-map unsupported: %w", err)
	}
	if err := features.HaveMapType(ebpf.LRUHash); err != nil {
		return fmt.Errorf("LRU hash maps unsupported: %w", err)
	}
	if err := features.HaveProgramHelper(ebpf.Kprobe, asm.FnGetNumaNodeId); err != nil {
		return fmt.Errorf("bpf_get_numa_node_id unsupported: %w", err)
	}
	return nil
}

// natMaps returns the node maps for lookups and deletes
func (nm *conntrackNUMAMaps) natMaps() natMaps {
	ms := make(natMaps, 0, len(nm.nodeMaps))
	for _, m := range nm.nodeMaps {
		ms = append(ms, m)
	}
	return ms
}

// configure makes the conntracker's programs write to the node maps instead of the conntrack map
func (nm *conntrackNUMAMaps) configure(opts *manager.Options) {
	opts.MapEditors[probes.ConntrackNUMAMap] = nm.outer
	opts.MapSpecEditors[probes.ConntrackNUMAMap] = manager.MapSpecEditor{
		Type:       ebpf.ArrayOfMaps,
		MaxEntries: nm.outer.MaxEntries(),
		EditorFlag: manager.EditType | manager.EditMaxEntries,
	}
	// unused alongside the node maps
	opts.MapSpecEditors[probes.ConntrackMap] = manager.MapSpecEditor{MaxEntries: 1, EditorFlag: manager.EditMaxEntries}
	setConntrackNUMAConstants(opts, nm.outer.MaxEntries(), nm.nodes)
}

// setConntrackNUMAConstants sets the constants conntrack/numa.h reads: the outer map's size, 0 to turn the per-node
// maps off, and the node IDs that have a map. The first is the fallback for CPUs whose node has none, and the startup
// dump is spread over them.
func setConntrackNUMAConstants(opts *manager.Options, slots uint32, nodes []int) {
	fallback := 0
	if len(nodes) > 0 {
		fallback = nodes[0]
	}
	opts.ConstantEditors = append(opts.ConstantEditors,
		manager.ConstantEditor{Name: "conntrack_numa_nodes", Value: uint64(slots)},
		manager.ConstantEditor{Name: "conntrack_numa_fallback_node", Value: uint64(fallback)},
		manager.ConstantEditor{Name: "conntrack_numa_populated", Value: uint64(len(nodes))},
	)
	for i := range conntrackNUMAMaxNodes {
		node := fallback
		if i < len(nodes) {
			node = nodes[i]
		}
		opts.ConstantEditors = append(opts.ConstantEditors, manager.ConstantEditor{Name: fmt.Sprintf("conntrack_numa_slot%d", i), Value: uint64(node)})
	}
}

// entries counts the entries of each node map, for the fill gauge. It iterates the maps, which costs a lookup per
// entry.
func (nm *conntrackNUMAMaps) entries() []int {
	counts := make([]int, len(nm.nodeMaps))
	for i, m := range nm.nodeMaps {
		var k, v netebpf.ConntrackTuple
		it := m.Map().Iterate()
		for it.Next(&k, &v) {
			counts[i]++
		}
	}
	return counts
}

// addNameMappings registers the node maps for map telemetry, which lists maps by ID; the outer map is registered with
// the manager's maps
func (nm *conntrackNUMAMaps) addNameMappings(module string) {
	for i, m := range nm.nodeMaps {
		ddebpf.AddNameMappingsForMap(m.Map(), fmt.Sprintf("conntrack_n%d", nm.nodes[i]), module)
	}
}

// Close closes the node maps and the outer map
func (nm *conntrackNUMAMaps) Close() {
	if nm == nil {
		return
	}
	var errs []error
	for _, m := range nm.nodeMaps {
		errs = append(errs, m.Map().Close())
	}
	if nm.outer != nil {
		errs = append(errs, nm.outer.Close())
	}
	_ = errors.Join(errs...)
}
