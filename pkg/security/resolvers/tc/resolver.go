// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package tc holds tc related files
package tc

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"

	"github.com/DataDog/datadog-go/v5/statsd"
	manager "github.com/DataDog/ebpf-manager"
	"github.com/hashicorp/go-multierror"
	"github.com/vishvananda/netlink"
	"go.uber.org/atomic"

	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/security/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	"github.com/DataDog/datadog-agent/pkg/security/probe/config"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

// ProgramKey is used to uniquely identify a tc program. It must hold exactly the fields that make
// up the probe identification pair of the eBPF manager: keying on anything else (the device name
// for instance, which changes when a veth is renamed by the container runtime) makes us clone a
// program that the manager already knows about, and the clone is rejected.
type ProgramKey struct {
	UID              string
	FuncName         string
	IfIndex          uint32
	NetNS            uint32
	NetworkDirection manager.TrafficType
}

// Key return an identifier
func (t *ProgramKey) Key() string {
	return t.UID + "_" + t.FuncName + "_" + strconv.FormatUint(uint64(t.IfIndex), 10) + "_" + strconv.FormatUint(uint64(t.NetNS), 10)
}

// programEntry holds a TC program entry
// we keep track of the program ID in addition to the probe itself
// in case the probe is removed from the manager, or reset, to be
// able to clean up ddebpf mappings
type programEntry struct {
	programID  uint32
	probe      *manager.Probe
	deviceName string
	attachMode manager.TCAttachMode
}

// Resolver defines a TC resolver
type Resolver struct {
	sync.RWMutex
	// probesLock serializes the changes to the TC programs of the manager with the activation of its probes. It is
	// taken after the locks of the network namespace resolver, and before the RWMutex.
	probesLock sync.Mutex
	config     *config.Config
	attachMode manager.TCAttachMode
	programs   map[ProgramKey]programEntry
	staleLinks atomic.Int64
	// resolveLinkLayout resolves the layout of the packets of a device, and is only replaced by tests
	resolveLinkLayout func(device model.NetDevice, netnsHandle *os.File) (linkLayout, error)
}

// NewResolver returns a TC resolver, whose attach mode is read once from a config already checked against the kernel
func NewResolver(config *config.Config) *Resolver {
	attachMode := manager.TCAttachModeLegacy
	if config.NetworkTCXEnabled {
		attachMode = manager.TCAttachModeTCX
	}

	return &Resolver{
		config:            config,
		attachMode:        attachMode,
		programs:          make(map[ProgramKey]programEntry),
		resolveLinkLayout: resolveLinkLayout,
	}
}

// AttachMode returns how the classifiers are attached to their devices
func (tcr *Resolver) AttachMode() manager.TCAttachMode {
	return tcr.attachMode
}

// SendTCProgramsStats sends TC programs stats
func (tcr *Resolver) SendTCProgramsStats(statsdClient statsd.ClientInterface) {
	tcr.RLock()
	defer tcr.RUnlock()

	counts := make(map[manager.TCAttachMode]int)
	for _, entry := range tcr.programs {
		counts[entry.attachMode]++
	}

	for mode, count := range counts {
		_ = statsdClient.Gauge(metrics.MetricTCProgram, float64(count), []string{"attach_mode:" + mode.String()}, 1.0)
	}
	tcr.sendStaleLinksStats(statsdClient)
}

// FilterPriority returns the priority of the filters of the classifiers
func (tcr *Resolver) FilterPriority() uint16 {
	// the eBPF manager falls back to its default priority when none is provided
	if tcr.config.NetworkClassifierPriority == 0 {
		return manager.DefaultTCFilterPriority
	}
	return tcr.config.NetworkClassifierPriority
}

// Directions returns the directions of the hooks the classifiers are attached to
func (tcr *Resolver) Directions() []manager.TrafficType {
	var directions []manager.TrafficType
	for _, tcProbe := range probes.GetTCProbes(tcr.config.NetworkIngressEnabled, tcr.config.NetworkRawPacketEnabled) {
		if !slices.Contains(directions, tcProbe.NetworkDirection) {
			directions = append(directions, tcProbe.NetworkDirection)
		}
	}
	return directions
}

// ProgramIDs returns the IDs of the classifiers attached in the provided network namespace
func (tcr *Resolver) ProgramIDs(netns uint32) map[uint32]struct{} {
	tcr.RLock()
	defer tcr.RUnlock()

	ids := make(map[uint32]struct{})
	for key, entry := range tcr.programs {
		// 0 is an unknown ID, which would also match every filter whose ID the kernel doesn't report
		if key.NetNS == netns && entry.programID != 0 {
			ids[entry.programID] = struct{}{}
		}
	}
	return ids
}

