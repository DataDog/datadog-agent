// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package checks

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"time"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/benbjohnson/clock"

	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	npcollector "github.com/DataDog/datadog-agent/comp/networkpath/npcollector/def"
	npmodel "github.com/DataDog/datadog-agent/comp/networkpath/npcollector/model"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/hosttags"
	"github.com/DataDog/datadog-agent/pkg/network/dns"
	netEncoding "github.com/DataDog/datadog-agent/pkg/network/encoding/unmarshal"
	"github.com/DataDog/datadog-agent/pkg/network/indexedset"
	"github.com/DataDog/datadog-agent/pkg/network/remoteservice"
	"github.com/DataDog/datadog-agent/pkg/process/metadata/parser"
	"github.com/DataDog/datadog-agent/pkg/process/net/resolver"
	proccontainers "github.com/DataDog/datadog-agent/pkg/process/util/containers"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/util/cloudproviders/network"
	"github.com/DataDog/datadog-agent/pkg/util/fargate"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	hostinfoutils "github.com/DataDog/datadog-agent/pkg/util/hostinfo"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	maxResolverPidCacheSize  = 32768
	maxResolverAddrCacheSize = 4096
)

var (
	// ProcessAgentClientID process-agent unique ID
	ProcessAgentClientID = "process-agent-unique-id"
)

// NewConnectionsCheck returns an instance of the ConnectionsCheck.
func NewConnectionsCheck(config, sysprobeYamlConfig pkgconfigmodel.Reader, syscfg *sysconfigtypes.Config, wmeta workloadmeta.Component, npCollector npcollector.Component, tagger tagger.Component) *ConnectionsCheck {
	return &ConnectionsCheck{
		config:             config,
		syscfg:             syscfg,
		sysprobeYamlConfig: sysprobeYamlConfig,
		wmeta:              wmeta,
		npCollector:        npCollector,
		tagger:             tagger,
	}
}

// ConnectionsCheck collects statistics about live TCP and UDP connections.
type ConnectionsCheck struct {
	syscfg             *sysconfigtypes.Config
	sysprobeYamlConfig pkgconfigmodel.Reader
	config             pkgconfigmodel.Reader

	hostInfo               *HostInfo
	maxConnsPerMessage     int
	networkID              string
	notInitializedLogLimit *log.Limit
	// When the network ID is missing at Init only because system-probe was unreachable, it is
	// fetched again from Run at networkIDRetryAfter, at most maxNetworkIDRetries times.
	// networkIDFinal means it is never fetched again (known, or missing for another reason).
	networkIDRetryAfter time.Time
	networkIDRetries    int
	networkIDFinal      bool

	dockerFilter         *parser.DockerProxy
	serviceExtractor     *parser.ServiceExtractor
	processNameExtractor *parser.ProcessNameExtractor
	processData          *ProcessData

	localresolver *resolver.LocalResolver
	wmeta         workloadmeta.Component

	npCollector npcollector.Component

	sysprobeClient *http.Client

	hostTagProvider *hosttags.HostTagProvider
	tagger          tagger.Component
	clock           clock.Clock
}

// hostTags returns the host tags for the payloads of a check run: the expected host tags and, on
// ECS Fargate, the task's tags. The fargate_task: hostname already identifies the task; the tags
// are sent so both CNM senders send the same ones. They're sorted and deduplicated, so encoding
// them for each batch doesn't modify them.
func (c *ConnectionsCheck) hostTags() []string {
	hostTags := slices.Clone(c.hostTagProvider.GetHostTags())
	taskTags, _ := fargate.ECSTaskTags(c.tagger)
	hostTags = append(hostTags, taskTags...)
	slices.Sort(hostTags)
	return slices.Compact(hostTags)
}

