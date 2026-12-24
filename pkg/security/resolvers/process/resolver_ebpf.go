// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package process holds process related files
package process

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"
	manager "github.com/DataDog/ebpf-manager"
	lib "github.com/cilium/ebpf"
	"github.com/hashicorp/golang-lru/v2/simplelru"
	"github.com/shirou/gopsutil/v4/process"
	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/pkg/discovery/tracermetadata"
	tracermetadatamodel "github.com/DataDog/datadog-agent/pkg/discovery/tracermetadata/model"
	"github.com/DataDog/datadog-agent/pkg/security/ebpf"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	"github.com/DataDog/datadog-agent/pkg/security/otelprocessctx"
	"github.com/DataDog/datadog-agent/pkg/security/otelthreadctx"
	"github.com/DataDog/datadog-agent/pkg/security/probe/config"
	"github.com/DataDog/datadog-agent/pkg/security/probe/managerhelper"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/envvars"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/mount"
	spath "github.com/DataDog/datadog-agent/pkg/security/resolvers/path"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/usergroup"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/usersessions"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model/sharedconsts"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	stime "github.com/DataDog/datadog-agent/pkg/util/ktime"
)

const (
	Snapshotting = iota // Snapshotting describes the state where resolvers are being populated
	Snapshotted         // Snapshotted describes the state where resolvers are fully populated
)

const (
	procResolveMaxDepth              = 16
	maxParallelArgsEnvs              = 512 // == number of parallel starting processes
	argsEnvsValueCacheSize           = 8192
	numAllowedPIDsToResolvePerPeriod = 1
	procFallbackLimiterPeriod        = 30 * time.Second // proc fallback period by pid

	// otelProcCtxQueueSize bounds the pids waiting for OTel process context
	// resolution.
	otelProcCtxQueueSize     = 10000
	tryReparentMaxForkDepth  = 3  // max ancestor fork levels to check in TryReparentFromProcfs (execs not counted)
	tryReparentMaxIterations = 64 // hard cap on total loop iterations in tryReparentFromProcfs to prevent hangs on ancestor cycles or long exec chains
)

// EBPFResolver resolved process context
type EBPFResolver struct {
	sync.RWMutex
	state *atomic.Int64

	manager      *manager.Manager
	config       *config.Config
	statsdClient statsd.ClientInterface
	scrubber     *utils.Scrubber

	mountResolver       mount.ResolverInterface
	cgroupResolver      *cgroup.Resolver
	userGroupResolver   *usergroup.Resolver
	timeResolver        *stime.Resolver
	pathResolver        spath.ResolverInterface
	envVarsResolver     *envvars.Resolver
	userSessionResolver *usersessions.Resolver

	inodeFileMap        ebpf.Map
	procCacheMap        ebpf.Map
	pidCacheMap         ebpf.Map
	pathIDMap           ebpf.Map
	kernelThreadPidsMap ebpf.Map
	goLabelsMap         ebpf.Map
	otelTLSMap          ebpf.Map
	opts                ResolverOpts

	// otelProcCtxQueue carries the pids whose OTel process context is waiting to
	// be resolved by the loop Start spawns. otelProcCtxPending mirrors what the
	// channel holds so a pid is never queued twice, and keeps when it was first
	// queued.
	otelProcCtxQueue   chan uint32
	otelProcCtxPending map[uint32]time.Time
	otelProcCtxLock    sync.Mutex

	// otelUpdates buffers tracer metadata and thread-local attribute key updates
	// resolved by resolveOTelProcessContextLoop so they are applied on the
	// event-loop goroutine via ApplyPendingOTelUpdates, keeping ProcessCacheEntry
	// single-writer and avoiding data races with event consumers, serializers,
	// and DeepCopy.
	otelUpdatesLock sync.Mutex
	otelUpdates     []otelTracerUpdate
	hasOTelUpdates  atomic.Bool

	// stats
	hitsStats                    map[string]*atomic.Int64
	missStats                    *atomic.Int64
	addedEntriesFromEvent        *atomic.Int64
	addedEntriesFromKernelMap    *atomic.Int64
	addedEntriesFromProcFS       *atomic.Int64
	flushedEntries               *atomic.Int64
	pathErrStats                 *atomic.Int64
	containerContextCleared      *atomic.Int64
	argsTruncated                *atomic.Int64
	argsSize                     *atomic.Int64
	envsTruncated                *atomic.Int64
	envsSize                     *atomic.Int64
	brokenLineage                *atomic.Int64
	reparentSuccessStats         map[string]*atomic.Int64
	reparentFailedStats          map[string]*atomic.Int64
	reparentProcfsResolutionOk   *atomic.Int64
	reparentProcfsResolutionFail *atomic.Int64
	procFallbackLimiterDrop      *atomic.Int64
	inodeErrStats                map[string]*atomic.Int64     // inode error stats by tag
	spanCtxStats                 map[spanCtxKey]*atomic.Int64 // span context stats by (step, status)

	entryCache    map[uint32]*model.ProcessCacheEntry
	argsEnvsCache *simplelru.LRU[uint64, *argsEnvsCacheEntry]

	// limiters
	procFallbackLimiter *utils.Limiter[uint32]

	exitedQueue []uint32

	// preReparentCb, if non-nil, is invoked just before an entry's parent
	// link is updated (e.g. subreaper or procfs reparenting). It is called
	// with the resolver lock held; the implementation must not call back into
	// the resolver. Used to snapshot inherited SECL variables so they keep
	// their pre-reparent value after the parent chain changes.
	preReparentCb func(*model.ProcessCacheEntry)
}

// SetPreReparentCb registers a callback invoked just before the parent
// link of a process cache entry is updated.
func (p *EBPFResolver) SetPreReparentCb(cb func(*model.ProcessCacheEntry)) {
	p.Lock()
	defer p.Unlock()
	p.preReparentCb = cb
}

// execChainRoot returns the oldest ProcessCacheEntry for the same PID in
// entry's exec chain. The Ancestor link is used for both exec transitions
// (same PID) and fork lineage (different PID); reparenting must update the
// fork edge at the root of the exec chain so the exec chain is preserved.
func execChainRoot(entry *model.ProcessCacheEntry) *model.ProcessCacheEntry {
	root := entry
	for iterations := 0; root != nil && root.Ancestor != nil && root.Ancestor.Pid == root.Pid; iterations++ {
		if iterations >= tryReparentMaxIterations {
			break
		}
		root = root.Ancestor
	}
	return root
}

// updateExecChainPPid updates the cached PPid on every same-PID exec entry
// reachable from entry. This keeps process.ppid consistent while the actual
// parent edge is stored only on the root fork entry.
func updateExecChainPPid(entry *model.ProcessCacheEntry, ppid uint32) {
	pid := entry.Pid
	for iterations, pc := 0, entry; pc != nil && pc.Pid == pid; iterations, pc = iterations+1, pc.Ancestor {
		if iterations >= tryReparentMaxIterations {
			break
		}
		pc.PPid = ppid
	}
}

// wouldCreateAncestorCycle returns true if newParent is already below entry in
// the ancestor chain. Reparenting in that case would create a cycle and retain
// the whole chain indefinitely.
func wouldCreateAncestorCycle(entry *model.ProcessCacheEntry, newParent *model.ProcessCacheEntry) bool {
	for iterations, pc := 0, newParent; pc != nil; iterations, pc = iterations+1, pc.Ancestor {
		if pc == entry {
			return true
		}
		if iterations >= tryReparentMaxIterations {
			return true
		}
	}
	return false
}

func markExecChainExited(entry *model.ProcessCacheEntry, exitTime time.Time) {
	pid := entry.Pid
	for iterations, pc := 0, entry; pc != nil && pc.Pid == pid; iterations, pc = iterations+1, pc.Ancestor {
		if iterations >= tryReparentMaxIterations {
			break
		}
		pc.Exit(exitTime)
	}
}

// applyReparent snapshots inherited SECL variables, moves target's parent edge
// to newParent, and updates cached PPid along entry's exec chain. If entryCache
// holds a distinct head sharing the same exec-chain root (for example, when
// reparenting a transient procfs entry or an ancestor's fork-root), that cached
// head is synchronized as well. Must be called with the lock held.
func (p *EBPFResolver) applyReparent(entry, target, newParent *model.ProcessCacheEntry) {
	head := p.entryCache[entry.Pid]
	syncHead := head != nil && head != entry && execChainRoot(head) == target
	if p.preReparentCb != nil {
		p.preReparentCb(entry)
		if syncHead {
			p.preReparentCb(head)
		}
	}
	target.Reparent(newParent)
	updateExecChainPPid(entry, newParent.Pid)
	if syncHead {
		updateExecChainPPid(head, newParent.Pid)
	}
}

// reparentTo looks up newPPid in the cache (falling back to procfs) and
// reparents entry's exec-chain root to the resolved parent. Metrics are tracked
// via callpathTag. Must be called with the lock held.
func (p *EBPFResolver) reparentTo(entry *model.ProcessCacheEntry, newPPid uint32, callpathTag string, newEntryCb func(*model.ProcessCacheEntry, error)) *model.ProcessCacheEntry {
	target := execChainRoot(entry)
	if target == nil || newPPid == 0 {
		p.reparentFailedStats[callpathTag].Inc()
		return nil
	}

	newParent := p.entryCache[newPPid]
	if newParent == nil && p.allowProcFallback(newPPid) {
		newParent = p.resolveFromProcfs(newPPid, 0, procResolveMaxDepth, newEntryCb)
		if newParent != nil {
			p.clearProcFallbackLimit(newPPid)
			p.reparentProcfsResolutionOk.Inc()
		} else {
			p.reparentProcfsResolutionFail.Inc()
		}
	}
	if newParent != nil {
		if newParent == target || wouldCreateAncestorCycle(target, newParent) {
			p.reparentFailedStats[callpathTag].Inc()
			return nil
		}
		p.applyReparent(entry, target, newParent)
		p.reparentSuccessStats[callpathTag].Inc()
	} else {
		p.reparentFailedStats[callpathTag].Inc()
	}
	return newParent
}

// resolveParentFromProcfs resolves the PPid of the given entry from procfs and links
// it to its parent in the cache if available. Unlike reparentTo, this only checks
// the local cache and does NOT fall back to resolveFromProcfs for the parent, since
// it is called during insertEntry where deep procfs resolution is not desirable.
// Must be called with the lock held.
func (p *EBPFResolver) resolveParentFromProcfs(entry *model.ProcessCacheEntry, callpathTag string) {
	proc, err := process.NewProcess(int32(entry.Pid))
	if err != nil {
		seclog.Debugf("unable to create process for pid %d during ppid resolution: %v", entry.Pid, err)
		return
	}

	newPPid, err := proc.Ppid()
	if err != nil {
		seclog.Debugf("unable to resolve ppid from procfs for pid %d: %v", entry.Pid, err)
		return
	}

	newPPidU32 := uint32(newPPid)
	if newPPidU32 == entry.PPid {
		return
	}

	if newParent := p.entryCache[newPPidU32]; newParent != nil {
		target := execChainRoot(entry)
		if newParent == target || wouldCreateAncestorCycle(target, newParent) {
			p.reparentFailedStats[callpathTag].Inc()
			return
		}
		p.applyReparent(entry, target, newParent)
		p.reparentSuccessStats[callpathTag].Inc()
	} else {
		p.reparentFailedStats[callpathTag].Inc()
	}
}

// tryReparentFromProcfs is the internal unlocked version.
// Must be called with the lock held.
func (p *EBPFResolver) tryReparentFromProcfs(entry *model.ProcessCacheEntry, callpathTag string, newEntryCb func(*model.ProcessCacheEntry, error)) {
	var prev *model.ProcessCacheEntry
	forkDepth := 0
	iterations := 0
	for pc := entry; pc != nil && pc.Pid != 1; prev, pc = pc, pc.Ancestor {
		iterations++
		if iterations > tryReparentMaxIterations {
			break
		}

		if prev != nil && pc.Pid != prev.Pid {
			forkDepth++

			if !pc.ExitTime.IsZero() {
				entryToReparent := prev
				if prev.Pid == entry.Pid {
					// prev is the fork-root of entry's exec chain. Reparent from
					// the head so PPid is updated on all same-PID exec entries.
					entryToReparent = entry
				}
				if p.tryReparentEntryFromProcfs(entryToReparent, pc, callpathTag, newEntryCb) {
					break
				}
			}
		}

		if pc.Ancestor == nil {
			if p.tryResolveMissingAncestor(pc, callpathTag, newEntryCb) == nil {
				break
			}
		}

		if forkDepth > tryReparentMaxForkDepth {
			break
		}
	}
}

