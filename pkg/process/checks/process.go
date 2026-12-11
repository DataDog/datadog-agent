// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package checks

import (
	"crypto/tls"
	"errors"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/benbjohnson/clock"
	"github.com/shirou/gopsutil/v4/cpu"

	taggerdef "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmetacomp "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	gpusubscriber "github.com/DataDog/datadog-agent/comp/process/gpusubscriber/def"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/process/metadata"
	"github.com/DataDog/datadog-agent/pkg/process/metadata/parser"
	"github.com/DataDog/datadog-agent/pkg/process/metadata/workloadmeta"
	"github.com/DataDog/datadog-agent/pkg/process/net"
	"github.com/DataDog/datadog-agent/pkg/process/procutil"
	"github.com/DataDog/datadog-agent/pkg/process/util"
	proccontainers "github.com/DataDog/datadog-agent/pkg/process/util/containers"
	"github.com/DataDog/datadog-agent/pkg/process/util/coreagent"
	"github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	emptyCtrID                 = ""
	configCustomSensitiveWords = "process_config.custom_sensitive_words"
	configScrubArgs            = "process_config.scrub_args"
	configStripProcArgs        = "process_config.strip_proc_arguments"
	configDisallowList         = "process_config.blacklist_patterns"
	configIgnoreZombies        = "process_config.ignore_zombie_processes"
	configEnableAllZombies     = "process_config.enable_all_zombie_processes"
)

// NewProcessCheck returns an instance of the ProcessCheck.
func NewProcessCheck(config pkgconfigmodel.Reader, sysprobeYamlConfig pkgconfigmodel.Reader, wmeta workloadmetacomp.Component, gpuSubscriber gpusubscriber.Component, statsd statsd.ClientInterface, grpcServerTLSConfig *tls.Config, tagger taggerdef.Component) *ProcessCheck {
	serviceExtractorEnabled := true
	useWindowsServiceName := sysprobeYamlConfig.GetBool("system_probe_config.process_service_inference.use_windows_service_name")
	useImprovedAlgorithm := sysprobeYamlConfig.GetBool("system_probe_config.process_service_inference.use_improved_algorithm")
	check := &ProcessCheck{
		config:              config,
		sysConfig:           sysprobeYamlConfig,
		scrubber:            procutil.NewDefaultDataScrubber(),
		lookupIDProbe:       NewLookupIDProbe(config),
		serviceExtractor:    parser.NewServiceExtractor(serviceExtractorEnabled, useWindowsServiceName, useImprovedAlgorithm),
		wmeta:               wmeta,
		gpuSubscriber:       gpuSubscriber,
		statsd:              statsd,
		grpcServerTLSConfig: grpcServerTLSConfig,
		tagger:              tagger,
		clock:               clock.New(),
	}

	return check
}

var errEmptyCPUTime = errors.New("empty CPU time information returned")

const (
	//nolint:revive // TODO(PROC) Fix revive linter
	ProcessDiscoveryHint int32 = 1 << iota // 1
)

// ProcessCheck collects full state, including cmdline args and related metadata,
// for running and zombie processes. The instance will store some state between
// checks that will be used for rates, cpu calculations, etc.
type ProcessCheck struct {
	config    pkgconfigmodel.Reader
	sysConfig pkgconfigmodel.Reader

	probe procutil.Probe
	// scrubber is a DataScrubber to hide command line sensitive words
	scrubber *procutil.DataScrubber

	// disallowList to hide processes
	disallowList []*regexp.Regexp

	// determine if zombie processes are excluded from individual collection and parent aggregation
	ignoreZombieProcesses bool
	// submitAllZombies submits non-GPU zombies individually for backward compatibility; it is never set while
	// ignoreZombieProcesses is.
	submitAllZombies bool

	hostInfo                   *HostInfo
	clock                      clock.Clock
	lastCPUTime                cpu.TimesStat
	lastProcs                  map[int32]*procutil.Process
	lastRun                    time.Time
	containerProvider          proccontainers.ContainerProvider
	lastContainerRates         map[string]*proccontainers.ContainerRateMetrics
	realtimeLastContainerRates map[string]*proccontainers.ContainerRateMetrics
	networkID                  string
	initializeNetworkID        func()

	realtimeLastCPUTime cpu.TimesStat
	realtimeLastProcs   map[int32]*procutil.Stats
	realtimeLastRun     time.Time

	notInitializedLogLimit *log.Limit

	// lastPIDs is []int32 that holds PIDs that the check fetched last time,
	// will be reused by RT process collection to get stats
	lastPIDs []int32

	sysProbeConfig *SysProbeConfig

	maxBatchSize  int
	maxBatchBytes int

	checkCount uint32
	skipAmount uint32

	lookupIDProbe *LookupIDProbe

	extractors []metadata.Extractor

	workloadMetaExtractor *workloadmeta.WorkloadMetaExtractor
	workloadMetaServer    *workloadmeta.GRPCServer

	serviceExtractor *parser.ServiceExtractor

	wmeta workloadmetacomp.Component

	sysprobeClient *http.Client
	statsd         statsd.ClientInterface

	gpuSubscriber gpusubscriber.Component

	grpcServerTLSConfig *tls.Config

	tagger taggerdef.Component
}