// Init initializes a ConnectionsCheck instance.
func (c *ConnectionsCheck) Init(syscfg *SysProbeConfig, hostInfo *HostInfo, _ bool) error {
	c.hostInfo = hostInfo
	c.maxConnsPerMessage = syscfg.MaxConnsPerMessage
	c.notInitializedLogLimit = log.NewLogLimit(1, time.Minute*10)
	c.sysprobeClient = sysprobeclient.Get(syscfg.SystemProbeAddress)

	// Register process agent as a system probe's client
	// This ensures we start recording data from now to the first call to `Run`
	err := c.register()
	if err != nil {
		log.Warnf("could not register process-agent to system-probe: %s", err)
	}

	networkID, err := retryGetNetworkID(c.sysprobeClient)
	if err != nil {
		log.Infof("no network ID detected: %s", err)
	}
	c.networkID = networkID
	// Only a system-probe that was not up yet is worth retrying: other failures (e.g. a
	// non-cloud host) would fail again, so the lookup stays Init-only as before.
	c.networkIDFinal = err == nil || !isSystemProbeUnreachable(err)
	c.networkIDRetryAfter = time.Now().Add(networkIDRetryInterval)
	c.processData = NewProcessData(c.config)
	c.dockerFilter = parser.NewDockerProxy()
	serviceExtractorEnabled := c.sysprobeYamlConfig.GetBool("system_probe_config.process_service_inference.enabled")
	useWindowsServiceName := c.sysprobeYamlConfig.GetBool("system_probe_config.process_service_inference.use_windows_service_name")
	useImprovedAlgorithm := c.sysprobeYamlConfig.GetBool("system_probe_config.process_service_inference.use_improved_algorithm")
	c.serviceExtractor = parser.NewServiceExtractor(serviceExtractorEnabled, useWindowsServiceName, useImprovedAlgorithm)
	c.processNameExtractor = parser.NewProcessNameExtractor()
	c.processData.Register(c.dockerFilter)
	c.processData.Register(c.serviceExtractor)
	c.processData.Register(c.processNameExtractor)
	c.hostTagProvider = hosttags.NewHostTagProviderWithDuration(c.sysprobeYamlConfig.GetDuration("system_probe_config.expected_tags_duration"))

	// LocalResolver is a singleton LocalResolver
	sharedContainerProvider, err := proccontainers.GetSharedContainerProvider()
	if err != nil {
		return err
	}
	c.clock = clock.New()
	c.localresolver = resolver.NewLocalResolver(sharedContainerProvider, c.clock, maxResolverAddrCacheSize, maxResolverPidCacheSize)
	c.localresolver.Run()

	return nil
}

// IsEnabled returns true if the check is enabled by configuration
func (c *ConnectionsCheck) IsEnabled() bool {
	// connections check is only supported on the process agent
	if flavor.GetFlavor() != flavor.ProcessAgent {
		return false
	}

	_, npmModuleEnabled := c.syscfg.EnabledModules[sysconfigtypes.NetworkTracerModule]
	return npmModuleEnabled && c.syscfg.Enabled && !c.sysprobeYamlConfig.GetBool("network_config.direct_send")
}

// SupportsRunOptions returns true if the check supports RunOptions
func (c *ConnectionsCheck) SupportsRunOptions() bool {
	return false
}

// Name returns the name of the ConnectionsCheck.
func (c *ConnectionsCheck) Name() string { return ConnectionsCheckName }

// Realtime indicates if this check only runs in real-time mode.
func (c *ConnectionsCheck) Realtime() bool { return false }

// ShouldSaveLastRun indicates if the output from the last run should be saved for use in flares
func (c *ConnectionsCheck) ShouldSaveLastRun() bool { return false }