// TryReparentFromProcfs walks the ancestor chain of the given entry up to
// pid 1 and looks for exited ancestors whose child edge may not have been
// reparented yet. Since ProcessCacheEntry no longer keeps reverse Children
// references, the repair is lazy: when an entry (or one of its ancestors) is
// observed below an exited parent, the direct child edge is checked against
// procfs and moved to the current kernel parent when procfs has caught up.
// When a broken ancestor link is encountered (Ancestor is nil, PPid unknown),
// the parent is resolved from procfs so the walk can continue. Only ancestors
// within tryReparentMaxForkDepth fork levels are checked (exec transitions do
// not count toward the depth).
func (p *EBPFResolver) TryReparentFromProcfs(entry *model.ProcessCacheEntry, callpathTag string, newEntryCb func(*model.ProcessCacheEntry, error)) {
	p.Lock()
	defer p.Unlock()

	p.tryReparentFromProcfs(entry, callpathTag, newEntryCb)
}

// TryReparentFromProcfsLocked is like TryReparentFromProcfs but assumes the
// caller already holds the resolver lock. Use this from callbacks invoked
// during resolution (e.g. newEntryCb) to avoid deadlocking on the non-reentrant mutex.
func (p *EBPFResolver) TryReparentFromProcfsLocked(entry *model.ProcessCacheEntry, callpathTag string, newEntryCb func(*model.ProcessCacheEntry, error)) {
	p.tryReparentFromProcfs(entry, callpathTag, newEntryCb)
}

// TryReparentFromKernelPPid compares the live ppid reported by the kernel in
// the event with the ppid stored in the cache entry. When they differ the
// kernel has reparented the process (e.g. subreaper) and we update the cache
// to reflect the new parent. The new parent is resolved from the cache or, as
// a fallback, from procfs.
func (p *EBPFResolver) TryReparentFromKernelPPid(entry *model.ProcessCacheEntry, kernelPPid uint32, newEntryCb func(*model.ProcessCacheEntry, error)) {
	if kernelPPid == 0 || entry.Pid <= 1 {
		return
	}

	if kernelPPid == entry.PPid {
		return
	}

	p.Lock()
	defer p.Unlock()

	p.reparentTo(entry, kernelPPid, metrics.ReparentCallpathKernelPPid, newEntryCb)
}

// tryResolveMissingAncestor attempts to fill a broken ancestor link by
// resolving the parent from the cache or procfs. Returns the resolved parent
// or nil if resolution failed.
// Must be called with the lock held.
func (p *EBPFResolver) tryResolveMissingAncestor(pc *model.ProcessCacheEntry, callpathTag string, newEntryCb func(*model.ProcessCacheEntry, error)) *model.ProcessCacheEntry {
	ppid := pc.PPid
	if ppid == 0 {
		proc, err := process.NewProcess(int32(pc.Pid))
		if err != nil {
			p.reparentFailedStats[callpathTag].Inc()
			return nil
		}
		newPPid, err := proc.Ppid()
		if err != nil || newPPid <= 0 {
			p.reparentFailedStats[callpathTag].Inc()
			return nil
		}
		ppid = uint32(newPPid)
	}

	return p.reparentTo(pc, ppid, callpathTag, newEntryCb)
}

// tryReparentEntryFromProcfs reads the current ppid of a single entry from
// procfs and updates its parent link. If procfs hasn't been updated yet (race)
// or fails, the entry stays linked to the dead parent. It returns true when the
// entry was successfully reparented.
// Must be called with the lock held.
func (p *EBPFResolver) tryReparentEntryFromProcfs(entry *model.ProcessCacheEntry, exitedEntry *model.ProcessCacheEntry, callpathTag string, newEntryCb func(*model.ProcessCacheEntry, error)) bool {
	proc, err := process.NewProcess(int32(entry.Pid))
	if err != nil {
		return false
	}

	newPPid, err := proc.Ppid()
	if err != nil {
		return false
	}

	newPPidU32 := uint32(newPPid)
	if newPPidU32 == 0 || newPPidU32 == exitedEntry.Pid {
		p.reparentFailedStats[callpathTag].Inc()
		return false
	}

	return p.reparentTo(entry, newPPidU32, callpathTag, newEntryCb) != nil
}

// DequeueExited dequeue exited process
func (p *EBPFResolver) DequeueExited() {
	p.Lock()
	defer p.Unlock()

	delEntry := func(entry *model.ProcessCacheEntry, exitTime time.Time) {
		p.deleteEntry(entry.Pid, exitTime)
		p.flushedEntries.Inc()
	}

	now := time.Now()
	for _, pid := range p.exitedQueue {
		entry := p.entryCache[pid]
		if entry == nil {
			continue
		}

		if tm := entry.ExecTime; !tm.IsZero() && tm.Add(time.Minute).Before(now) {
			delEntry(entry, now)
		} else if tm := entry.ForkTime; !tm.IsZero() && tm.Add(time.Minute).Before(now) {
			delEntry(entry, now)
		} else if entry.ForkTime.IsZero() && entry.ExecTime.IsZero() {
			delEntry(entry, now)
		}
	}

	p.exitedQueue = p.exitedQueue[0:0]
}

// NewProcessCacheEntry returns a new process cache entry
func (p *EBPFResolver) NewProcessCacheEntry(pidContext model.PIDContext) *model.ProcessCacheEntry {
	entry := model.NewProcessCacheEntry()
	entry.PIDContext = pidContext
	entry.Cookie = utils.NewCookie()

	return entry
}

// CountBrokenLineage increments the counter of broken lineage
func (p *EBPFResolver) CountBrokenLineage() {
	p.brokenLineage.Inc()
}

// SendStats sends process resolver metrics
func (p *EBPFResolver) SendStats() error {
	if err := p.statsdClient.Gauge(metrics.MetricProcessResolverCacheSize, p.getEntryCacheSize(), []string{}, 1.0); err != nil {
		return fmt.Errorf("failed to send process_resolver cache_size metric: %w", err)
	}

	for _, resolutionType := range metrics.AllTypesTags {
		if count := p.hitsStats[resolutionType].Swap(0); count > 0 {
			if err := p.statsdClient.Count(metrics.MetricProcessResolverHits, count, []string{resolutionType}, 1.0); err != nil {
				return fmt.Errorf("failed to send process_resolver with `%s` metric: %w", resolutionType, err)
			}
		}
	}

	if count := p.missStats.Swap(0); count > 0 {
		if err := p.statsdClient.Count(metrics.MetricProcessResolverMiss, count, []string{}, 1.0); err != nil {
			return fmt.Errorf("failed to send process_resolver misses metric: %w", err)
		}
	}

	if count := p.addedEntriesFromEvent.Swap(0); count > 0 {
		if err := p.statsdClient.Count(metrics.MetricProcessResolverAdded, count, metrics.ProcessSourceEventTags, 1.0); err != nil {
			return fmt.Errorf("failed to send process_resolver added entries metric: %w", err)
		}
	}

	if count := p.addedEntriesFromKernelMap.Swap(0); count > 0 {
		if err := p.statsdClient.Count(metrics.MetricProcessResolverAdded, count, metrics.ProcessSourceKernelMapsTags, 1.0); err != nil {
			return fmt.Errorf("failed to send process_resolver added entries from kernel map metric: %w", err)
		}
	}

	if count := p.addedEntriesFromProcFS.Swap(0); count > 0 {
		if err := p.statsdClient.Count(metrics.MetricProcessResolverAdded, count, metrics.ProcessSourceProcTags, 1.0); err != nil {
			return fmt.Errorf("failed to send process_resolver added entries from kernel map metric: %w", err)
		}
	}

	if count := p.flushedEntries.Swap(0); count > 0 {
		if err := p.statsdClient.Count(metrics.MetricProcessResolverFlushed, count, []string{}, 1.0); err != nil {
			return fmt.Errorf("failed to send process_resolver flushed entries metric: %w", err)
		}
	}

	if count := p.pathErrStats.Swap(0); count > 0 {
		if err := p.statsdClient.Count(metrics.MetricProcessResolverPathError, count, []string{}, 1.0); err != nil {
			return fmt.Errorf("failed to send process_resolver path error metric: %w", err)
		}
	}

	if count := p.containerContextCleared.Swap(0); count > 0 {
		if err := p.statsdClient.Count(metrics.MetricProcessResolverContainerContextCleared, count, []string{}, 1.0); err != nil {
			return fmt.Errorf("failed to send process_resolver container context cleared metric: %w", err)
		}
	}

	if count := p.argsTruncated.Swap(0); count > 0 {
		if err := p.statsdClient.Count(metrics.MetricProcessResolverArgsTruncated, count, []string{}, 1.0); err != nil {
			return fmt.Errorf("failed to send args truncated metric: %w", err)
		}
	}

	if count := p.argsSize.Swap(0); count > 0 {
		if err := p.statsdClient.Count(metrics.MetricProcessResolverArgsSize, count, []string{}, 1.0); err != nil {
			return fmt.Errorf("failed to send args size metric: %w", err)
		}
	}

	if count := p.envsTruncated.Swap(0); count > 0 {
		if err := p.statsdClient.Count(metrics.MetricProcessResolverEnvsTruncated, count, []string{}, 1.0); err != nil {
			return fmt.Errorf("failed to send envs truncated metric: %w", err)
		}
	}

	if count := p.envsSize.Swap(0); count > 0 {
		if err := p.statsdClient.Count(metrics.MetricProcessResolverEnvsSize, count, []string{}, 1.0); err != nil {
			return fmt.Errorf("failed to send envs size metric: %w", err)
		}
	}

	if count := p.brokenLineage.Swap(0); count > 0 {
		if err := p.statsdClient.Count(metrics.MetricProcessEventBrokenLineage, count, []string{}, 1.0); err != nil {
			return fmt.Errorf("failed to send process_resolver broken lineage metric: %w", err)
		}
	}

	for _, tag := range metrics.AllReparentCallpathTags {
		if count := p.reparentSuccessStats[tag].Swap(0); count > 0 {
			if err := p.statsdClient.Count(metrics.MetricProcessResolverReparentSuccess, count, []string{tag}, 1.0); err != nil {
				return fmt.Errorf("failed to send process_resolver reparent success metric: %w", err)
			}
		}
		if count := p.reparentFailedStats[tag].Swap(0); count > 0 {
			if err := p.statsdClient.Count(metrics.MetricProcessResolverReparentFailed, count, []string{tag}, 1.0); err != nil {
				return fmt.Errorf("failed to send process_resolver reparent failed metric: %w", err)
			}
		}
	}

	if count := p.reparentProcfsResolutionOk.Swap(0); count > 0 {
		if err := p.statsdClient.Count(metrics.MetricProcessResolverReparentProcfsSuccess, count, []string{}, 1.0); err != nil {
			return fmt.Errorf("failed to send process_resolver reparent procfs resolution success metric: %w", err)
		}
	}

	if count := p.reparentProcfsResolutionFail.Swap(0); count > 0 {
		if err := p.statsdClient.Count(metrics.MetricProcessResolverReparentProcfsFailed, count, []string{}, 1.0); err != nil {
			return fmt.Errorf("failed to send process_resolver reparent procfs resolution failed metric: %w", err)
		}
	}

	if count := p.procFallbackLimiterDrop.Swap(0); count > 0 {
		if err := p.statsdClient.Count(metrics.MetricProcessResolverProcFallbackLimiterDrop, count, []string{}, 1.0); err != nil {
			return fmt.Errorf("failed to send process_resolver proc fallback limiter drop metric: %w", err)
		}
	}

	for _, tag := range allInodeErrTags() {
		if count := p.inodeErrStats[tag].Swap(0); count > 0 {
			if err := p.statsdClient.Count(metrics.MetricProcessInodeError, count, []string{tag}, 1.0); err != nil {
				return fmt.Errorf("failed to send process_resolver inode error metric: %w", err)
			}
		}
	}

	if err := p.sendSpanCtxStats(); err != nil {
		return err
	}

	return nil
}

type argsEnvsCacheEntry struct {
	values    []string
	truncated bool
}

var argsEnvsInterner = utils.NewLRUStringInterner(argsEnvsValueCacheSize)