// Init initializes the singleton ProcessCheck.
func (p *ProcessCheck) Init(syscfg *SysProbeConfig, info *HostInfo, oneShot bool) error {
	p.hostInfo = info
	p.sysProbeConfig = syscfg
	p.loadZombieConfig()
	p.probe = NewProcessProbe(p.config,
		procutil.WithPermission(syscfg.ProcessModuleEnabled),
		procutil.WithIgnoreZombieProcesses(p.ignoreZombieProcesses))
	sharedContainerProvider, err := proccontainers.GetSharedContainerProvider()
	if err != nil {
		return err
	}
	p.containerProvider = sharedContainerProvider

	p.notInitializedLogLimit = log.NewLogLimit(1, time.Minute*10)

	if syscfg.NetworkTracerModuleEnabled || syscfg.ProcessModuleEnabled {
		p.sysprobeClient = client.Get(syscfg.SystemProbeAddress)
	}

	// Network ID is enrichment for process payloads, not a prerequisite for
	// starting other components. Resolve it on the check's first Run instead of
	// blocking the process runner's OnStart hook with metadata retries.
	p.initializeNetworkID = p.deferredNetworkIDLookup(RetryGetNetworkID)

	p.maxBatchSize = GetMaxBatchSize(p.config)
	p.maxBatchBytes = getMaxBatchBytes(p.config)

	p.skipAmount = uint32(p.config.GetInt32("process_config.process_discovery.hint_frequency"))
	if p.skipAmount == 0 {
		log.Warnf("process_config.process_discovery.hint_frequency must be greater than 0. using default value %d",
			pkgconfigsetup.DefaultProcessDiscoveryHintFrequency)
		p.skipAmount = pkgconfigsetup.DefaultProcessDiscoveryHintFrequency
	}

	InitScrubber(p.config, p.scrubber)

	p.disallowList = initDisallowList(p.config)

	p.extractors = append(p.extractors, p.serviceExtractor)

	if !oneShot && workloadmeta.Enabled(p.config) && !p.WLMProcessCollectionEnabled() {
		p.workloadMetaExtractor = workloadmeta.GetSharedWorkloadMetaExtractor(pkgconfigsetup.SystemProbe())

		// The server is only needed on the process agent on non-Linux platforms
		if !coreagent.ProcessChecksRunInCoreAgent() && flavor.GetFlavor() == flavor.ProcessAgent {
			p.workloadMetaServer = workloadmeta.NewGRPCServer(p.config, p.workloadMetaExtractor, p.grpcServerTLSConfig)
			err = p.workloadMetaServer.Start()
			if err != nil {
				return log.Error("Failed to start the workloadmeta process entity gRPC server:", err)
			}
		}

		p.extractors = append(p.extractors, p.workloadMetaExtractor)
	}

	return nil
}

func (p *ProcessCheck) loadZombieConfig() {
	p.ignoreZombieProcesses = p.config.GetBool(configIgnoreZombies)
	p.submitAllZombies = p.config.GetBool(configEnableAllZombies) && !p.ignoreZombieProcesses
}

// IsEnabled returns true if the check is enabled by configuration
func (p *ProcessCheck) IsEnabled() bool {
	if coreagent.ProcessChecksRunInCoreAgent() && flavor.GetFlavor() == flavor.ProcessAgent {
		return false
	}
	return IsProcessCheckEnabled(p.config, p.sysConfig)
}

// SupportsRunOptions returns true if the check supports RunOptions
func (p *ProcessCheck) SupportsRunOptions() bool {
	return true
}

// Name returns the operational name of the ProcessCheck.
func (p *ProcessCheck) Name() string { return ProcessCheckName }