// Run runs the ConnectionsCheck to collect the active network connections
// and any closed network connections since the last Run.
// For each connection we'll return a `model.Connection`
// that will be bundled up into a `CollectorConnections`.
// See agent.proto for the schema of the message and models.
func (c *ConnectionsCheck) Run(nextGroupID func() int32, _ *RunOptions) (RunResult, error) {
	start := time.Now()

	conns, err := c.getConnections()
	if err != nil {
		if isSystemProbeUnreachable(err) {
			// system-probe is restarting (possibly in another pod): skip this run quietly,
			// the next one reconnects.
			if c.notInitializedLogLimit == nil || c.notInitializedLogLimit.ShouldLog() {
				log.Warnf("system-probe is unreachable, skipping connections check runs until it is back: %s", err)
			} else {
				log.Debugf("system-probe is unreachable: %s", err)
			}
			return nil, nil
		}
		return nil, err
	}
	// The network ID may have been unavailable at Init, when system-probe was not up yet.
	c.refreshNetworkID(start)

	// Filter out (in-place) connection data associated with docker-proxy
	err = c.processData.Fetch()
	if err != nil {
		log.Warnf("error collecting processes for filter and extraction: %s", err)
	} else {
		c.dockerFilter.Filter(conns)
	}
	// Resolve the Raddr side of connections for local containers
	netnsReattributed := c.localresolver.Resolve(conns)

	log.Debugf("collected connections in %s", time.Since(start))

	c.scheduleNetworkPath(conns)

	getContainersCB := c.getContainerTagsCallback(c.getContainersForExplicitTagging(conns.Conns))
	getProcessTagsCB := c.getProcessTagsCallback()

	// Fetch remote service tag data. On Windows these are HTTP calls to
	// system-probe and run concurrently; on Linux they are no-ops.
	iisTags, procCacheTags, listeners := fetchRemoteServiceData(c.sysprobeClient)

	// Supplement listeners from connections data. system-probe runs as root
	// and provides both sides of intra-host connections, so server-side
	// entries have the correct PID even when portlist.Poller (running as
	// dd-agent) cannot read /proc/<pid>/fd/ for other users' processes.
	if listeners == nil {
		listeners = make(map[remoteservice.ListenKey]int32)
	}
	addConnectionListeners(listeners, conns.Conns, netnsReattributed)

	groupID := nextGroupID()
	messages := batchConnections(c.hostInfo, c.hostTags(), getContainersCB, getProcessTagsCB, c.maxConnsPerMessage, groupID, conns.Conns, conns.Dns, c.networkID, conns.ConnTelemetryMap, conns.CompilationTelemetryByAsset, conns.KernelHeaderFetchResult, conns.CORETelemetryByAsset, conns.PrebuiltEBPFAssets, conns.Domains, conns.Routes, conns.Tags, conns.AgentConfiguration, c.serviceExtractor, c.processNameExtractor, conns.ResolvConfs, iisTags, procCacheTags, listeners, netnsReattributed)
	return StandardRunResult(messages), nil
}

// Cleanup frees any resource held by the ConnectionsCheck before the agent exits
func (c *ConnectionsCheck) Cleanup() {
	c.localresolver.Stop()
}

func (c *ConnectionsCheck) scheduleNetworkPath(conns *model.Connections) {
	c.npCollector.ScheduleNetworkPathTests(func(yield func(npmodel.NetworkPathConnection) bool) {
		for _, conn := range conns.Conns {
			srcIP, err := netip.ParseAddr(conn.Laddr.GetIp())
			if err != nil {
				continue
			}
			src := netip.AddrPortFrom(srcIP, uint16(conn.Laddr.Port))
			dstIP, err := netip.ParseAddr(conn.Raddr.GetIp())
			if err != nil {
				continue
			}
			dest := netip.AddrPortFrom(dstIP, uint16(conn.Raddr.Port))
			transDest := dest
			if conn.IpTranslation != nil && conn.IpTranslation.ReplDstIP != "" {
				transDestIP, err := netip.ParseAddr(conn.IpTranslation.ReplDstIP)
				if err == nil {
					transDest = netip.AddrPortFrom(transDestIP, uint16(conn.Raddr.Port))
				}
			}

			npc := npmodel.NetworkPathConnection{
				Source:            src,
				Dest:              dest,
				TranslatedDest:    transDest,
				SourceContainerID: conn.Laddr.GetContainerId(),
				Domain:            getDNSNameForIP(conns, conn.Raddr.GetIp()),
				Type:              conn.Type,
				Direction:         conn.Direction,
				Family:            conn.Family,
				IntraHost:         conn.IntraHost,
				SystemProbeConn:   conn.SystemProbeConn,
				SentBytes:         conn.LastBytesSent,
				RecvBytes:         conn.LastBytesReceived,
			}
			if !yield(npc) {
				return
			}
		}
	})
}

func getDNSNameForIP(conns *model.Connections, ip string) string {
	var domain string
	if dnsEntry := conns.Dns[ip]; dnsEntry != nil && len(dnsEntry.Names) > 0 {
		// We are only using the first entry for now, but in the future, if we find a good solution,
		// we might want to report the other DNS names too if necessary (need more investigation on how to best achieve that).
		domain = dnsEntry.Names[0]
	}
	return domain
}