func parseStringArray(data []byte) ([]string, bool) {
	truncated := false
	values, err := model.UnmarshalStringArray(data)
	if err != nil || len(data) == sharedconsts.MaxArgEnvSize {
		if len(values) > 0 {
			values[len(values)-1] += "..."
		}
		truncated = true
	}

	argsEnvsInterner.DeduplicateSlice(values)
	return values, truncated
}

func newArgsEnvsCacheEntry(event *model.ArgsEnvsEvent) *argsEnvsCacheEntry {
	values, truncated := parseStringArray(event.ValuesRaw[:event.Size])
	return &argsEnvsCacheEntry{
		values:    values,
		truncated: truncated,
	}
}

func (e *argsEnvsCacheEntry) extend(event *model.ArgsEnvsEvent) {
	values, truncated := parseStringArray(event.ValuesRaw[:event.Size])
	if truncated {
		e.truncated = true
	}
	e.values = append(e.values, values...)
}

// UpdateArgsEnvs updates arguments or environment variables of the given id
func (p *EBPFResolver) UpdateArgsEnvs(event *model.ArgsEnvsEvent) {
	if list, found := p.argsEnvsCache.Get(event.ID); found {
		list.extend(event)
	} else {
		p.argsEnvsCache.Add(event.ID, newArgsEnvsCacheEntry(event))
	}
}

// AddForkEntry adds an entry to the local cache and returns the newly created entry
func (p *EBPFResolver) AddForkEntry(event *model.Event, cgroupContext model.CGroupContext, newEntryCb func(*model.ProcessCacheEntry, error)) error {
	p.ApplyBootTime(event.ProcessCacheEntry)

	if event.ProcessCacheEntry.Pid == 0 {
		return errors.New("no pid")
	}
	if IsKworker(event.ProcessCacheEntry.PPid, event.ProcessCacheEntry.Pid) {
		return errors.New("process is kthread")
	}

	p.Lock()
	defer p.Unlock()
	p.insertForkEntry(event.ProcessCacheEntry, event.PIDContext.ExecInode, cgroupContext, model.ProcessCacheEntryFromEvent, newEntryCb)
	return nil
}

// AddExecEntry adds an entry to the local cache and returns the newly created entry
func (p *EBPFResolver) AddExecEntry(event *model.Event, cgroupContext model.CGroupContext) error {
	p.Lock()
	defer p.Unlock()

	var err error
	if err := p.resolveNewProcessCacheEntry(event.ProcessCacheEntry); err != nil {
		if _, ok := errors.AsType[*spath.ErrPathResolution](err); ok {
			event.SetPathResolutionError(&event.ProcessCacheEntry.FileEvent, err)
		}
	} else {
		if event.ProcessCacheEntry.Pid == 0 {
			return errors.New("no pid context")
		}
		p.insertExecEntry(event.ProcessCacheEntry, event.PIDContext.ExecInode, cgroupContext, model.ProcessCacheEntryFromEvent)
	}

	event.Exec.Process = &event.ProcessCacheEntry.Process

	return err
}

// ApplyExitEntry delete entry from the local cache if present
func (p *EBPFResolver) ApplyExitEntry(event *model.Event, newEntryCb func(*model.ProcessCacheEntry, error)) bool {
	p.Lock()
	defer p.Unlock()

	event.ProcessCacheEntry = p.resolve(event.PIDContext.Pid, event.PIDContext.Tid, event.PIDContext.PPid, event.PIDContext.ExecInode, false, newEntryCb)
	if event.ProcessCacheEntry == nil {
		// no need to dispatch an exit event that don't have the corresponding cache entry
		return false
	}

	// Use the event timestamp as exit time.
	// The local process cache hasn't been updated yet with the exit time when the exit event is first seen.
	// The pid_cache kernel map has the exit_time but it's only accessed if there's a local miss.
	markExecChainExited(event.ProcessCacheEntry, event.FieldHandlers.ResolveEventTime(event, &event.BaseEvent))
	event.Exit.Process = &event.ProcessCacheEntry.Process

	return true
}

// enrichEventFromProcfs uses /proc to enrich a ProcessCacheEntry with additional metadata
func (p *EBPFResolver) enrichEventFromProcfs(entry *model.ProcessCacheEntry, proc *process.Process, filledProc *utils.FilledProcess) error {
	// the provided process is a kernel process if its virtual memory size is null
	if filledProc.MemInfo.VMS == 0 {
		return errors.New("cannot snapshot kernel threads")
	}
	pid := uint32(proc.Pid)

	// Get process filename and pre-fill the cache
	procExecPath := utils.ProcExePath(pid)
	pathnameStr, err := os.Readlink(procExecPath)
	if err != nil {
		return fmt.Errorf("snapshot failed for %d: couldn't readlink binary: %w", proc.Pid, err)
	}
	if pathnameStr == "/ (deleted)" {
		return fmt.Errorf("snapshot failed for %d: binary was deleted", proc.Pid)
	}

	// Get the file fields of the process binary
	info, err := p.RetrieveFileFieldsFromProcfs(procExecPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("snapshot failed for %d: couldn't retrieve file info of `%s`: %w", proc.Pid, procExecPath, err)
		}

		// log the error and insert anyway the entry with the pathnameStr. This will avoid later broken lineage detection.
		if errors.Is(err, syscall.ESRCH) {
			seclog.Debugf("snapshot failed for %d: couldn't retrieve file info of `%s`(%s): %s ", proc.Pid, procExecPath, pathnameStr, err)
		} else {
			seclog.Errorf("snapshot failed for %d: couldn't retrieve file info of `%s`(%s): %s ", proc.Pid, procExecPath, pathnameStr, err)
		}

		// try to collect more information about the mount point
		if seclog.DefaultLogger.IsDebugging() && p.mountResolver != nil {
			var (
				bestPrefix string
				bestFS     string
			)
			p.mountResolver.Iterate(func(mount *model.Mount) {
				if strings.HasPrefix(pathnameStr, mount.Path) {
					if len(mount.Path) > len(bestPrefix) {
						bestPrefix = mount.Path
						bestFS = mount.FSType
					}
				}
			})

			seclog.Debugf("potential mount info for %s: %s (%s)", procExecPath, bestPrefix, bestFS)
		}
	} else {
		entry.FileEvent.FileFields = *info
		entry.FileCapabilities = readFileCapabilitiesFromProcfs(procExecPath, info.Inode)
	}

	entry.ProcfsReadTime = time.Now()
	setPathname(&entry.FileEvent, pathnameStr)

	// force mount from procfs/snapshot
	entry.FileEvent.MountOrigin = model.MountOriginProcfs
	entry.FileEvent.MountSource = model.MountSourceSnapshot
	entry.FileEvent.MountVisibilityResolved = true

	if entry.FileEvent.IsFileless() {
		entry.FileEvent.MountVisible = false
		entry.FileEvent.MountDetached = true
		entry.FileEvent.Filesystem = model.TmpFS
	} else if p.mountResolver != nil && entry.Process.FileEvent.MountID != 0 {
		entry.FileEvent.MountVisible = true
		entry.FileEvent.MountDetached = false
		// resolve container path with the MountEBPFResolver
		entry.FileEvent.Filesystem, err = p.mountResolver.ResolveFilesystem(entry.Process.FileEvent.MountID, entry.Process.Pid)
		if err != nil {
			seclog.Debugf("snapshot failed for mount %d with pid %d : couldn't get the filesystem: %s", entry.Process.FileEvent.MountID, proc.Pid, err)
		}
	}

	entry.ExecTime = time.Unix(0, filledProc.CreateTime*int64(time.Millisecond))
	entry.ForkTime = entry.ExecTime
	entry.Comm = filledProc.Name
	entry.PPid = uint32(filledProc.Ppid)
	entry.SID = utils.PidSID(uint32(filledProc.Pid))
	entry.TTYName = utils.PidTTY(uint32(filledProc.Pid))
	entry.ProcessContext.Pid = pid
	entry.ProcessContext.Tid = pid
	if len(filledProc.Uids) >= 4 {
		entry.Credentials.UID = filledProc.Uids[0]
		entry.Credentials.EUID = filledProc.Uids[1]
		entry.Credentials.FSUID = filledProc.Uids[3]
	}
	if len(filledProc.Gids) >= 4 {
		entry.Credentials.GID = filledProc.Gids[0]
		entry.Credentials.EGID = filledProc.Gids[1]
		entry.Credentials.FSGID = filledProc.Gids[3]
	}
	// fetch login_uid
	entry.Credentials.AUID, err = utils.GetLoginUID(uint32(proc.Pid))
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("snapshot failed for %d: couldn't get login UID: %w", proc.Pid, err)
		}
		entry.Credentials.AUID = sharedconsts.AuditUIDUnset
	}

	entry.Credentials.CapEffective, entry.Credentials.CapPermitted, err = utils.CapEffCapEprm(uint32(proc.Pid))
	if err != nil {
		return fmt.Errorf("snapshot failed for %d: couldn't parse kernel capabilities: %w", proc.Pid, err)
	}
	p.SetProcessUsersGroups(entry)

	// args and envs
	entry.ArgsEntry = &model.ArgsEntry{}
	if len(filledProc.Cmdline) > 0 {
		entry.ArgsEntry.Values = filledProc.Cmdline
	}

	entry.EnvsEntry = &model.EnvsEntry{}
	if envs, truncated, err := p.envVarsResolver.ResolveEnvVars(uint32(proc.Pid)); err == nil {
		entry.EnvsEntry.Values = envs
		entry.EnvsEntry.Truncated = truncated
	}

	// group & container context will be set in the insertEntry function

	// Heuristic to detect likely interpreter event
	// Cannot detect when a script if as follows:
	// perl <<__HERE__
	// #!/usr/bin/perl
	//
	// sleep 10;
	//
	// print "Hello from Perl\n";
	// __HERE__
	// Because the entry only has 1 argument (perl in this case). But can detect when a script is as follows:
	// cat << EOF > perlscript.pl
	// #!/usr/bin/perl
	//
	// sleep 15;
	//
	// print "Hello from Perl\n";
	//
	// EOF
	if values := entry.ArgsEntry.Values; len(values) > 1 {
		firstArg := values[0]
		lastArg := values[len(values)-1]
		// Example result: comm value: pyscript.py | args: [/usr/bin/python3 ./pyscript.py]
		if path.Base(lastArg) == entry.Comm && path.IsAbs(firstArg) {
			entry.LinuxBinprm.FileEvent = entry.FileEvent
		}
	}

	if !entry.HasInterpreter() {
		// mark it as resolved to avoid abnormal path later in the call flow
		entry.LinuxBinprm.FileEvent.SetPathnameStr("")
		entry.LinuxBinprm.FileEvent.SetBasenameStr("")
	}

	// add namespace ids
	entry.NetNS, _ = utils.NewNSPathFromPid(pid, utils.NetNsType).GetNSID()
	entry.MntNS, _ = utils.NewNSPathFromPid(pid, utils.MntNsType).GetNSID()

	if p.config.NetworkEnabled {
		// snapshot pid routes in kernel space
		_, _ = proc.OpenFiles()
	}

	return nil
}

func (p *EBPFResolver) statFile(filename string) (uint64, []byte, error) {
	// first stat to reserve the entry in the map and let the second stat update the entry
	stat, err := utils.UnixStat(filename)
	if err != nil {
		return 0, nil, err
	}

	inodeb := make([]byte, 8)
	binary.NativeEndian.PutUint64(inodeb, stat.Ino)

	// push to allocate the entry
	fileFields := model.FileFields{
		PathKey: model.PathKey{
			Inode: stat.Ino,
		},
	}

	data := make([]byte, model.FileFieldsSize)
	if _, err = fileFields.MarshalBinary(data); err != nil {
		return 0, inodeb, err
	}

	if err = p.inodeFileMap.Put(inodeb, data); err != nil {
		return 0, nil, err
	}

	// stat again to let the kernel part update the entry
	if _, err = utils.UnixStat(filename); err != nil {
		return 0, nil, err
	}

	return stat.Ino, inodeb, nil
}

// RetrieveFileFieldsFromProcfs fetches inode metadata from kernel space.
// stat the file which triggers the security_inode_getattr, which fill a map with the needed data
func (p *EBPFResolver) RetrieveFileFieldsFromProcfs(filename string) (*model.FileFields, error) {
	inode, inodeb, err := p.statFile(filename)
	if err != nil {
		return nil, err
	}

	data, err := p.inodeFileMap.LookupBytes(inodeb)
	// go back to a sane error value
	if data == nil && err == nil {
		err = lib.ErrKeyNotExist
	}
	if err != nil {
		return nil, fmt.Errorf("unable to get filename for inode `%d`: %w", inode, err)
	}

	// free the slot
	_ = p.inodeFileMap.Delete(inodeb)

	var fileFields model.FileFields
	if _, err := fileFields.UnmarshalBinary(data); err != nil {
		return nil, fmt.Errorf("unable to unmarshal entry for inode `%d`: %w", inode, err)
	}

	if fileFields.Inode == 0 {
		return nil, fmt.Errorf("inode `%d` not found", inode)
	}

	return &fileFields, nil
}