// StatusNames returns the user-facing names of the features using the ProcessCheck for Agent status.
func (p *ProcessCheck) StatusNames() []string {
	names := make([]string, 0, 2)
	if p.config.GetBool("process_config.process_collection.enabled") {
		names = append(names, ProcessCheckName)
	}
	if p.sysConfig.GetBool("discovery.enabled") {
		names = append(names, ServiceDiscoveryCheckName)
	}
	return names
}

// Realtime indicates if this check only runs in real-time mode.
func (p *ProcessCheck) Realtime() bool { return false }

// ShouldSaveLastRun indicates if the output from the last run should be saved for use in flares
func (p *ProcessCheck) ShouldSaveLastRun() bool { return true }

// Cleanup frees any resource held by the ProcessCheck before the agent exits
func (p *ProcessCheck) Cleanup() {
	if p.workloadMetaServer != nil {
		p.workloadMetaServer.Stop()
	}
}

func (p *ProcessCheck) run(groupID int32, collectRealTime bool) (RunResult, error) {
	start := p.clock.Now()
	cpuTimes, err := cpu.Times(false)
	if err != nil {
		return nil, err
	}
	if len(cpuTimes) == 0 {
		return nil, errEmptyCPUTime
	}

	procs, err := p.processesByPID(start)
	if err != nil {
		return nil, err
	}
	if len(procs) == 0 {
		log.Tracef("No processes found")
		return CombinedRunResult{}, nil
	}

	// Store PIDs for RTProcess, retaining collected zombies for payload-time zombie filtering.
	p.lastPIDs = p.lastPIDs[:0]
	for pid, proc := range procs {
		if proc == nil || proc.Stats == nil || (p.ignoreZombieProcesses && proc.Stats.IsZombie()) {
			continue
		}
		p.lastPIDs = append(p.lastPIDs, pid)
	}

	if p.sysprobeClient != nil && p.sysProbeConfig.ProcessModuleEnabled {
		pStats, err := fetchSystemProbeStatsForProcesses(p.sysprobeClient, procs)
		if err != nil {
			log.Debugf("cannot do GetProcStats from system-probe for process check: %s", err)
		} else if pStats != nil {
			mergeProcWithSysprobeStats(procs, pStats)
		}
	}

	var containers []*model.Container
	var pidToCid map[int]string
	var lastContainerRates map[string]*proccontainers.ContainerRateMetrics
	cacheValidity := CacheValidityNoRT
	if collectRealTime {
		cacheValidity = CacheValidityRT
	}

	containers, lastContainerRates, pidToCid, err = p.containerProvider.GetContainers(cacheValidity, p.lastContainerRates)
	if err == nil {
		p.lastContainerRates = lastContainerRates
	} else {
		log.Debugf("Unable to gather stats for containers, err: %v", err)
	}

	// Notify the workload meta extractor that the mapping between pid and cid has changed
	if p.workloadMetaExtractor != nil {
		p.workloadMetaExtractor.SetLastPidToCid(pidToCid)
	}

	for _, extractor := range p.extractors {
		extractor.Extract(procs)
	}

	// End check early if this is our first run.
	if p.lastProcs == nil {
		p.lastProcs = procs
		p.lastCPUTime = cpuTimes[0]
		p.lastRun = start

		if collectRealTime {
			p.realtimeLastCPUTime = p.lastCPUTime
			p.realtimeLastProcs = procsToStats(procs, p.ignoreZombieProcesses)
			p.realtimeLastRun = p.lastRun
		}
		return CombinedRunResult{}, nil
	}

	collectorProcHints := p.generateHints()
	p.checkCount++

	pidToGPUTags := p.gpuSubscriber.GetGPUTags()

	aggregationEnabled := !p.ignoreZombieProcesses
	var zombiesByPPID map[int32]zombieAggregate
	if aggregationEnabled {
		zombiesByPPID = p.aggregateZombiesByParent(procs, start)
	}
	procsByCtr := fmtProcesses(p.scrubber, p.disallowList, procs, p.lastProcs, pidToCid, cpuTimes[0], p.lastCPUTime, p.lastRun, p.lookupIDProbe, zombiesByPPID, p.ignoreZombieProcesses, p.submitAllZombies, p.serviceExtractor, pidToGPUTags, p.tagger, start)
	messages, totalProcs, totalContainers := createProcCtrMessages(p.hostInfo, procsByCtr, containers, p.maxBatchSize, p.maxBatchBytes, groupID, p.networkID, collectorProcHints)

	// Store the last state for comparison on the next run.
	// Note: not storing the filtered in case there are new processes that haven't had a chance to show up twice.
	p.lastProcs = procs
	p.lastCPUTime = cpuTimes[0]
	p.lastRun = start

	result := &CombinedRunResult{
		Standard: messages,
	}
	if collectRealTime {
		stats := procsToStats(procs, p.ignoreZombieProcesses)

		if p.realtimeLastProcs != nil {
			// TODO: deduplicate chunking with RT collection
			chunkedStats := fmtProcessStats(p.maxBatchSize, stats, p.realtimeLastProcs, pidToCid, pidToGPUTags, p.submitAllZombies, cpuTimes[0], p.realtimeLastCPUTime, p.realtimeLastRun, start)
			groupSize := len(chunkedStats)
			chunkedCtrStats := ConvertAndChunkContainers(containers, groupSize)

			messages := make([]model.MessageBody, 0, groupSize)
			for i := 0; i < groupSize; i++ {
				messages = append(messages, &model.CollectorRealTime{
					HostName:          p.hostInfo.HostName,
					Stats:             chunkedStats[i],
					ContainerStats:    chunkedCtrStats[i],
					GroupId:           groupID,
					GroupSize:         int32(groupSize),
					NumCpus:           int32(len(p.hostInfo.SystemInfo.Cpus)),
					TotalMemory:       p.hostInfo.SystemInfo.TotalMemory,
					ContainerHostType: p.hostInfo.ContainerHostType,
				})
			}
			result.Realtime = messages
		}

		p.realtimeLastCPUTime = p.lastCPUTime
		p.realtimeLastProcs = stats
		p.realtimeLastRun = p.lastRun
	}

	agentNameTag := "agent:" + flavor.GetFlavor()
	_ = p.statsd.Gauge("datadog.process.containers.host_count", float64(totalContainers), []string{agentNameTag}, 1)
	_ = p.statsd.Gauge("datadog.process.processes.host_count", float64(totalProcs), []string{agentNameTag}, 1)
	log.Debugf("collected processes in %s", time.Since(start))

	return result, nil
}