// getContainersForExplicitTagging returns all containers that are relevant for explicit tagging based on the current connections.
// A container is relevant for explicit tagging if it appears as a local container in the given connections, and
// it started less than `expected_tags_duration` ago, or the agent start time is within the `expected_tags_duration` window.
func (c *ConnectionsCheck) getContainersForExplicitTagging(currentConnections []*model.Connection) map[string]types.EntityID {
	// Get a list of all container IDs that are currently belong with the given connections.
	ids := make(map[string]struct{})
	for _, conn := range currentConnections {
		if conn.Laddr.ContainerId != "" {
			ids[conn.Laddr.ContainerId] = struct{}{}
		}
	}

	currentTime := c.clock.Now()
	duration := c.sysprobeYamlConfig.GetDuration("system_probe_config.expected_tags_duration")
	withinAgentStartingPeriod := pkgconfigsetup.StartTime.Add(duration).After(currentTime)

	res := make(map[string]types.EntityID, len(ids))
	// Iterate through the workloadmeta containers, and for the containers whose IDs are in the `ids` map (a.k.a, relevant
	// containers), check if the container started less than `duration` ago. If so, we consider it relevant for explicit
	// tagging and map the container ID to its EntityID.
	_ = c.wmeta.ListContainersWithFilter(func(container *workloadmeta.Container) bool {
		_, ok := ids[container.ID]
		if !ok {
			return false
		}

		// Either the container started less than `duration` ago, or the agent start time is within the `duration` window.
		if withinAgentStartingPeriod || container.State.StartedAt.Add(duration).After(currentTime) {
			res[container.ID] = types.NewEntityID(types.ContainerID, container.ID)
		}
		// No need to actually return the container instance, as we already extracted the relevant information.
		return false
	})
	return res
}

// getContainerTagsCallback returns a callback that returns the container tags for the given `id`, if the
// container is relevant for explicit tagging.
func (c *ConnectionsCheck) getContainerTagsCallback(relevantContainers map[string]types.EntityID) func(string) ([]string, error) {
	return func(id string) ([]string, error) {
		if entityID, ok := relevantContainers[id]; ok {
			return c.tagger.Tag(entityID, types.HighCardinality)
		}
		// If the container is not relevant for explicit tagging, we return an empty slice.
		return nil, nil
	}
}

// getProcessTagsCallback returns a callback that returns the process tags for the given pid.
func (c *ConnectionsCheck) getProcessTagsCallback() func(int32) ([]string, error) {
	return func(pid int32) ([]string, error) {
		if pid <= 0 {
			return nil, nil
		}
		processEntityID := types.NewEntityID(types.Process, strconv.Itoa(int(pid)))
		return c.tagger.Tag(processEntityID, types.HighCardinality)
	}
}

func (c *ConnectionsCheck) register() error {
	url := sysprobeclient.ModuleURL(sysconfigtypes.NetworkTracerModule, "/register?client_id="+ProcessAgentClientID)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return err
	}

	resp, err := c.sysprobeClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("conn request failed: url: %s, status code: %d", req.URL, resp.StatusCode)
	}
	return nil
}

func (c *ConnectionsCheck) getConnections() (*model.Connections, error) {
	url := sysprobeclient.ModuleURL(sysconfigtypes.NetworkTracerModule, "/connections?client_id="+ProcessAgentClientID)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Accept", "application/protobuf")
	resp, err := c.sysprobeClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("conn request failed: url: %s, status code: %d", req.URL, resp.StatusCode)
	}

	body, err := sysprobeclient.ReadAllResponseBody(resp)
	if err != nil {
		return nil, err
	}

	contentType := resp.Header.Get("Content-type")
	return netEncoding.GetUnmarshaler(contentType).Unmarshal(body)
}

func convertDNSEntry(dnstable map[string]*model.DNSDatabaseEntry, namemap map[string]int32, namedb *[]string, ip string, entry *model.DNSEntry) {
	dbentry := &model.DNSDatabaseEntry{
		NameOffsets: make([]int32, 0, len(entry.Names)),
	}
	for _, name := range entry.Names {
		// at this point, the NameOffsets slice is actually a slice of indices into
		// the name slice.  It will be converted prior to encoding.
		if idx, ok := namemap[name]; ok {
			dbentry.NameOffsets = append(dbentry.NameOffsets, idx)
		} else {
			dblen := int32(len(*namedb))
			*namedb = append(*namedb, name)
			namemap[name] = dblen
			dbentry.NameOffsets = append(dbentry.NameOffsets, dblen)
		}

	}
	dnstable[ip] = dbentry
}