func (p *EBPFResolver) insertEntry(entry *model.ProcessCacheEntry, cgroupContext model.CGroupContext, source uint64) {
	if p.mountResolver != nil {
		p.mountResolver.SetPidMntNs(entry.Pid, entry.MntNS)
	}
	entry.Source = source

	p.entryCache[entry.Pid] = entry

	// resolve missing PPid from procfs
	if entry.PPid == 0 && entry.Pid != 1 {
		p.resolveParentFromProcfs(entry, metrics.ReparentCallpathSetProcessContext)
	}

	// handle cgroup & container context
	if p.cgroupResolver != nil {
		// safeguard log, this should never happen. cgroupContext should be null for entries from procfs or snapshot as
		// it will be resolved from the procfs fallback of the cgroup resolver.
		if (source == model.ProcessCacheEntryFromProcFS || source == model.ProcessCacheEntryFromSnapshot) && !cgroupContext.IsNull() {
			seclog.Debugf("cgroupContext should be null entry from procfs or snapshot: %s %+v", entry.Comm, entry)
		}

		createdAt := entry.ForkTime
		if entry.ExecTime.After(createdAt) {
			createdAt = entry.ExecTime
		}
		cgroupContext.CreatedAt = uint64(createdAt.UnixNano())

		// resolve the cgroup source
		switch source {
		case model.ProcessCacheEntryFromEvent:
			cgroupContext.CGroupSource = model.CGroupSourceEvent
		case model.ProcessCacheEntryFromProcFS, model.ProcessCacheEntryFromSnapshot:
			cgroupContext.CGroupSource = model.CGroupSourceProcFS
		default:
			cgroupContext.CGroupSource = model.CGroupSourceUnknown
		}

		// add the new PID in the right cgroup_resolver bucket
		if cacheEntry := p.cgroupResolver.AddPID(entry.Pid, cgroupContext); cacheEntry != nil {
			entry.CGroup = cacheEntry.GetCGroupContext()
			entry.Process.ContainerContext = cacheEntry.GetContainerContext()
		}
	}

	// increment the stats
	switch source {
	case model.ProcessCacheEntryFromEvent:
		p.addedEntriesFromEvent.Inc()
	case model.ProcessCacheEntryFromKernelMap:
		p.addedEntriesFromKernelMap.Inc()
	case model.ProcessCacheEntryFromProcFS:
		p.addedEntriesFromProcFS.Inc()
	}
}

func (p *EBPFResolver) insertForkEntry(entry *model.ProcessCacheEntry, inode uint64, cgroupContext model.CGroupContext, source uint64, newEntryCb func(*model.ProcessCacheEntry, error)) {
	if entry.Pid == 0 {
		return
	}

	prev := p.entryCache[entry.Pid]
	if prev != nil {
		// this shouldn't happen but it is better to exit the prev and let the new one replace it
		markExecChainExited(prev, entry.ForkTime)
	}
	if entry.Pid != 1 {
		parent := p.entryCache[entry.PPid]
		if entry.PPid >= 1 && inode != 0 && (parent == nil || parent.FileEvent.Inode != inode) {
			if parent != nil && parent.FileEvent.Inode != inode {
				seclog.Debugf("parent is present but with different inodes (%d/%d), parent:%s and entry:%s",
					parent.FileEvent.Inode, inode, parent.FileEvent.PathnameStr, entry.FileEvent.PathnameStr)
			}
			if candidate := p.resolve(entry.PPid, entry.PPid, 0, inode, true, newEntryCb); candidate != nil {
				parent = candidate
			} else {
				entry.IsParentMissing = true
				p.inodeErrStats[inodeErrTagForkParentMissing].Inc()
			}
		}

		if parent != nil {
			parent.Fork(entry)
		} else {
			entry.IsParentMissing = true
			if entry.FileEvent.Inode != 0 && !entry.FileEvent.IsPathnameStrResolved && len(entry.FileEvent.PathnameStr) == 0 && len(entry.FileEvent.BasenameStr) == 0 {
				if p.mountResolver != nil {
					p.mountResolver.SetPidMntNs(entry.Pid, entry.MntNS)
				}
				if _, err := p.setProcessPath(&entry.FileEvent, entry); err != nil {
					entry.FileEvent.IsPathnameStrResolved = false
					entry.FileEvent.IsBasenameStrResolved = false
					entry.FileEvent.PathResolutionError = nil
				}
			}
		}
	}

	p.insertEntry(entry, cgroupContext, source)
}

// isMismatchedProcfsFallback reports whether entry comes from a /proc fallback
// whose executable image does not match expectedInode for an exec occurring at
// execTime: if the exec happened strictly after /proc was observed, entry
// represents a legitimate earlier image (even if its creation hit a mismatch or
// an intermediate exec was lost); otherwise it is mismatched when /proc already
// disagreed with the event inode when entry was created, or when entry's
// resolved inode disagrees with expectedInode.
func isMismatchedProcfsFallback(entry *model.ProcessCacheEntry, expectedInode uint64, execTime time.Time) bool {
	if entry.Source != model.ProcessCacheEntryFromProcFS {
		return false
	}
	if !entry.ProcfsReadTime.IsZero() && !execTime.IsZero() && execTime.After(entry.ProcfsReadTime) {
		return false
	}
	if entry.IsProcfsInodeMismatched {
		return true
	}
	if expectedInode == 0 || entry.FileEvent.Inode == 0 || entry.FileEvent.Inode == expectedInode {
		return false
	}
	return true
}

func (p *EBPFResolver) insertExecEntry(entry *model.ProcessCacheEntry, inode uint64, cgroupContext model.CGroupContext, source uint64) {
	if entry.Pid == 0 {
		return
	}

	prev := p.entryCache[entry.Pid]
	if prev != nil && isMismatchedProcfsFallback(prev, inode, entry.ExecTime) {
		// prev comes from a /proc fallback whose binary does not match the
		// pre-exec image (for example, /proc was read after the process had
		// already exec'd to a newer binary). Do not attach entry under prev,
		// as that would invert the same-PID exec lineage. Skip any mismatched
		// procfs fallback entries for this PID and link entry to the first
		// trustworthy ancestor instead.
		ancestor := prev
		for iterations := 0; ancestor != nil && ancestor.Pid == entry.Pid && isMismatchedProcfsFallback(ancestor, inode, entry.ExecTime); iterations++ {
			ancestor.StopExecution(entry.ExecTime)
			ancestor = ancestor.Ancestor
			if iterations >= tryReparentMaxIterations {
				ancestor = nil
				break
			}
		}

		if ancestor != nil && ancestor.Pid == entry.Pid {
			if inode != 0 && ancestor.FileEvent.Inode != inode {
				entry.IsParentMissing = true
				p.inodeErrStats[inodeErrTagExecParentMissing].Inc()
			}

			// check exec bomb, keep the ancestor entry and update it (only when the
			// pre-exec inode is consistent so an A -> B -> A transition with a
			// missing intermediate B is not collapsed into the earlier A entry)
			if !entry.IsParentMissing && ancestor.Equals(entry) {
				ancestor.ApplyExecTimeOf(entry)
				p.entryCache[entry.Pid] = ancestor
				return
			}
			ancestor.Exec(entry)
		} else {
			entry.IsParentMissing = true
			p.inodeErrStats[inodeErrTagExecParentMissing].Inc()

			if entry.PPid != 0 && entry.Pid != 1 && (ancestor == nil || ancestor.Pid != entry.PPid) {
				if parent := p.entryCache[entry.PPid]; parent != nil && parent.Pid != entry.Pid {
					ancestor = parent
				}
			}

			if ancestor != nil {
				// ancestor belongs to a different PID (the parent process);
				// link without calling ancestor.Exec(entry) so we do not mark
				// the parent process as having stopped executing.
				entry.SetExecParent(ancestor)
				entry.IsExecExec = false
				entry.PPid = ancestor.Pid
			} else {
				entry.SetAsExec()
			}
		}

		p.insertEntry(entry, cgroupContext, source)
		return
	}

	if prev != nil {
		if inode != 0 && prev.FileEvent.Inode != inode {
			entry.IsParentMissing = true
			p.inodeErrStats[inodeErrTagExecParentMissing].Inc()
		}

		// check exec bomb, keep the prev entry and update it
		if prev.Equals(entry) {
			prev.ApplyExecTimeOf(entry)
			return
		}
		prev.Exec(entry)
	} else {
		entry.IsParentMissing = true
	}

	p.insertEntry(entry, cgroupContext, source)
}

func (p *EBPFResolver) deleteEntry(pid uint32, exitTime time.Time) {
	p.clearProcFallbackLimit(pid)

	// Start by updating the exit timestamp of the pid cache entry
	entry, ok := p.entryCache[pid]
	if !ok {
		return
	}

	if p.cgroupResolver != nil {
		p.cgroupResolver.DelPID(entry.Pid)
	}

	markExecChainExited(entry, exitTime)
	delete(p.entryCache, entry.Pid)
}

// DeleteEntry tries to delete an entry in the process cache
func (p *EBPFResolver) DeleteEntry(pid uint32, exitTime time.Time) {
	p.Lock()
	defer p.Unlock()

	p.deleteEntry(pid, exitTime)
}

// Resolve returns the cache entry for the given pid
func (p *EBPFResolver) Resolve(pid, tid, ppid uint32, inode uint64, useProcFS bool, newEntryCb func(*model.ProcessCacheEntry, error)) *model.ProcessCacheEntry {
	if pid == 0 {
		return nil
	}

	p.Lock()
	defer p.Unlock()

	return p.resolve(pid, tid, ppid, inode, useProcFS, newEntryCb)
}

func (p *EBPFResolver) resolve(pid, tid, ppid uint32, inode uint64, useProcFS bool, newEntryCb func(*model.ProcessCacheEntry, error)) *model.ProcessCacheEntry {
	if entry := p.resolveFromCache(pid, tid, inode); entry != nil {
		p.hitsStats[metrics.CacheTag].Inc()
		return entry
	}

	if p.state.Load() != Snapshotted {
		return nil
	}

	// fallback to the kernel maps directly, the perf event may be delayed / may have been lost
	if entry := p.resolveFromKernelMaps(pid, tid, ppid, inode, newEntryCb); entry != nil {
		p.hitsStats[metrics.KernelMapsTag].Inc()
		return entry
	}

	if !useProcFS {
		p.missStats.Inc()
		return nil
	}

	if p.allowProcFallback(pid) {
		// fallback to /proc, the in-kernel LRU may have deleted the entry
		if entry := p.resolveFromProcfs(pid, inode, procResolveMaxDepth, newEntryCb); entry != nil {
			p.hitsStats[metrics.ProcFSTag].Inc()
			return entry
		}
	}

	p.missStats.Inc()
	return nil
}

// setProcessPath resolves process file path
func (p *EBPFResolver) setProcessPath(fileEvent *model.FileEvent, pce *model.ProcessCacheEntry) (string, error) {
	onError := func(pathnameStr string, err error) (string, error) {
		fileEvent.SetPathnameStr("")
		fileEvent.SetBasenameStr("")
		fileEvent.PathResolutionError = err

		p.pathErrStats.Inc()

		return pathnameStr, err
	}

	if fileEvent.Inode == 0 {
		return onError("", &model.ErrInvalidKeyPath{Inode: fileEvent.Inode, MountID: fileEvent.MountID})
	}
	pathnameStr, mountPath, source, origin, err := p.pathResolver.ResolveFullFilePath(&fileEvent.FileFields, &pce.PIDContext)
	if err != nil {
		return onError(pathnameStr, err)
	}
	setPathname(fileEvent, pathnameStr)
	fileEvent.MountPath = mountPath
	fileEvent.MountSource = source
	fileEvent.MountOrigin = origin
	err = p.pathResolver.ResolveMountAttributes(fileEvent, &pce.PIDContext)
	if err != nil {
		seclog.Warnf("Failed to resolve mount attributes for mount id %d: %s", fileEvent.MountID, err)
	}

	return fileEvent.PathnameStr, nil
}

