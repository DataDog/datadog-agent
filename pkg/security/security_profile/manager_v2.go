// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package securityprofile holds security profiles related files
package securityprofile

import (
	"bytes"
	"container/heap"
	"container/list"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"
	ebpfmanager "github.com/DataDog/ebpf-manager"
	"github.com/cilium/ebpf"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/hashicorp/golang-lru/v2/simplelru"
	"go.uber.org/atomic"

	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	"github.com/DataDog/datadog-agent/pkg/security/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	"github.com/DataDog/datadog-agent/pkg/security/probe/managerhelper"
	"github.com/DataDog/datadog-agent/pkg/security/proto/api"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/securitycontext"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/tags"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
	activity_tree "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree"
	mtdt "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree/metadata"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/storage"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/storage/backend"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/version"
)

type pendingProfile struct {
	workloadID containerutils.WorkloadID
	firstSeen  time.Time
	events     *list.List
}

// sampleCookieEntry maps a kernel dedup cookie to the profile and tree nodes it refreshes.
type sampleCookieEntry struct {
	profile       *profile.Profile
	processNode   *activity_tree.ProcessNode
	eventNodeBase *activity_tree.NodeBase
	imageTag      string
}

// isOrphaned reports whether the nodes this cookie points at have been evicted. A
// ProcessNode can outlive the node sampled under it, so the leaf is checked too.
// Callers must hold e.profile's lock.
func (e sampleCookieEntry) isOrphaned() bool {
	if e.processNode == nil || e.processNode.SeenIsEmpty() {
		return true
	}
	return e.eventNodeBase != nil && e.eventNodeBase.SeenIsEmpty()
}

// sampleCookieMapSize sums the enabled kernel dedup maps. The kernel assumes a cookie it
// refreshes is still mapped here, so a smaller LRU turns refreshes into misses and lets
// nodes of running workloads be evicted.
func sampleCookieMapSize(cfg *config.Config) int {
	var size int
	if cfg.RuntimeSecurity.EventSamplingEnabledFor(model.FileOpenEventType) {
		size += probes.OpenSamplesMaxEntries
	}
	if cfg.RuntimeSecurity.EventSamplingEnabledFor(model.BindEventType) {
		size += probes.BindSamplesMaxEntries
	}
	if cfg.RuntimeSecurity.EventSamplingEnabledFor(model.ConnectEventType) {
		size += probes.ConnectSamplesMaxEntries
	}
	if size == 0 {
		// lru.New rejects non-positive sizes.
		return 1
	}
	return size
}

const (
	metricSourceRuntime = iota
	metricSourceReplay
	metricSourceRelated
	metricSourceCount
)

// insertionErrorKey identifies an event error or an unexpected activity-tree insertion failure by
// event type, a bounded error-type label and the outcome of the event.
type insertionErrorKey struct {
	eventType model.EventType
	errorType string
	outcome   string
}

// Outcomes of an event counted as an insertion error
const (
	insertionErrorKept         = "kept"
	insertionErrorUnattributed = "unattributed"
	insertionErrorDropped      = "dropped"
)

var insertionErrorOutcomes = []string{insertionErrorKept, insertionErrorUnattributed, insertionErrorDropped}

// perEventTypeMetrics holds the precomputed statsd tags and the counters for a
// (source, event_type) pair.
type perEventTypeMetrics struct {
	tags            []string
	eventsImmediate *atomic.Uint64
	eventsDelayed   *atomic.Uint64
	eventsDropped   *atomic.Uint64
}

// persistenceMetricsKey identifies a persistence metrics bucket by the storage
// request attributes that make up its statsd tags.
type persistenceMetricsKey struct {
	format      config.StorageFormat
	storageType config.StorageType
	compression bool
}

// persistenceMetrics holds the precomputed statsd tags and the counters for a
// given (format, storage_type, compression) persistence bucket.
type persistenceMetrics struct {
	tags              []string
	sizeInBytes       *atomic.Uint64
	persistedProfiles *atomic.Uint64
}

type ManagerV2 struct {
	config        *config.Config
	statsdClient  statsd.ClientInterface
	resolvers     *resolvers.EBPFResolvers
	kernelVersion *kernel.Version

	sendAnomalyDetection func(*model.Event)
	triggerNopEvent      func() error
	afterProfileLookup   func()
	pendingEventsReady   atomic.Bool
	nopWakeupPending     atomic.Bool
	// beforeAnomalyClaim lets tests interleave a merge between the insertion of an event and the claim
	// of its anomaly emission. Nil outside tests.
	beforeAnomalyClaim func()

	hostname string

	startTimeMono int64

	profiles     map[cgroupModel.WorkloadSelector]*profile.Profile
	profilesLock sync.Mutex
	pathsReducer *activity_tree.PathsReducer

	eventFiltering map[eventFilteringEntry]*atomic.Uint64

	insertionErrors map[insertionErrorKey]*atomic.Uint64

	eventMetrics [metricSourceCount]map[model.EventType]*perEventTypeMetrics

	// storage
	localStorage              *storage.Directory
	remoteStorage             *storage.ActivityDumpRemoteStorageForwarder
	configuredStorageRequests map[config.StorageFormat][]config.StorageRequest
	persistLock               sync.Mutex

	profilePendingEvents     map[containerutils.CGroupID]*pendingProfile
	profilePendingEventsLock sync.Mutex

	// Metrics counters (gauges that need to be tracked)
	queueSize       *atomic.Uint64 // total events currently queued (gauge)
	pendingProfiles *atomic.Uint64 // cgroups currently waiting for tags

	// Track cgroups with resolved tags (for cgroups_resolved gauge)
	resolvedCgroups     map[containerutils.CGroupID]struct{}
	resolvedCgroupsLock sync.Mutex

	// Pending profile removals (selector -> time when removal was queued)
	pendingProfileRemovals     map[cgroupModel.WorkloadSelector]time.Time
	pendingProfileRemovalsLock sync.Mutex

	// Sample refresh: maps kernel dedup cookie → (process node, event node, imageTag)
	sampleCookieMap       *lru.Cache[uint64, sampleCookieEntry]
	sampleRefreshReceived *atomic.Uint64
	sampleRefreshHits     *atomic.Uint64
	sampleRefreshMisses   *atomic.Uint64
	agentOpensSkipped     *atomic.Uint64

	// Counters accumulated outside the SendStats path (ticker callbacks, tag
	// resolution) and flushed once per SendStats cycle, like the other counters above.
	tagResolutionEventsDropped  *atomic.Uint64
	tagResolutionCgroupsExpired *atomic.Uint64
	tagResolutionCappedCgroup   *atomic.Uint64
	tagResolutionCappedTotal    *atomic.Uint64
	evictionRuns                *atomic.Uint64

	// Per-(format, storage_type, compression) persistence counters, precomputed from
	// the configured storage requests and flushed in SendStats.
	persistenceMetrics map[persistenceMetricsKey]*persistenceMetrics

	containerFilters workloadfilter.FilterBundle
	imageExcluder    *imageExcluder
	agentWorkload    *agentWorkload

	// excludedCgroupsMap holds cgroup inodes skipped by the in-kernel event samplers.
	// excludedCgroupsLock is a leaf lock serializing excludedCgroupsCache and map updates.
	excludedCgroupsMap   cgroupExclusionMap
	excludedCgroupsCache *simplelru.LRU[uint64, excludedCgroupEntry]
	excludedAliasInodes  map[uint64][]uint64
	excludedAliasOwner   map[uint64]uint64
	excludedCgroupsLock  sync.Mutex
	syscallUsageMap      pidUsageMap

	// sampleMaps are the kernel sample maps of the enabled samplers, by event type.
	sampleMaps map[model.EventType]*ebpf.Map

	// cooldownExpiries are the nodes and image tags whose anomaly event cooldown is running, by node then
	// image tag, ordered by expiration time in cooldownExpiryHeap. When a cooldown expires, the sample
	// cookies of the node for that image tag are removed from the kernel sample maps. Keyed by node first,
	// so that a path-pattern merge moves the expiries of a folded node without scanning the others.
	cooldownExpiries     map[*activity_tree.NodeBase]map[string]*cooldownExpiry
	cooldownExpiryHeap   cooldownExpiryHeap
	cooldownExpiriesLock sync.Mutex
}

// sampleMapNames are the kernel sample maps, by the event type they sample.
var sampleMapNames = map[model.EventType]string{
	model.FileOpenEventType: "open_samples",
	model.BindEventType:     "bind_samples",
	model.ConnectEventType:  "connect_samples",
}

// sampleEntry mirrors struct sample_entry_t, the value of the kernel sample maps.
type sampleEntry struct {
	Cookie        uint64
	LastRefreshNs uint64
}

// cooldownKey is a node and an image tag: each image tag of a node has its own anomaly event cooldown, so the
// sample cookies of a node are released per image tag. The cookie of a kernel sample key belongs to the process,
// hence to the image tag, of the event that minted it: releasing it when the cooldown of another image tag
// expires would delay or anticipate the anomalies of its own image tag.
type cooldownKey struct {
	node     *activity_tree.NodeBase
	imageTag string
}

// cooldownExpiry is a node and an image tag whose anomaly event cooldown is running.
type cooldownExpiry struct {
	node      *activity_tree.NodeBase
	imageTag  string
	eventType model.EventType
	expiresAt time.Time
	index     int
}

// cooldownExpiryHeap is a min-heap of cooldownExpiry ordered by expiresAt.
type cooldownExpiryHeap []*cooldownExpiry

func (h cooldownExpiryHeap) Len() int           { return len(h) }
func (h cooldownExpiryHeap) Less(i, j int) bool { return h[i].expiresAt.Before(h[j].expiresAt) }
func (h cooldownExpiryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *cooldownExpiryHeap) Push(x any) {
	expiry := x.(*cooldownExpiry)
	expiry.index = len(*h)
	*h = append(*h, expiry)
}

func (h *cooldownExpiryHeap) Pop() any {
	old := *h
	n := len(old)
	expiry := old[n-1]
	old[n-1] = nil
	expiry.index = -1
	*h = old[:n-1]
	return expiry
}

const excludedCgroupRefreshInterval = time.Second

var (
	errWorkloadExcluded          = errors.New("workload excluded")
	errWorkloadExcludedTransient = errors.New("workload excluded pending pod tags")
)

const syscallUsageValueSize = 200 // matches sizeof(struct syscall_usage_t) in structs/syscalls.h; u32 excluded is at offset 0

type cgroupExclusionMap interface {
	Put(key, value any) error
	Delete(key any) error
}

type pidUsageMap interface {
	Lookup(key, valueOut any) error
	Delete(key any) error
}

type excludedCgroupEntry struct {
	flags     uint8
	updatedAt time.Time
}

func NewManagerV2(cfg *config.Config, statsdClient statsd.ClientInterface, ebpfManager *ebpfmanager.Manager, resolvers *resolvers.EBPFResolvers, kernelVersion *kernel.Version, dumpHandler backend.ActivityDumpHandler, sendAnomalyDetection func(*model.Event), triggerNopEvent func() error, hostname string, startTime time.Time, filterStore workloadfilter.Component) (*ManagerV2, error) {
	var excludedCgroupsMap cgroupExclusionMap
	if ebpfManager != nil && cfg.RuntimeSecurity.AnyEventSamplingEnabled() {
		m, err := managerhelper.Map(ebpfManager, "excluded_cgroups")
		if err != nil {
			return nil, err
		}
		excludedCgroupsMap = m
	}
	var syscallUsageMap pidUsageMap
	if ebpfManager != nil && cfg.RuntimeSecurity.SecurityProfileV2EnabledFor(model.SyscallsEventType) {
		m, err := managerhelper.Map(ebpfManager, "syscall_usage")
		if err != nil {
			return nil, err
		}
		syscallUsageMap = m
	}
	var sampleMaps map[model.EventType]*ebpf.Map
	if cfg.RuntimeSecurity.AnomalyDetectionEventCooldown > 0 {
		var err error
		sampleMaps, err = enabledSampleMaps(cfg, ebpfManager)
		if err != nil {
			return nil, err
		}
	}

	if cfg.RuntimeSecurity.SecurityProfileV2ClearLocalProfilesOnStart {
		if err := storage.ClearLocalProfilesOnStart(cfg.RuntimeSecurity.ActivityDumpLocalStorageDirectory); err != nil {
			return nil, fmt.Errorf("couldn't clear local security profiles: %w", err)
		}
	}

	localStorage, err := storage.NewDirectory(cfg.RuntimeSecurity.ActivityDumpLocalStorageDirectory, cfg.RuntimeSecurity.ActivityDumpLocalStorageMaxDumpsCount)
	if err != nil {
		return nil, fmt.Errorf("couldn't instantiate the local storage: %w", err)
	}

	remoteStorage, err := storage.NewActivityDumpRemoteStorageForwarder(dumpHandler)
	if err != nil {
		return nil, fmt.Errorf("couldn't instantiate the remote storage forwarder: %w", err)
	}

	var configuredStorageRequests []config.StorageRequest
	for _, format := range cfg.RuntimeSecurity.ActivityDumpLocalStorageFormats {
		configuredStorageRequests = append(configuredStorageRequests, config.NewStorageRequest(
			config.LocalStorage,
			format,
			cfg.RuntimeSecurity.ActivityDumpLocalStorageCompression,
			cfg.RuntimeSecurity.ActivityDumpLocalStorageDirectory,
		))
	}

	configuredStorageRequests = append(configuredStorageRequests, config.NewStorageRequest(
		config.RemoteStorage,
		config.Protobuf,
		true, // force remote compression
		"",
	))

	cookieMap, err := lru.New[uint64, sampleCookieEntry](sampleCookieMapSize(cfg))
	if err != nil {
		return nil, fmt.Errorf("couldn't instantiate the sample cookie map: %w", err)
	}

	excludedCgroupsCache, err := simplelru.NewLRU[uint64, excludedCgroupEntry](probes.ExcludedCgroupsMaxEntries, nil)
	if err != nil {
		return nil, fmt.Errorf("couldn't instantiate the excluded cgroups cache: %w", err)
	}

	var containerFilter workloadfilter.FilterBundle
	if filterStore != nil {
		containerFilter = filterStore.GetContainerRuntimeSecurityFilters()
		if errs := containerFilter.GetErrors(); len(errs) > 0 {
			return nil, errors.Join(errs...)
		}
	}

	imgExcluder, err := newImageExcluder(cfg.RuntimeSecurity.SecurityProfileV2ExcludedImages)
	if err != nil {
		return nil, fmt.Errorf("couldn't build security profile v2 image excluder: %w", err)
	}

	m := &ManagerV2{
		config:                      cfg,
		statsdClient:                statsdClient,
		resolvers:                   resolvers,
		kernelVersion:               kernelVersion,
		profilePendingEvents:        make(map[containerutils.CGroupID]*pendingProfile),
		queueSize:                   atomic.NewUint64(0),
		pendingProfiles:             atomic.NewUint64(0),
		pathsReducer:                activity_tree.NewPathsReducer(),
		profiles:                    make(map[cgroupModel.WorkloadSelector]*profile.Profile),
		localStorage:                localStorage,
		remoteStorage:               remoteStorage,
		configuredStorageRequests:   perFormatStorageRequests(configuredStorageRequests),
		hostname:                    hostname,
		startTimeMono:               resolvers.TimeResolver.ComputeMonotonicTimestamp(startTime),
		sendAnomalyDetection:        sendAnomalyDetection,
		triggerNopEvent:             triggerNopEvent,
		eventFiltering:              make(map[eventFilteringEntry]*atomic.Uint64),
		insertionErrors:             make(map[insertionErrorKey]*atomic.Uint64),
		resolvedCgroups:             make(map[containerutils.CGroupID]struct{}),
		pendingProfileRemovals:      make(map[cgroupModel.WorkloadSelector]time.Time),
		sampleCookieMap:             cookieMap,
		sampleRefreshReceived:       atomic.NewUint64(0),
		sampleRefreshHits:           atomic.NewUint64(0),
		sampleRefreshMisses:         atomic.NewUint64(0),
		agentOpensSkipped:           atomic.NewUint64(0),
		tagResolutionEventsDropped:  atomic.NewUint64(0),
		tagResolutionCgroupsExpired: atomic.NewUint64(0),
		tagResolutionCappedCgroup:   atomic.NewUint64(0),
		tagResolutionCappedTotal:    atomic.NewUint64(0),
		evictionRuns:                atomic.NewUint64(0),
		containerFilters:            containerFilter,
		imageExcluder:               imgExcluder,
		agentWorkload:               newOwnAgentWorkload(),
		excludedCgroupsMap:          excludedCgroupsMap,
		excludedCgroupsCache:        excludedCgroupsCache,
		syscallUsageMap:             syscallUsageMap,
		sampleMaps:                  sampleMaps,
		cooldownExpiries:            make(map[*activity_tree.NodeBase]map[string]*cooldownExpiry),
	}

	m.initMetricsMap()
	m.initEventMetrics()
	m.initPersistenceMetrics()
	return m, nil
}

