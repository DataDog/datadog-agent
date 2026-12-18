// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package tc

import (
	"errors"
	"os"
	"regexp"
	"syscall"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"
	manager "github.com/DataDog/ebpf-manager"
	"github.com/vishvananda/netlink"

	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

// legacyFilterName matches the filter names of legacy attaches, such as
// classifier_egress_security_classifier_raw_packet_egress_2_4026531840_1234, and captures the pid of their agent
var legacyFilterName = regexp.MustCompile(`_security_classifier_(?:raw_packet_)?(?:ingress|egress)_[0-9]+_[0-9]+_([0-9]+)$`)

// removeStaleLegacyFilters removes the filters of every classifier, whatever the config enables, that legacy agents now
// gone left on a device: unlike legacy attaches, TCX ones leave them.
func removeStaleLegacyFilters(device model.NetDevice, netnsHandle *os.File, m *manager.Manager) error {
	ntl, err := m.GetNetlinkSocket(uint64(netnsHandle.Fd()), device.NetNS)
	if err != nil {
		return err
	}

	link := &netlink.Device{LinkAttrs: netlink.LinkAttrs{Index: int(device.IfIndex)}}
	var errs []error
	for _, parent := range []uint32{netlink.HANDLE_MIN_INGRESS, netlink.HANDLE_MIN_EGRESS} {
		filters, err := ntl.Sock.FilterList(link, parent)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, filter := range filters {
			if bpfFilter, ok := filter.(*netlink.BpfFilter); !ok || !isStaleLegacyFilter(bpfFilter.Name) {
				continue
			}
			if err := ntl.Sock.FilterDel(filter); err != nil && !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ENODEV) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// isStaleLegacyFilter returns true if a filter is named after a classifier, and the agent that attached it is gone
func isStaleLegacyFilter(name string) bool {
	match := legacyFilterName.FindStringSubmatch(name)
	if match == nil {
		return false
	}
	// as legacy attaches do, to avoid a CPU spike when many filters match
	time.Sleep(80 * time.Microsecond)
	// any other error, such as an unreadable procfs, keeps the filters of an agent that may still run
	_, err := os.Stat(kernel.HostProc(match[1]))
	return errors.Is(err, os.ErrNotExist)
}

// detachInactiveHook detaches an inactive entry, and counts its TCX link when it was stale. The TCX link of a deleted
// device reports ifindex 0, so a TCX entry whose link still reports one is stale: its device left the namespace of the
// entry. Needs to be called with probesLock and the lock held.
func (tcr *Resolver) detachInactiveHook(key ProgramKey, entry programEntry, m *manager.Manager) {
	if entry.attachMode == manager.TCAttachModeTCX {
		if ifIndex, err := entry.probe.TCXLinkIfIndex(); err == nil && ifIndex != 0 {
			tcr.staleLinks.Inc()
		}
	}
	tcr.detachHook(key, entry, m)
}

// DetachMovedDevice detaches the TCX entries of a device that moved to the namespace netNS, which only knows its
// ifindex in its previous namespace. The entries of other devices sharing that ifindex stay attached.
func (tcr *Resolver) DetachMovedDevice(ifIndex uint32, netNS uint32, m *manager.Manager) {
	if tcr.attachMode != manager.TCAttachModeTCX {
		return
	}

	tcr.probesLock.Lock()
	defer tcr.probesLock.Unlock()
	tcr.Lock()
	defer tcr.Unlock()

	for key, entry := range tcr.programs {
		if key.IfIndex == ifIndex && key.NetNS != netNS && !entry.probe.IsTCFilterActive() {
			tcr.detachInactiveHook(key, entry, m)
		}
	}
}

// AttachedIfIndexes returns the ifindexes of the devices of a namespace that hold at least one classifier
func (tcr *Resolver) AttachedIfIndexes(netNS uint32) map[uint32]struct{} {
	tcr.RLock()
	defer tcr.RUnlock()

	ifIndexes := make(map[uint32]struct{})
	for key := range tcr.programs {
		if key.NetNS == netNS {
			ifIndexes[key.IfIndex] = struct{}{}
		}
	}
	return ifIndexes
}

// sendStaleLinksStats flushes the count of stale TCX links
func (tcr *Resolver) sendStaleLinksStats(statsdClient statsd.ClientInterface) {
	if val := tcr.staleLinks.Swap(0); val > 0 {
		_ = statsdClient.Count(metrics.MetricTCStaleLinks, val, []string{}, 1.0)
	}
}