// SetProcessSymlink resolves process file symlink path
func (p *EBPFResolver) SetProcessSymlink(entry *model.ProcessCacheEntry) {
	// TODO: busybox workaround only for now
	if IsBusybox(entry.FileEvent.PathnameStr) || IsThroughSymLink(entry) {
		arg0, _ := GetProcessArgv0(&entry.Process)
		base := path.Base(arg0)

		entry.SymlinkPathnameStr[0] = "/bin/" + base
		entry.SymlinkPathnameStr[1] = "/usr/bin/" + base

		entry.SymlinkBasenameStr = base
	}
}

// SetProcessFilesystem resolves process file system
func (p *EBPFResolver) setProcessFilesystem(entry *model.ProcessCacheEntry) (string, error) {
	if entry.FileEvent.MountID != 0 {
		fs, err := p.mountResolver.ResolveFilesystem(entry.FileEvent.MountID, entry.Pid)
		if err != nil {
			return "", err
		}
		entry.FileEvent.Filesystem = fs
	}

	return entry.FileEvent.Filesystem, nil
}

// ApplyBootTime realign timestamp from the boot time
func (p *EBPFResolver) ApplyBootTime(entry *model.ProcessCacheEntry) {
	entry.ExecTime = p.timeResolver.ApplyBootTime(entry.ExecTime)
	entry.ForkTime = p.timeResolver.ApplyBootTime(entry.ForkTime)
	entry.ExitTime = p.timeResolver.ApplyBootTime(entry.ExitTime)
	entry.StopExecutionTime = p.timeResolver.ApplyBootTime(entry.StopExecutionTime)
}

// ResolveFromCache resolves cache entry from the cache
func (p *EBPFResolver) ResolveFromCache(pid, tid uint32, inode uint64) *model.ProcessCacheEntry {
	p.Lock()
	defer p.Unlock()
	return p.resolveFromCache(pid, tid, inode)
}

func (p *EBPFResolver) resolveFromCache(pid, tid uint32, inode uint64) *model.ProcessCacheEntry {
	entry, exists := p.entryCache[pid]
	if !exists {
		return nil
	}

	// Compare inode to ensure that the cache is up-to-date.
	// Be sure to compare with the file inode and not the pidcontext which can be empty
	// if the entry originates from procfs.
	if inode != 0 && inode != entry.Process.FileEvent.Inode {
		return nil
	}

	// make to update the tid with the that triggers the resolution
	entry.Tid = tid

	return entry
}

// resolveNewProcessCacheEntry resolves the context fields of a new process cache entry parsed from kernel data
func (p *EBPFResolver) resolveNewProcessCacheEntry(entry *model.ProcessCacheEntry) error {
	if _, err := p.setProcessPath(&entry.FileEvent, entry); err != nil {
		return &spath.ErrPathResolution{Err: fmt.Errorf("failed to resolve exec path (pid=%d, comm=%q): %w", entry.Pid, entry.Comm, err)}
	}

	if entry.HasInterpreter() {
		if _, err := p.setProcessPath(&entry.LinuxBinprm.FileEvent, entry); err != nil {
			return &spath.ErrPathResolution{Err: fmt.Errorf("failed to resolve interpreter path (pid=%d, comm=%q, exe=%q): %w", entry.Pid, entry.Comm, entry.FileEvent.PathnameStr, err)}
		}
	} else {
		// mark it as resolved to avoid abnormal path later in the call flow
		entry.LinuxBinprm.FileEvent.SetPathnameStr("")
		entry.LinuxBinprm.FileEvent.SetBasenameStr("")
	}

	p.SetProcessArgs(entry)
	p.SetProcessEnvs(entry)
	p.SetProcessTTY(entry)
	p.SetProcessUsersGroups(entry)
	p.ApplyBootTime(entry)
	p.SetProcessSymlink(entry)

	_, err := p.setProcessFilesystem(entry)

	return err
}

// ResolveFromKernelMaps resolves the entry from the kernel maps. ppid is the
// parent PID observed in the triggering event and is used when the map entry
// represents a forked process.
func (p *EBPFResolver) ResolveFromKernelMaps(pid, tid, ppid uint32, inode uint64, newEntryCb func(*model.ProcessCacheEntry, error)) *model.ProcessCacheEntry {
	p.Lock()
	defer p.Unlock()
	return p.resolveFromKernelMaps(pid, tid, ppid, inode, newEntryCb)
}

func (p *EBPFResolver) resolveFromKernelMaps(pid, tid, ppid uint32, inode uint64, newEntryCb func(*model.ProcessCacheEntry, error)) *model.ProcessCacheEntry {
	if pid == 0 {
		return nil
	}

	pidb := make([]byte, 4)
	binary.NativeEndian.PutUint32(pidb, pid)

	pidCache, err := p.pidCacheMap.LookupBytes(pidb)
	if err != nil {
		// LookupBytes doesn't return an error if the key is not found thus it is a critical error
		seclog.Errorf("kernel map lookup error: %v", err)
	}
	if pidCache == nil {
		return nil
	}

	// first 4 bytes are the actual cookie
	procCache, err := p.procCacheMap.LookupBytes(pidCache[0:model.SizeOfCookie])
	if err != nil {
		// LookupBytes doesn't return an error if the key is not found thus it is a critical error
		seclog.Errorf("kernel map lookup error: %v", err)
	}
	if procCache == nil {
		return nil
	}

	entry := p.NewProcessCacheEntry(model.PIDContext{Pid: pid, Tid: tid, PPid: ppid, ExecInode: inode})

	cgroupRead, err := entry.CGroup.CGroupPathKey.UnmarshalBinary(procCache)
	if err != nil {
		return nil
	}

	if _, err := entry.UnmarshalProcEntryBinary(procCache[cgroupRead:]); err != nil {
		return nil
	}

	// check that the cache entry correspond to the event
	if entry.FileEvent.Inode != 0 && entry.FileEvent.Inode != entry.ExecInode {
		return nil
	}

	if _, err := entry.UnmarshalPidCacheBinary(pidCache); err != nil {
		return nil
	}

	if err = p.resolveNewProcessCacheEntry(entry); err != nil {
		if newEntryCb != nil {
			newEntryCb(entry, err)
		}

		return nil
	}

	if entry.ExecTime.IsZero() {
		p.insertForkEntry(entry, entry.FileEvent.Inode, entry.CGroup, model.ProcessCacheEntryFromKernelMap, newEntryCb)
	} else {
		p.insertExecEntry(entry, 0, entry.CGroup, model.ProcessCacheEntryFromKernelMap)
	}

	if newEntryCb != nil {
		newEntryCb(entry, nil)
	}

	return entry
}

// allowProcFallback checks whether a procfs fallback lookup is allowed for pid
// by procFallbackLimiter, incrementing procFallbackLimiterDrop when throttled.
// Must be called with the lock held.
func (p *EBPFResolver) allowProcFallback(pid uint32) bool {
	if p.procFallbackLimiter == nil || p.procFallbackLimiter.Allow(pid) {
		return true
	}
	p.procFallbackLimiterDrop.Inc()
	return false
}

// clearProcFallbackLimit removes pid from procFallbackLimiter so a successful
// parent lookup or subsequent PID reuse after exit is not throttled.
// Must be called with the lock held.
func (p *EBPFResolver) clearProcFallbackLimit(pid uint32) {
	if p.procFallbackLimiter != nil {
		p.procFallbackLimiter.Remove(pid)
	}
}

// ResolveFromProcfs resolves the entry from procfs
func (p *EBPFResolver) ResolveFromProcfs(pid uint32, inode uint64, newEntryCb func(*model.ProcessCacheEntry, error)) *model.ProcessCacheEntry {
	p.Lock()
	defer p.Unlock()
	return p.resolveFromProcfs(pid, inode, procResolveMaxDepth, newEntryCb)
}

func (p *EBPFResolver) resolveFromProcfs(pid uint32, inode uint64, maxDepth int, newEntryCb func(*model.ProcessCacheEntry, error)) *model.ProcessCacheEntry {
	if maxDepth < 1 {
		seclog.Tracef("max depth reached during procfs resolution: %d", pid)
		return nil
	}

	if pid == 0 {
		seclog.Tracef("no pid: %d", pid)
		return nil
	}

	proc, err := process.NewProcess(int32(pid))
	if err != nil {
		seclog.Tracef("unable to find pid: %d", pid)
		return nil
	}

	filledProc, err := utils.GetFilledProcess(proc)
	if err != nil {
		seclog.Tracef("unable to get a filled process for pid %d: %d", pid, err)
		return nil
	}

	// ignore kworker/kthreads
	if IsKworker(uint32(filledProc.Ppid), uint32(filledProc.Pid)) {
		return nil
	}

	ppid := uint32(filledProc.Ppid)
	if maxDepth > 1 && ppid != 0 && p.entryCache[ppid] == nil && p.allowProcFallback(ppid) {
		// do not use the inode from the pid context on the parent
		// it may be a different process
		if p.resolveFromProcfs(ppid, 0, maxDepth-1, newEntryCb) != nil {
			p.clearProcFallbackLimit(ppid)
		}
	}

	return p.newEntryFromProcfs(proc, filledProc, inode, model.ProcessCacheEntryFromProcFS, newEntryCb)
}

// SetProcessArgs set arguments to cache entry
func (p *EBPFResolver) SetProcessArgs(pce *model.ProcessCacheEntry) {
	if entry, found := p.argsEnvsCache.Get(pce.ArgsID); found {
		if pce.ArgsTruncated {
			p.argsTruncated.Inc()
		}

		p.argsSize.Add(int64(len(entry.values)))

		pce.ArgsEntry = &model.ArgsEntry{
			Values:    entry.values,
			Truncated: entry.truncated,
		}

		// no need to keep it in LRU now as attached to a process
		p.argsEnvsCache.Remove(pce.ArgsID)
	}
}

// GetProcessArgvScrubbed returns the scrubbed args of the event as an array
func (p *EBPFResolver) GetProcessArgvScrubbed(pr *model.Process) ([]string, bool) {
	if pr.ArgsEntry == nil || pr.ArgsEntry.ScrubbedResolved {
		return pr.Argv, pr.ArgsTruncated
	}

	if p.scrubber != nil && len(pr.ArgsEntry.Values) > 0 {
		pr.ArgsEntry.Lock()
		defer pr.ArgsEntry.Unlock()

		// replace with the scrubbed version
		argv := p.scrubber.ScrubCommand(pr.ArgsEntry.Values[1:])
		pr.ArgsEntry.Values = []string{pr.ArgsEntry.Values[0]}
		pr.ArgsEntry.Values = append(pr.ArgsEntry.Values, argv...)
	}
	pr.ArgsEntry.ScrubbedResolved = true

	return GetProcessArgv(pr)
}

// SetProcessEnvs set envs to cache entry
func (p *EBPFResolver) SetProcessEnvs(pce *model.ProcessCacheEntry) {
	if !p.opts.envsResolutionEnabled {
		return
	}

	if entry, found := p.argsEnvsCache.Get(pce.EnvsID); found {
		if pce.EnvsTruncated {
			p.envsTruncated.Inc()
		}

		p.envsSize.Add(int64(len(entry.values)))

		pce.EnvsEntry = &model.EnvsEntry{
			Values:    entry.values,
			Truncated: entry.truncated,
		}

		// no need to keep it in LRU now as attached to a process
		p.argsEnvsCache.Remove(pce.EnvsID)
	}
}

// GetProcessEnvs returns the envs of the event
func (p *EBPFResolver) GetProcessEnvs(pr *model.Process) ([]string, bool) {
	if pr.EnvsEntry == nil {
		return pr.Envs, pr.EnvsTruncated
	}

	keys, truncated := pr.EnvsEntry.FilterEnvs(p.opts.envsWithValue)
	pr.Envs = keys
	pr.EnvsTruncated = pr.EnvsTruncated || truncated
	return pr.Envs, pr.EnvsTruncated
}

// GetProcessEnvp returns the unscrubbed envs of the event with their values. Use with caution.
func (p *EBPFResolver) GetProcessEnvp(pr *model.Process) ([]string, bool) {
	if pr.EnvsEntry == nil {
		return pr.Envp, pr.EnvsTruncated
	}

	pr.Envp = pr.EnvsEntry.Values
	pr.EnvsTruncated = pr.EnvsTruncated || pr.EnvsEntry.Truncated
	return pr.Envp, pr.EnvsTruncated
}