func (p *ProcessCheck) generateHints() int32 {
	var hints int32

	if p.checkCount%p.skipAmount == 0 {
		log.Tracef("generated a process discovery hint on check #%d", p.checkCount)
		hints |= ProcessDiscoveryHint
	}
	return hints
}

func procsToStats(procs map[int32]*procutil.Process, zombiesIgnored bool) map[int32]*procutil.Stats {
	stats := make(map[int32]*procutil.Stats, len(procs))
	for pid, proc := range procs {
		if proc == nil || proc.Stats == nil || (zombiesIgnored && proc.Stats.IsZombie()) {
			continue
		}
		stats[pid] = proc.Stats
	}
	return stats
}

type zombieAggregate struct {
	count   uint32
	netRate float64
}

// sameProcessIdentity compares process lifetimes, independent of command-line changes.
func sameProcessIdentity(current, previous *procutil.Process) bool {
	return current != nil && previous != nil && current.Stats != nil && previous.Stats != nil &&
		current.Pid == previous.Pid && current.Stats.CreateTime == previous.Stats.CreateTime
}

// aggregateZombiesByParent returns per-parent zombie aggregates keyed by PPID.
// Current zombies contribute to the count, while process identities across the
// current and previous polls determine the creation and reaping rate.
func (p *ProcessCheck) aggregateZombiesByParent(procs map[int32]*procutil.Process, now time.Time) map[int32]zombieAggregate {
	var zombiesByPPID map[int32]zombieAggregate

	var interval float64
	if !p.lastRun.IsZero() && now.After(p.lastRun) {
		interval = now.Sub(p.lastRun).Seconds()
	}

	// Count current zombies and creations under their current parent.
	for pid, proc := range procs {
		if proc == nil || !proc.Stats.IsZombie() {
			continue
		}
		if zombiesByPPID == nil {
			zombiesByPPID = make(map[int32]zombieAggregate)
		}
		parentAgg := zombiesByPPID[proc.Ppid]
		parentAgg.count++
		previous := p.lastProcs[pid]
		if interval > 0 && (previous == nil || !previous.Stats.IsZombie() || !sameProcessIdentity(proc, previous)) {
			parentAgg.netRate += 1.0 / interval
		}
		zombiesByPPID[proc.Ppid] = parentAgg
	}

	if interval <= 0 {
		return zombiesByPPID
	}

	// Debit previous zombies that are no longer represented by the same process
	// identity. If the PID was reused by a new zombie, that process is both a
	// reap for the previous parent and a creation for the current parent.
	for pid, previous := range p.lastProcs {
		if previous == nil || !previous.Stats.IsZombie() {
			continue
		}
		current := procs[pid]
		if current != nil && current.Stats.IsZombie() && sameProcessIdentity(current, previous) {
			continue
		}

		if !sameProcessIdentity(procs[previous.Ppid], p.lastProcs[previous.Ppid]) {
			continue
		}
		if zombiesByPPID == nil {
			zombiesByPPID = make(map[int32]zombieAggregate)
		}
		parentAgg := zombiesByPPID[previous.Ppid]
		parentAgg.netRate -= 1.0 / interval
		zombiesByPPID[previous.Ppid] = parentAgg
	}

	return zombiesByPPID
}