// enabledSampleMaps returns the kernel sample maps of the enabled samplers, by event type.
func enabledSampleMaps(cfg *config.Config, ebpfManager *ebpfmanager.Manager) (map[model.EventType]*ebpf.Map, error) {
	sampleMaps := make(map[model.EventType]*ebpf.Map, len(sampleMapNames))
	if ebpfManager == nil {
		return sampleMaps, nil
	}
	for eventType, mapName := range sampleMapNames {
		if !cfg.RuntimeSecurity.EventSamplingEnabledFor(eventType) {
			continue
		}
		sampleMap, err := managerhelper.Map(ebpfManager, mapName)
		if err != nil {
			return nil, err
		}
		sampleMaps[eventType] = sampleMap
	}
	return sampleMaps, nil
}

// initMetricsMap initializes the event filtering metrics map with all combinations of event types, states, and results
func (m *ManagerV2) initMetricsMap() {
	for i := range model.MaxKernelEventType {
		for _, errorType := range activity_tree.InsertionErrorTypes {
			for _, outcome := range insertionErrorOutcomes {
				m.insertionErrors[insertionErrorKey{eventType: i, errorType: errorType, outcome: outcome}] = atomic.NewUint64(0)
			}
		}
		for _, state := range model.AllEventFilteringProfileState {
			for _, result := range allEventFilteringResults {
				m.eventFiltering[eventFilteringEntry{
					eventType: i,
					state:     state,
					result:    result,
				}] = atomic.NewUint64(0)
			}
		}
	}
}

// initEventMetrics precomputes the {source, event_type} tags and counters for every source and
// every configured profile event type. Event types that are never captured by V2 profiles are
// filtered out in ProcessEvent, so there's no point allocating counters for them.
func (m *ManagerV2) initEventMetrics() {
	sources := [metricSourceCount]model.EventSource{
		metricSourceRuntime: model.EventSourceRuntime,
		metricSourceReplay:  model.EventSourceReplay,
		metricSourceRelated: model.EventSourceRelated,
	}
	eventTypes := m.config.RuntimeSecurity.SecurityProfileV2EventTypes
	for src, sourceName := range sources {
		m.eventMetrics[src] = make(map[model.EventType]*perEventTypeMetrics, len(eventTypes))
		for _, et := range eventTypes {
			m.eventMetrics[src][et] = &perEventTypeMetrics{
				tags:            []string{"source:" + string(sourceName), "event_type:" + et.String()},
				eventsImmediate: atomic.NewUint64(0),
				eventsDelayed:   atomic.NewUint64(0),
				eventsDropped:   atomic.NewUint64(0),
			}
		}
	}
}

// initPersistenceMetrics precomputes the statsd tags and counters for every configured
// persistence bucket, keyed by (format, storage_type, compression). Buckets are derived from
// the same storage requests used when persisting, so sendPersistenceMetrics always finds an entry.
func (m *ManagerV2) initPersistenceMetrics() {
	m.persistenceMetrics = make(map[persistenceMetricsKey]*persistenceMetrics)
	for _, requests := range m.configuredStorageRequests {
		for _, request := range requests {
			key := persistenceMetricsKey{
				format:      request.Format,
				storageType: request.Type,
				compression: request.Compression,
			}
			if _, ok := m.persistenceMetrics[key]; ok {
				continue
			}
			m.persistenceMetrics[key] = &persistenceMetrics{
				tags: []string{
					"format:" + request.Format.String(),
					"storage_type:" + request.Type.String(),
					"compression:" + strconv.FormatBool(request.Compression),
				},
				sizeInBytes:       atomic.NewUint64(0),
				persistedProfiles: atomic.NewUint64(0),
			}
		}
	}
}

// eventMetricsFor returns the metric counters for the given source/event type, or nil if the
// event type isn't one of the configured profile event types. The three known sources (runtime,
// replay, related) each map to their own shard so related traffic isn't misreported as runtime.
func (m *ManagerV2) eventMetricsFor(source model.EventSource, et model.EventType) *perEventTypeMetrics {
	src := metricSourceRuntime
	switch source {
	case model.EventSourceReplay:
		src = metricSourceReplay
	case model.EventSourceRelated:
		src = metricSourceRelated
	}
	return m.eventMetrics[src][et]
}