// FreezePrograms returns the selector of the TC programs that are running, and keeps TC programs from being added or
// removed until the returned function is called. Probes activated in between can't fail on a program that is gone, nor
// detach one they weren't asked to keep.
func (tcr *Resolver) FreezePrograms() (manager.ProbesSelector, func()) {
	tcr.probesLock.Lock()
	return tcr.selectTCProbes(), tcr.probesLock.Unlock
}

// selectTCProbes selects the TC probes that are running. The caller must hold probesLock.
func (tcr *Resolver) selectTCProbes() manager.ProbesSelector {
	tcr.RLock()
	defer tcr.RUnlock()

	var activatedProbes manager.BestEffort
	for _, entry := range tcr.programs {
		if entry.probe.IsRunning() {
			activatedProbes.Selectors = append(activatedProbes.Selectors, &manager.ProbeSelector{
				ProbeIdentificationPair: entry.probe.ProbeIdentificationPair,
			})
		}
	}
	return &activatedProbes
}

// programKey returns the key of the program of the provided TC probe on the provided device
func programKey(tcProbe *manager.Probe, device model.NetDevice) ProgramKey {
	return ProgramKey{
		UID:              tcProbe.UID,
		FuncName:         tcProbe.EBPFFuncName,
		IfIndex:          device.IfIndex,
		NetNS:            device.NetNS,
		NetworkDirection: tcProbe.NetworkDirection,
	}
}

// hasMissingProgram returns true if at least one of the provided TC probes isn't attached to the provided device
func (tcr *Resolver) hasMissingProgram(device model.NetDevice, tcProbes []*manager.Probe) bool {
	tcr.RLock()
	defer tcr.RUnlock()

	return slices.ContainsFunc(tcProbes, func(tcProbe *manager.Probe) bool {
		_, ok := tcr.programs[programKey(tcProbe, device)]
		return !ok
	})
}

// SetupNewTCClassifierWithNetNSHandle creates and attaches TC probes on the provided device. WARNING: this function
// will not close the provided netns handle, so the caller of this function needs to take care of it.
func (tcr *Resolver) SetupNewTCClassifierWithNetNSHandle(device model.NetDevice, netnsHandle *os.File, m *manager.Manager) error {
	tcProbes := probes.GetTCProbes(tcr.config.NetworkIngressEnabled, tcr.config.NetworkRawPacketEnabled)

	var (
		layout         linkLayout
		layoutResolved bool
	)
	// the link type requires a netlink request in the network namespace of the device, so it is resolved before
	// locking the resolver, and only when at least one program has to be cloned
	if tcr.hasMissingProgram(device, tcProbes) {
		var err error
		if layout, err = tcr.resolveLinkLayout(device, netnsHandle); err != nil {
			// return now since we won't be able to attach anything at all
			return err
		}
		layoutResolved = true
	}

	tcr.probesLock.Lock()
	defer tcr.probesLock.Unlock()
	tcr.Lock()
	defer tcr.Unlock()

	var (
		combinedErr         multierror.Error
		staleFiltersChecked bool
	)
	for _, tcProbe := range tcProbes {
		// make sure we're not overriding an existing network probe
		progKey := programKey(tcProbe, device)
		// skip if probe already attached, but keep track of the latest name of the interface
		if entry, ok := tcr.programs[progKey]; ok {
			if entry.deviceName != device.Name {
				entry.deviceName = device.Name
				tcr.programs[progKey] = entry
			}
			continue
		}

		newProbe := tcProbe.Copy()
		newProbe.CopyProgram = true
		newProbe.UID = progKey.Key()

		newProbe.IfIndex = int(device.IfIndex)
		newProbe.IfIndexNetns = uint64(netnsHandle.Fd())
		newProbe.IfIndexNetnsID = device.NetNS
		newProbe.KeepProgramSpec = false
		tcr.setAttachPoint(newProbe)

		if !layoutResolved {
			// the programs of the device were removed since they were checked: resolve the link type now
			var err error
			if layout, err = tcr.resolveLinkLayout(device, netnsHandle); err != nil {
				// return now since we won't be able to attach anything at all
				return err
			}
			layoutResolved = true
		}

		constantEditors := []manager.ConstantEditor{
			{
				Name:  "netns",
				Value: uint64(device.NetNS),
			},
			{
				Name:  "tc_l3_device",
				Value: utils.BoolTouint64(layout.isL3(tcProbe.NetworkDirection)),
			},
		}

		if err := m.CloneProgram(probes.SecurityAgentUID, newProbe, constantEditors, nil); err != nil {
			linkNotFoundErr := &netlink.LinkNotFoundError{}
			if errors.As(err, linkNotFoundErr) {
				// return now since we won't be able to attach anything at all
				return err
			}
			_ = multierror.Append(&combinedErr, fmt.Errorf("couldn't clone %s: %w", tcProbe.ProbeIdentificationPair, err))
		} else {
			entry := programEntry{
				programID:  newProbe.ID(),
				probe:      newProbe,
				deviceName: device.Name,
				attachMode: newProbe.TCAttachMode,
			}

			tcr.programs[progKey] = entry

			// do not use dynamic program name here, it explodes cardinality
			ddebpf.AddProgramNameMapping(entry.programID, entry.probe.EBPFFuncName, "cws")

			// the eBPF manager only removes the filters of dead agents on legacy attaches
			if tcr.attachMode == manager.TCAttachModeTCX && !staleFiltersChecked {
				staleFiltersChecked = true
				if err := removeStaleLegacyFilters(device, netnsHandle, m); err != nil {
					seclog.Warnf("couldn't remove the stale legacy filters of %+v: %v", device, err)
				}
			}
		}
	}
	return combinedErr.ErrorOrNil()
}