// deferredNetworkIDLookup retains the existing retry and failure behavior, but
// performs it only once, on the check runner's goroutine. No process sample or
// payload is produced until lookup completes, and no extra worker needs teardown.
func (p *ProcessCheck) deferredNetworkIDLookup(lookup func(*http.Client) (string, error)) func() {
	return sync.OnceFunc(func() {
		networkID, err := lookup(p.sysprobeClient)
		if err != nil {
			log.Infof("no network ID detected: %s", err)
		}
		p.networkID = networkID
	})
}

// Run collects process data (regular metadata + stats) and/or realtime process data (stats only)
func (p *ProcessCheck) Run(nextGroupID func() int32, options *RunOptions) (RunResult, error) {
	if p.initializeNetworkID != nil {
		p.initializeNetworkID()
	}

	if options == nil {
		return p.run(nextGroupID(), false)
	}

	// For no chunking, set max batch size to max value to ensure one chunk
	if options.NoChunking {
		oldMaxBatchSize := p.maxBatchSize
		oldMaxBatchBytes := p.maxBatchBytes
		p.maxBatchSize = math.MaxInt
		p.maxBatchBytes = math.MaxInt

		defer func() {
			p.maxBatchSize = oldMaxBatchSize
			p.maxBatchBytes = oldMaxBatchBytes
		}()
	}

	if options.RunStandard {
		log.Tracef("Running process check")
		return p.run(nextGroupID(), options.RunRealtime)
	}

	if options.RunRealtime {
		log.Tracef("Running rtprocess check")
		return p.runRealtime(nextGroupID())
	}
	return nil, errors.New("invalid run options for check")
}

func createProcCtrMessages(
	hostInfo *HostInfo,
	procsByCtr map[string][]*model.Process,
	containers []*model.Container,
	maxBatchSize int,
	maxBatchWeight int,
	groupID int32,
	networkID string,
	hints int32,
) ([]model.MessageBody, int, int) {
	collectorProcs, totalProcs, totalContainers := chunkProcessesAndContainers(procsByCtr, containers, maxBatchSize, maxBatchWeight)
	// fill in GroupSize for each CollectorProc and convert them to final messages
	// also count containers and processes
	messages := make([]model.MessageBody, 0, len(*collectorProcs))
	for idx := range *collectorProcs {
		m := &(*collectorProcs)[idx]
		m.GroupSize = int32(len(*collectorProcs))
		m.HostName = hostInfo.HostName
		m.NetworkId = networkID
		m.Info = hostInfo.SystemInfo
		m.GroupId = groupID
		m.ContainerHostType = hostInfo.ContainerHostType
		m.Hints = &model.CollectorProc_HintMask{HintMask: hints}

		messages = append(messages, m)
	}

	log.Tracef("Created %d process messages", len(messages))

	return messages, totalProcs, totalContainers
}

func chunkProcessesAndContainers(
	procsByCtr map[string][]*model.Process,
	containers []*model.Container,
	maxChunkSize int,
	maxChunkWeight int,
) (*[]model.CollectorProc, int, int) {
	chunker := &util.ChunkAllocator[model.CollectorProc, *model.Process]{
		AppendToChunk: func(c *model.CollectorProc, ps []*model.Process) {
			c.Processes = append(c.Processes, ps...)
		},
	}

	totalProcs := len(procsByCtr[emptyCtrID])

	// we first split non-container processes in chunks
	chunkProcessesBySizeAndWeight(procsByCtr[emptyCtrID], nil, maxChunkSize, maxChunkWeight, chunker)

	totalContainers := len(containers)
	for _, ctr := range containers {
		procs := procsByCtr[ctr.Id]
		totalProcs += len(procs)

		chunkProcessesBySizeAndWeight(procs, ctr, maxChunkSize, maxChunkWeight, chunker)
	}
	return chunker.GetChunks(), totalProcs, totalContainers
}