func remapDNSStatsByDomain(c *model.Connection, namemap map[string]int32, namedb *[]string, dnslist []string) {
	old := c.DnsStatsByDomain
	if len(old) == 0 {
		return
	}
	c.DnsStatsByDomain = make(map[int32]*model.DNSStats)
	for key, val := range old {
		// key is the index into the old array (dnslist)
		domainstr := dnslist[key]
		if idx, ok := namemap[domainstr]; ok {
			c.DnsStatsByDomain[idx] = val
		} else {
			dblen := int32(len(*namedb))
			*namedb = append(*namedb, domainstr)
			namemap[domainstr] = dblen
			c.DnsStatsByDomain[dblen] = val
		}
	}
}

func remapDNSStatsByDomainByQueryType(c *model.Connection, namemap map[string]int32, namedb *[]string, dnslist []string) {
	old := c.DnsStatsByDomainByQueryType
	c.DnsStatsByDomainByQueryType = make(map[int32]*model.DNSStatsByQueryType)
	for key, val := range old {
		// key is the index into the old array (dnslist)
		domainstr := dnslist[key]
		if idx, ok := namemap[domainstr]; ok {
			c.DnsStatsByDomainByQueryType[idx] = val
		} else {
			dblen := int32(len(*namedb))
			*namedb = append(*namedb, domainstr)
			namemap[domainstr] = dblen
			c.DnsStatsByDomainByQueryType[dblen] = val
		}
	}

}

func remapDNSStatsByOffset(c *model.Connection, indexToOffset []int32) {
	oldByDomain := c.DnsStatsByDomain
	oldByDomainByQueryType := c.DnsStatsByDomainByQueryType

	c.DnsStatsByDomainOffsetByQueryType = make(map[int32]*model.DNSStatsByQueryType)

	// first, walk the stats by domain.  Put them in by query type 'A`
	for key, val := range oldByDomain {
		off := indexToOffset[key]
		if _, ok := c.DnsStatsByDomainOffsetByQueryType[off]; !ok {
			c.DnsStatsByDomainOffsetByQueryType[off] = &model.DNSStatsByQueryType{}
			c.DnsStatsByDomainOffsetByQueryType[off].DnsStatsByQueryType = make(map[int32]*model.DNSStats)
		}
		c.DnsStatsByDomainOffsetByQueryType[off].DnsStatsByQueryType[int32(dns.TypeA)] = val
	}
	for key, val := range oldByDomainByQueryType {
		off := indexToOffset[key]
		c.DnsStatsByDomainOffsetByQueryType[off] = val
	}
	c.DnsStatsByDomain = nil
	c.DnsStatsByDomainByQueryType = nil
}