func (m *ManagerV2) Start(ctx context.Context) {
	sendTickerChan := m.setupPersistenceTicker()
	nodeEvictionTickerChan := m.setupNodeEvictionTicker()
	profileCleanupTickerChan := m.setupProfileCleanupTicker()
	stalePurgeTickerChan := m.setupStalePurgeTicker()
	cooldownExpiryTickerChan := m.setupCooldownExpiryTicker()

	// Register listener for cgroup deletions to track active cgroups
	if err := m.resolvers.CGroupResolver.RegisterListener(cgroup.CGroupDeleted, m.onCGroupDeleted); err != nil {
		seclog.Errorf("failed to register cgroup deletion listener: %v", err)
	}

	// Register listener for cgroup creations to exclude host/systemd cgroups from event samplers
	if m.config.RuntimeSecurity.AnyEventSamplingEnabled() {
		if err := m.resolvers.CGroupResolver.RegisterListener(cgroup.CGroupCreated, m.onCGroupCreated); err != nil {
			seclog.Errorf("failed to register cgroup creation listener: %v", err)
		} else {
			// Exclude cgroups discovered before this registration (the resolver snapshot can run first).
			var existing []*cgroupModel.CacheEntry
			m.resolvers.CGroupResolver.IterateCacheEntries(func(cgce *cgroupModel.CacheEntry) bool {
				existing = append(existing, cgce)
				return false
			})
			for _, cgce := range existing {
				m.onCGroupCreated(cgce)
			}
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if m.config.RuntimeSecurity.SecurityProfileV2Enabled && m.resolvers != nil && m.resolvers.TagsResolver != nil {
		if err := m.resolvers.TagsResolver.SubscribeContainerTags(ctx, "security-profile-v2", m.onTagsUpdated); err != nil {
			seclog.Debugf("tagger subscription unavailable for security profile v2: %v", err)
		}
	}

	seclog.Infof("security profile manager v2 started")

	for {
		select {
		case <-ctx.Done():
			if m.config.RuntimeSecurity.SecurityProfileV2Enabled {
				m.persistAllProfilesLocal()
			}
			return
		case <-sendTickerChan:
			m.persistAllProfiles()
		case <-nodeEvictionTickerChan:
			m.evictUnusedNodes()
		case <-profileCleanupTickerChan:
			m.cleanupPendingProfiles()
		case <-stalePurgeTickerChan:
			m.purgeStalePendingEvents(time.Now())
		case now := <-cooldownExpiryTickerChan:
			m.expireCooldowns(now)
		}
	}
}

// setupPersistenceTicker creates the ticker channel for periodic profile persistence
func (m *ManagerV2) setupPersistenceTicker() <-chan time.Time {
	if !m.config.RuntimeSecurity.SecurityProfileV2Enabled {
		return make(chan time.Time)
	}

	return time.NewTicker(m.config.RuntimeSecurity.ActivityDumpCgroupDumpTimeout).C
}

// setupNodeEvictionTicker creates the ticker channel for periodic node eviction
func (m *ManagerV2) setupNodeEvictionTicker() <-chan time.Time {
	if !m.config.RuntimeSecurity.SecurityProfileV2Enabled || m.config.RuntimeSecurity.SecurityProfileNodeEvictionTimeout <= 0 {
		return make(chan time.Time)
	}

	return time.NewTicker(m.config.RuntimeSecurity.SecurityProfileNodeEvictionTimeout).C
}

// setupProfileCleanupTicker creates the ticker channel for periodic profile cleanup
func (m *ManagerV2) setupProfileCleanupTicker() <-chan time.Time {
	if !m.config.RuntimeSecurity.SecurityProfileV2Enabled || m.config.RuntimeSecurity.SecurityProfileCleanupDelay <= 0 {
		return make(chan time.Time)
	}

	// Check every minute for profiles that need to be cleaned up
	return time.NewTicker(1 * time.Minute).C
}

// setupStalePurgesTicker creates the ticker channel for periodic purge of stale pending events
func (m *ManagerV2) setupStalePurgeTicker() <-chan time.Time {
	if !m.config.RuntimeSecurity.SecurityProfileV2Enabled {
		return make(chan time.Time)
	}

	// Purge stale pending events every 10 seconds
	return time.NewTicker(10 * time.Second).C
}

// setupCooldownExpiryTicker creates the ticker channel for the expiration of the anomaly event cooldowns.
// Only the nodes fed by a kernel sampler hold sample cookies, so it doesn't run without one.
func (m *ManagerV2) setupCooldownExpiryTicker() <-chan time.Time {
	if !m.config.RuntimeSecurity.SecurityProfileV2Enabled || m.config.RuntimeSecurity.AnomalyDetectionEventCooldown <= 0 || len(m.sampleMaps) == 0 {
		return make(chan time.Time)
	}

	// Releasing cookies walks sampleCookieMap and the kernel sample maps, so the expirations are
	// batched: a node is released up to this period after its cooldown has expired.
	return time.NewTicker(10 * time.Second).C
}

func (m *ManagerV2) excludeCgroupLocked(inode uint64, reason uint8, refresh bool, now time.Time) bool {
	if m.excludedCgroupsCache == nil {
		cache, err := simplelru.NewLRU[uint64, excludedCgroupEntry](probes.ExcludedCgroupsMaxEntries, nil)
		if err != nil {
			return false
		}
		m.excludedCgroupsCache = cache
	}

	prev, ok := m.excludedCgroupsCache.Peek(inode)
	next := prev.flags | reason
	if ok && next == prev.flags && (!refresh || now.Sub(prev.updatedAt) < excludedCgroupRefreshInterval) {
		return true
	}

	if err := m.excludedCgroupsMap.Put(inode, next); err != nil {
		seclog.Debugf("couldn't exclude cgroup inode %d from sampling: %v", inode, err)
		return false
	}
	m.excludedCgroupsCache.Add(inode, excludedCgroupEntry{flags: next, updatedAt: now})
	return true
}

func (m *ManagerV2) excludeCgroup(inode uint64, reason uint8, refresh bool) {
	if inode == 0 || m.excludedCgroupsMap == nil {
		return
	}

	now := time.Now()
	m.excludedCgroupsLock.Lock()
	defer m.excludedCgroupsLock.Unlock()
	m.excludeCgroupLocked(inode, reason, refresh, now)
}

const maxExcludedAliasesPerCgroup = 64

func (m *ManagerV2) detachExcludedAliasLocked(primaryInode, aliasInode uint64) {
	aliases := slices.DeleteFunc(m.excludedAliasInodes[primaryInode], func(ino uint64) bool {
		return ino == aliasInode
	})
	if len(aliases) == 0 {
		delete(m.excludedAliasInodes, primaryInode)
	} else {
		m.excludedAliasInodes[primaryInode] = aliases
	}
	delete(m.excludedAliasOwner, aliasInode)
}

func (m *ManagerV2) excludeAliasCgroup(primaryInode, aliasInode uint64, reason uint8, refresh bool) {
	if primaryInode == 0 || aliasInode == 0 || primaryInode == aliasInode || m.excludedCgroupsMap == nil {
		return
	}

	now := time.Now()
	m.excludedCgroupsLock.Lock()
	defer m.excludedCgroupsLock.Unlock()

	alreadyTracked := slices.Contains(m.excludedAliasInodes[primaryInode], aliasInode)
	if !alreadyTracked && len(m.excludedAliasInodes[primaryInode]) >= maxExcludedAliasesPerCgroup {
		return
	}
	if !m.excludeCgroupLocked(aliasInode, reason, refresh, now) {
		return
	}
	if m.excludedAliasInodes == nil {
		m.excludedAliasInodes = make(map[uint64][]uint64)
		m.excludedAliasOwner = make(map[uint64]uint64)
	}
	if prevPrimary, ok := m.excludedAliasOwner[aliasInode]; ok && prevPrimary != primaryInode {
		m.detachExcludedAliasLocked(prevPrimary, aliasInode)
	}
	if !alreadyTracked {
		m.excludedAliasInodes[primaryInode] = append(m.excludedAliasInodes[primaryInode], aliasInode)
		m.excludedAliasOwner[aliasInode] = primaryInode
	}
}

func (m *ManagerV2) resetSyscallUsageForCGroup(cgce *cgroupModel.CacheEntry, includeContainerPIDs bool) {
	if cgce == nil || m.syscallUsageMap == nil {
		return
	}
	cgroupPIDs := cgce.GetPIDs()
	seen := make(map[uint32]struct{}, len(cgroupPIDs))
	pids := make([]uint32, 0, len(cgroupPIDs))
	for _, pid := range cgroupPIDs {
		if _, ok := seen[pid]; !ok {
			seen[pid] = struct{}{}
			pids = append(pids, pid)
		}
	}
	if includeContainerPIDs {
		if containerID := cgce.GetContainerID(); containerID != "" && m.resolvers != nil && m.resolvers.CGroupResolver != nil {
			for _, pid := range m.resolvers.CGroupResolver.GetContainerPIDs(containerID) {
				if _, ok := seen[pid]; !ok {
					seen[pid] = struct{}{}
					pids = append(pids, pid)
				}
			}
		}
	}
	var raw [syscallUsageValueSize]byte
	for _, pid := range pids {
		if err := m.syscallUsageMap.Lookup(pid, &raw); err != nil {
			if !errors.Is(err, ebpf.ErrKeyNotExist) {
				seclog.Debugf("couldn't look up syscall usage for pid %d: %v", pid, err)
			}
			continue
		}
		if binary.NativeEndian.Uint32(raw[:4]) == 0 {
			continue
		}
		if err := m.syscallUsageMap.Delete(pid); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			seclog.Debugf("couldn't reset syscall usage for pid %d: %v", pid, err)
		}
	}
}

func (m *ManagerV2) unexcludeCgroupLocked(inode uint64) bool {
	removed := m.excludedCgroupsCache != nil && m.excludedCgroupsCache.Remove(inode)
	err := m.excludedCgroupsMap.Delete(inode)
	if err == nil {
		removed = true
	} else if !errors.Is(err, ebpf.ErrKeyNotExist) {
		seclog.Debugf("couldn't remove cgroup inode %d from exclusion map: %v", inode, err)
	}
	return removed
}

func (m *ManagerV2) unexcludeCgroup(inode uint64) bool {
	if inode == 0 || m.excludedCgroupsMap == nil {
		return false
	}

	m.excludedCgroupsLock.Lock()
	defer m.excludedCgroupsLock.Unlock()

	removed := m.unexcludeCgroupLocked(inode)
	if primary, ok := m.excludedAliasOwner[inode]; ok {
		m.detachExcludedAliasLocked(primary, inode)
		removed = true
	}
	if aliases := m.excludedAliasInodes[inode]; len(aliases) > 0 {
		delete(m.excludedAliasInodes, inode)
		for _, alias := range aliases {
			delete(m.excludedAliasOwner, alias)
			m.unexcludeCgroupLocked(alias)
		}
		removed = true
	}
	return removed
}

func (m *ManagerV2) isSampleSkippedByExcludedCgroup(event *model.Event, reason uint8) bool {
	if m.config == nil || m.config.RuntimeSecurity == nil {
		return false
	}
	eventType := event.GetEventType()
	switch eventType {
	case model.SyscallsEventType:
		return m.config.RuntimeSecurity.SecurityProfileV2EnabledFor(model.SyscallsEventType)
	case model.BindEventType, model.ConnectEventType:
		return sampleCookieFromEvent(event) != 0 && m.config.RuntimeSecurity.EventSamplingEnabledFor(eventType)
	case model.FileOpenEventType:
		return sampleCookieFromEvent(event) != 0 &&
			m.config.RuntimeSecurity.EventSamplingEnabledFor(model.FileOpenEventType) &&
			(reason&^m.config.RuntimeSecurity.SBOMOpenUsageMask()) != 0
	default:
		return false
	}
}

func (m *ManagerV2) excludeEventCgroups(event *model.Event, cacheEntry *cgroupModel.CacheEntry, reason uint8) {
	if cacheEntry == nil || cacheEntry.IsDeleted() {
		return
	}

	refresh := event != nil && event.Error == nil && m.isSampleSkippedByExcludedCgroup(event, reason)
	workloadInode := cacheEntry.GetCGroupInode()
	m.excludeCgroup(workloadInode, reason, refresh)

	if event != nil && event.ProcessContext != nil {
		eventInode := event.ProcessContext.Process.CGroup.CGroupPathKey.Inode
		if eventInode != 0 && eventInode != workloadInode && m.resolvers != nil && m.resolvers.CGroupResolver != nil {
			if entry := m.resolvers.CGroupResolver.GetCacheEntryByInode(eventInode); cacheEntryMatchesWorkloadID(entry, workloadIDFromCacheEntry(cacheEntry)) {
				m.excludeAliasCgroup(workloadInode, eventInode, reason, refresh)
			}
		}
	}
}

func (m *ManagerV2) excludeDisabledProfileCgroups(secprof *profile.Profile, event *model.Event, cacheEntry *cgroupModel.CacheEntry) {
	secprof.InstancesLock.Lock()
	inodes := make([]uint64, 0, len(secprof.Instances))
	for _, inst := range secprof.Instances {
		if inst != nil && inst.GCroupCacheEntry != nil && !inst.GCroupCacheEntry.IsDeleted() {
			inodes = append(inodes, inst.GCroupCacheEntry.GetCGroupInode())
		}
	}
	secprof.InstancesLock.Unlock()

	m.excludeEventCgroups(event, cacheEntry, config.ExcludedCgroupProfile)
	for _, inode := range inodes {
		m.excludeCgroup(inode, config.ExcludedCgroupProfile, false)
	}
}

// onCGroupCreated excludes host/systemd cgroups from event samplers and un-excludes
// container cgroups (defensive against cgroup inode reuse).
func (m *ManagerV2) onCGroupCreated(cgce *cgroupModel.CacheEntry) {
	inode := cgce.GetCGroupInode()
	if cgce.IsContainerContextNull() {
		m.excludeCgroup(inode, config.ExcludedCgroupHost, false)
		return
	}
	wasExcluded := m.unexcludeCgroup(inode)
	m.resetSyscallUsageForCGroup(cgce, wasExcluded)
}

// onCGroupDeleted is called when a cgroup is deleted from the system
func (m *ManagerV2) onCGroupDeleted(cgce *cgroupModel.CacheEntry) {
	cgroupID := cgce.GetCGroupID()

	m.unexcludeCgroup(cgce.GetCGroupInode())

	// Remove from resolvedCgroups
	m.resolvedCgroupsLock.Lock()
	delete(m.resolvedCgroups, cgroupID)
	m.resolvedCgroupsLock.Unlock()

	var replacement *cgroupModel.CacheEntry
	if !cgce.IsContainerContextNull() && m.resolvers != nil && m.resolvers.CGroupResolver != nil {
		if entry := m.resolvers.CGroupResolver.GetCacheEntryContainerID(cgce.GetContainerID()); entry != nil && entry != cgce && !entry.IsDeleted() {
			replacement = entry
		}
	}

	// Find and unlink this workload from its profile
	var disabledReplacementInode uint64
	m.profilesLock.Lock()
	for selector, prof := range m.profiles {
		if replacement != nil {
			if m.replaceContainerWorkloadCGroup(prof, cgce, replacement) {
				prof.RemoveBaseMountNamespace(cgce.GetCGroupInode())
				if !prof.IsEnabled() {
					disabledReplacementInode = replacement.GetCGroupInode()
				}
				break
			}
			continue
		}
		if removed, remainingInstances := m.unlinkWorkloadFromProfile(prof, cgce); removed {
			prof.RemoveBaseMountNamespace(cgce.GetCGroupInode())
			if remainingInstances == 0 {
				// Queue for delayed removal
				m.pendingProfileRemovalsLock.Lock()
				if _, alreadyPending := m.pendingProfileRemovals[selector]; !alreadyPending {
					m.pendingProfileRemovals[selector] = time.Now()
					seclog.Debugf("queued profile [%s] for delayed removal", selector.String())
				}
				m.pendingProfileRemovalsLock.Unlock()
			}
			break
		}
	}
	m.profilesLock.Unlock()

	if disabledReplacementInode != 0 {
		m.excludeCgroup(disabledReplacementInode, config.ExcludedCgroupProfile, false)
	}
}

// cleanupPendingProfiles removes profiles that have been pending removal for longer than the cleanup delay
func (m *ManagerV2) cleanupPendingProfiles() {
	cleanupDelay := m.config.RuntimeSecurity.SecurityProfileCleanupDelay
	if cleanupDelay <= 0 {
		return
	}

	now := time.Now()

	var removed []removedProfile

	m.profilesLock.Lock()
	m.pendingProfileRemovalsLock.Lock()

	for selector, queuedAt := range m.pendingProfileRemovals {
		if now.Sub(queuedAt) < cleanupDelay {
			continue
		}

		prof := m.profiles[selector]
		if prof == nil {
			delete(m.pendingProfileRemovals, selector)
			continue
		}

		if m.profileHasActiveInstances(prof) {
			seclog.Debugf("profile [%s] has regained active instances, skipping removal", selector.String())
			continue
		}

		seclog.Infof("removing profile [%s] after cleanup delay", selector.String())
		m.purgeCookiesForProfile(prof)
		delete(m.profiles, selector)
		delete(m.pendingProfileRemovals, selector)

		removed = append(removed, removedProfile{selector: selector, prof: prof})
	}

	m.pendingProfileRemovalsLock.Unlock()
	m.profilesLock.Unlock()

	for i := range removed {
		r := &removed[i]
		shortImage, enabled := r.prof.ShortImage(), r.prof.IsEnabled()
		// the workload profiles of every image tag leave with their security profile
		for _, imageTag := range r.prof.GetVersions() {
			m.sendWorkloadProfileRemoved(r.selector.Image, imageTag, shortImage, enabled, removalReasonCleanup)
		}
	}
}

// removedProfile is a profile leaving m.profiles, collected under profilesLock. Its short image, status and
// versions are read after profilesLock is released, since they take the profile's own lock.
type removedProfile struct {
	selector cgroupModel.WorkloadSelector
	prof     *profile.Profile
}

// Reasons of the workload_profile.removed metric.
const (
	// removalReasonCleanup: the security profile was removed after the cleanup delay, with every workload profile.
	removalReasonCleanup = "cleanup"
	// removalReasonMaxImageTags: the least recently seen workload profile was removed to honor
	// SecurityProfileMaxImageTags.
	removalReasonMaxImageTags = "max_image_tags"
)

// workloadProfileTags returns the tags of the workload profile of an image tag: the image name of its security
// profile, the image tag, the extra tags, and the short image when known.
func workloadProfileTags(imageName, imageTag, shortImage string, extra ...string) []string {
	return metrics.WithProfileShortImage(append([]string{
		"profile_image_name:" + imageName,
		"profile_image_tag:" + imageTag,
	}, extra...), shortImage)
}

// sendWorkloadProfileCreated emits one workload_profile.created count for the workload profile of an image tag.
func (m *ManagerV2) sendWorkloadProfileCreated(imageName, imageTag, shortImage string, enabled bool, source string) {
	tags := workloadProfileTags(imageName, imageTag, shortImage, "source:"+source, profileStatusTag(enabled))
	if err := m.statsdClient.Count(metrics.MetricWorkloadProfileCreated, 1, tags, 1.0); err != nil {
		seclog.Debugf("failed to send %s: %v", metrics.MetricWorkloadProfileCreated, err)
	}
}

// sendWorkloadProfileRemoved emits one workload_profile.removed count for the workload profile of an image tag.
func (m *ManagerV2) sendWorkloadProfileRemoved(imageName, imageTag, shortImage string, enabled bool, reason string) {
	tags := workloadProfileTags(imageName, imageTag, shortImage, "reason:"+reason, profileStatusTag(enabled))
	if err := m.statsdClient.Count(metrics.MetricWorkloadProfileRemoved, 1, tags, 1.0); err != nil {
		seclog.Debugf("failed to send %s: %v", metrics.MetricWorkloadProfileRemoved, err)
	}
}

// profileHasActiveInstances checks if a profile has any active workload instances
func (m *ManagerV2) profileHasActiveInstances(prof *profile.Profile) bool {
	prof.InstancesLock.Lock()
	defer prof.InstancesLock.Unlock()
	return len(prof.Instances) > 0
}

func (m *ManagerV2) snapshotProfiles() []*profile.Profile {
	m.profilesLock.Lock()
	defer m.profilesLock.Unlock()

	profiles := make([]*profile.Profile, 0, len(m.profiles))
	for _, p := range m.profiles {
		profiles = append(profiles, p)
	}
	return profiles
}

// persistAllProfiles encodes and persists all profiles to configured storage backends
func (m *ManagerV2) persistAllProfiles() {
	profiles := m.snapshotProfiles()

	m.persistLock.Lock()
	defer m.persistLock.Unlock()

	for _, p := range profiles {
		_ = m.persistProfile(p)
	}
}

func (m *ManagerV2) persistAllProfilesLocal() {
	profiles := m.snapshotProfiles()

	m.persistLock.Lock()
	defer m.persistLock.Unlock()

	for _, p := range profiles {
		_ = m.persistProfileWithOptions(p, true, false)
	}
}

// capabilitiesMonitored reports whether profiles record every capability their
// workloads use. Without the capable and netlink_capable hooks, the checks
// against the initial user namespace are not recorded, which reads like a
// workload that made none.
func (m *ManagerV2) capabilitiesMonitored() bool {
	if m.config == nil || m.config.Probe == nil || m.config.RuntimeSecurity == nil {
		return false
	}
	return m.config.Probe.CapabilitiesMonitoringEnabled &&
		m.config.Probe.CapabilitiesMonitoringHostUserNSEnabled &&
		m.config.RuntimeSecurity.SecurityProfileV2EnabledFor(model.CapabilitiesEventType)
}

// persistProfile encodes and persists a single profile to all configured storage backends
func (m *ManagerV2) persistProfile(p *profile.Profile) error {
	return m.persistProfileWithOptions(p, false, true)
}

func (m *ManagerV2) persistProfileWithOptions(p *profile.Profile, localOnly bool, markSent bool) error {
	enabled := p.IsEnabled()

	capabilitiesMonitored := m.capabilitiesMonitored()

	p.Lock()
	p.CapabilitiesMonitoring = capabilitiesMonitored
	// Group sibling files into patterns before encoding, even in
	// directories below the insert-time fan-out threshold.
	if p.ActivityTree != nil {
		p.FinalizePatternsLocked()
		m.retargetSampleCookies(p, p.ActivityTree.Stats.TakeMovedNodes())
	}
	// the versions this send carries: they end their waiting period once it reached a storage
	sentVersions := p.SeenVersionsLocked()
	p.Unlock()

	var errs error
	// when the backend is configured, the profile is sent once one of its dumps reached it, whatever the local storage
	remoteConfigured, localPersisted := false, false
	var remoteSentVersions []profile.VersionRef
	encoded := make(map[config.StorageFormat]*bytes.Buffer)
	for format, requests := range m.configuredStorageRequests {
		for _, request := range requests {
			if localOnly && request.Type != config.LocalStorage {
				continue
			}
			// Avoid sending a disabled profile to the backend
			if !enabled && request.Type != config.LocalStorage {
				continue
			}

			// The backend receives one activity dump per profile: one per image tag of the security profile
			if request.Type == config.RemoteStorage {
				// the periodic persistence only sends the versions edited since their last periodic dump, an
				// on-demand flush sends them all
				sentImageTags, err := m.persistImageTagsToRemoteStorage(p, request, markSent)
				if errors.Is(err, storage.ErrNoActivityDumpHandler) {
					// nothing to forward the dumps to: the backend isn't configured
					continue
				}
				remoteConfigured = true
				if err != nil {
					errs = errors.Join(errs, err)
				}
				// the profile has been sent as soon as one of its image tags reached the backend
				remoteSentVersions = append(remoteSentVersions, sentImageTags...)
				continue
			}

			data, ok := encoded[format]
			if !ok {
				var err error
				data, err = p.Encode(format)
				if err != nil {
					seclog.Errorf("couldn't encode profile [%s] to %s format: %v", p.GetSelectorStr(), format, err)
					errs = errors.Join(errs, err)
					break
				}
				encoded[format] = data
			}

			if err := m.persistProfileToStorage(p, request, data); err != nil {
				errs = errors.Join(errs, err)
			} else {
				localPersisted = true
			}
		}
	}

	// with the backend configured, a version ends its waiting period once its own dump reached it
	if remoteConfigured {
		sentVersions = remoteSentVersions
	}
	persisted := len(remoteSentVersions) > 0 || (!remoteConfigured && localPersisted)
	if markSent && enabled && persisted {
		p.SetHasAlreadyBeenSent()
		p.MarkVersionsSent(sentVersions)
	}
	return errs
}

// persistImageTagsToRemoteStorage splits the security profile into one activity dump per image tag, and forwards
// each of them with the header of its image tag. An image tag that no node was seen for yet isn't sent. A periodic
// persistence doesn't send an image tag whose nodes didn't change since its last periodic dump reached the backend;
// an on-demand flush sends every image tag, and doesn't count as their last dump. The security profile itself isn't
// changed. Returns the image tags whose dump was sent.
func (m *ManagerV2) persistImageTagsToRemoteStorage(p *profile.Profile, request config.StorageRequest, periodic bool) ([]profile.VersionRef, error) {
	// without a handler, the backend isn't configured: say so before encoding the dumps, even when there is none to send
	if !m.remoteStorage.HasHandler() {
		return nil, storage.ErrNoActivityDumpHandler
	}

	dumps, errs := p.EncodeImageTagDumps(request.Format, periodic)
	if errs != nil {
		seclog.Errorf("couldn't encode the image tags of profile [%s] to %s format: %v", p.GetSelectorStr(), request.Format, errs)
	}

	var sent []profile.VersionRef
	shortImage := p.ShortImage()
	for _, dump := range dumps {
		if err := m.remoteStorage.PersistImageTag(request, p, dump); err != nil {
			if errors.Is(err, storage.ErrNoActivityDumpHandler) {
				return nil, err
			}
			seclog.Errorf("couldn't persist the image tag %s of [%s] to %s storage: %v", dump.ImageTag, p.GetSelectorStr(), request.Type, err)
			errs = errors.Join(errs, err)
			continue
		}
		m.sendPersistenceMetrics(request, dump.Data.Len())
		m.sendWorkloadProfileDumpSent(p.GetWorkloadSelector().Image, dump.ImageTag, shortImage, request.Format)
		if periodic {
			p.MarkImageTagDumpSent(dump)
		}
		sent = append(sent, dump.Version)
	}
	return sent, errs
}

// sendWorkloadProfileDumpSent emits one workload_profile.dumps_sent count for the dump of an image tag that reached
// the backend.
func (m *ManagerV2) sendWorkloadProfileDumpSent(imageName, imageTag, shortImage string, format config.StorageFormat) {
	tags := workloadProfileTags(imageName, imageTag, shortImage, "format:"+format.String())
	if err := m.statsdClient.Count(metrics.MetricWorkloadProfileDumpsSent, 1, tags, 1.0); err != nil {
		seclog.Debugf("failed to send %s: %v", metrics.MetricWorkloadProfileDumpsSent, err)
	}
}

// persistProfileToStorage persists profile data to a specific storage backend
// should we send profiles that have not changed ? Just setting a proper time interval should be enough ?
func (m *ManagerV2) persistProfileToStorage(p *profile.Profile, request config.StorageRequest, data *bytes.Buffer) error {
	var storageBackend storage.ActivityDumpStorage
	switch request.Type {
	case config.LocalStorage:
		storageBackend = m.localStorage
	default:
		err := fmt.Errorf("couldn't persist [%s]: unknown storage type: %s", p.GetSelectorStr(), request.Type)
		seclog.Errorf("%v", err)
		return err
	}

	if err := storageBackend.Persist(request, p, data); err != nil {
		seclog.Errorf("couldn't persist [%s] to %s storage: %v", p.GetSelectorStr(), request.Type, err)
		return err
	}

	m.sendPersistenceMetrics(request, data.Len())
	return nil
}

// sendPersistenceMetrics accumulates persistence metrics after successful profile persistence.
// The counters are flushed once per SendStats cycle.
func (m *ManagerV2) sendPersistenceMetrics(request config.StorageRequest, dataSize int) {
	pm := m.persistenceMetrics[persistenceMetricsKey{
		format:      request.Format,
		storageType: request.Type,
		compression: request.Compression,
	}]
	if pm == nil {
		return
	}

	pm.sizeInBytes.Add(uint64(dataSize))
	pm.persistedProfiles.Inc()
}

func (m *ManagerV2) withinProfilingStartupDelay(nowMono uint64) bool {
	delay := m.config.RuntimeSecurity.SecurityProfileV2ProfilingStartupDelay
	if delay == 0 {
		return false
	}
	return int64(nowMono)-m.startTimeMono < delay.Nanoseconds()
}

func (m *ManagerV2) ProcessEvent(event *model.Event) {
	if event.ProcessContext == nil {
		return
	}

	// Filter out systemd cgroups for now, we will add support for them later
	if event.ProcessContext.Process.ContainerContext.IsNull() {
		if event.Error == nil && m.isSampleSkippedByExcludedCgroup(event, config.ExcludedCgroupHost) {
			m.excludeCgroup(event.ProcessContext.Process.CGroup.CGroupPathKey.Inode, config.ExcludedCgroupHost, true)
		}
		return
	}

	if m.withinProfilingStartupDelay(event.TimestampRaw) {
		return
	}

	if !m.config.RuntimeSecurity.RuntimeEnabled {
		return
	}

	// Filter out events that are not in the configured V2 event types
	eventType := profileEventType(event)
	if !slices.Contains(m.config.RuntimeSecurity.SecurityProfileV2EventTypes, eventType) {
		return
	}

	// The scanners of the Agent open the files of the host and of its
	// containers, for SBOMs and compliance benchmarks. Their opens that reach
	// system-probe only for profiling, which the rule engine skips as well,
	// stay out of the profiles.
	if eventType == model.FileOpenEventType && event.IsSavedByActivityDumps() && m.agentWorkload.Match(&event.ProcessContext.Process) {
		m.agentOpensSkipped.Inc()
		return
	}

	workloadID := getWorkloadIDFromEvent(event)
	if workloadID == nil {
		return
	}

	if activity_tree.EventInsertionError(event) != nil {
		m.incrementEventWithError(event, insertionErrorDropped)
		return
	}

	// Resolve event source and look up its precomputed (source, event_type) counters.
	source := event.FieldHandlers.ResolveSource(event, &event.BaseEvent)
	em := m.eventMetricsFor(source, model.EventType(event.Type))

	m.DrainPendingEvents()

	// Try to resolve tags for this workload
	workloadTags, err := m.resolvers.TagsResolver.ResolveWithErr(workloadID)
	if isWorkloadTagsResolved(workloadTags, err) {
		// Set resolved tags on the event for downstream processing
		event.ProcessContext.Process.ContainerContext.Tags = workloadTags

		if em != nil {
			em.eventsImmediate.Inc()
		}
		m.processEventWithResolvedTags(event)
	} else {
		if em != nil {
			em.eventsDelayed.Inc()
		}
		created := m.queueEventForTagResolution(event, em)
		if created {
			if workloadTags, err := m.resolvers.TagsResolver.ResolveWithErr(workloadID); isWorkloadTagsResolved(workloadTags, err) {
				m.drainPendingEventsForCgroup(event.ProcessContext.Process.CGroup.CGroupID, workloadTags)
			}
		}
	}
}

func isWorkloadTagsResolved(workloadTags []string, err error) bool {
	return err == nil && len(workloadTags) != 0 && utils.GetTagValue("image_tag", workloadTags) != ""
}

func (m *ManagerV2) onTagsUpdated() {
	if m.pendingProfiles.Load() == 0 {
		return
	}
	m.pendingEventsReady.Store(true)
	if m.triggerNopEvent != nil && m.nopWakeupPending.CompareAndSwap(false, true) {
		if err := m.triggerNopEvent(); err != nil {
			m.nopWakeupPending.Store(false)
			seclog.Debugf("couldn't trigger nop event for pending tag resolution: %v", err)
		}
	}
}

// DrainPendingEvents resolves and drains any pending profile events whose workload tags have become available
func (m *ManagerV2) DrainPendingEvents() {
	if m.nopWakeupPending.Load() {
		m.nopWakeupPending.Store(false)
	}
	if !m.pendingEventsReady.Load() || !m.pendingEventsReady.Swap(false) {
		return
	}
	m.drainResolvedPendingEvents()
}

type pendingWorkload struct {
	cgroupID   containerutils.CGroupID
	workloadID containerutils.WorkloadID
}

func (m *ManagerV2) drainResolvedPendingEvents() {
	if m.resolvers == nil || m.resolvers.TagsResolver == nil || m.pendingProfiles.Load() == 0 {
		return
	}

	m.profilePendingEventsLock.Lock()
	if len(m.profilePendingEvents) == 0 {
		m.profilePendingEventsLock.Unlock()
		return
	}
	pending := make([]pendingWorkload, 0, len(m.profilePendingEvents))
	for cgroupID, pe := range m.profilePendingEvents {
		if pe.workloadID != nil {
			pending = append(pending, pendingWorkload{
				cgroupID:   cgroupID,
				workloadID: pe.workloadID,
			})
		}
	}
	m.profilePendingEventsLock.Unlock()

	for _, pw := range pending {
		workloadTags, err := m.resolvers.TagsResolver.ResolveWithErr(pw.workloadID)
		if isWorkloadTagsResolved(workloadTags, err) {
			m.drainPendingEventsForCgroup(pw.cgroupID, workloadTags)
		}
	}
}

// purgeStalePendingEvents removes pending entries that have been waiting for tags for more than 60 seconds
func (m *ManagerV2) purgeStalePendingEvents(currentTimestamp time.Time) {
	m.profilePendingEventsLock.Lock()
	defer m.profilePendingEventsLock.Unlock()

	for cgroupID, pendingEvents := range m.profilePendingEvents {
		if currentTimestamp.Sub(pendingEvents.firstSeen) > 60*time.Second {
			// Decrement queue size by the number of events being dropped
			eventsLen := pendingEvents.events.Len()
			if eventsLen > 0 {
				m.queueSize.Sub(uint64(eventsLen))
				// Accumulate dropped events; flushed in SendStats as reason:cgroup_expired (source unknown for queued events)
				m.tagResolutionEventsDropped.Add(uint64(eventsLen))
			}

			delete(m.profilePendingEvents, cgroupID)
			m.pendingProfiles.Dec()

			// Accumulate expired cgroup count; flushed in SendStats
			m.tagResolutionCgroupsExpired.Inc()
		}
	}
}

// processEventWithResolvedTags handles events that have their tags resolved.
// It also dequeues and processes any pending events for the same cgroup.
func (m *ManagerV2) processEventWithResolvedTags(event *model.Event) {
	cgroupID := event.ProcessContext.Process.CGroup.CGroupID

	// Track cgroups with resolved tags (for cgroups_resolved gauge)
	m.recordResolvedCgroup(cgroupID, getWorkloadIDFromEvent(event))

	m.drainPendingEventsForCgroup(cgroupID, event.ProcessContext.Process.ContainerContext.Tags)

	// Process the current event
	m.onEventTagsResolved(event)
}

func (m *ManagerV2) recordResolvedCgroup(cgroupID containerutils.CGroupID, workloadID containerutils.WorkloadID) {
	m.resolvedCgroupsLock.Lock()
	_, exists := m.resolvedCgroups[cgroupID]
	m.resolvedCgroupsLock.Unlock()
	if exists || !m.isWorkloadActive(workloadID) {
		return
	}
	m.resolvedCgroupsLock.Lock()
	m.resolvedCgroups[cgroupID] = struct{}{}
	m.resolvedCgroupsLock.Unlock()
}

func (m *ManagerV2) drainPendingEventsForCgroup(cgroupID containerutils.CGroupID, workloadTags []string) {
	m.profilePendingEventsLock.Lock()
	pendingEvents := m.profilePendingEvents[cgroupID]
	if pendingEvents != nil {
		m.queueSize.Sub(uint64(pendingEvents.events.Len()))
		m.pendingProfiles.Dec()
		delete(m.profilePendingEvents, cgroupID)
	}
	m.profilePendingEventsLock.Unlock()

	if pendingEvents == nil {
		return
	}

	m.recordResolvedCgroup(cgroupID, pendingEvents.workloadID)

	latency := time.Since(pendingEvents.firstSeen)
	if err := m.statsdClient.Gauge(metrics.MetricSecurityProfileV2TagResolutionLatency, latency.Seconds(), []string{}, 1.0); err != nil {
		seclog.Warnf("couldn't send %s metric: %v", metrics.MetricSecurityProfileV2TagResolutionLatency, err)
	}

	for e := pendingEvents.events.Front(); e != nil; e = e.Next() {
		queuedEvent := e.Value.(*model.Event)
		queuedEvent.ProcessContext.Process.ContainerContext.Tags = workloadTags
		m.onEventTagsResolved(queuedEvent)
	}
}

// queueEventForTagResolution queues an event while waiting for tag resolution
func (m *ManagerV2) queueEventForTagResolution(event *model.Event, em *perEventTypeMetrics) bool {
	cgroupID := event.ProcessContext.Process.CGroup.CGroupID

	m.profilePendingEventsLock.Lock()
	defer m.profilePendingEventsLock.Unlock()

	pendingEvents := m.profilePendingEvents[cgroupID]
	created := false

	// Resolve the event time before firstSeen reads it: Timestamp stays zero until resolved
	event.ResolveEventTime()

	// Create pending entry if it doesn't exist
	if pendingEvents == nil {
		pendingEvents = &pendingProfile{
			workloadID: getWorkloadIDFromEvent(event),
			firstSeen:  event.Timestamp,
			events:     list.New(),
		}
		m.profilePendingEvents[cgroupID] = pendingEvents
		m.pendingProfiles.Inc()
		created = true
	}

	// Check if event is too old (>10s since first event for this cgroup)
	// If so, drop this event and clear the queue - stale events won't be processed
	if event.Timestamp.Sub(pendingEvents.firstSeen) > 10*time.Second {
		// Count this event, and the queued ones. Later events of the cgroup hit this branch with an empty queue,
		// so each of them counts once too, until the queue is purged.
		dropped := 1
		if eventsLen := pendingEvents.events.Len(); eventsLen > 0 {
			// Decrement queue size BEFORE clearing the list
			m.queueSize.Sub(uint64(eventsLen))
			pendingEvents.events.Init()
			dropped += eventsLen
		}
		if em != nil {
			em.eventsDropped.Add(uint64(dropped))
		}
		return created
	}

	// some containers never resolve tags (e.g. Docker-in-Docker), so the queue is bounded
	if pendingEvents.events.Len() >= m.config.RuntimeSecurity.SecurityProfileV2TagResolutionMaxPendingEventsPerCgroup {
		m.tagResolutionCappedCgroup.Inc()
		return created
	}
	if m.queueSize.Load() >= uint64(m.config.RuntimeSecurity.SecurityProfileV2TagResolutionMaxPendingEvents) {
		m.tagResolutionCappedTotal.Inc()
		return created
	}

	// Queue the event (deep copy to preserve state)
	event.ResolveFieldsForAD()
	cpy := event.DeepCopy()
	pendingEvents.events.PushBack(cpy)
	m.queueSize.Inc()
	return created
}

// shouldSendAnomalyDetection reports whether the waiting period of the image tag is over: each image tag of the image
// has its own, during which the activity it adds is learned without being sent as an anomaly. It ends with the first
// send of the profile that carries the version of the image tag, or, in the time based mode, once the version is
// older than the reporting delay.
func (m *ManagerV2) shouldSendAnomalyDetection(p *profile.Profile, imageTag string, now time.Time) bool {
	if !m.config.RuntimeSecurity.SecurityProfileV2ProfileReportingDelayTimeBased {
		return p.HasVersionBeenSent(imageTag)
	}

	firstSeen := p.VersionFirstSeen(imageTag)
	return firstSeen != 0 && now.Sub(time.Unix(0, int64(firstSeen))) >= m.config.RuntimeSecurity.SecurityProfileV2ProfileReportingDelayDuration
}

// HasCooldownExpired reports whether an anomaly was already sent for one of these activity nodes and this image tag,
// and that send is more than AnomalyDetectionEventCooldown old. The cooldown of an image tag doesn't apply to the
// others. Callers must not hold p's lock.
func (m *ManagerV2) HasCooldownExpired(p *profile.Profile, imageTag string, nodes []*activity_tree.NodeBase, now time.Time) bool {
	cooldown := m.config.RuntimeSecurity.AnomalyDetectionEventCooldown
	// A zero cooldown disables re-emission. An activity that was learned without an anomaly being
	// sent stays quiet.
	if cooldown == 0 || p == nil || len(nodes) == 0 {
		return false
	}

	p.Lock()
	defer p.Unlock()
	return m.hasCooldownExpired(liveNodes(nodes), p.ActivityTree.GetImageTagID(imageTag), now)
}

// hasCooldownExpired is HasCooldownExpired for live nodes. Callers must hold the lock of their profile.
func (m *ManagerV2) hasCooldownExpired(nodes []*activity_tree.NodeBase, imageTagID uint64, now time.Time) bool {
	cooldown := m.config.RuntimeSecurity.AnomalyDetectionEventCooldown
	for _, node := range nodes {
		lastSent, ok := node.GetLastAnomalySentForImageTag(imageTagID)
		if ok && now.Sub(lastSent) > cooldown {
			return true
		}
	}
	return false
}

// liveNodes returns the nodes of the tree that hold the observations of these nodes, which a merge may
// have folded since they were returned by an insertion. Callers must hold the lock of their profile.
func liveNodes(nodes []*activity_tree.NodeBase) []*activity_tree.NodeBase {
	live := make([]*activity_tree.NodeBase, 0, len(nodes))
	for _, node := range nodes {
		if node = node.Live(); !slices.Contains(live, node) {
			live = append(live, node)
		}
	}
	return live
}

// claimAnomalyEmission starts the event cooldown of the activity nodes of an event about to be sent as an
// anomaly. It re-evaluates the eligibility of a known activity under the profile lock, on the nodes that
// hold it now: a merge may have folded the inserted nodes, and a concurrent emission may have claimed them.
// Returns whether the anomaly should be sent.
func (m *ManagerV2) claimAnomalyEmission(p *profile.Profile, imageTag string, eventType model.EventType, newActivity bool, nodes []*activity_tree.NodeBase, now time.Time) bool {
	if len(nodes) == 0 {
		return true
	}

	p.Lock()
	defer p.Unlock()
	live := liveNodes(nodes)
	imageTagID := p.ActivityTree.GetImageTagID(imageTag)
	if !newActivity && !m.hasCooldownExpired(live, imageTagID, now) {
		return false
	}
	for _, node := range live {
		node.RecordAnomalySentForImageTag(imageTagID, now)
	}
	// the last anomaly sent is part of the dump of the version
	p.RecordVersionEditedLocked(imageTag)
	m.scheduleCooldownExpiry(eventType, imageTag, imageTagID, live, now)
	return true
}

// sampleCookieFromEvent returns the kernel sample cookie carried by this event, or 0 when
// the event did not come from the sampler.
func sampleCookieFromEvent(event *model.Event) uint64 {
	switch event.GetEventType() {
	case model.FileOpenEventType:
		return event.Open.SampleCookie
	case model.BindEventType:
		return event.Bind.SampleCookie
	case model.ConnectEventType:
		return event.Connect.SampleCookie
	default:
		return 0
	}
}

// scheduleCooldownExpiry tracks the nodes of an event of this type whose anomaly event cooldown is
// running for the image tag, so that their sample cookies of the image tag are removed when it
// expires. Nodes that never sent an anomaly for the image tag aren't tracked: the kernel keeps their
// sample keys, and they stay quiet. Callers must hold the lock of the profile of these nodes.
func (m *ManagerV2) scheduleCooldownExpiry(eventType model.EventType, imageTag string, imageTagID uint64, nodes []*activity_tree.NodeBase, now time.Time) {
	cooldown := m.config.RuntimeSecurity.AnomalyDetectionEventCooldown
	// Only event types that are affected by kernel sampling have cookies to be deleted
	if cooldown <= 0 {
		return
	}
	if _, ok := m.sampleMaps[eventType]; !ok {
		return
	}

	m.cooldownExpiriesLock.Lock()
	defer m.cooldownExpiriesLock.Unlock()
	if m.cooldownExpiries == nil {
		m.cooldownExpiries = make(map[*activity_tree.NodeBase]map[string]*cooldownExpiry)
	}
	for _, node := range nodes {
		lastSent, ok := node.GetLastAnomalySentForImageTag(imageTagID)
		if !ok {
			continue
		}
		// A cooldown that already expired without a new anomaly restarts from now, so the kernel sample
		// keys of a node that doesn't emit (anomaly detection disabled for example) aren't released in a loop.
		expiresAt := lastSent.Add(cooldown)
		if expiresAt.Before(now) {
			expiresAt = now.Add(cooldown)
		}
		byImageTag := m.cooldownExpiries[node]
		if expiry, ok := byImageTag[imageTag]; ok {
			expiry.eventType = eventType
			expiry.expiresAt = expiresAt
			heap.Fix(&m.cooldownExpiryHeap, expiry.index)
			continue
		}
		if byImageTag == nil {
			byImageTag = make(map[string]*cooldownExpiry)
			m.cooldownExpiries[node] = byImageTag
		}
		expiry := &cooldownExpiry{node: node, imageTag: imageTag, eventType: eventType, expiresAt: expiresAt}
		byImageTag[imageTag] = expiry
		heap.Push(&m.cooldownExpiryHeap, expiry)
	}
}

// expireCooldowns removes the sample cookies of the nodes and image tags whose anomaly event cooldown
// has expired, from sampleCookieMap and from the kernel sample maps. The kernel then mints a new cookie
// and sends a full event on the next occurrence of each of these sample keys. The cookies of the other
// image tags of a node stay until their own cooldown expires.
func (m *ManagerV2) expireCooldowns(now time.Time) {
	m.cooldownExpiriesLock.Lock()
	var expired map[cooldownKey]model.EventType
	for len(m.cooldownExpiryHeap) > 0 && now.After(m.cooldownExpiryHeap[0].expiresAt) {
		expiry := heap.Pop(&m.cooldownExpiryHeap).(*cooldownExpiry)
		m.deleteCooldownExpiryLocked(expiry)
		key := cooldownKey{node: expiry.node, imageTag: expiry.imageTag}
		if expired == nil {
			expired = make(map[cooldownKey]model.EventType)
		}
		expired[key] = expiry.eventType
	}
	m.cooldownExpiriesLock.Unlock()

	if len(expired) == 0 {
		return
	}

	// A node gets one cookie per kernel sample key, a bind node one per process for example
	cookies := make(map[model.EventType]map[uint64]struct{})
	for _, cookie := range m.sampleCookieMap.Keys() {
		entry, ok := m.sampleCookieMap.Peek(cookie)
		if !ok {
			continue
		}
		eventType, ok := expired[cooldownKey{node: entry.eventNodeBase, imageTag: entry.imageTag}]
		if !ok {
			// should be the default path, when this cookie has not it's cooldown expired yet
			continue
		}
		m.sampleCookieMap.Remove(cookie)
		if cookies[eventType] == nil {
			cookies[eventType] = make(map[uint64]struct{})
		}
		cookies[eventType][cookie] = struct{}{}
	}

	for eventType, eventCookies := range cookies {
		if err := deleteKernelSamples(m.sampleMaps[eventType], eventCookies); err != nil {
			seclog.Warnf("couldn't remove the %s sample cookies of the expired anomaly cooldowns: %v", eventType, err)
		}
	}
}

// deleteKernelSamples deletes the entries of a kernel sample map that hold one of these cookies.
// The map is keyed by the sample key, which userspace doesn't know, so the entries are found by cookie.
func deleteKernelSamples(sampleMap *ebpf.Map, cookies map[uint64]struct{}) error {
	if sampleMap == nil || len(cookies) == 0 {
		return nil
	}

	var (
		key   []byte
		entry sampleEntry // mimic the C structure sample_entry_t
		keys  [][]byte
	)
	it := sampleMap.Iterate()
	for it.Next(&key, &entry) {
		if _, ok := cookies[entry.Cookie]; ok {
			keys = append(keys, key)
		}
	}

	// The cookies are already gone from sampleCookieMap, so the keys found before an aborted
	// iteration are deleted anyway: they wouldn't be released again.
	errs := []error{it.Err()}
	for _, key := range keys {
		if err := sampleMap.Delete(key); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// onEventTagsResolved is called when an event has its tags resolved and is ready to be inserted into a profile
func (m *ManagerV2) onEventTagsResolved(event *model.Event) {
	insertedImageTag, hasImageTag := eventImageTag(event)
	profile, inserted, newForImageTag, activityNodes := m.insertEvent(event, insertedImageTag, hasImageTag)
	now := event.ResolveEventTime()
	if profile == nil || !m.shouldSendAnomalyDetection(profile, insertedImageTag, now) {
		return
	}
	// A new activity is always eligible, a known one once the cooldown of its node has expired for the image tag
	// the event was inserted with. By default, an activity is new when no image tag of the image had it; with
	// anomaly_detection.per_image_tag, when its image tag didn't have it yet, so that each image tag reports its own
	// anomalies.
	newActivity := inserted
	if m.config.RuntimeSecurity.SecurityProfileV2AnomalyDetectionPerImageTag {
		newActivity = newForImageTag
	}
	if !newActivity && !m.HasCooldownExpired(profile, insertedImageTag, activityNodes, now) {
		return
	}

	if !m.config.RuntimeSecurity.AnomalyDetectionEnabled {
		return
	}

	workloadID := getWorkloadIDFromEvent(event)
	var imageTag string

	if !event.ProcessContext.Process.ContainerContext.IsNull() {
		imageTag = utils.GetTagValue("image_tag", event.ProcessContext.Process.ContainerContext.Tags)
	} else if event.ProcessContext.Process.CGroup.IsResolved() {
		tags, err := m.resolvers.TagsResolver.ResolveWithErr(workloadID)
		if err != nil {
			seclog.Errorf("failed to resolve tags for cgroup %s: %v", workloadID, err)
			return
		}
		imageTag = utils.GetTagValue("version", tags)
	}

	if imageTag == "" {
		imageTag = "latest"
	}

	if m.beforeAnomalyClaim != nil {
		m.beforeAnomalyClaim()
	}
	if !m.claimAnomalyEmission(profile, insertedImageTag, event.GetEventType(), newActivity, activityNodes, now) {
		return
	}

	event.SecurityProfileContext.Name = profile.Metadata.Name
	if tags, ok := profile.GetVersionContextTags(imageTag); ok {
		event.SecurityProfileContext.Tags = tags
	}
	event.SecurityProfileContext.ProfileAlreadySent = profile.HasVersionBeenSent(insertedImageTag)

	// Flag as an anomaly so the serializer emits the sampled syscall (mirrors the V1 path).
	event.AddToFlags(model.EventFlagsAnomalyDetectionEvent)
	m.sendAnomalyDetection(event)
}

func profileStatusTag(enabled bool) string {
	if enabled {
		return "status:enabled"
	}
	return "status:disabled"
}

func (m *ManagerV2) SendStats() error {
	// Tag resolution gauges
	if err := m.statsdClient.Gauge(metrics.MetricSecurityProfileV2TagResolutionEventsQueued, float64(m.queueSize.Load()), []string{}, 1.0); err != nil {
		return err
	}
	if err := m.statsdClient.Gauge(metrics.MetricSecurityProfileV2TagResolutionCgroupsPending, float64(m.pendingProfiles.Load()), []string{}, 1.0); err != nil {
		return err
	}

	// Current cgroups with resolved tags (gauge of actively profiled cgroups)
	m.resolvedCgroupsLock.Lock()
	numResolved := len(m.resolvedCgroups)
	m.resolvedCgroupsLock.Unlock()
	if err := m.statsdClient.Gauge(metrics.MetricSecurityProfileV2TagResolutionCgroupsResolved, float64(numResolved), []string{}, 1.0); err != nil {
		return err
	}

	// V2 tracks one security profile per image name, shared by all its image tags: the workload profile of an image
	// tag is a version of it. The gauge is 1 per workload profile, enabled or disabled with its security profile.
	type trackedProfile struct {
		selector   cgroupModel.WorkloadSelector
		prof       *profile.Profile
		shortImage string
		enabled    bool
	}

	m.profilesLock.Lock()
	tracked := make([]trackedProfile, 0, len(m.profiles))
	for selector, prof := range m.profiles {
		tracked = append(tracked, trackedProfile{selector: selector, prof: prof})
	}
	m.profilesLock.Unlock()

	// Read the short images, status and versions outside profilesLock: they take the profile lock.
	workloadProfiles := 0
	for i := range tracked {
		tp := &tracked[i]
		tp.shortImage = tp.prof.ShortImage()
		tp.enabled = tp.prof.IsEnabled()
		for _, imageTag := range tp.prof.GetVersions() {
			workloadProfiles++
			if err := m.statsdClient.Gauge(metrics.MetricWorkloadProfileProfiles, 1, workloadProfileTags(tp.selector.Image, imageTag, tp.shortImage, profileStatusTag(tp.enabled)), 1.0); err != nil {
				return err
			}
		}
	}
	if workloadProfiles == 0 {
		if err := m.statsdClient.Gauge(metrics.MetricWorkloadProfileProfiles, 0, []string{}, 1.0); err != nil {
			return err
		}
	}

	// Profile.SendStats takes the profile lock, so iterate outside profilesLock.
	for _, tp := range tracked {
		extra := metrics.WithProfileShortImage(nil, tp.shortImage)
		if err := tp.prof.SendStats(m.statsdClient, extra...); err != nil {
			seclog.Debugf("couldn't send metrics for [%s]: %v", tp.prof.GetSelectorStr(), err)
		}
	}

	// Sample refresh metrics
	if value := m.sampleRefreshReceived.Swap(0); value > 0 {
		if err := m.statsdClient.Count(metrics.MetricSecurityProfileV2SampleRefreshReceived, int64(value), []string{}, 1.0); err != nil {
			return err
		}
	}
	if value := m.sampleRefreshHits.Swap(0); value > 0 {
		if err := m.statsdClient.Count(metrics.MetricSecurityProfileV2SampleRefreshHits, int64(value), []string{}, 1.0); err != nil {
			return err
		}
	}
	if value := m.sampleRefreshMisses.Swap(0); value > 0 {
		if err := m.statsdClient.Count(metrics.MetricSecurityProfileV2SampleRefreshMisses, int64(value), []string{}, 1.0); err != nil {
			return err
		}
	}
	if value := m.agentOpensSkipped.Swap(0); value > 0 {
		if err := m.statsdClient.Count(metrics.MetricSecurityProfileV2AgentOpensSkipped, int64(value), []string{}, 1.0); err != nil {
			return err
		}
	}

	// Tag resolution, cleanup and eviction counters accumulated outside SendStats
	if value := m.tagResolutionEventsDropped.Swap(0); value > 0 {
		if err := m.statsdClient.Count(metrics.MetricSecurityProfileV2TagResolutionEventsDropped, int64(value), []string{"reason:cgroup_expired"}, 1.0); err != nil {
			return err
		}
	}
	if value := m.tagResolutionCgroupsExpired.Swap(0); value > 0 {
		if err := m.statsdClient.Count(metrics.MetricSecurityProfileV2TagResolutionCgroupsExpired, int64(value), []string{}, 1.0); err != nil {
			return err
		}
	}
	if value := m.tagResolutionCappedCgroup.Swap(0); value > 0 {
		if err := m.statsdClient.Count(metrics.MetricSecurityProfileV2TagResolutionEventsCapped, int64(value), []string{"limit:cgroup"}, 1.0); err != nil {
			return err
		}
	}
	if value := m.tagResolutionCappedTotal.Swap(0); value > 0 {
		if err := m.statsdClient.Count(metrics.MetricSecurityProfileV2TagResolutionEventsCapped, int64(value), []string{"limit:total"}, 1.0); err != nil {
			return err
		}
	}
	if value := m.evictionRuns.Swap(0); value > 0 {
		if err := m.statsdClient.Count(metrics.MetricSecurityProfileV2EvictionRuns, int64(value), []string{}, 1.0); err != nil {
			return err
		}
	}

	// Per-(format, storage_type, compression) persistence counters
	for _, pm := range m.persistenceMetrics {
		if value := pm.sizeInBytes.Swap(0); value > 0 {
			if err := m.statsdClient.Count(metrics.MetricSecurityProfileV2SizeInBytes, int64(value), pm.tags, 1.0); err != nil {
				return err
			}
		}
		if value := pm.persistedProfiles.Swap(0); value > 0 {
			if err := m.statsdClient.Count(metrics.MetricSecurityProfileV2PersistedProfiles, int64(value), pm.tags, 1.0); err != nil {
				return err
			}
		}
	}

	// Event filtering metrics
	for entry, count := range m.eventFiltering {
		tags := []string{
			"event_type:" + entry.eventType.String(),
			entry.state.ToTag(),
			entry.result.toTag(),
		}
		if value := count.Swap(0); value > 0 {
			if err := m.statsdClient.Count(metrics.MetricSecurityProfileEventFiltering, int64(value), tags, 1.0); err != nil {
				return err
			}
		}
	}

	// Event errors and unexpected activity-tree insertion failures
	for key, count := range m.insertionErrors {
		if value := count.Swap(0); value > 0 {
			tags := []string{"event_type:" + key.eventType.String(), "error_type:" + key.errorType, "outcome:" + key.outcome}
			if err := m.statsdClient.Count(metrics.MetricSecurityProfileV2InsertionErrors, int64(value), tags, 1.0); err != nil {
				return err
			}
		}
	}

	// Per-(source, event_type) event counters.
	for src := range m.eventMetrics {
		for _, em := range m.eventMetrics[src] {
			if value := em.eventsImmediate.Swap(0); value > 0 {
				tags := append(slices.Clip(em.tags), "resolution:immediate")
				if err := m.statsdClient.Count(metrics.MetricSecurityProfileV2EventsReceived, int64(value), tags, 1.0); err != nil {
					return err
				}
			}
			if value := em.eventsDelayed.Swap(0); value > 0 {
				tags := append(slices.Clip(em.tags), "resolution:delayed")
				if err := m.statsdClient.Count(metrics.MetricSecurityProfileV2EventsReceived, int64(value), tags, 1.0); err != nil {
					return err
				}
			}
			if value := em.eventsDropped.Swap(0); value > 0 {
				// Clip prevents append from writing into em.tags' backing array.
				tags := append(slices.Clip(em.tags), "reason:stale_timeout")
				if err := m.statsdClient.Count(metrics.MetricSecurityProfileV2TagResolutionEventsDropped, int64(value), tags, 1.0); err != nil {
					return err
				}
			}
		}
	}

	// Per-profile size (RAM and disk reported under the same metric, differentiated by storage tag).
	// ComputeHeapSize takes the per-profile lock, so it is called outside profilesLock, on the
	// snapshot taken above.
	shortImageBySelector := m.localStorage.ShortImagesBySelector()
	for _, tp := range tracked {
		if tp.shortImage != "" {
			shortImageBySelector[tp.selector] = tp.shortImage
		}
		tags := metrics.WithProfileShortImage([]string{
			"profile_image_name:" + tp.selector.Image,
			"profile_image_tag:" + tp.selector.Tag,
			"storage:ram",
			profileStatusTag(tp.enabled),
		}, tp.shortImage)
		if err := m.statsdClient.Gauge(metrics.MetricSecurityProfileV2ProfileSize, float64(tp.prof.ComputeHeapSize()), tags, 1.0); err != nil {
			return err
		}
	}

	// the profiles deleted from the disk; the profiles stored are the series of the disk profile size
	m.localStorage.SendDeletedTelemetry(m.statsdClient, metrics.MetricSecurityProfileV2LocalStorageProfilesDeleted)

	for selector, size := range m.localStorage.SizesBySelector() {
		// Skip entries with an unresolved selector: the on-disk file is tracked for cleanup
		// but emitting metrics with empty image/tag tags pollutes cardinality without adding signal.
		if !selector.IsReady() {
			continue
		}
		tags := metrics.WithProfileShortImage([]string{
			"profile_image_name:" + selector.Image,
			"profile_image_tag:" + selector.Tag,
			"storage:disk",
		}, shortImageBySelector[selector])
		if err := m.statsdClient.Gauge(metrics.MetricSecurityProfileV2ProfileSize, float64(size), tags, 1.0); err != nil {
			return err
		}
	}

	return nil
}

// eventImageTag returns the image tag an event is inserted with: the image tag of its workload, latest when the
// workload has none, and whether the workload has one.
func eventImageTag(event *model.Event) (string, bool) {
	if imageTag := utils.GetTagValue("image_tag", event.ProcessContext.Process.ContainerContext.Tags); imageTag != "" {
		return imageTag, true
	}
	return "latest", false
}

// insertEventIntoProfile is insertEvent without the novelty of the activity for its image tag.
func (m *ManagerV2) insertEventIntoProfile(event *model.Event) (*profile.Profile, bool, []*activity_tree.NodeBase) {
	imageTag, hasImageTag := eventImageTag(event)
	p, inserted, _, activityNodes := m.insertEvent(event, imageTag, hasImageTag)
	return p, inserted, activityNodes
}

// insertEvent gets or creates a profile for the workload and inserts the event into its ActivityTree. Returns the
// profile, whether the event added new data to the tree, whether it added its activity to its image tag (see
// ActivityTree.NewForImageTag), and the activity nodes the anomaly event cooldown is tracked on. imageTag is the
// image tag of the event (eventImageTag), looked up once by the caller; hasImageTag is false for the latest fallback.
func (m *ManagerV2) insertEvent(event *model.Event, imageTag string, hasImageTag bool) (*profile.Profile, bool, bool, []*activity_tree.NodeBase) {
	if !m.config.RuntimeSecurity.SecurityProfileV2Enabled {
		return nil, false, false, nil
	}

	// Build selector from event tags
	selector, err := m.buildWorkloadSelector(event)
	if err != nil {
		return nil, false, false, nil
	}

	// Leave instanceSelector.Tag empty when imageTag is only the "latest" fallback so a
	// subsequent event with a resolved image_tag can upgrade the instance's association,
	// while a genuine image_tag:latest stays pinned to "latest".
	instanceTag := ""
	if hasImageTag {
		instanceTag = imageTag
	}
	instanceSelector := cgroupModel.WorkloadSelector{Image: selector.Image, Tag: instanceTag}
	workloadID := getWorkloadIDFromEvent(event)
	cacheEntry := m.getCacheEntryForEvent(event, workloadID)

	// Get or create the profile for this workload
	secprof, err := m.getOrCreateProfileForEvent(selector, instanceSelector, event, cacheEntry, event.ProcessContext.Process.ContainerContext.Tags)
	if err != nil {
		return nil, false, false, nil
	}
	if m.afterProfileLookup != nil {
		m.afterProfileLookup()
	}
	if !secprof.IsEnabled() {
		m.excludeEventCgroups(event, cacheEntry, config.ExcludedCgroupProfile)
		m.incrementEventFilteringStat(event.GetEventType(), model.ProfileAtMaxSize, NA)
		return nil, false, false, nil
	}

	// Use the current event's tag, not the profile's: a profile is shared across an image's tags.
	if !hasImageTag {
		seclog.Warnf("no image_tag for %s, falling back to 'latest'", secprof.GetSelectorStr())
	}
	// Evict surplus versions before the size check, since eviction can free enough space.
	m.ensureVersionContext(secprof, selector, imageTag, event.ProcessContext.Process.ContainerContext.Tags)

	if cacheEntry != nil {
		m.seedMountsForCGroup(secprof, cacheEntry.GetCGroupInode(), event, imageTag)
	}

	// Check if profile has reached max size. V2 uses its own knob evaluated against the
	// accurate heap footprint — V1's activity_dump.max_dump_size keeps its legacy shallow
	// semantics for ActivityDump/legacy Manager paths.
	if secprof.ComputeHeapSize() >= int64(m.config.RuntimeSecurity.SecurityProfileV2MaxDumpSize()) {
		secprof.Disable()
		m.excludeDisabledProfileCgroups(secprof, event, cacheEntry)
		seclog.Infof("Activity dump of %s was stopped because it reached the maximum allowed size of %d.", secprof.GetSelectorStr(), int64(m.config.RuntimeSecurity.SecurityProfileV2MaxDumpSize()))
		m.incrementEventFilteringStat(event.GetEventType(), model.ProfileAtMaxSize, NA)
		return nil, false, false, nil
	}

	// Same lock as FinalizePatterns, so an activity node can't be folded before its cookie exists.
	secprof.Lock()
	inserted, processNode, activityNodes, err := secprof.InsertLocked(event, true, imageTag, activity_tree.Runtime, m.resolvers)
	unattributed := processNode != nil && processNode == secprof.ActivityTree.UnattributedActivity
	newForImageTag := err == nil && secprof.ActivityTree.NewForImageTag()
	if err == nil {
		m.retargetSampleCookies(secprof, secprof.ActivityTree.Stats.TakeMovedNodes())
		m.registerSampleCookie(event, secprof, processNode, activityNodes, imageTag)
		if sampleCookieFromEvent(event) != 0 {
			// A node in cooldown can get a new cookie from a new sample key, or from a restart that emptied
			// the kernel maps: it has to be released when the cooldown expires too.
			m.scheduleCooldownExpiry(event.GetEventType(), imageTag, secprof.ActivityTree.GetImageTagID(imageTag), activityNodes, event.ResolveEventTime())
		}
	}
	secprof.Unlock()
	if err != nil {
		switch {
		case errors.Is(err, activity_tree.ErrBrokenLineage) && errors.Is(event.Error, model.ErrNoProcessContext):
			// the tree only finds the lineage of the placeholder process broken
			m.incrementEventWithError(event, insertionErrorDropped)
		case !activity_tree.IsExpectedFilterError(err):
			m.incrementInsertionError(event.GetEventType(), err, insertionErrorDropped)
			seclog.Debugf("couldn't insert event into profile: %v", err)
		case event.Error != nil:
			m.incrementEventWithError(event, insertionErrorDropped)
		}
		return nil, false, false, nil
	}
	switch {
	case unattributed && event.Error == nil:
		// the activity tree may find the lineage broken although the event doesn't carry the error
		m.incrementInsertionError(profileEventType(event), activity_tree.ErrBrokenLineage, insertionErrorUnattributed)
	case unattributed:
		m.incrementEventWithError(event, insertionErrorUnattributed)
	case event.Error != nil:
		m.incrementEventWithError(event, insertionErrorKept)
	}

	// the unattributed activity isn't compared with the activity of the processes, what is new there may not be new
	// for the workload
	return secprof, inserted && !unattributed, newForImageTag && !unattributed, activityNodes
}

// registerSampleCookie maps the event's sample cookie to its nodes. Callers must hold prof's lock.
// File, bind and connect each contribute one activity node, which is where the cookie is stored.
func (m *ManagerV2) registerSampleCookie(event *model.Event, prof *profile.Profile, processNode *activity_tree.ProcessNode, activityNodes []*activity_tree.NodeBase, imageTag string) {
	if processNode == nil {
		return
	}
	var sampleCookie uint64
	switch event.GetEventType() {
	case model.FileOpenEventType:
		sampleCookie = event.Open.SampleCookie
	case model.BindEventType:
		sampleCookie = event.Bind.SampleCookie
	case model.ConnectEventType:
		sampleCookie = event.Connect.SampleCookie
	}
	if sampleCookie == 0 {
		return
	}
	var eventNodeBase *activity_tree.NodeBase
	if len(activityNodes) > 0 {
		eventNodeBase = activityNodes[0]
	}
	m.sampleCookieMap.Add(sampleCookie, sampleCookieEntry{
		profile:       prof,
		processNode:   processNode,
		eventNodeBase: eventNodeBase,
		imageTag:      imageTag,
	})
}

// buildWorkloadSelector creates a workload selector from the event's container tags
func (m *ManagerV2) buildWorkloadSelector(event *model.Event) (cgroupModel.WorkloadSelector, error) {
	imageName := utils.GetTagValue("image_name", event.ProcessContext.Process.ContainerContext.Tags)
	return cgroupModel.NewWorkloadSelector(imageName, "*")
}

// profileEventType returns the type of the event in profiles: a full DNS response is only remapped to a DNS event once
// decoded, so one that failed decoding is still a DNS event of the profile
func profileEventType(event *model.Event) model.EventType {
	if event.GetEventType() == model.FullDNSResponseEventType && errors.Is(event.Error, model.ErrFailedDNSPacketDecoding) {
		return model.DNSEventType
	}
	return event.GetEventType()
}

// getWorkloadIDFromEvent extracts the workload ID from an event, preferring container ID over cgroup ID
func getWorkloadIDFromEvent(event *model.Event) containerutils.WorkloadID {
	if !event.ProcessContext.Process.ContainerContext.IsNull() {
		return event.ProcessContext.Process.ContainerContext.ContainerID
	}
	if event.ProcessContext.Process.CGroup.IsResolved() {
		return event.ProcessContext.Process.CGroup.CGroupID
	}
	return nil
}

// getCacheEntryForEvent resolves the live cgroup cache entry for an event's workloadID
// without allocating a Workload object or filtering tags.
func (m *ManagerV2) getCacheEntryForEvent(event *model.Event, workloadID containerutils.WorkloadID) *cgroupModel.CacheEntry {
	cacheEntry := m.getCacheEntryForWorkload(workloadID)
	if cacheEntry == nil && m.resolvers != nil && m.resolvers.CGroupResolver != nil {
		if inode := event.ProcessContext.Process.CGroup.CGroupPathKey.Inode; inode != 0 {
			if candidate := m.resolvers.CGroupResolver.GetCacheEntryByInode(inode); cacheEntryMatchesWorkloadID(candidate, workloadID) {
				cacheEntry = candidate
			}
		}
	}

	if !cacheEntryMatchesWorkloadID(cacheEntry, workloadID) {
		return nil
	}
	return cacheEntry
}

// getOrCreateWorkload creates a workload object from an event for tracking in profile Instances
func (m *ManagerV2) getOrCreateWorkload(event *model.Event, selector cgroupModel.WorkloadSelector, workloadID containerutils.WorkloadID) *tags.Workload {
	cacheEntry := m.getCacheEntryForEvent(event, workloadID)
	if cacheEntry == nil {
		return nil
	}

	return &tags.Workload{
		GCroupCacheEntry: cacheEntry,
		Selector:         selector,
		Tags:             profile.FilterInstanceTags(event.ProcessContext.Process.ContainerContext.Tags),
	}
}

func (m *ManagerV2) getCacheEntryForWorkload(workloadID containerutils.WorkloadID) *cgroupModel.CacheEntry {
	if m.resolvers == nil || m.resolvers.CGroupResolver == nil {
		return nil
	}

	var cacheEntry *cgroupModel.CacheEntry
	switch id := workloadID.(type) {
	case containerutils.ContainerID:
		cacheEntry = m.resolvers.CGroupResolver.GetCacheEntryContainerID(id)
	case containerutils.CGroupID:
		cacheEntry = m.resolvers.CGroupResolver.GetCacheEntryByCgroupID(id)
	}

	if cacheEntry == nil || cacheEntry.IsDeleted() {
		return nil
	}
	return cacheEntry
}

func cacheEntryMatchesWorkloadID(cacheEntry *cgroupModel.CacheEntry, workloadID containerutils.WorkloadID) bool {
	if cacheEntry == nil || cacheEntry.IsDeleted() {
		return false
	}
	switch id := workloadID.(type) {
	case containerutils.ContainerID:
		return id != "" && cacheEntry.GetContainerID() == id
	case containerutils.CGroupID:
		return id != "" && cacheEntry.GetCGroupID() == id
	default:
		return false
	}
}

func (m *ManagerV2) isWorkloadActive(workloadID containerutils.WorkloadID) bool {
	return m.getCacheEntryForWorkload(workloadID) != nil
}

func workloadIDFromCacheEntry(cacheEntry *cgroupModel.CacheEntry) containerutils.WorkloadID {
	if id := cacheEntry.GetContainerID(); id != "" {
		return id
	}
	if id := cacheEntry.GetCGroupID(); id != "" {
		return id
	}
	return nil
}

// trackWorkloadInstance ensures cacheEntry is tracked in prof.Instances.
// For an already-tracked instance, it checks under InstancesLock + w.RLock() without
// allocating or taking prof.Lock(); if its selector tag or instance tags changed, it
// returns needsTagUpdate=true so the caller can merge them outside m.profilesLock.
func (m *ManagerV2) trackWorkloadInstance(prof *profile.Profile, cacheEntry *cgroupModel.CacheEntry, selector cgroupModel.WorkloadSelector, rawTags []string) (linked bool, needsTagUpdate bool) {
	if cacheEntry == nil {
		return false, false
	}

	workloadID := workloadIDFromCacheEntry(cacheEntry)

	prof.InstancesLock.Lock()
	for _, w := range prof.Instances {
		if w.GetWorkloadID() == workloadID {
			w.RLock()
			needsTagUpdate = ((w.Selector.Tag == "" || w.Selector.Tag == "*") && selector.Tag != "" && selector.Tag != "*") ||
				profile.HasNewInstanceTags(w.Tags, rawTags)
			w.RUnlock()
			prof.InstancesLock.Unlock()
			return false, needsTagUpdate
		}
	}
	prof.InstancesLock.Unlock()

	return prof.AddOrUpdateInstance(cacheEntry, selector, rawTags), false
}

// baseMountNamespaceFromEvent returns the mount namespace to treat as the workload's base,
// and whether that value is authoritative. It is authoritative when it comes from the
// process the tree would root the workload on; otherwise it falls back to the event's own
// namespace, which is only a guess because the event may come from a process that setns'd.
func baseMountNamespaceFromEvent(event *model.Event) (uint32, bool) {
	pc := event.ProcessContext
	if pc == nil {
		return 0, false
	}

	if root := activity_tree.FindRootProcess(pc); root != nil && root.Process.MntNS != 0 {
		return root.Process.MntNS, true
	}

	if activity_tree.IsContainerRuntime(pc) {
		return 0, false
	}

	return pc.Process.MntNS, false
}

func processMountNamespaceFromEvent(event *model.Event) uint32 {
	pc := event.ProcessContext
	if pc == nil || activity_tree.IsContainerRuntime(pc) {
		return 0
	}
	return pc.Process.MntNS
}

func liveMountIDFromEvent(event *model.Event) uint32 {
	switch event.GetEventType() {
	case model.FileMountEventType, model.FileMoveMountEventType, model.PivotRootEventType:
		return event.Mount.Mount.MountID
	default:
		return 0
	}
}

// seedMountsForWorkload seeds a profile's mount table with the workload's
// pre-existing mounts from its base mount namespace and any non-base mount
// namespace entered by the event's process. Later changes come from live mount
// events.
func (m *ManagerV2) seedMountsForWorkload(secprof *profile.Profile, workload *tags.Workload, event *model.Event, imageTag string) {
	if workload == nil {
		return
	}
	m.seedMountsForCGroup(secprof, workload.GCroupCacheEntry.GetCGroupInode(), event, imageTag)
}

func (m *ManagerV2) seedMountsForCGroup(secprof *profile.Profile, cgroupInode uint64, event *model.Event, imageTag string) {
	if !m.config.RuntimeSecurity.SecurityProfileV2EnabledFor(model.FileMountEventType) {
		return
	}

	pid := event.ProcessContext.Process.Pid
	liveMountID := liveMountIDFromEvent(event)

	baseNsID, authoritative := baseMountNamespaceFromEvent(event)
	if baseNsID != 0 && secprof.PinBaseMountNamespace(cgroupInode, baseNsID, authoritative) {
		basePid := pid
		if root := activity_tree.FindRootProcess(event.ProcessContext); root != nil && root.Process.MntNS != 0 && root.Process.Pid != 0 {
			basePid = root.Process.Pid
		}
		m.seedMountNamespace(secprof, cgroupInode, baseNsID, basePid, liveMountID, imageTag)
	}

	if procNsID := processMountNamespaceFromEvent(event); procNsID != 0 && secprof.ClaimMountNamespaceSeed(cgroupInode, procNsID, imageTag) {
		if !m.seedMountNamespace(secprof, cgroupInode, procNsID, pid, liveMountID, imageTag) {
			secprof.ReleaseMountNamespaceSeed(procNsID, imageTag)
		}
	}
}

func (m *ManagerV2) seedMountNamespace(secprof *profile.Profile, cgroupInode uint64, nsID uint32, pid uint32, skipMountID uint32, imageTag string) bool {
	var mounts []model.Mount
	m.resolvers.MountResolver.IterateNamespace(nsID, pid, func(mnt *model.Mount) {
		if skipMountID != 0 && mnt.MountID == skipMountID {
			return
		}
		mounts = append(mounts, *mnt)
	})

	maxSize := int64(m.config.RuntimeSecurity.SecurityProfileV2MaxDumpSize())
	now := time.Now()
	seeded := false
	for i := range mounts {
		if secprof.ComputeHeapSize() >= maxSize {
			break
		}
		mnt := &mounts[i]

		// mount paths are resolved lazily, so a cached entry may have an empty Path.
		// Resolve it here (the iterator lock is released) and skip mounts we cannot
		// resolve rather than recording an empty mount point.
		mountPoint := mnt.Path
		if resolved, _, _, err := m.resolvers.MountResolver.ResolveMountPath(mnt.MountID, pid); err == nil && resolved != "" {
			mountPoint = resolved
		}
		if mountPoint == "" {
			continue
		}
		mnt.Path = mountPoint

		secprof.InsertMount(mnt, cgroupInode, imageTag, activity_tree.Snapshot, now)
		seeded = true
	}
	return seeded
}

func (m *ManagerV2) replaceContainerWorkloadCGroup(prof *profile.Profile, deleted, replacement *cgroupModel.CacheEntry) bool {
	prof.InstancesLock.Lock()
	defer prof.InstancesLock.Unlock()

	containerID := deleted.GetContainerID()
	if containerID == "" {
		return false
	}

	for _, w := range prof.Instances {
		if w.GetWorkloadID() == containerID {
			if w.GCroupCacheEntry == deleted {
				w.GCroupCacheEntry = replacement
			}
			return true
		}
	}
	return false
}

// unlinkWorkloadFromProfile removes a workload from a profile's Instances
// Returns (removed, remainingInstances) - whether the workload was found and removed, and the remaining instance count
func (m *ManagerV2) unlinkWorkloadFromProfile(prof *profile.Profile, cgce *cgroupModel.CacheEntry) (bool, int) {
	var workloadID containerutils.WorkloadID
	if !cgce.IsContainerContextNull() {
		workloadID = cgce.GetContainerID()
	} else if cgce.IsCGroupContextResolved() {
		workloadID = cgce.GetCGroupID()
	} else {
		prof.InstancesLock.Lock()
		remaining := len(prof.Instances)
		prof.InstancesLock.Unlock()
		return false, remaining
	}

	return prof.RemoveInstance(workloadID)
}

// getOrCreateProfile retrieves an existing profile or creates a new one for the given selector.
// It first tries to load the profile from local storage, and if not found, creates a new one.
func (m *ManagerV2) getOrCreateProfile(selector cgroupModel.WorkloadSelector, event *model.Event, workload *tags.Workload) (*profile.Profile, error) {
	if workload == nil {
		return m.getOrCreateProfileForEvent(selector, selector, event, nil, event.ProcessContext.Process.ContainerContext.Tags)
	}
	rawTags := workload.Tags
	if len(rawTags) == 0 {
		rawTags = event.ProcessContext.Process.ContainerContext.Tags
	}
	return m.getOrCreateProfileForEvent(selector, workload.Selector, event, workload.GCroupCacheEntry, rawTags)
}

func (m *ManagerV2) getOrCreateProfileForEvent(selector cgroupModel.WorkloadSelector, instanceSelector cgroupModel.WorkloadSelector, event *model.Event, cacheEntry *cgroupModel.CacheEntry, rawTags []string) (*profile.Profile, error) {
	secprof, linked, needsTagUpdate, creation, err := m.getOrCreateProfileLocked(selector, instanceSelector, event, cacheEntry, rawTags)
	if err != nil {
		if errors.Is(err, errWorkloadExcluded) {
			m.excludeEventCgroups(event, cacheEntry, config.ExcludedCgroupProfile)
		}
		return nil, err
	}
	// Update existing instance tags outside m.profilesLock so tag merges don't block other profiles.
	if needsTagUpdate && cacheEntry != nil {
		secprof.UpdateInstanceTags(workloadIDFromCacheEntry(cacheEntry), instanceSelector, rawTags)
	}
	// Emitted outside profilesLock: ShortImage, IsEnabled and GetVersions take the per-profile lock. A profile created
	// empty has no workload profile yet: its first one is counted when the version of the event is created.
	if creation.source == profileSourceDisk {
		shortImage, enabled := secprof.ShortImage(), secprof.IsEnabled()
		for _, imageTag := range secprof.GetVersions() {
			m.sendWorkloadProfileCreated(selector.Image, imageTag, shortImage, enabled, profileSourceDisk)
		}
		for imageTag, nodes := range creation.evictedOnLoad {
			m.sendNodesEvicted(selector.Image, imageTag, shortImage, evictionReasonTimeoutAfterLoad, nodes)
		}
	}
	if linked && cacheEntry != nil && secprof.IsEnabled() {
		m.unexcludeCgroup(cacheEntry.GetCGroupInode())
		m.resetSyscallUsageForCGroup(cacheEntry, true)
		m.resolveAndSaveSecurityContext(secprof, cacheEntry.GetContainerID())
	}
	return secprof, nil
}

const (
	// profileSourceDisk: the profile was reloaded from the local storage
	profileSourceDisk = "disk"
	// profileSourceRuntime: the profile was started empty, and is learned from the events
	profileSourceRuntime = "runtime"
)

// profileCreation describes how getOrCreateProfileLocked got a profile it didn't track yet
type profileCreation struct {
	// source is profileSourceDisk or profileSourceRuntime when the profile was created, and empty when it was tracked
	source string
	// evictedOnLoad is the number of (node, image tag) entries evicted per image tag from the profile when it was
	// reloaded from the local storage
	evictedOnLoad map[string]int
}

func hasWorkloadInstance(prof *profile.Profile, cacheEntry *cgroupModel.CacheEntry) bool {
	if prof == nil || cacheEntry == nil {
		return false
	}

	prof.InstancesLock.Lock()
	defer prof.InstancesLock.Unlock()

	workloadID := workloadIDFromCacheEntry(cacheEntry)
	for _, w := range prof.Instances {
		if w.GetWorkloadID() == workloadID {
			return true
		}
	}
	return false
}

func (m *ManagerV2) isWorkloadExcluded(selector cgroupModel.WorkloadSelector, event *model.Event, cacheEntry *cgroupModel.CacheEntry) (bool, bool) {
	if event == nil || event.ProcessContext == nil || (m.containerFilters == nil && m.imageExcluder == nil) {
		return false, false
	}

	containerTags := event.ProcessContext.Process.ContainerContext.Tags
	containerName, imageName, podNamespace := utils.GetContainerFilterTags(containerTags)
	if m.imageExcluder != nil {
		imageTag := utils.GetTagValue("image_tag", containerTags)
		if m.imageExcluder.IsExcluded(imageName, imageTag) {
			seclog.Debugf("workload %s excluded by image filter (image=%s tag=%s)", selector.String(), imageName, imageTag)
			return true, true
		}
	}

	if m.containerFilters != nil && m.containerFilters.IsExcluded(workloadfilter.CreateContainer("", containerName, imageName, workloadfilter.CreatePod("", "", podNamespace, nil, nil, nil))) {
		seclog.Debugf("workload %s excluded by container filter (container=%s image=%s namespace=%s)", selector.String(), containerName, imageName, podNamespace)
		podUID := event.ProcessContext.Process.ContainerContext.PodUID
		if podUID == "" && cacheEntry != nil {
			podUID = cacheEntry.GetContainerContext().PodUID
		}
		return true, podUID == "" || podNamespace != ""
	}
	return false, false
}

// getOrCreateProfileLocked returns the profile of selector, and how it was created when the manager didn't track it yet.
func (m *ManagerV2) getOrCreateProfileLocked(selector cgroupModel.WorkloadSelector, instanceSelector cgroupModel.WorkloadSelector, event *model.Event, cacheEntry *cgroupModel.CacheEntry, rawTags []string) (*profile.Profile, bool, bool, profileCreation, error) {
	m.profilesLock.Lock()
	defer m.profilesLock.Unlock()

	secprof := m.profiles[selector]
	if (m.containerFilters != nil || m.imageExcluder != nil) && !hasWorkloadInstance(secprof, cacheEntry) {
		if excluded, excludeCgroup := m.isWorkloadExcluded(selector, event, cacheEntry); excluded {
			if excludeCgroup {
				return nil, false, false, profileCreation{}, errWorkloadExcluded
			}
			return nil, false, false, profileCreation{}, errWorkloadExcludedTransient
		}
	}

	var creation profileCreation
	if secprof == nil {
		// Try to load from local storage first
		var loaded bool
		secprof, loaded, creation.evictedOnLoad = m.loadProfileFromStorage(selector, event)
		if !loaded {
			// Create a new profile if not found in storage
			secprof = m.createNewProfile(selector, event)
			creation.source = profileSourceRuntime
			seclog.Debugf("created new profile for selector %s", selector.String())
		} else {
			creation.source = profileSourceDisk
			seclog.Debugf("loaded profile from storage for selector %s", selector.String())
		}

		m.profiles[selector] = secprof
	}

	activeWorkload := cacheEntry != nil && !cacheEntry.IsDeleted()
	m.pendingProfileRemovalsLock.Lock()
	if activeWorkload {
		if _, pending := m.pendingProfileRemovals[selector]; pending {
			delete(m.pendingProfileRemovals, selector)
			seclog.Debugf("cancelled pending removal for profile [%s] - selector reappeared", selector.String())
		}
	} else if !m.profileHasActiveInstances(secprof) {
		m.pendingProfileRemovals[selector] = time.Now()
	}
	m.pendingProfileRemovalsLock.Unlock()

	linked := false
	needsTagUpdate := false
	if activeWorkload {
		linked, needsTagUpdate = m.trackWorkloadInstance(secprof, cacheEntry, instanceSelector, rawTags)
	}

	return secprof, linked, needsTagUpdate, creation, nil
}

// pathPatternConfig returns the path-pattern merging configuration of v2
// profiles: built-in defaults overridden by the user-facing settings.
func (m *ManagerV2) pathPatternConfig() activity_tree.PathPatternConfig {
	cfg := activity_tree.DefaultPathPatternConfig()
	cfg.Enabled = m.config.RuntimeSecurity.SecurityProfileV2PathPatternsEnabled
	cfg.MaxChildren = m.config.RuntimeSecurity.SecurityProfileV2PathPatternsMaxChildren
	cfg.MinGroupSizeOnInsert = m.config.RuntimeSecurity.SecurityProfileV2PathPatternsMinGroupSizeOnInsert
	cfg.MinGroupSize = m.config.RuntimeSecurity.SecurityProfileV2PathPatternsMinGroupSize
	cfg.MinDateGroupSize = m.config.RuntimeSecurity.SecurityProfileV2PathPatternsMinDateGroupSize
	return cfg
}

// loadProfileFromStorage attempts to load a profile from local storage.
// Returns the loaded profile and true if successful, otherwise nil and false. It also returns the number of
// nodes evicted right after the load, when the node eviction timeout is set.
func (m *ManagerV2) loadProfileFromStorage(selector cgroupModel.WorkloadSelector, event *model.Event) (*profile.Profile, bool, map[string]int) {
	// Create a base profile with the required options
	secprof := profile.New(
		profile.WithPathsReducer(m.pathsReducer),
		profile.WithDifferentiateArgs(m.config.RuntimeSecurity.ActivityDumpCgroupDifferentiateArgs),
		profile.WithDNSMatchMaxDepth(m.config.RuntimeSecurity.SecurityProfileDNSMatchMaxDepth),
		profile.WithEventTypes(m.config.RuntimeSecurity.SecurityProfileV2EventTypes),
		profile.WithWorkloadSelector(selector),
		profile.WithObservedRollups(),
		profile.WithUnattributedActivity(),
		profile.WithPathPatterns(m.pathPatternConfig()),
	)

	// Try to load from local storage
	ok, err := m.localStorage.Load(&selector, secprof)
	if err != nil {
		seclog.Warnf("couldn't load profile from local storage: %v", err)
		return nil, false, nil
	}
	if !ok {
		return nil, false, nil
	}

	// Profile was loaded successfully; recompute stats so SizeBytes reflects the loaded tree.
	secprof.ActivityTree.ComputeActivityTreeStats()
	secprof.SetTreeType(secprof, "security_profile")

	// Update metadata with current event context for proper matching
	secprof.Metadata.ContainerID = event.ProcessContext.Process.ContainerContext.ContainerID
	secprof.Metadata.CGroupContext = event.ProcessContext.Process.CGroup

	m.resolveAndSaveSecurityContext(secprof, event.ProcessContext.Process.ContainerContext.ContainerID)

	// Apply eviction right away if configured
	var evictedOnLoad map[string]int
	if m.config.RuntimeSecurity.SecurityProfileNodeEvictionTimeout > 0 {
		workloadID := getWorkloadIDFromEvent(event)
		containersOnly := !m.config.RuntimeSecurity.ActivityDumpTraceSystemdCgroups
		filepathsInProcessCache := m.GetNodesInProcessCache(workloadID, containersOnly)
		// the profile isn't shared yet, the lock only follows the contract of EvictUnusedNodesLocked
		secprof.Lock()
		evicted := secprof.EvictUnusedNodesLocked(
			time.Now().Add(-m.config.RuntimeSecurity.SecurityProfileNodeEvictionTimeout),
			filepathsInProcessCache,
			selector.Image,
		)
		secprof.Unlock()
		evictedOnLoad = evicted
		if len(evicted) > 0 {
			seclog.Debugf("evicted unused (node, image tag) entries from loaded profile [%s]: %v", selector.String(), evicted)
			if purged := m.purgeOrphanedCookies(); purged > 0 {
				seclog.Debugf("purged %d orphaned sample cookies after loading profile [%s]", purged, selector.String())
			}
		}
	}

	return secprof, true, evictedOnLoad
}

// createNewProfile initializes a new profile with all required metadata. The tags of the
// workloads are held by the version contexts of the profile, see ensureVersionContext.
func (m *ManagerV2) createNewProfile(selector cgroupModel.WorkloadSelector, event *model.Event) *profile.Profile {
	secprof := profile.New(
		profile.WithPathsReducer(m.pathsReducer),
		profile.WithDifferentiateArgs(m.config.RuntimeSecurity.ActivityDumpCgroupDifferentiateArgs),
		profile.WithDNSMatchMaxDepth(m.config.RuntimeSecurity.SecurityProfileDNSMatchMaxDepth),
		profile.WithEventTypes(m.config.RuntimeSecurity.SecurityProfileV2EventTypes),
		profile.WithWorkloadSelector(selector),
		profile.WithObservedRollups(),
		profile.WithUnattributedActivity(),
		profile.WithPathPatterns(m.pathPatternConfig()),
	)
	secprof.SetTreeType(secprof, "security_profile")

	eventTime := event.ResolveEventTime()

	// Initialize metadata
	secprof.Metadata = mtdt.Metadata{
		AgentVersion:      version.AgentVersion,
		AgentCommit:       version.Commit,
		KernelVersion:     m.kernelVersion.Code.String(),
		LinuxDistribution: m.kernelVersion.OsRelease["PRETTY_NAME"],
		Arch:              utils.RuntimeArch(),
		Name:              "activity-dump-" + utils.RandString(10),
		ProtobufVersion:   profile.ProtobufVersion,
		DifferentiateArgs: m.config.RuntimeSecurity.ActivityDumpCgroupDifferentiateArgs,
		ContainerID:       event.ProcessContext.Process.ContainerContext.ContainerID,
		CGroupContext:     event.ProcessContext.Process.CGroup,
		Start:             eventTime,
		End:               eventTime,
	}
	m.resolveAndSaveSecurityContext(secprof, event.ProcessContext.Process.ContainerContext.ContainerID)
	secprof.Header.Host = m.hostname
	secprof.Header.Source = ActivityDumpSource

	return secprof
}

// resolveAndSaveSecurityContext resolves the container's declared SecurityContext
// and saves it under its workload-template key. For Localhost seccomp profiles it
// also resolves the effective filter from the node's kubelet seccomp directory.
func (m *ManagerV2) resolveAndSaveSecurityContext(secprof *profile.Profile, id containerutils.ContainerID) {
	if m.resolvers == nil || m.resolvers.SecurityContextResolver == nil || len(id) == 0 {
		return
	}
	key, sc := m.resolvers.SecurityContextResolver.Resolve(id)
	if sc == nil || key.IsZero() {
		return
	}

	if sc.Seccomp != nil && sc.Seccomp.Type == securitycontext.SeccompLocalhost {
		filter, err := m.resolvers.SecurityContextResolver.ResolveSeccompFilter(sc.Seccomp)
		if err != nil {
			seclog.Warnf("seccomp filter resolution failed for container %s: %v", id, err)
		} else if filter != nil {
			sc.Seccomp.Filter = filter
		}
	}

	secprof.SaveSecurityContext(key, sc)
}

// ensureVersionContext creates a version context if needed and evicts surplus versions.
// The tags of the workload that the version context doesn't hold yet are added to it.
func (m *ManagerV2) ensureVersionContext(secprof *profile.Profile, selector cgroupModel.WorkloadSelector, tag string, workloadTags []string) {
	created, evicted := secprof.EnsureVersion(tag, workloadTags, m.config.RuntimeSecurity.SecurityProfileMaxImageTags)
	if len(evicted) > 0 {
		m.purgeCookiesForProfile(secprof, slices.Collect(maps.Keys(evicted))...)
	}
	if !created && len(evicted) == 0 {
		return
	}
	shortImage, enabled := secprof.ShortImage(), secprof.IsEnabled()
	if created {
		m.sendWorkloadProfileCreated(selector.Image, tag, shortImage, enabled, profileSourceRuntime)
	}
	for imageTag, nodes := range evicted {
		m.sendWorkloadProfileRemoved(selector.Image, imageTag, shortImage, enabled, removalReasonMaxImageTags)
		m.sendNodesEvicted(selector.Image, imageTag, shortImage, evictionReasonTooManyTags, nodes)
	}
}

// FillProfileContextFromWorkloadID fills the given ctx with workload id infos
func (m *ManagerV2) FillProfileContextFromWorkloadID(id containerutils.WorkloadID, ctx *model.SecurityProfileContext, imageTag string) {
	if !m.config.RuntimeSecurity.SecurityProfileV2Enabled {
		return
	}

	m.profilesLock.Lock()
	defer m.profilesLock.Unlock()

	// Iterate through profiles and their instances to find matching workload
	for _, prof := range m.profiles {
		matched := false
		prof.InstancesLock.Lock()
		for _, instance := range prof.Instances {
			instance.RLock()
			if instance.GetWorkloadID() == id {
				matched = true
			}
			instance.RUnlock()
			if matched {
				break
			}
		}
		prof.InstancesLock.Unlock()
		if matched {
			ctx.Name = prof.Metadata.Name
			if tags, ok := prof.GetVersionContextTags(imageTag); ok {
				ctx.Tags = tags
			}
			return
		}
	}
}

func (m *ManagerV2) incrementEventFilteringStat(eventType model.EventType, state model.EventFilteringProfileState, result EventFilteringResult) {
	if entry, ok := m.eventFiltering[eventFilteringEntry{eventType, state, result}]; ok {
		entry.Inc()
	}
}

// incrementInsertionError records an event error or an unexpected activity-tree insertion failure
// for the given event type and outcome, categorizing err into a bounded error-type label.
func (m *ManagerV2) incrementInsertionError(eventType model.EventType, err error, outcome string) {
	key := insertionErrorKey{eventType: eventType, errorType: activity_tree.InsertionErrorType(err), outcome: outcome}
	if entry, ok := m.insertionErrors[key]; ok {
		entry.Inc()
	}
}

// incrementEventWithError records an event carrying an error, labeled with the error that kept it out of the tree if
// there is one
func (m *ManagerV2) incrementEventWithError(event *model.Event, outcome string) {
	err := activity_tree.EventInsertionError(event)
	if err == nil {
		err = event.Error
	}
	m.incrementInsertionError(profileEventType(event), err, outcome)
}

// evictUnusedNodes performs periodic eviction of non-touched nodes from all active profiles
func (m *ManagerV2) evictUnusedNodes() {
	m.evictUnusedNodesBefore(time.Now().Add(-m.config.RuntimeSecurity.SecurityProfileNodeEvictionTimeout))
}

// evictUnusedNodesBefore runs one node eviction cycle that evicts the image tags last seen before evictionTime
func (m *ManagerV2) evictUnusedNodesBefore(evictionTime time.Time) {
	// Accumulate eviction run count; flushed in SendStats
	m.evictionRuns.Inc()

	totalEvicted := 0

	containersOnly := !m.config.RuntimeSecurity.ActivityDumpTraceSystemdCgroups
	filepathsInProcessCache := m.GetNodesInProcessCache(nil, containersOnly)

	// prof and evicted are set while profilesLock is held, shortImage once it is released.
	type evictedProfile struct {
		selector cgroupModel.WorkloadSelector
		prof     *profile.Profile
		evicted  map[string]int
	}
	var evictedProfiles []evictedProfile

	m.profilesLock.Lock()
	for selector, profile := range m.profiles {
		if profile == nil || !profile.IsEnabled() {
			continue
		}

		profile.Lock()
		if profile.ActivityTree == nil {
			profile.Unlock()
			continue
		}
		evicted := profile.EvictUnusedNodesLocked(evictionTime, filepathsInProcessCache, selector.Image)
		profile.Unlock()

		if len(evicted) > 0 {
			for _, entries := range evicted {
				totalEvicted += entries
			}
			seclog.Debugf("evicted (node, image tag) entries from profile [%s]: %v", selector.String(), evicted)
			evictedProfiles = append(evictedProfiles, evictedProfile{selector: selector, prof: profile, evicted: evicted})
		}
	}

	if totalEvicted > 0 {
		seclog.Infof("evicted %d (node, image tag) entries across all profiles", totalEvicted)
		// Free cookies whose target subtree has been pruned.
		if purged := m.purgeOrphanedCookies(); purged > 0 {
			seclog.Debugf("purged %d orphaned sample cookies after eviction cycle", purged)
		}
	}
	m.profilesLock.Unlock()

	// Emitted outside profilesLock: ShortImage takes the per-profile lock.
	for _, e := range evictedProfiles {
		shortImage := e.prof.ShortImage()
		for imageTag, entries := range e.evicted {
			m.sendNodesEvicted(e.selector.Image, imageTag, shortImage, evictionReasonTimeout, entries)
		}
	}
}

// Reasons of the workload_profile.eviction.nodes_evicted metric.
const (
	// evictionReasonTimeout: the node was not seen since SecurityProfileNodeEvictionTimeout, in the periodic eviction.
	evictionReasonTimeout = "timeout"
	// evictionReasonTimeoutAfterLoad: same timeout, applied when a profile is loaded from local storage.
	evictionReasonTimeoutAfterLoad = "timeout_after_load"
	// evictionReasonTooManyTags: the least recently seen image tag was removed to honor SecurityProfileMaxImageTags.
	evictionReasonTooManyTags = "too_many_tags"
)

// sendNodesEvicted emits the (node, image tag) entries evicted from the workload profile of an image tag for the
// given reason. shortImage must be read by the caller outside profilesLock, since ShortImage takes the per-profile
// lock.
func (m *ManagerV2) sendNodesEvicted(imageName, imageTag, shortImage, reason string, evicted int) {
	if evicted <= 0 {
		return
	}
	tags := workloadProfileTags(imageName, imageTag, shortImage, "reason:"+reason)
	if err := m.statsdClient.Count(metrics.MetricWorkloadProfileNodesEvicted, int64(evicted), tags, 1.0); err != nil {
		seclog.Debugf("failed to send %s: %v", metrics.MetricWorkloadProfileNodesEvicted, err)
	}
}

// GetNodesInProcessCache returns a map with ImageProcessKey as key and bool as value for filepaths in the process cache
func (m *ManagerV2) GetNodesInProcessCache(workloadID containerutils.WorkloadID, containersOnly bool) map[activity_tree.ImageProcessKey]bool {
	// If workloadID provided, do direct lookup for the given workload
	if workloadID != nil {
		return m.getNodesForSingleWorkload(workloadID, containersOnly)
	}

	// Otherwise iterate through all cache entries for all workloads
	return m.getNodesForAllWorkloads(containersOnly)
}

// getNodesForSingleWorkload returns nodes for a specific workload by direct cache lookup
func (m *ManagerV2) getNodesForSingleWorkload(workloadID containerutils.WorkloadID, containersOnly bool) map[activity_tree.ImageProcessKey]bool {
	result := make(map[activity_tree.ImageProcessKey]bool)

	cgr := m.resolvers.CGroupResolver
	pr := m.resolvers.ProcessResolver
	tagsResolver := m.resolvers.TagsResolver

	var pids []uint32
	var imageName, imageTag string

	switch id := workloadID.(type) {
	case containerutils.ContainerID:
		if cgr.GetCacheEntryContainerID(id) == nil {
			return result
		}
		tags, err := tagsResolver.ResolveWithErr(id)
		if err != nil {
			return result
		}
		imageName = utils.GetTagValue("image_name", tags)
		imageTag = utils.GetTagValue("image_tag", tags)
		pids = cgr.GetContainerPIDs(id)

	case containerutils.CGroupID:
		// Skip systemd cgroups if containersOnly is true
		if containersOnly {
			return result
		}
		cacheEntry := cgr.GetCacheEntryByCgroupID(id)
		if cacheEntry == nil {
			return result
		}
		tags, err := tagsResolver.ResolveWithErr(id)
		if err != nil {
			return result
		}
		imageName = utils.GetTagValue("service", tags)
		imageTag = utils.GetTagValue("version", tags)
		pids = cacheEntry.GetPIDs()

	default:
		return result
	}

	if imageTag == "" {
		imageTag = "latest"
	}

	// Resolve filepaths for PIDs
	key := activity_tree.ImageProcessKey{
		ImageName: imageName,
		ImageTag:  imageTag,
	}

	for _, pid := range pids {
		pce := pr.Get(pid)
		if pce == nil {
			continue
		}
		key.Filepath = pce.FileEvent.PathnameStr
		result[key] = true
	}

	return result
}

// getNodesForAllWorkloads returns nodes for all cgroups, optionally filtering by container type
func (m *ManagerV2) getNodesForAllWorkloads(containersOnly bool) map[activity_tree.ImageProcessKey]bool {
	cgr := m.resolvers.CGroupResolver
	pr := m.resolvers.ProcessResolver
	tagsResolver := m.resolvers.TagsResolver

	type imageTagKey struct {
		imageName string
		imageTag  string
	}

	pids := make(map[imageTagKey][]uint32)

	result := make(map[activity_tree.ImageProcessKey]bool)

	cgr.IterateCacheEntries(func(cgce *cgroupModel.CacheEntry) bool {
		var cgceTags []string
		var err error
		var imageName, imageTag string
		if !cgce.IsContainerContextNull() {
			cgceTags, err = tagsResolver.ResolveWithErr(cgce.GetContainerID())
			if err != nil {
				return false
			}
			imageName = utils.GetTagValue("image_name", cgceTags)
			imageTag = utils.GetTagValue("image_tag", cgceTags)
		} else if cgce.IsCGroupContextResolved() {
			// Skip non-container cgroups if containersOnly is true
			if containersOnly {
				return false
			}
			cgceTags, err = tagsResolver.ResolveWithErr(cgce.GetCGroupID())
			if err != nil {
				return false
			}
			imageName = utils.GetTagValue("service", cgceTags)
			imageTag = utils.GetTagValue("version", cgceTags)
		} else {
			return false
		}

		if imageTag == "" {
			imageTag = "latest"
		}

		imageTagKey := imageTagKey{
			imageName: imageName,
			imageTag:  imageTag,
		}
		pids[imageTagKey] = append(pids[imageTagKey], cgce.GetPIDs()...)

		return false
	})

	// we do the resolution of filepaths here so that we can release the cgroup resolver lock before acquiring the process resolver lock
	for k, pids := range pids {

		key := activity_tree.ImageProcessKey{
			ImageName: k.imageName,
			ImageTag:  k.imageTag,
			Filepath:  "",
		}

		for _, pid := range pids {
			pce := pr.Get(pid)
			if pce == nil {
				seclog.Debugf("couldn't resolve process cache entry for pid %d, this process may have exited", pid)
				continue
			}

			key.Filepath = pce.FileEvent.PathnameStr
			result[key] = true
		}
	}

	return result
}

// HandleSampleRefresh handles a sample refresh event from the kernel.
// It updates the LastSeen timestamp of the process node associated with the given cookie.
func (m *ManagerV2) HandleSampleRefresh(cookie uint64) {
	m.sampleRefreshReceived.Inc()

	entry, ok := m.sampleCookieMap.Get(cookie)
	if !ok {
		// Cookie never registered, usually because the first EVENT_SYSCALLS was dropped, or because
		// the cookie came on an open of the Agent's scanners, which profiles skip. Nothing to
		// refresh; the kernel entry self-heals by re-sampling once it goes stale or is evicted.
		m.sampleRefreshMisses.Inc()
		return
	}

	m.sampleRefreshHits.Inc()

	prof := entry.profile
	prof.Lock()
	defer prof.Unlock()

	// a merge may have retargeted the cookie while this refresh waited for the lock
	if entry, ok = m.sampleCookieMap.Peek(cookie); !ok || entry.profile != prof {
		return
	}
	if entry.isOrphaned() {
		m.sampleCookieMap.Remove(cookie)
		return
	}

	imageTagID := entry.profile.ActivityTree.GetImageTagID(entry.imageTag)
	if imageTagID == 0 {
		// the image tag left the tree (version evicted, or profile disabled): release the cookie
		m.sampleCookieMap.Remove(cookie)
		return
	}

	// the version is seen with the nodes the refresh stamps
	now := time.Now()
	if !prof.RecordVersionSeenLocked(entry.imageTag, now) {
		m.sampleCookieMap.Remove(cookie)
		return
	}
	delta, _ := entry.processNode.AppendImageTagID(imageTagID, now)
	entry.profile.ActivityTree.Stats.SizeBytes += delta
	if entry.eventNodeBase != nil {
		delta, _ = entry.eventNodeBase.AppendImageTagID(imageTagID, now)
		entry.profile.ActivityTree.Stats.SizeBytes += delta
	}
}

// retargetSampleCookies points the cookies of prof whose event node was
// folded by a path-pattern merge at the node that absorbed it. Callers must
// hold prof's lock since the merge.
func (m *ManagerV2) retargetSampleCookies(prof *profile.Profile, moved map[*activity_tree.NodeBase]*activity_tree.NodeBase) {
	if len(moved) == 0 {
		return
	}
	m.retargetCooldownExpiries(prof, moved)
	for _, key := range m.sampleCookieMap.Keys() {
		entry, ok := m.sampleCookieMap.Peek(key)
		if !ok || entry.profile != prof || entry.eventNodeBase == nil {
			continue
		}
		if to, ok := moved[entry.eventNodeBase]; ok {
			entry.eventNodeBase = to
			m.sampleCookieMap.Add(key, entry)
		}
	}
}

// retargetCooldownExpiries moves the cooldown expiries of the folded nodes of prof to the nodes that absorbed
// them, which now hold their sample cookies, image tag by image tag. The expiry is computed again from the merged
// last anomaly sent of the image tag. Callers must hold prof's lock.
func (m *ManagerV2) retargetCooldownExpiries(prof *profile.Profile, moved map[*activity_tree.NodeBase]*activity_tree.NodeBase) {
	m.cooldownExpiriesLock.Lock()
	retargeted := make(map[cooldownKey]model.EventType)
	for from, to := range moved {
		for imageTag, expiry := range m.cooldownExpiries[from] {
			heap.Remove(&m.cooldownExpiryHeap, expiry.index)
			retargeted[cooldownKey{node: to, imageTag: imageTag}] = expiry.eventType
		}
		delete(m.cooldownExpiries, from)
	}
	m.cooldownExpiriesLock.Unlock()

	now := time.Now()
	for key, eventType := range retargeted {
		var imageTagID uint64
		if prof != nil && prof.ActivityTree != nil {
			imageTagID = prof.ActivityTree.GetImageTagID(key.imageTag)
		}
		m.scheduleCooldownExpiry(eventType, key.imageTag, imageTagID, []*activity_tree.NodeBase{key.node}, now)
	}
}

// deleteCooldownExpiryLocked removes an expiry from cooldownExpiries, and its node once it has no other
// image tag. Callers must hold cooldownExpiriesLock.
func (m *ManagerV2) deleteCooldownExpiryLocked(expiry *cooldownExpiry) {
	byImageTag := m.cooldownExpiries[expiry.node]
	delete(byImageTag, expiry.imageTag)
	if len(byImageTag) == 0 {
		delete(m.cooldownExpiries, expiry.node)
	}
}

// purgeCookiesForProfile removes cookies for a profile, optionally restricted to the given versions.
func (m *ManagerV2) purgeCookiesForProfile(prof *profile.Profile, imageTags ...string) {
	for _, key := range m.sampleCookieMap.Keys() {
		if entry, ok := m.sampleCookieMap.Peek(key); ok && entry.profile == prof {
			if len(imageTags) == 0 || slices.Contains(imageTags, entry.imageTag) {
				m.sampleCookieMap.Remove(key)
			}
		}
	}
}

// purgeOrphanedCookies removes sampleCookieMap entries whose target nodes have been
// evicted. Returns the number of entries removed.
func (m *ManagerV2) purgeOrphanedCookies() int {
	var removed int
	for _, key := range m.sampleCookieMap.Keys() {
		entry, ok := m.sampleCookieMap.Peek(key)
		if !ok {
			continue
		}
		if entry.profile == nil {
			m.sampleCookieMap.Remove(key)
			removed++
			continue
		}
		// Entries can span profiles, so lock per entry.
		entry.profile.Lock()
		orphaned := entry.isOrphaned()
		entry.profile.Unlock()
		if orphaned {
			m.sampleCookieMap.Remove(key)
			removed++
		}
	}
	return removed
}

// ListActivityDumps returns the in-memory profiles formatted as activity dump messages.
func (m *ManagerV2) ListActivityDumps(_ *api.ActivityDumpListParams) (*api.ActivityDumpListMessage, error) {
	if !m.config.RuntimeSecurity.SecurityProfileV2Enabled {
		return &api.ActivityDumpListMessage{
			Error: ErrSecurityProfileManagerDisabled.Error(),
		}, ErrSecurityProfileManagerDisabled
	}

	m.profilesLock.Lock()
	defer m.profilesLock.Unlock()

	timeout := m.config.RuntimeSecurity.ActivityDumpCgroupDumpTimeout
	var dumps []*api.ActivityDumpMessage
	for _, p := range m.profiles {
		dumps = append(dumps, p.ToSecurityActivityDumpMessage(timeout, m.configuredStorageRequests))
	}
	return &api.ActivityDumpListMessage{
		Dumps: dumps,
	}, nil
}

func profileMatchesStopParams(p *profile.Profile, params *api.ActivityDumpStopParams) bool {
	p.Lock()
	defer p.Unlock()

	if name := params.GetName(); name != "" && p.Metadata.Name == name {
		return true
	}

	p.InstancesLock.Lock()
	defer p.InstancesLock.Unlock()

	hasActiveInstances := len(p.Instances) > 0
	if cid := containerutils.ContainerID(params.GetContainerID()); cid != "" {
		for _, inst := range p.Instances {
			if inst.GCroupCacheEntry.GetContainerID() == cid {
				return true
			}
		}
		if !hasActiveInstances && p.Metadata.ContainerID == cid {
			return true
		}
	}
	if cgid := containerutils.CGroupID(params.GetCGroupID()); cgid != "" {
		for _, inst := range p.Instances {
			if inst.GCroupCacheEntry.GetCGroupID() == cgid {
				return true
			}
		}
		if !hasActiveInstances && p.Metadata.CGroupContext.CGroupID == cgid {
			return true
		}
	}
	return false
}

// StopActivityDump flushes the matching profile to configured storage backends on demand without ending the profile's learning window.
func (m *ManagerV2) StopActivityDump(params *api.ActivityDumpStopParams) (*api.ActivityDumpStopMessage, error) {
	if !m.config.RuntimeSecurity.SecurityProfileV2Enabled {
		return &api.ActivityDumpStopMessage{
			Error: ErrSecurityProfileManagerDisabled.Error(),
		}, ErrSecurityProfileManagerDisabled
	}

	if params.GetName() == "" && params.GetContainerID() == "" && params.GetCGroupID() == "" {
		err := errors.New("you must specify one selector between name, containerID and cgroupID")
		return &api.ActivityDumpStopMessage{Error: err.Error()}, err
	}

	m.profilesLock.Lock()
	var matched *profile.Profile
	for _, p := range m.profiles {
		if profileMatchesStopParams(p, params) {
			matched = p
			break
		}
	}
	m.profilesLock.Unlock()

	if matched != nil {
		m.persistLock.Lock()
		err := m.persistProfileWithOptions(matched, false, false)
		m.persistLock.Unlock()
		if err != nil {
			return &api.ActivityDumpStopMessage{Error: err.Error()}, err
		}
		return &api.ActivityDumpStopMessage{}, nil
	}

	var err error
	if params.GetName() != "" {
		err = fmt.Errorf("the activity dump manager does not contain any ActivityDump with the following name: %s", params.GetName())
	} else if params.GetContainerID() != "" {
		err = fmt.Errorf("the activity dump manager does not contain any ActivityDump with the following containerID: %s", params.GetContainerID())
	} else {
		err = fmt.Errorf("the activity dump manager does not contain any ActivityDump with the following cgroup ID: %s", params.GetCGroupID())
	}
	return &api.ActivityDumpStopMessage{Error: err.Error()}, err
}

// ============================================================================
// NO-OP METHODS - ProfileManager Interface Compatibility
// ============================================================================
//
// The following methods are no-ops in ManagerV2. They exist solely to satisfy
// the ProfileManager interface, allowing V1 and V2 managers to be used
// interchangeably through the same interface.
//
// These methods will be removed once V2 is fully validated and V1 is deprecated.
// ============================================================================

// LookupEventInProfiles lookups event in profiles.
// NO-OP in V2: Event filtering is handled differently through ProcessEvent which builds
// profiles from activity dump samples. The profile lookup/filtering logic from V1 is not
// applicable to the V2 lifecycle.
func (m *ManagerV2) LookupEventInProfiles(_ *model.Event) {}

// HasActiveActivityDump returns true if the given event has an active dump.
// NO-OP in V2: Always returns false. V2 doesn't use the traditional activity dump mechanism
// with kernel-space traced cgroups. Instead, it builds profiles directly from activity dump samples.
func (m *ManagerV2) HasActiveActivityDump(_ *model.Event) bool { return false }

// HandleCGroupTracingEvent handles a cgroup tracing event.
// NO-OP in V2: V2 doesn't use cgroup tracing events from kernel space. Profiles are built
// from activity dump samples instead.
func (m *ManagerV2) HandleCGroupTracingEvent(_ *model.CgroupTracingEvent) {}

// SyncTracedCgroups recovers lost CGroup tracing events by going through the kernel space map of cgroups.
// NO-OP in V2: V2 doesn't manage kernel-space traced cgroups maps.
func (m *ManagerV2) SyncTracedCgroups() {}

// DumpActivity dumps the activity.
// NO-OP in V2: V2 doesn't support on-demand activity dumping through this API.
func (m *ManagerV2) DumpActivity(_ *api.ActivityDumpParams) (*api.ActivityDumpMessage, error) {
	return nil, nil
}

// GenerateTranscoding generates a transcoding request for the given activity dump.
// NO-OP in V2: V2 doesn't support transcoding through this API.
func (m *ManagerV2) GenerateTranscoding(_ *api.TranscodingRequestParams) (*api.TranscodingRequestMessage, error) {
	return nil, nil
}