// SetProcessTTY resolves TTY and cache the result
func (p *EBPFResolver) SetProcessTTY(pce *model.ProcessCacheEntry) string {
	if pce.TTYName == "" && p.opts.ttyFallbackEnabled {
		tty := utils.PidTTY(pce.Pid)
		pce.TTYName = tty
	}
	return pce.TTYName
}

// SetProcessUsersGroups resolves and set users and groups
func (p *EBPFResolver) SetProcessUsersGroups(pce *model.ProcessCacheEntry) {
	pce.User, _ = p.userGroupResolver.ResolveUser(int(pce.Credentials.UID), pce.Process.ContainerContext.ContainerID)
	pce.EUser, _ = p.userGroupResolver.ResolveUser(int(pce.Credentials.EUID), pce.Process.ContainerContext.ContainerID)
	pce.FSUser, _ = p.userGroupResolver.ResolveUser(int(pce.Credentials.FSUID), pce.Process.ContainerContext.ContainerID)

	pce.Group, _ = p.userGroupResolver.ResolveGroup(int(pce.Credentials.GID), pce.Process.ContainerContext.ContainerID)
	pce.EGroup, _ = p.userGroupResolver.ResolveGroup(int(pce.Credentials.EGID), pce.Process.ContainerContext.ContainerID)
	pce.FSGroup, _ = p.userGroupResolver.ResolveGroup(int(pce.Credentials.FSGID), pce.Process.ContainerContext.ContainerID)
}

// Get returns the cache entry for a specified pid
func (p *EBPFResolver) Get(pid uint32) *model.ProcessCacheEntry {
	p.RLock()
	defer p.RUnlock()
	return p.entryCache[pid]
}

// UpdateUID updates the credentials of the provided pid
func (p *EBPFResolver) UpdateUID(pid uint32, e *model.Event) {
	if e.ProcessContext.Pid != e.ProcessContext.Tid {
		return
	}

	p.Lock()
	defer p.Unlock()
	entry := p.entryCache[pid]
	if entry != nil {
		entry.Credentials.UID = e.SetUID.UID
		entry.Credentials.User = e.FieldHandlers.ResolveSetuidUser(e, &e.SetUID)
		entry.Credentials.EUID = e.SetUID.EUID
		entry.Credentials.EUser = e.FieldHandlers.ResolveSetuidEUser(e, &e.SetUID)
		entry.Credentials.FSUID = e.SetUID.FSUID
		entry.Credentials.FSUser = e.FieldHandlers.ResolveSetuidFSUser(e, &e.SetUID)
	}
}

// UpdateGID updates the credentials of the provided pid
func (p *EBPFResolver) UpdateGID(pid uint32, e *model.Event) {
	if e.ProcessContext.Pid != e.ProcessContext.Tid {
		return
	}

	p.Lock()
	defer p.Unlock()
	entry := p.entryCache[pid]
	if entry != nil {
		entry.Credentials.GID = e.SetGID.GID
		entry.Credentials.Group = e.FieldHandlers.ResolveSetgidGroup(e, &e.SetGID)
		entry.Credentials.EGID = e.SetGID.EGID
		entry.Credentials.EGroup = e.FieldHandlers.ResolveSetgidEGroup(e, &e.SetGID)
		entry.Credentials.FSGID = e.SetGID.FSGID
		entry.Credentials.FSGroup = e.FieldHandlers.ResolveSetgidFSGroup(e, &e.SetGID)
	}
}

// UpdateCapset updates the credentials of the provided pid
func (p *EBPFResolver) UpdateCapset(pid uint32, e *model.Event) {
	if e.ProcessContext.Pid != e.ProcessContext.Tid {
		return
	}

	p.Lock()
	defer p.Unlock()
	entry := p.entryCache[pid]
	if entry != nil {
		entry.Credentials.CapEffective = e.Capset.CapEffective
		entry.Credentials.CapPermitted = e.Capset.CapPermitted
	}
}

// UpdateLoginUID updates the AUID of the provided pid
func (p *EBPFResolver) UpdateLoginUID(pid uint32, e *model.Event) {
	if e.ProcessContext.Pid != e.ProcessContext.Tid {
		return
	}

	p.Lock()
	defer p.Unlock()
	entry := p.entryCache[pid]
	if entry != nil {
		entry.Credentials.AUID = e.LoginUIDWrite.AUID
	}
}

// AddTracerMetadata reads tracer metadata from a memfd and adds it to the process cache entry.
func (p *EBPFResolver) AddTracerMetadata(pid uint32, event *model.Event) error {
	fd := event.TracerMemfdSeal.Fd
	fdPath := kernel.HostProc(strconv.Itoa(int(pid)), "fd", strconv.Itoa(int(fd)))

	tmeta, err := tracermetadata.GetTracerMetadataFromPath(fdPath)
	if err != nil {
		return fmt.Errorf("failed to read tracer metadata: %w", err)
	}

	p.applyTracerMetadata(pid, tmeta)
	return nil
}

// hasEntry reports whether pid has a process cache entry.
func (p *EBPFResolver) hasEntry(pid uint32) bool {
	return p.getEntry(pid) != nil
}

// getEntry returns pid's current process cache entry, or nil if absent.
func (p *EBPFResolver) getEntry(pid uint32) *model.ProcessCacheEntry {
	p.RLock()
	defer p.RUnlock()
	return p.entryCache[pid]
}

// SnapshotTracer detects whether a process that started before the agent is
// running a Datadog tracer and, if so, applies its metadata the same way the
// runtime tracer_memfd_seal event handler does.
func (p *EBPFResolver) SnapshotTracer(pid uint32) {
	// Only do the (mildly expensive) /proc/<pid>/fd scan for pids that
	// SyncCache actually entered into the cache — anything else can't be
	// updated downstream anyway.
	if !p.hasEntry(pid) {
		return
	}

	tmeta, err := tracermetadata.GetTracerMetadata(int(pid), kernel.HostProc())
	if err != nil {
		// The common case for non-tracer processes — silent.
		return
	}

	p.applyTracerMetadata(pid, tmeta)
}

// applyTracerMetadata stores tracer metadata on the process cache entry and, when
// span tracking is enabled, resolves the pprof label offsets of a Go process.
// The thread-context readers hang off the OTel process context instead, which a
// tracer publishes separately -- see ResolveOTelProcessContext. Must be called
// WITHOUT the resolver lock held, since ELF I/O happens outside the lock.
func (p *EBPFResolver) applyTracerMetadata(pid uint32, tmeta tracermetadatamodel.TracerMetadata) {
	p.Lock()
	if entry := p.entryCache[pid]; entry != nil {
		entry.Tracer.Metadata = tmeta
		entry.Tracer.MetadataSource = model.TracerMetadataSourceMemfd
	}
	p.Unlock()

	if !p.config.SpanTrackingEnabled || tmeta.TracerLanguage != "go" {
		return
	}

	err := p.resolveGoLabels(pid)
	p.reportSpanCtx(spanCtxStepGoLabels, pid, err)
}

// ResolveOTelProcessContext queues the resolution of the OTel process context
// the given pid publishes.
func (p *EBPFResolver) ResolveOTelProcessContext(pid uint32) {
	if !p.config.SpanTrackingEnabled || p.otelTLSMap == nil {
		return
	}

	p.otelProcCtxLock.Lock()
	defer p.otelProcCtxLock.Unlock()

	if _, pending := p.otelProcCtxPending[pid]; pending {
		return
	}

	select {
	case p.otelProcCtxQueue <- pid:
		p.otelProcCtxPending[pid] = time.Now()
	default:
		p.countSpanCtx(spanCtxStepProcessCtx, spanCtxQueueFull)
		seclog.Warnf("OTel process context queue full, dropping pid %d", pid)
	}
}

// OTelProcessContextSnapshot resolves the OTel process contexts of processes
// that published before the agent was watching. It holds the scratch state one
// Resolve hands to the next, so a walk wants one of these for its whole length
// rather than one per process -- and, being scoped to the walk, releases that
// state when the walk is done.
//
// Not safe for concurrent use.
type OTelProcessContextSnapshot struct {
	resolver *EBPFResolver
	target   *otelthreadctx.Target
}

// NewOTelProcessContextSnapshot returns a snapshot to resolve a walk's
// processes through.
func (p *EBPFResolver) NewOTelProcessContextSnapshot() *OTelProcessContextSnapshot {
	return &OTelProcessContextSnapshot{resolver: p, target: otelthreadctx.NewTarget(kernel.HostProc())}
}

// Resolve resolves the OTel process context of pid.
func (s *OTelProcessContextSnapshot) Resolve(pid uint32) {
	p := s.resolver
	if !p.config.SpanTrackingEnabled || p.otelTLSMap == nil {
		return
	}
	entry := p.getEntry(pid)
	if entry == nil {
		return
	}

	p.resolveAndUpdateOTelTLS(pid, entry, s.target)
	p.ApplyPendingOTelUpdates()
}

// resolveOTelProcessContextLoop drains otelProcCtxQueue and resolves each pid's
// OTel process context
func (p *EBPFResolver) resolveOTelProcessContextLoop(ctx context.Context) {
	// Reused across resolutions: parsing /proc/<pid>/maps is the bulk of a
	// resolution's allocations, and this loop runs one for every process that
	// publishes or updates an OTel process context. Owned by this goroutine,
	// which is why it needs no synchronization.
	target := otelthreadctx.NewTarget(kernel.HostProc())

	for {
		select {
		case <-ctx.Done():
			return
		case pid := <-p.otelProcCtxQueue:
			// Cleared before resolving, so an update that lands while this pid
			// is in flight is queued again rather than lost.
			p.otelProcCtxLock.Lock()
			queuedAt := p.otelProcCtxPending[pid]
			delete(p.otelProcCtxPending, pid)
			p.otelProcCtxLock.Unlock()
			p.reportOTelProcCtxQueueLatency(queuedAt)

			entry := p.getEntry(pid)
			if entry == nil {
				p.countSpanCtx(spanCtxStepProcessCtx, spanCtxNoProcessEntry)
				continue
			}
			p.resolveAndUpdateOTelTLS(pid, entry, target)
		}
	}
}

// resolveAndUpdateOTelTLS resolves pid's OTel process context through target,
// which it rebinds to pid: callers pass a target they own and reuse across
// calls rather than one per resolution.
func (p *EBPFResolver) resolveAndUpdateOTelTLS(pid uint32, entry *model.ProcessCacheEntry, target *otelthreadctx.Target) {
	start := time.Now()
	target.Reset(pid)

	res, err := target.Resolve(otelTLSRegistry{resolver: p, entry: entry})
	var stepErr *otelthreadctx.StepError
	if err != nil && !errors.As(err, &stepErr) {
		stepErr = &otelthreadctx.StepError{Step: otelthreadctx.StepLayout, Err: err}
	}
	if stepErr != nil && stepErr.Step == otelthreadctx.StepProcessContext {
		p.reportSpanCtxError(spanCtxStepProcessCtx, pid, stepErr.Err)
		return
	}
	if res.ProcessContext == nil {
		return
	}
	p.countSpanCtx(spanCtxStepProcessCtx, spanCtxOK)
	seclog.Debugf("read the OTel process context of pid %d", pid)

	p.enqueueOTelTracerMetadata(pid, entry, res.ProcessContext)

	if stepErr != nil && stepErr.Step == otelthreadctx.StepAttributeKeys {
		p.reportSpanCtx(spanCtxStepOTelTLS, pid, stepErr.Err)
		return
	}
	// When LayoutResolved is true, otelTLSRegistry.Register already enqueued
	// attributeKeys before inserting the layout into otelTLSMap.
	if !res.LayoutResolved {
		p.enqueueOTelAttributeKeys(pid, entry, res.AttributeKeys)
	}

	var layoutErr error
	if stepErr != nil {
		layoutErr = stepErr.Err
	}
	p.reportSpanCtx(spanCtxStepOTelTLS, pid, layoutErr)
	if layoutErr == nil || res.LayoutResolved {
		p.reportOTelTLSLatency(start, res.LayoutResolved)
	}
}

// otelTracerUpdate carries a deferred Tracer update for a specific process
// cache entry so mutations happen exclusively on the event-loop goroutine.
type otelTracerUpdate struct {
	pid           uint32
	entry         *model.ProcessCacheEntry
	tmeta         tracermetadatamodel.TracerMetadata
	hasMetadata   bool
	attributeKeys []string
	hasAttrKeys   bool
}