// setAttachPoint sets where a clone is attached on its device
func (tcr *Resolver) setAttachPoint(probe *manager.Probe) {
	probe.TCAttachMode = tcr.attachMode
	if tcr.attachMode == manager.TCAttachModeTCX {
		// as with legacy filters sharing a priority, the clone attached last runs first: raw packet, in both modes
		probe.TCXAnchor = manager.TCXAnchorHead
		return
	}

	probe.TCFilterPrio = tcr.config.NetworkClassifierPriority
	if slices.Contains(probes.RawPacketTCProgram, probe.EBPFFuncName) {
		probe.TCFilterHandle = netlink.MakeHandle(0, tcr.config.RawNetworkClassifierHandle)
	} else {
		probe.TCFilterHandle = netlink.MakeHandle(0, tcr.config.NetworkClassifierHandle)
	}
}

// AddProgramNameMappings registers the TC programs in the eBPF telemetry again, after the mappings of the module were
// cleared
func (tcr *Resolver) AddProgramNameMappings() {
	tcr.RLock()
	defer tcr.RUnlock()

	for _, entry := range tcr.programs {
		ddebpf.AddProgramNameMapping(entry.programID, entry.probe.EBPFFuncName, "cws")
	}
}

// detachHook detaches and deletes a TC hook from the resolver, needs to be called with probesLock and the lock held
func (tcr *Resolver) detachHook(tcKey ProgramKey, entry programEntry, m *manager.Manager) {
	if err := m.DetachHook(entry.probe.ProbeIdentificationPair); err != nil {
		// fall through and clean up our local state below if the ebpf-manager has already stopped
		if !errors.Is(err, manager.ErrManagerNotInitialized) {
			seclog.Errorf("couldn't detach TC classifier %s: %v", entry.probe.ProbeIdentificationPair, err)
			return
		}
	}

	// only remove the program mapping if the ebpf-manager successfully detached the eBPF program
	// otherwise SetupNewTCClassifierWithNetNSHandle might try to recreate the probe when it already exists
	// from the ebpf-manager PoV.
	// TODO(yoanngh): fix this ebpf-manager/tc resolver desync
	ddebpf.RemoveProgramID(entry.programID, "cws")
	delete(tcr.programs, tcKey)
}

// CleanupNetworkNamespace removes the TC programs of the provided network namespace, along with the other references
// the manager holds on that namespace
func (tcr *Resolver) CleanupNetworkNamespace(namespaceID uint32, m *manager.Manager) {
	tcr.probesLock.Lock()
	defer tcr.probesLock.Unlock()

	_ = m.CleanupNetworkNamespace(namespaceID)

	tcr.Lock()
	defer tcr.Unlock()

	for tcKey, entry := range tcr.programs {
		if tcKey.NetNS == namespaceID {
			ddebpf.RemoveProgramID(entry.programID, "cws")
			delete(tcr.programs, tcKey)
		}
	}
}

// FlushInactiveProbes detaches and deletes inactive probes. This function returns a map containing the count of active
// probes per network namespace, only counting the probes of the interfaces for which keepsNetNS returns true.
func (tcr *Resolver) FlushInactiveProbes(m *manager.Manager, keepsNetNS func(netlink.Link) bool) map[uint32]int {
	tcr.probesLock.Lock()
	defer tcr.probesLock.Unlock()
	tcr.Lock()
	defer tcr.Unlock()

	probesCount := make(map[uint32]int)
	for tcKey, entry := range tcr.programs {
		if !entry.probe.IsTCFilterActive() {
			tcr.detachInactiveHook(tcKey, entry, m)
		} else if link, err := entry.probe.ResolveLink(); err == nil && keepsNetNS(link) {
			probesCount[tcKey.NetNS]++
		}
	}

	return probesCount
}

// ResolveNetworkDeviceIfName resolves network device name
func (tcr *Resolver) ResolveNetworkDeviceIfName(ifIndex, netNS uint32) (string, bool) {
	tcr.RLock()
	defer tcr.RUnlock()

	for key, entry := range tcr.programs {
		if key.IfIndex == ifIndex && key.NetNS == netNS {
			return entry.deviceName, true
		}
	}

	return "", false
}