// Connections are split up into a chunks of a configured size conns per message to limit the message size on intake.
func batchConnections(
	hostInfo *HostInfo,
	hostTags []string,
	containerTagProvider func(string) ([]string, error),
	processTagProvider func(int32) ([]string, error),
	maxConnsPerMessage int,
	groupID int32,
	cxs []*model.Connection,
	dns map[string]*model.DNSEntry,
	networkID string,
	connTelemetryMap map[string]int64,
	compilationTelemetry map[string]*model.RuntimeCompilationTelemetry,
	kernelHeaderFetchResult model.KernelHeaderFetchResult,
	coreTelemetry map[string]model.COREResult,
	prebuiltAssets []string,
	domains []string,
	routes []*model.Route,
	tags []string,
	agentCfg *model.AgentConfiguration,
	serviceExtractor *parser.ServiceExtractor,
	processNameExtractor *parser.ProcessNameExtractor,
	resolvConfs []string,
	iisTags map[string][]string,
	procCacheTags map[uint32][]string,
	listeners map[remoteservice.ListenKey]int32,
	netnsReattributed map[*model.Connection]string,
) []model.MessageBody {
	groupSize := groupSize(len(cxs), maxConnsPerMessage)
	batches := make([]model.MessageBody, 0, groupSize)

	dnsEncoder := model.NewV2DNSEncoder()

	// Build the remote service resolver for intra-host connection enrichment.
	var getIISTags func(remotePort, localPort int32) []string
	if iisTags != nil {
		getIISTags = func(remotePort, localPort int32) []string {
			iisKey := strconv.FormatInt(int64(remotePort), 10) + "-" + strconv.FormatInt(int64(localPort), 10)
			if tags, ok := iisTags[iisKey]; ok {
				return tags
			}
			return nil
		}
	}
	remoteServiceResolver := &remoteservice.Resolver{
		GetServiceContext: serviceExtractor.GetServiceContext,
		GetProcessTags:    func(pid int32) []string { return getRemoteProcessTags(pid, procCacheTags, processTagProvider) },
		GetIISTags:        getIISTags,
		Listeners:         listeners,
	}

	if len(cxs) > maxConnsPerMessage {
		// Sort connections by remote IP/PID for more efficient resolution
		sort.Slice(cxs, func(i, j int) bool {
			if cxs[i].Raddr.Ip != cxs[j].Raddr.Ip {
				return cxs[i].Raddr.Ip < cxs[j].Raddr.Ip
			}
			return cxs[i].Pid < cxs[j].Pid
		})
	}

	for len(cxs) > 0 {
		batchSize := min(maxConnsPerMessage, len(cxs))
		batchConns := cxs[:batchSize] // Connections for this particular batch

		ctrIDForPID := make(map[int32]string)
		batchDNS := make(map[string]*model.DNSDatabaseEntry)
		namemap := make(map[string]int32)
		namedb := make([]string, 0)

		connectionsTagsEncoder := model.NewV3TagEncoder()
		tagsEncoder := model.NewV3TagEncoder()
		// Adding a dummy tag to ensure the indices we get are always >= 0.
		_ = tagsEncoder.Encode([]string{"-"})

		for _, c := range batchConns { // We only want to include DNS entries relevant to this batch of connections
			if entries, ok := dns[c.Raddr.Ip]; ok {
				if _, present := batchDNS[c.Raddr.Ip]; !present {
					// first, walks through and converts entries of type DNSEntry to DNSDatabaseEntry,
					// so that we're always sending the same (newer) type.
					convertDNSEntry(batchDNS, namemap, &namedb, c.Raddr.Ip, entries)
				}
			}

			// a socket attributed to its network namespace's container is still owned by the
			// proxy process, so PID-keyed data must keep describing the proxy, not the pod
			processCID, reattributed := netnsReattributed[c]

			c.LocalContainerTagsIndex = -1
			if c.Laddr.ContainerId != "" {
				if reattributed {
					ctrIDForPID[c.Pid] = processCID
				} else {
					ctrIDForPID[c.Pid] = c.Laddr.ContainerId
				}
				if containerTagProvider != nil {
					if entityTags, err := containerTagProvider(c.Laddr.ContainerId); err != nil {
						log.Debugf("error getting tags for container %s: %v", c.Laddr.ContainerId, err)
					} else if len(entityTags) > 0 {
						c.LocalContainerTagsIndex = int32(tagsEncoder.Encode(entityTags))
					}
				}
			}

			// remap functions create a new map; the map is by string _index_ (not offset)
			// in the namedb.  Each unique string should only occur once.
			remapDNSStatsByDomain(c, namemap, &namedb, domains)
			remapDNSStatsByDomainByQueryType(c, namemap, &namedb, domains)

			// tags remap
			var serviceCtx []string
			if !reattributed {
				serviceCtx = serviceExtractor.GetServiceContext(c.Pid)
			}
			tagsStr := convertAndEnrichWithServiceCtx(tags, c.Tags, serviceCtx...)
			if len(tagsStr) > 0 {
				log.Debugf("batchConnections: pid=%d resolved tags from system-probe: %v", c.Pid, tagsStr)
			}

			// For same-host connections, resolve and attach the remote service tags.
			c.RemoteServiceTagsIdx = -1
			// USM supports TCP only; skip UDP connections.
			if c.IntraHost && c.Laddr.ContainerId == "" && c.Type == model.ConnectionType_tcp {
				if remoteTags := remoteServiceResolver.Resolve(c.Pid, c.Raddr.Ip, c.Raddr.Port, c.Laddr.Port); len(remoteTags) > 0 {
					c.RemoteServiceTagsIdx = int32(tagsEncoder.Encode(remoteTags))
				}
			}

			// Get process tags and add them to the connection tags
			if processTagProvider != nil && !reattributed {
				if processTags, err := processTagProvider(c.Pid); err != nil {
					log.Debugf("error getting tags for process %v: %v", c.Pid, err)
				} else {
					tagsStr = append(tagsStr, processTags...)
				}
			}

			// process_name is kept for reattributed connections: it names the socket's owning process
			// (for example ztunnel), not a service, and lets users find proxied traffic
			if processNameExtractor != nil {
				if name := processNameExtractor.GetProcessName(c.Pid); name != "" {
					tagsStr = append(tagsStr, "process_name:"+name)
				}
			}

			if len(tagsStr) > 0 {
				c.Tags = nil
				c.TagsIdx = int32(connectionsTagsEncoder.Encode(tagsStr))
			} else {
				c.TagsIdx = -1
			}
		}

		// remap route indices
		// map of old index to new index
		newRouteIndices := make(map[int32]int32)
		var batchRoutes []*model.Route
		for _, c := range batchConns {
			if c.RouteIdx < 0 {
				continue
			}
			if i, ok := newRouteIndices[c.RouteIdx]; ok {
				c.RouteIdx = i
				continue
			}

			newIdx := int32(len(newRouteIndices))
			newRouteIndices[c.RouteIdx] = newIdx
			batchRoutes = append(batchRoutes, routes[c.RouteIdx])
			c.RouteIdx = newIdx
		}

		// remap resolv.conf indices for this batch
		resolvConfSet := indexedset.New[string](0)
		for _, c := range batchConns {
			if c.ResolvConfIdx >= 0 && int(c.ResolvConfIdx) < len(resolvConfs) {
				c.ResolvConfIdx = resolvConfSet.Add(resolvConfs[c.ResolvConfIdx])
			} else {
				c.ResolvConfIdx = -1
			}
		}

		// EncodeDomainDatabase will take the namedb (a simple slice of strings with each unique
		// domain string) and convert it into a buffer of all of the strings.
		// indexToOffset contains the map from the string index to where it occurs in the encodedNameDb
		var mappedDNSLookups []byte
		encodedNameDb, indexToOffset, err := dnsEncoder.EncodeDomainDatabase(namedb)
		if err != nil {
			encodedNameDb = nil
			// since we were unable to properly encode the indexToOffet map, the
			// rest of the maps will now be unreadable by the back-end.  Just clear them
			for _, c := range batchConns { // We only want to include DNS entries relevant to this batch of connections
				c.DnsStatsByDomain = nil
				c.DnsStatsByDomainByQueryType = nil
				c.DnsStatsByDomainOffsetByQueryType = nil
			}
		} else {

			// Now we have all available information.  EncodeMapped with take the string indices
			// that are used, and encode (using the indexToOffset array) the offset into the buffer
			// this way individual strings can be directly accessed on decode.
			mappedDNSLookups, err = dnsEncoder.EncodeMapped(batchDNS, indexToOffset)
			if err != nil {
				mappedDNSLookups = nil
			}
			for _, c := range batchConns { // We only want to include DNS entries relevant to this batch of connections
				remapDNSStatsByOffset(c, indexToOffset)
			}
		}

		hostTagsIndex := -1
		// Add host tags if needed
		if len(hostTags) > 0 {
			hostTagsIndex = tagsEncoder.Encode(hostTags)
		}

		cc := &model.CollectorConnections{
			AgentConfiguration:     agentCfg,
			HostName:               hostInfo.HostName,
			NetworkId:              networkID,
			Connections:            batchConns,
			GroupId:                groupID,
			GroupSize:              groupSize,
			ContainerForPid:        ctrIDForPID,
			EncodedDomainDatabase:  encodedNameDb,
			EncodedDnsLookups:      mappedDNSLookups,
			ContainerHostType:      hostInfo.ContainerHostType,
			Routes:                 batchRoutes,
			EncodedConnectionsTags: connectionsTagsEncoder.Buffer(),
			EncodedTags:            tagsEncoder.Buffer(),
			HostTagsIndex:          int32(hostTagsIndex),
			ResolvConfs:            resolvConfSet.UniqueKeys(),
		}

		// Add OS telemetry
		if hostInfo := hostinfoutils.GetInformation(); hostInfo != nil {
			cc.KernelVersion = hostInfo.KernelVersion
			cc.Architecture = hostInfo.KernelArch
			cc.Platform = hostInfo.Platform
			cc.PlatformVersion = hostInfo.PlatformVersion
		}

		// only add the telemetry to the first message to prevent double counting
		if len(batches) == 0 {
			cc.ConnTelemetryMap = connTelemetryMap
			cc.CompilationTelemetryByAsset = compilationTelemetry
			cc.KernelHeaderFetchResult = kernelHeaderFetchResult
			cc.CORETelemetryByAsset = coreTelemetry
			cc.PrebuiltEBPFAssets = prebuiltAssets
		}
		batches = append(batches, cc)

		cxs = cxs[batchSize:]
	}
	return batches
}