// fmtProcesses goes through each process, converts them to process object and group them by containers
// non-container processes would be in a single group with key as empty string ""
func fmtProcesses(
	scrubber *procutil.DataScrubber,
	disallowList []*regexp.Regexp,
	procs map[int32]*procutil.Process,
	lastProcs map[int32]*procutil.Process,
	ctrByProc map[int]string,
	syst2, syst1 cpu.TimesStat,
	lastRun time.Time,
	lookupIDProbe *LookupIDProbe,
	zombiesByPPID map[int32]zombieAggregate,
	zombiesIgnored bool,
	submitAllZombies bool,
	serviceExtractor *parser.ServiceExtractor,
	pidToGPUTags map[int32][]string,
	tagger taggerdef.Component,
	now time.Time,
) map[string][]*model.Process {
	procsByCtr := make(map[string][]*model.Process)

	for _, fp := range procs {
		if skipProcess(disallowList, fp, lastProcs, zombiesIgnored) {
			continue
		}
		gpuTags, usesGPU := pidToGPUTags[fp.Pid]
		if fp.Stats.IsZombie() && !submitsZombieIndividually(usesGPU, submitAllZombies) {
			continue
		}

		// Hide disallow-listed args if the Scrubber is enabled
		fp.Cmdline = scrubber.ScrubProcessCommand(fp)
		var voluntaryCtxSwitches, involuntaryCtxSwitches uint64
		if fp.Stats.CtxSwitches != nil {
			voluntaryCtxSwitches = uint64(fp.Stats.CtxSwitches.Voluntary)
			involuntaryCtxSwitches = uint64(fp.Stats.CtxSwitches.Involuntary)
		}
		proc := &model.Process{
			Pid:                    fp.Pid,
			NsPid:                  fp.NsPid,
			Command:                FormatCommand(fp),
			User:                   FormatUser(fp, lookupIDProbe),
			Memory:                 formatMemory(fp.Stats),
			Cpu:                    formatCPU(fp.Stats, lastProcs[fp.Pid].Stats, syst2, syst1),
			CreateTime:             fp.Stats.CreateTime,
			OpenFdCount:            fp.Stats.OpenFdCount,
			State:                  model.ProcessState(model.ProcessState_value[fp.Stats.Status]),
			IoStat:                 formatIO(fp.Stats, lastProcs[fp.Pid].Stats.IOStat, now, lastRun),
			VoluntaryCtxSwitches:   voluntaryCtxSwitches,
			InvoluntaryCtxSwitches: involuntaryCtxSwitches,
			ContainerId:            ctrByProc[int(fp.Pid)],
			ProcessContext:         serviceExtractor.GetServiceContext(fp.Pid),
			// SERVICE DISCOVERY FIELDS
			PortInfo:             formatPorts(fp.PortsCollected, fp.TCPPorts, fp.UDPPorts), // only populated if service discovery is enabled + linux
			Language:             formatLanguage(fp.Language),                              // only populated if language detection is enabled + linux
			ServiceDiscovery:     formatServiceDiscovery(fp.Service),                       // only populated if service discovery is enabled + linux
			InjectionState:       formatInjectionState(fp.InjectionState),                  // only populated if service discovery is enabled + linux
			ZombieChildrenCount:  zombiesByPPID[fp.Pid].count,
			ZombieNetRate:        zombiesByPPID[fp.Pid].netRate,
			HasZombieAggregation: !zombiesIgnored,
		}

		if usesGPU {
			log.Debugf("Detected GPU, and process is in activePids, adding GPU tags to pid: %d, tags: %v", fp.Pid, gpuTags)
			proc.Tags = append(proc.Tags, gpuTags...)
		}

		if tagger != nil {
			processEntityID := taggertypes.NewEntityID(taggertypes.Process, strconv.Itoa(int(fp.Pid)))
			if processTags, err := tagger.Tag(processEntityID, taggertypes.HighCardinality); err == nil && len(processTags) > 0 {
				proc.Tags = append(proc.Tags, processTags...)
			}
		}

		_, ok := procsByCtr[proc.ContainerId]
		if !ok {
			procsByCtr[proc.ContainerId] = make([]*model.Process, 0)
		}
		procsByCtr[proc.ContainerId] = append(procsByCtr[proc.ContainerId], proc)
	}

	scrubber.IncrementCacheAge()

	return procsByCtr
}