// otelTLSRegistry stores layouts in the otel_tls map.
type otelTLSRegistry struct {
	resolver *EBPFResolver
	entry    *model.ProcessCacheEntry
}

// Registered implements otelthreadctx.Registry.
func (r otelTLSRegistry) Registered(pid uint32) bool {
	value, err := r.resolver.otelTLSMap.LookupBytes(pid)
	if err != nil {
		seclog.Errorf("kernel map lookup error: %v", err)
	}
	return value != nil
}

// Register implements otelthreadctx.Registry.
func (r otelTLSRegistry) Register(pid uint32, layout otelthreadctx.Layout, attributeKeys []string) error {
	r.resolver.enqueueOTelAttributeKeys(pid, r.entry, attributeKeys)
	if err := r.resolver.otelTLSMap.Put(pid, layout.Serialize()); err != nil {
		return fmt.Errorf("%w: %w", errSpanCtxMapError, err)
	}
	return nil
}

func (p *EBPFResolver) enqueueOTelUpdate(u otelTracerUpdate) {
	p.otelUpdatesLock.Lock()
	p.otelUpdates = append(p.otelUpdates, u)
	p.hasOTelUpdates.Store(true)
	p.otelUpdatesLock.Unlock()
}

// enqueueOTelTracerMetadata queues tracer metadata for tracers without a memfd (e.g. PHP).
func (p *EBPFResolver) enqueueOTelTracerMetadata(pid uint32, entry *model.ProcessCacheEntry, procCtx otelprocessctx.ProcessContext) {
	tmeta := otelprocessctx.TracerMetadata(procCtx)
	if tmeta.IsZero() {
		return
	}

	p.enqueueOTelUpdate(otelTracerUpdate{
		pid:         pid,
		entry:       entry,
		tmeta:       tmeta,
		hasMetadata: true,
	})
}

// enqueueOTelAttributeKeys queues the OTel attribute key names for pid.
func (p *EBPFResolver) enqueueOTelAttributeKeys(pid uint32, entry *model.ProcessCacheEntry, attributeKeys []string) {
	p.enqueueOTelUpdate(otelTracerUpdate{
		pid:           pid,
		entry:         entry,
		attributeKeys: attributeKeys,
		hasAttrKeys:   true,
	})
}

// findEntryInExecChain returns target if it is head or one of head's same-PID
// exec ancestors, or nil if target is not part of head's exec chain (e.g. PID
// reuse after exit).
func findEntryInExecChain(head, target *model.ProcessCacheEntry) *model.ProcessCacheEntry {
	if head == nil || target == nil {
		return nil
	}
	pid := head.Pid
	for iterations, pc := 0, head; pc != nil && pc.Pid == pid; iterations, pc = iterations+1, pc.Ancestor {
		if pc == target {
			return pc
		}
		if iterations >= tryReparentMaxIterations {
			break
		}
	}
	return nil
}

// ApplyPendingOTelUpdates applies deferred OTel tracer metadata and thread-local
// attribute key updates to process cache entries. Must be called from the
// event-loop goroutine (or synchronously during Snapshot) so ProcessCacheEntry
// mutations stay single-writer.
func (p *EBPFResolver) ApplyPendingOTelUpdates() {
	if !p.hasOTelUpdates.Load() {
		return
	}

	p.otelUpdatesLock.Lock()
	updates := p.otelUpdates
	p.otelUpdates = nil
	p.hasOTelUpdates.Store(false)
	p.otelUpdatesLock.Unlock()

	if len(updates) == 0 {
		return
	}

	p.Lock()
	for _, u := range updates {
		entry := findEntryInExecChain(p.entryCache[u.pid], u.entry)
		if entry == nil {
			continue
		}
		if u.hasMetadata && entry.Tracer.MetadataSource != model.TracerMetadataSourceMemfd {
			entry.Tracer.Metadata = u.tmeta
			entry.Tracer.MetadataSource = model.TracerMetadataSourceOTelProcessContext
		}
		if u.hasAttrKeys {
			entry.Tracer.ThreadlocalAttributeKeys = u.attributeKeys
		}
	}
	p.Unlock()
}

// UpdateAWSSecurityCredentials records credentials received by the local requesting process.
func (p *EBPFResolver) UpdateAWSSecurityCredentials(pid uint32, e *model.Event) {
	// An egress response belongs to its sender (potentially a local credential
	// broker), not to the process receiving the credentials. Unknown recipients
	// and directions must not enrich a process either.
	if pid == 0 || e.IMDS.Type != model.IMDSResponseType ||
		e.NetworkContext.NetworkDirection != uint32(model.Ingress) ||
		len(e.IMDS.AWS.SecurityCredentials.AccessKeyID) == 0 {
		return
	}

	p.Lock()
	defer p.Unlock()

	entry := p.entryCache[pid]
	if entry == nil {
		return
	}

	// check if this key is already in cache
	for _, key := range entry.AWSSecurityCredentials {
		if key.AccessKeyID == e.IMDS.AWS.SecurityCredentials.AccessKeyID {
			return
		}
	}
	entry.AWSSecurityCredentials = append(entry.AWSSecurityCredentials, e.IMDS.AWS.SecurityCredentials)
}

// FetchAWSSecurityCredentials returns the list of AWS Security Credentials valid at the time of the event for the
// provided process, and prunes expired entries. Credentials are attributed to the process that made the IMDS request,
// so only that process should report them (not its ancestors).
func (p *EBPFResolver) FetchAWSSecurityCredentials(e *model.Event, process *model.Process) []model.AWSSecurityCredentials {
	p.Lock()
	defer p.Unlock()

	// check if we should delete
	var toDelete []int
	for id, key := range process.AWSSecurityCredentials {
		if key.Expiration.Before(e.ResolveEventTime()) {
			toDelete = append([]int{id}, toDelete...)
		}
	}

	// delete expired entries
	for _, id := range toDelete {
		process.AWSSecurityCredentials = append(process.AWSSecurityCredentials[0:id], process.AWSSecurityCredentials[id+1:]...)
	}

	return process.AWSSecurityCredentials
}

// Start starts the resolver
func (p *EBPFResolver) Start(ctx context.Context) error {
	var err error
	if p.inodeFileMap, err = managerhelper.Map(p.manager, "inode_file"); err != nil {
		return err
	}

	if p.procCacheMap, err = managerhelper.Map(p.manager, "proc_cache"); err != nil {
		return err
	}

	if p.pidCacheMap, err = managerhelper.Map(p.manager, "pid_cache"); err != nil {
		return err
	}

	if p.pathIDMap, err = managerhelper.Map(p.manager, "pid_path_keys"); err != nil {
		return err
	}

	if p.kernelThreadPidsMap, err = managerhelper.Map(p.manager, "kernel_thread_pids"); err != nil {
		return err
	}

	if p.goLabelsMap, err = managerhelper.Map(p.manager, "go_labels_procs"); err != nil {
		return err
	}

	// optional map: without it, OTel span context is simply never resolved
	if p.otelTLSMap, err = managerhelper.Map(p.manager, "otel_tls"); err != nil {
		return err
	}

	go p.cacheFlush(ctx)
	go p.resolveOTelProcessContextLoop(ctx)

	return nil
}

func (p *EBPFResolver) cacheFlush(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			procPids, err := process.Pids()
			if err != nil {
				continue
			}
			procPidsMap := make(map[uint32]bool)
			for _, pid := range procPids {
				procPidsMap[uint32(pid)] = true
			}

			p.Lock()
			for pid := range p.entryCache {
				if _, exists := procPidsMap[pid]; !exists {
					if entry := p.entryCache[pid]; entry != nil {
						p.exitedQueue = append(p.exitedQueue, pid)
					}
				}
			}
			p.Unlock()
		case <-ctx.Done():
			return
		}
	}
}

// SyncCache snapshots /proc for the provided pid.
func (p *EBPFResolver) SyncCache(proc *process.Process) {
	p.Lock()
	defer p.Unlock()

	filledProc, err := utils.GetFilledProcess(proc)
	if err != nil {
		seclog.Tracef("unable to get a filled process for %d: %v", proc.Pid, err)
		return
	}

	// ignore kworker/kthreads
	if IsKworker(uint32(filledProc.Ppid), uint32(filledProc.Pid)) {
		value := uint8(1)
		if err = p.kernelThreadPidsMap.Put(uint32(filledProc.Pid), value); err != nil {
			seclog.Errorf("couldn't push kernel_thread_pids entry to kernel space: %s", err)
		}
		return
	}

	if entry := p.newEntryFromProcfs(proc, filledProc, 0, model.ProcessCacheEntryFromSnapshot, nil); entry != nil {
		p.syncKernelMaps(entry)
	}
}

func (p *EBPFResolver) syncKernelMaps(entry *model.ProcessCacheEntry) {
	bootTime := p.timeResolver.GetBootTime()

	// insert new entry in kernel maps
	procCacheEntryB := make([]byte, model.ProcCacheEntrySize)
	_, err := entry.Process.MarshalProcCache(procCacheEntryB, bootTime)
	if err != nil {
		seclog.Errorf("couldn't marshal proc_cache entry: %s", err)
	} else {
		if err = p.procCacheMap.Put(entry.Cookie, procCacheEntryB); err != nil {
			seclog.Errorf("couldn't push proc_cache entry to kernel space: %s", err)
		}
	}
	pidCacheEntryB := make([]byte, model.PidCacheEntrySize)
	_, err = entry.Process.MarshalPidCache(pidCacheEntryB, bootTime)
	if err != nil {
		seclog.Errorf("couldn't marshal pid_cache entry: %s", err)
	} else {
		if err = p.pidCacheMap.Put(entry.PIDContext.Pid, pidCacheEntryB); err != nil {
			seclog.Errorf("couldn't push pid_cache entry to kernel space: %s", err)
		}
	}

	if !entry.FileEvent.PathKey.IsNull() {
		buffer, err := entry.FileEvent.PathKey.MarshalBinary()
		if err != nil {
			seclog.Errorf("couldn't marshal path key: %s", err)
		} else if err = p.pathIDMap.Put(entry.PIDContext.Pid, buffer); err != nil {
			seclog.Errorf("couldn't push path_id entry to kernel space: %s", err)
		}
	}
}

const procfsDeletedSuffix = " (deleted)"

// sameExecutableImage reports whether prev and current refer to the same
// executable image, using currentInode (the inode read from /proc before any
// sanitization). It supports regular paths, unlinked binaries, and fileless
// (memfd) entries (whose /proc/<pid>/exe readlink carries a " (deleted)" suffix).
func sameExecutableImage(prev, current *model.ProcessCacheEntry, currentInode uint64) bool {
	if currentInode == 0 || prev.FileEvent.Inode != currentInode {
		return false
	}
	prevPath := strings.TrimSuffix(prev.FileEvent.PathnameStr, procfsDeletedSuffix)
	currPath := strings.TrimSuffix(current.FileEvent.PathnameStr, procfsDeletedSuffix)
	if currPath != "" || prevPath != "" {
		return prevPath == currPath
	}
	prevBase := strings.TrimSuffix(prev.FileEvent.BasenameStr, procfsDeletedSuffix)
	currBase := strings.TrimSuffix(current.FileEvent.BasenameStr, procfsDeletedSuffix)
	return currBase != "" && prevBase == currBase
}

