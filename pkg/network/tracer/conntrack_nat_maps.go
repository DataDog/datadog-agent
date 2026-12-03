// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package tracer

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/cilium/ebpf"

	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
)

// conntrackNUMAMaxNodes is the most NUMA nodes the per-node conntrack maps support: the BPF lookup has this many
// steps. It matches CONNTRACK_NUMA_MAX_NODES in pkg/network/ebpf/c/conntrack/numa.h.
const conntrackNUMAMaxNodes = 4

// conntrackNUMAMinNodes is the fewest NUMA nodes with CPUs for the per-node maps. Tests lower it to 1, so single-node
// test VMs exercise the per-node maps with one node map.
var conntrackNUMAMinNodes = 2

// natMap is one map of NAT translations, keyed by a connection's tuple, with the other direction as the value
type natMap interface {
	Lookup(key, valueOut *netebpf.ConntrackTuple) error
	Delete(key *netebpf.ConntrackTuple) error
}

// natMaps is where the eBPF conntracker keeps its NAT translations: one map, or one per NUMA node. Both directions of
// a connection are written by the same BPF program on the same CPU, so they are in the same map. A connection can have
// entries in more than one node map when its tuple is reused before the first connection's entries are deleted. The
// per-node maps stamp each value's X_pad with a coarse insert time, and lookups return the newest entry, as the BPF
// lookup does (conntrack_numa_find); the single map's values have stamp 0.
type natMaps []natMap

// stampNewer says whether insert stamp a is later than b, allowing for wrapping, as conntrack_numa_newer does
func stampNewer(a, b uint32) bool {
	return int32(a-b) > 0
}

// lookup finds key's newest translation in the maps; on a tie, the first map's
func (ms natMaps) lookup(key, valueOut *netebpf.ConntrackTuple) error {
	found := false
	var v netebpf.ConntrackTuple
	for _, m := range ms {
		err := m.Lookup(key, &v)
		if err != nil {
			if !errors.Is(err, ebpf.ErrKeyNotExist) {
				return err
			}
			continue
		}
		if !found || stampNewer(v.X_pad, valueOut.X_pad) {
			*valueOut = v
			found = true
		}
	}
	if !found {
		return ebpf.ErrKeyNotExist
	}
	return nil
}

// deleteResult says what deleteTranslation found and deleted
type deleteResult struct {
	// found is true if key was in at least one map
	found bool
	// deleted counts the entries deleted, both directions included
	deleted int
	// errs holds the errors other than ErrKeyNotExist
	errs []error
}

// deleteTranslation deletes key from every map holding it, along with the other direction of the connection from the
// same map. scratch receives the other direction.
func (ms natMaps) deleteTranslation(key, scratch *netebpf.ConntrackTuple) deleteResult {
	var res deleteResult
	del := func(m natMap, k *netebpf.ConntrackTuple) {
		if err := m.Delete(k); err == nil {
			res.deleted++
		} else if !errors.Is(err, ebpf.ErrKeyNotExist) {
			res.errs = append(res.errs, err)
		}
	}
	for _, m := range ms {
		err := m.Lookup(key, scratch)
		if err != nil {
			if !errors.Is(err, ebpf.ErrKeyNotExist) {
				res.errs = append(res.errs, err)
			}
			continue
		}
		res.found = true
		del(m, key)
		// the other direction's key is the value, without its insert stamp; copy it, since it is overwritten by the next
		// lookup
		other := *scratch
		other.X_pad = 0
		del(m, &other)
	}
	return res
}

// errNUMADetection wraps failures to find the host's NUMA nodes, as opposed to a host whose nodes don't suit the
// per-node maps
var errNUMADetection = errors.New("could not list NUMA nodes")

// numaNodesWithCPUs returns the IDs of the NUMA nodes that have CPUs, from the first of the sysfs roots that lists
// them. Nodes without CPUs, such as memory-only CXL nodes, never run the conntrack probes, so they get no map.
//
// Callers pass the host's sysfs (kernel.HostSys()) first, then /sys: the device tree isn't namespaced, so a container's
// own /sys has the host's nodes, while a deployment's HOST_SYS mount can hold only part of the host's sysfs, such as
// /host/sys/fs/cgroup in the Helm chart.
func numaNodesWithCPUs(sysRoots ...string) ([]int, error) {
	var errs []error
	for _, root := range slices.Compact(slices.Clone(sysRoots)) {
		path := filepath.Join(root, "devices", "system", "node", "has_cpu")
		content, err := os.ReadFile(path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		nodes, err := parseNodeList(strings.TrimSpace(string(content)))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", path, err))
			continue
		}
		return nodes, nil
	}
	if len(errs) == 0 {
		errs = append(errs, errors.New("no sysfs root"))
	}
	return nil, fmt.Errorf("%w: %w", errNUMADetection, errors.Join(errs...))
}

// parseNodeList parses the kernel's list format for node and CPU masks, such as "0", "0-1" or "0,2-3"
func parseNodeList(s string) ([]int, error) {
	if s == "" {
		return nil, errors.New("empty node list")
	}
	var nodes []int
	for part := range strings.SplitSeq(s, ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		first, err := strconv.Atoi(lo)
		if err != nil || first < 0 {
			return nil, fmt.Errorf("invalid node list %q", s)
		}
		last := first
		if isRange {
			if last, err = strconv.Atoi(hi); err != nil || last < first {
				return nil, fmt.Errorf("invalid node list %q", s)
			}
		}
		for n := first; n <= last; n++ {
			nodes = append(nodes, n)
		}
	}
	slices.Sort(nodes)
	return slices.Compact(nodes), nil
}

// numaMapLayout is the shape of the per-node maps
type numaMapLayout struct {
	// nodes are the node IDs that get a map. The outer map is indexed by node ID, so it has nodes[len-1]+1 slots.
	nodes []int
	// perNode is each node map's max entries
	perNode uint32
}

// outerSize is the number of slots in the outer map
func (l numaMapLayout) outerSize() uint32 {
	return uint32(l.nodes[len(l.nodes)-1] + 1)
}

// planNUMAMaps decides whether the conntracker uses per-node maps, and how they are sized. It returns an error, and
// the conntracker keeps its single map, if the host has one node, too many, or node IDs too large for the BPF lookup.
//
// Each node map gets maxStateSize divided by the node count, rounded up, so the total memory and capacity match the
// single map's. The probes run in softirq on the CPU that processes the packet, and RSS spreads flows over queues and
// so over nodes, so entries split across the node maps roughly evenly. A host whose packet processing is pinned to one
// node fills that node's map at 1/n of the single map's capacity, and evicts earlier; give it a larger
// conntrack_max_state_size, or leave this off.
func planNUMAMaps(nodes []int, maxStateSize int) (numaMapLayout, error) {
	if len(nodes) < conntrackNUMAMinNodes || len(nodes) == 0 {
		return numaMapLayout{}, fmt.Errorf("%d NUMA node(s) with CPUs, per-node maps need at least %d", len(nodes), conntrackNUMAMinNodes)
	}
	if maxStateSize <= 0 {
		return numaMapLayout{}, fmt.Errorf("invalid conntrack max state size %d", maxStateSize)
	}
	l := numaMapLayout{nodes: nodes}
	if l.outerSize() > conntrackNUMAMaxNodes {
		return numaMapLayout{}, fmt.Errorf("NUMA node IDs %v exceed the supported %d", nodes, conntrackNUMAMaxNodes)
	}
	n := len(nodes)
	l.perNode = uint32((maxStateSize + n - 1) / n)
	return l, nil
}