// FormatCommand returns a Command model
func FormatCommand(fp *procutil.Process) *model.Command {
	return &model.Command{
		Args:   fp.Cmdline,
		Cwd:    fp.Cwd,
		Root:   "",    // TODO
		OnDisk: false, // TODO
		Ppid:   fp.Ppid,
		Exe:    fp.Exe,
		Comm:   fp.Comm,
	}
}

func formatIO(fp *procutil.Stats, lastIO *procutil.IOCountersStat, now time.Time, before time.Time) *model.IOStat {
	if fp.IORateStat != nil {
		return formatIORates(fp.IORateStat)
	}

	if fp.IOStat == nil { // This will be nil for Mac
		return &model.IOStat{}
	}

	diff := now.Unix() - before.Unix()
	if before.IsZero() || diff <= 0 {
		return &model.IOStat{}
	}

	// Reading -1 as counter means the file could not be opened due to permissions.
	// In that case we set the rate as -1 to distinguish from a real 0 in rates.
	readRate := float32(-1)
	if fp.IOStat.ReadCount >= 0 {
		readRate = calculateRate(uint64(fp.IOStat.ReadCount), uint64(lastIO.ReadCount), now, before)
	}
	writeRate := float32(-1)
	if fp.IOStat.WriteCount >= 0 {
		writeRate = calculateRate(uint64(fp.IOStat.WriteCount), uint64(lastIO.WriteCount), now, before)
	}
	readBytesRate := float32(-1)
	if fp.IOStat.ReadBytes >= 0 {
		readBytesRate = calculateRate(uint64(fp.IOStat.ReadBytes), uint64(lastIO.ReadBytes), now, before)
	}
	writeBytesRate := float32(-1)
	if fp.IOStat.WriteBytes >= 0 {
		writeBytesRate = calculateRate(uint64(fp.IOStat.WriteBytes), uint64(lastIO.WriteBytes), now, before)
	}
	return &model.IOStat{
		ReadRate:       readRate,
		WriteRate:      writeRate,
		ReadBytesRate:  readBytesRate,
		WriteBytesRate: writeBytesRate,
	}
}

func formatIORates(ioRateStat *procutil.IOCountersRateStat) *model.IOStat {
	return &model.IOStat{
		ReadRate:       float32(ioRateStat.ReadRate),
		WriteRate:      float32(ioRateStat.WriteRate),
		ReadBytesRate:  float32(ioRateStat.ReadBytesRate),
		WriteBytesRate: float32(ioRateStat.WriteBytesRate),
	}
}

func formatMemory(fp *procutil.Stats) *model.MemoryStat {
	ms := &model.MemoryStat{
		Rss:  fp.MemInfo.RSS,
		Vms:  fp.MemInfo.VMS,
		Swap: fp.MemInfo.Swap,
	}

	if fp.MemInfoEx != nil {
		ms.Shared = fp.MemInfoEx.Shared
		ms.Text = fp.MemInfoEx.Text
		ms.Lib = fp.MemInfoEx.Lib
		ms.Data = fp.MemInfoEx.Data
		ms.Dirty = fp.MemInfoEx.Dirty
	}
	return ms
}

func formatNetworks(conns []*model.Connection, interval int) *model.ProcessNetworks {
	connRate := float32(len(conns)) / float32(interval)
	totalTraffic := uint64(0)
	for _, conn := range conns {
		totalTraffic += conn.LastBytesSent + conn.LastBytesReceived
	}
	bytesRate := float32(totalTraffic) / float32(interval)
	return &model.ProcessNetworks{ConnectionRate: connRate, BytesRate: bytesRate}
}

func formatCPU(statsNow, statsBefore *procutil.Stats, syst2, syst1 cpu.TimesStat) *model.CPUStat {
	if statsNow.CPUPercent != nil {
		return &model.CPUStat{
			LastCpu:   "cpu",
			TotalPct:  float32(statsNow.CPUPercent.UserPct + statsNow.CPUPercent.SystemPct),
			UserPct:   float32(statsNow.CPUPercent.UserPct),
			SystemPct: float32(statsNow.CPUPercent.SystemPct),
		}
	}
	return formatCPUTimes(statsNow, statsNow.CPUTime, statsBefore.CPUTime, syst2, syst1)
}