// newEntryFromProcfs creates a new process cache entry by snapshotting /proc for the provided pid
func (p *EBPFResolver) newEntryFromProcfs(proc *process.Process, filledProc *utils.FilledProcess, inode uint64, source uint64, newEntryCb func(*model.ProcessCacheEntry, error)) *model.ProcessCacheEntry {
	pid := uint32(proc.Pid)

	entry := p.NewProcessCacheEntry(model.PIDContext{Pid: pid, Tid: pid})

	// update the cache entry
	if err := p.enrichEventFromProcfs(entry, proc, filledProc); err != nil {
		seclog.Trace(err)
		return nil
	}

	// use the inode from the pid context if set so that we don't propagate a potentially wrong inode
	// it may happen if the activity is from a process (same pid) that was replaced since then.
	if inode != 0 {
		if entry.FileEvent.Inode != inode {
			procfsInode := entry.FileEvent.Inode
			seclog.Debugf("inode mismatch, using inode from pid context %d: %d != %d", pid, procfsInode, inode)

			entry.FileEvent.Inode = inode
			// The current executable is not the image observed by the event.
			entry.FileCapabilities = model.FileCapabilities{}
			entry.IsParentMissing = true
			entry.IsProcfsInodeMismatched = true
			p.inodeErrStats[inodeErrTagProcfsMismatch].Inc()

			// If /proc still reports the same executable image as the cached entry
			// for this PID, the process did not exec; the triggering event carried
			// a stale or mismatched inode. Return a transient entry linked to prev's
			// ancestor without overwriting entryCache[pid], linking entry as a
			// same-PID exec of prev, or emitting a synthetic related exec event.
			if prev := p.entryCache[pid]; prev != nil && sameExecutableImage(prev, entry, procfsInode) {
				entry.Source = source
				if prev.Ancestor != nil {
					if prev.IsExec {
						entry.SetExecParent(prev.Ancestor)
						entry.IsExecExec = prev.IsExecExec
					} else {
						entry.SetForkParent(prev.Ancestor)
					}
					if prev.Ancestor.Pid != entry.Pid {
						entry.PPid = prev.Ancestor.Pid
					} else if prev.PPid != 0 {
						entry.PPid = prev.PPid
					}
				} else {
					if prev.IsExec {
						entry.SetAsExec()
					}
					if prev.PPid != 0 {
						entry.PPid = prev.PPid
					}
				}
				entry.CGroup = prev.CGroup
				entry.Process.ContainerContext = prev.Process.ContainerContext
				if p.userSessionResolver != nil {
					p.userSessionResolver.HandleSSHUserSessionFromPCE(entry)
				}
				return entry
			}
		}
	}

	parent := p.entryCache[entry.PPid]
	if parent != nil {
		if parent.EqualsForProcfs(entry) {
			entry.SetForkParent(parent)
		} else if prev := p.entryCache[pid]; prev != nil { // exec-exec
			entry.SetExecParent(prev)
		} else { // exec
			entry.SetExecParent(parent)
		}
	} else if pid == 1 {
		entry.SetAsExec()
	} else {
		seclog.Debugf("unable to set the type of process, not pid 1, no parent in cache: %+v", entry)
	}

	// snapshot SSH session
	if p.userSessionResolver != nil {
		p.userSessionResolver.HandleSSHUserSessionFromPCE(entry)
	}

	// use an empty cgroup context to force the fallback to resolve the cgroup
	// we don't want to use the cgroup of the entry has it can be inherited from the parent.
	p.insertEntry(entry, model.CGroupContext{}, source)

	seclog.Tracef("New process cache entry added: %s %s %d/%d", entry.Comm, entry.FileEvent.PathnameStr, pid, entry.FileEvent.Inode)

	if newEntryCb != nil {
		newEntryCb(entry, nil)
	}

	return entry
}

// ToJSON return a json version of the cache
func (p *EBPFResolver) ToJSON(raw bool) ([]byte, error) {
	dump := struct {
		Entries []json.RawMessage
	}{}

	p.Walk(func(entry *model.ProcessCacheEntry) {
		var (
			d   []byte
			err error
		)

		if raw {
			d, err = json.Marshal(entry)
		} else {
			e := struct {
				PID             uint32
				PPID            uint32
				Path            string
				Inode           uint64
				MountID         uint32
				Source          string
				ExecInode       uint64
				IsExec          bool
				IsParentMissing bool
				CGroup          string
				ContainerID     string
			}{
				PID:             entry.Pid,
				PPID:            entry.PPid,
				Path:            entry.FileEvent.PathnameStr,
				Inode:           entry.FileEvent.Inode,
				MountID:         entry.FileEvent.MountID,
				Source:          model.ProcessSourceToString(entry.Source),
				ExecInode:       entry.ExecInode,
				IsExec:          entry.IsExec,
				IsParentMissing: entry.IsParentMissing,
				CGroup:          string(entry.CGroup.CGroupID),
				ContainerID:     string(entry.Process.ContainerContext.ContainerID),
			}

			d, err = json.Marshal(e)
		}

		if err == nil {
			dump.Entries = append(dump.Entries, d)
		}
	})

	return json.Marshal(dump)
}

func (p *EBPFResolver) toDot(writer io.Writer, entry *model.ProcessCacheEntry, already map[string]bool, withArgs bool) {
	for entry != nil {
		label := entry.Comm + ":" + strconv.FormatUint(uint64(entry.Pid), 10)
		if _, exists := already[label]; !exists {
			if !entry.ExitTime.IsZero() {
				label = "[" + label + "]"
			}

			if withArgs {
				argv, _ := p.GetProcessArgvScrubbed(&entry.Process)
				fmt.Fprintf(writer, `"%d:%s" [label="%s", comment="%s"];`, entry.Pid, entry.Comm, label, strings.Join(argv, " "))
			} else {
				fmt.Fprintf(writer, `"%d:%s" [label="%s"];`, entry.Pid, entry.Comm, label)
			}
			fmt.Fprintln(writer)

			already[label] = true
		}

		if entry.Ancestor != nil {
			relation := fmt.Sprintf(`"%d:%s" -> "%d:%s";`, entry.Ancestor.Pid, entry.Ancestor.Comm, entry.Pid, entry.Comm)
			if _, exists := already[relation]; !exists {
				fmt.Fprintln(writer, relation)

				already[relation] = true
			}
		}

		entry = entry.Ancestor
	}
}

// ToDot create a temp file and dump the cache
func (p *EBPFResolver) ToDot(withArgs bool) (string, error) {
	dump, err := os.CreateTemp("/tmp", "process-cache-dump-")
	if err != nil {
		return "", err
	}

	defer dump.Close()

	if err := os.Chmod(dump.Name(), 0400); err != nil {
		return "", err
	}

	p.RLock()
	defer p.RUnlock()

	fmt.Fprintf(dump, "digraph ProcessTree {\n")

	already := make(map[string]bool)
	for _, entry := range p.entryCache {
		p.toDot(dump, entry, already, withArgs)
	}

	fmt.Fprintf(dump, `}`)

	if err = dump.Close(); err != nil {
		return "", fmt.Errorf("could not close file [%s]: %w", dump.Name(), err)
	}
	return dump.Name(), nil
}

// getEntryCacheSize returns the cache size of the process resolver
func (p *EBPFResolver) getEntryCacheSize() float64 {
	p.RLock()
	defer p.RUnlock()
	return float64(len(p.entryCache))
}

// SetState sets the process resolver state
func (p *EBPFResolver) SetState(state int64) {
	p.state.Store(state)
}

// Walk iterates through the entire tree and call the provided callback on each entry
func (p *EBPFResolver) Walk(callback func(entry *model.ProcessCacheEntry)) {
	p.RLock()
	defer p.RUnlock()

	for _, entry := range p.entryCache {
		callback(entry)
	}
}

// UpdateProcessContexts replaces the cgroup and container contexts of the given process together
func (p *EBPFResolver) UpdateProcessContexts(pce *model.ProcessCacheEntry, cgroupContext model.CGroupContext, containerContext model.ContainerContext) {
	p.Lock()
	defer p.Unlock()

	if cgroupContext.IsNull() {
		return
	}

	hadContainerContext := pce.Process.ContainerContext.ContainerID != "" || pce.Process.ContainerContext.PodUID != ""
	hasContainerContext := containerContext.ContainerID != "" || containerContext.PodUID != ""
	if hadContainerContext && !hasContainerContext {
		p.containerContextCleared.Inc()
	}

	// CallReleaseCallback panics on a nil Releasable
	if containerContext.Releasable == nil {
		containerContext.Releasable = &model.Releasable{}
	}

	pce.Process.CGroup = cgroupContext
	pce.Process.ContainerContext = containerContext
}

// UpdateSID updates the SID of the given process cache entry
func (p *EBPFResolver) UpdateSID(pce *model.ProcessCacheEntry, sid uint32) {
	p.RLock()
	currSID := pce.SID
	p.RUnlock()

	if currSID == sid {
		return
	}

	p.Lock()
	defer p.Unlock()

	pce.SID = sid
}

// UpdateMntNS updates the mount namespace of the given process cache entry
func (p *EBPFResolver) UpdateMntNS(pce *model.ProcessCacheEntry, mntNS uint32) {
	p.RLock()
	currMntNS := pce.MntNS
	p.RUnlock()

	if currMntNS == mntNS {
		return
	}

	p.Lock()
	defer p.Unlock()

	// keep the namespace from fork or exec, a first resolution of an unknown one isn't a change
	if pce.InitialMntNS == 0 {
		pce.InitialMntNS = currMntNS
	}
	pce.MntNS = mntNS
	if p.mountResolver != nil {
		p.mountResolver.SetPidMntNs(pce.Pid, mntNS)
	}
}

const (
	inodeErrTagForkParentMissing = "type:fork_parent_missing"
	inodeErrTagExecParentMissing = "type:exec_parent_missing"
	inodeErrTagProcfsMismatch    = "type:procfs_mismatch"
)

func allInodeErrTags() []string {
	return []string{
		inodeErrTagForkParentMissing,
		inodeErrTagExecParentMissing,
		inodeErrTagProcfsMismatch,
	}
}

// NewEBPFResolver returns a new process resolver
func NewEBPFResolver(manager *manager.Manager, config *config.Config, statsdClient statsd.ClientInterface,
	scrubber *utils.Scrubber, mountResolver mount.ResolverInterface,
	cgroupResolver *cgroup.Resolver, userGroupResolver *usergroup.Resolver, timeResolver *stime.Resolver,
	pathResolver spath.ResolverInterface, envVarsResolver *envvars.Resolver, userSessionResolver *usersessions.Resolver, opts *ResolverOpts) (*EBPFResolver, error) {
	argsEnvsCache, err := simplelru.NewLRU[uint64, *argsEnvsCacheEntry](maxParallelArgsEnvs, nil)
	if err != nil {
		return nil, err
	}

	p := &EBPFResolver{
		manager:                      manager,
		config:                       config,
		statsdClient:                 statsdClient,
		scrubber:                     scrubber,
		entryCache:                   make(map[uint32]*model.ProcessCacheEntry),
		opts:                         *opts,
		argsEnvsCache:                argsEnvsCache,
		state:                        atomic.NewInt64(Snapshotting),
		hitsStats:                    map[string]*atomic.Int64{},
		missStats:                    atomic.NewInt64(0),
		addedEntriesFromEvent:        atomic.NewInt64(0),
		addedEntriesFromKernelMap:    atomic.NewInt64(0),
		addedEntriesFromProcFS:       atomic.NewInt64(0),
		flushedEntries:               atomic.NewInt64(0),
		pathErrStats:                 atomic.NewInt64(0),
		containerContextCleared:      atomic.NewInt64(0),
		argsTruncated:                atomic.NewInt64(0),
		argsSize:                     atomic.NewInt64(0),
		envsTruncated:                atomic.NewInt64(0),
		envsSize:                     atomic.NewInt64(0),
		brokenLineage:                atomic.NewInt64(0),
		reparentSuccessStats:         make(map[string]*atomic.Int64),
		reparentFailedStats:          make(map[string]*atomic.Int64),
		reparentProcfsResolutionOk:   atomic.NewInt64(0),
		reparentProcfsResolutionFail: atomic.NewInt64(0),
		procFallbackLimiterDrop:      atomic.NewInt64(0),
		inodeErrStats:                make(map[string]*atomic.Int64),
		spanCtxStats:                 newSpanCtxStats(),
		mountResolver:                mountResolver,
		cgroupResolver:               cgroupResolver,
		userGroupResolver:            userGroupResolver,
		timeResolver:                 timeResolver,
		pathResolver:                 pathResolver,
		envVarsResolver:              envVarsResolver,
		userSessionResolver:          userSessionResolver,
		otelProcCtxQueue:             make(chan uint32, otelProcCtxQueueSize),
		otelProcCtxPending:           make(map[uint32]time.Time),
	}

	for _, t := range metrics.AllTypesTags {
		p.hitsStats[t] = atomic.NewInt64(0)
	}

	for _, tag := range metrics.AllReparentCallpathTags {
		p.reparentSuccessStats[tag] = atomic.NewInt64(0)
		p.reparentFailedStats[tag] = atomic.NewInt64(0)
	}

	for _, tag := range allInodeErrTags() {
		p.inodeErrStats[tag] = atomic.NewInt64(0)
	}

	// Create rate limiter that allows for 128 pids
	limiter, err := utils.NewLimiter[uint32](128, numAllowedPIDsToResolvePerPeriod, procFallbackLimiterPeriod)
	if err != nil {
		return nil, err
	}
	p.procFallbackLimiter = limiter

	return p, nil
}