func groupSize(total, maxBatchSize int) int32 {
	groupSize := total / maxBatchSize
	if total%maxBatchSize > 0 {
		groupSize++
	}
	return int32(groupSize)
}

// converts the tags based on the tagOffsets for encoding. It also enriches it with service context if any
func convertAndEnrichWithServiceCtx(tags []string, tagOffsets []uint32, serviceCtxs ...string) []string {
	tagCount := len(tagOffsets) + len(serviceCtxs)
	if tagCount == 0 {
		return nil
	}
	tagsStr := make([]string, 0, tagCount)
	for _, t := range tagOffsets {
		tagsStr = append(tagsStr, tags[t])
	}
	tagsStr = append(tagsStr, serviceCtxs...)
	return tagsStr
}

const (
	// networkIDRetryInterval is the first delay before a missing network ID is fetched again
	// from Run; it doubles after each failed retry.
	networkIDRetryInterval = 5 * time.Minute
	// maxNetworkIDRetries bounds the retries from Run.
	maxNetworkIDRetries = 3
)

// getNetworkIDFunc is getNetworkID, replaced in tests.
var getNetworkIDFunc = getNetworkID

// refreshNetworkID fetches the network ID again when it was missing at Init because
// system-probe was unreachable (e.g. it starts after process-agent in another pod). It retries
// at most maxNetworkIDRetries times, with a doubling delay, and stops at the first failure
// that is not "system-probe unreachable".
func (c *ConnectionsCheck) refreshNetworkID(now time.Time) {
	if c.networkIDFinal || now.Before(c.networkIDRetryAfter) {
		return
	}
	c.networkIDRetries++
	networkID, err := getNetworkIDFunc(c.sysprobeClient)
	if err != nil {
		c.networkIDFinal = !isSystemProbeUnreachable(err) || c.networkIDRetries >= maxNetworkIDRetries
		c.networkIDRetryAfter = now.Add(networkIDRetryInterval << c.networkIDRetries)
		log.Debugf("still no network ID detected: %s", err)
		return
	}
	log.Infof("network ID detected: %s", networkID)
	c.networkID = networkID
	c.networkIDFinal = true
}