// skipProcess will skip a given process if it's disallow-listed, hasn't
// existed for multiple collections, or is a zombie while zombie collection is disabled.
func skipProcess(
	disallowList []*regexp.Regexp,
	fp *procutil.Process,
	lastProcs map[int32]*procutil.Process,
	zombiesIgnored bool,
) bool {
	cl := fp.Cmdline
	if len(cl) == 0 {
		cl = []string{fp.Exe}
		log.Debugf("Empty commandline for pid:%d using exe:[%s] to check if the process should be skipped", fp.Pid, cl)
	}
	if isDisallowListed(cl, disallowList) {
		return true
	}
	if _, ok := lastProcs[fp.Pid]; !ok {
		// Skipping any processes that didn't exist in the previous run.
		// The check runs every 10 seconds by default, so this means
		// processes that live less than 20 seconds may not be captured.
		return true
	}
	return zombiesIgnored && fp.Stats.IsZombie()
}

// submitsZombieIndividually reports whether a collected zombie gets its own payload entry.
// Other zombies only count toward their parent's zombie aggregate.
func submitsZombieIndividually(usesGPU, submitAllZombies bool) bool {
	return usesGPU || submitAllZombies
}

func pidsForSystemProbeStats(procs map[int32]*procutil.Process) []int32 {
	pids := make([]int32, 0, len(procs))
	for pid, proc := range procs {
		if !proc.Stats.IsZombie() {
			pids = append(pids, pid)
		}
	}
	return pids
}

func fetchSystemProbeStatsForProcesses(client *http.Client, procs map[int32]*procutil.Process) (*model.ProcStatsWithPermByPID, error) {
	pids := pidsForSystemProbeStats(procs)
	if len(pids) == 0 {
		return nil, nil
	}
	return net.GetProcStats(client, pids)
}

// mergeProcWithSysprobeStats takes a process by PID map and fill the stats from system probe into the processes in the map
func mergeProcWithSysprobeStats(procs map[int32]*procutil.Process, pStats *model.ProcStatsWithPermByPID) {
	for pid, proc := range procs {
		if proc.Stats.IsZombie() {
			continue
		}
		if s, ok := pStats.StatsByPID[pid]; ok {
			proc.Stats.OpenFdCount = s.OpenFDCount
			proc.Stats.IOStat.ReadCount = s.ReadCount
			proc.Stats.IOStat.WriteCount = s.WriteCount
			proc.Stats.IOStat.ReadBytes = s.ReadBytes
			proc.Stats.IOStat.WriteBytes = s.WriteBytes
		}
	}
}

func InitScrubber(config pkgconfigmodel.Reader, scrubber *procutil.DataScrubber) {
	// Enable/Disable the DataScrubber to obfuscate process args
	scrubber.Enabled = config.GetBool(configScrubArgs)

	if scrubber.Enabled { // Scrubber is enabled by default when it's created
		log.Debug("Starting process collection with Scrubber enabled")
	}

	// A custom word list to enhance the default one used by the DataScrubber
	if words := config.GetStringSlice(configCustomSensitiveWords); len(words) > 0 {
		scrubber.AddCustomSensitiveWords(words)
		log.Debug("Adding custom sensitives words to Scrubber:", words)
	}

	// Strips all process arguments
	if config.GetBool(configStripProcArgs) {
		log.Debug("Strip all process arguments enabled")
		scrubber.StripAllArguments = true
	}
}

func initDisallowList(config pkgconfigmodel.Reader) []*regexp.Regexp {
	var disallowList []*regexp.Regexp
	// A list of regex patterns that will exclude a process if matched.
	for _, b := range config.GetStringSlice(configDisallowList) {
		r, err := regexp.Compile(b)
		if err != nil {
			log.Warnf("Ignoring invalid disallow list pattern: %s", b)
			continue
		}
		disallowList = append(disallowList, r)
	}
	return disallowList
}

// isDisallowListed returns a boolean indicating if the given command is disallow-listed by our config.
func isDisallowListed(cmdline []string, disallowList []*regexp.Regexp) bool {
	cmd := strings.Join(cmdline, " ")
	for _, b := range disallowList {
		if b.MatchString(cmd) {
			return true
		}
	}
	return false
}