// isSystemProbeUnreachable reports whether err means the system-probe socket refused the
// connection or did not exist, as opposed to an error from a running system-probe.
func isSystemProbeUnreachable(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// retryGetNetworkID attempts to fetch the network_id maxRetries times before failing
// as the endpoint is sometimes unavailable during host startup
func retryGetNetworkID(sysProbeClient *http.Client) (string, error) {
	const maxRetries = 4
	var err error
	var networkID string
	for attempt := 1; attempt <= maxRetries; attempt++ {
		networkID, err = getNetworkID(sysProbeClient)
		if err == nil {
			return networkID, nil
		}
		if errors.Is(err, network.ErrCloudProviderUnsupported) {
			// the host's cloud provider is known and doesn't support network ID
			// resolution: retrying won't produce a different result
			return "", err
		}
		log.Debugf(
			"failed to fetch network ID (attempt %d/%d): %s",
			attempt,
			maxRetries,
			err,
		)
		if attempt < maxRetries {
			time.Sleep(time.Duration(250*attempt) * time.Millisecond)
		}
	}
	return "", fmt.Errorf("failed to get network ID after %d attempts: %w", maxRetries, err)
}

// addConnectionListeners records the PID listening on each intra-host TCP address, without
// overwriting entries already present.
func addConnectionListeners(listeners map[remoteservice.ListenKey]int32, conns []*model.Connection, netnsReattributed map[*model.Connection]string) {
	for _, cx := range conns {
		// a reattributed socket's PID is the proxy's, so it must not name the service listening on the pod's address
		if _, reattributed := netnsReattributed[cx]; reattributed {
			continue
		}
		// USM supports TCP only; skip UDP connections.
		if cx.IntraHost && cx.Pid > 0 && cx.Laddr.Port > 0 && cx.Type == model.ConnectionType_tcp {
			key := remoteservice.ListenKey{IP: cx.Laddr.Ip, Port: cx.Laddr.Port}
			if _, exists := listeners[key]; !exists {
				listeners[key] = cx.Pid
			}
		}
	}
}
