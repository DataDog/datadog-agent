// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package quic

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
	"unsafe"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/features"
	"github.com/cilium/ebpf/perf"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/maps"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	telemetryModule = "network_tracer__quic"
	// flowDone matches QUIC_FLOW_DONE: the kernel stops copying a flow's datagrams
	flowDone = 0xff
	// NewFlowsPerSecond is the host-wide limit on new flows of each protocol copied to userspace, halved when both are on
	NewFlowsPerSecond = 1000
	maxFlows          = 1024
	flowIdle          = 30 * time.Second
	budgetTTL         = 3 * time.Minute
	// a finished flow's entry only needs to outlast the handshake's retransmitted Initials
	doneBudgetTTL = 30 * time.Second
	// The connection stats copy a flow's protocol stack and tags on its next packet, so the shared map entries are
	// deleted soon after they are written. Nothing else deletes UDP entries before connProtoTTL, and they share
	// maps sized for TCP.
	sharedEntryTTL = 5 * time.Second
	purgeInterval  = 2 * time.Second
	// minBudgetEntries sizes the budget map per protocol on, since QUIC and DTLS flows share it. The LRU keeps a free
	// list per CPU, so it is sized up on hosts with many.
	minBudgetEntries = 4096
	// perCPUBufferBytes is rounded up to whole pages, which are 64 KiB on some arm64 kernels
	perCPUBufferBytes = 64 << 10
)

// The counters are bound to their tag values once, so the per-datagram path doesn't look them up.
var (
	datagramsRead     = telemetryimpl.GetCompatComponent().NewSimpleCounter(telemetryModule, "datagrams", "Counter measuring the QUIC datagrams copied to userspace")
	datagramsLost     = telemetryimpl.GetCompatComponent().NewSimpleCounter(telemetryModule, "datagrams_lost", "Counter measuring the QUIC datagrams lost in the perf buffer")
	handshakesRead    = telemetryimpl.GetCompatComponent().NewSimpleCounter(telemetryModule, "handshakes", "Counter measuring the QUIC handshakes whose TLS tags were read")
	flowsRejected     = telemetryimpl.GetCompatComponent().NewCounter(telemetryModule, "new_flow_datagrams_rejected", []string{"protocol"}, "Counter measuring the datagrams that would have started a QUIC or DTLS flow but were refused by that protocol's new flows per second limit. A flow's copies on each interface and its retransmissions each count.")
	datagramsSkipped  = telemetryimpl.GetCompatComponent().NewCounter(telemetryModule, "datagrams_skipped", []string{"protocol"}, "Counter measuring the datagrams of QUIC or DTLS flows still being copied that the kernel didn't copy, because they hold no QUIC Initial or Retry packet or DTLS hello")
	dtlsDropped       = telemetryimpl.GetCompatComponent().NewSimpleCounter(telemetryModule, "dtls_fragments_dropped", "Counter measuring the DTLS datagrams whose hello fragments were dropped, or made another flow's be released, to bound reassembly memory")
	dtlsHandshakes    = telemetryimpl.GetCompatComponent().NewSimpleCounter(telemetryModule, "dtls_handshakes", "Counter measuring the DTLS handshakes whose TLS tags were read")
	flowsEvicted      = telemetryimpl.GetCompatComponent().NewSimpleCounter(telemetryModule, "flows_evicted", "Counter measuring the QUIC handshakes forgotten to make room for newer ones")
	sharedMapsFull    = telemetryimpl.GetCompatComponent().NewSimpleCounter(telemetryModule, "shared_maps_full", "Counter measuring the QUIC flows not tagged because they already hold their share of the connection maps")
	mapErrors         = telemetryimpl.GetCompatComponent().NewCounter(telemetryModule, "map_errors", []string{"map"}, "Counter measuring failed writes to the QUIC tags and budget maps")
	tagsMapErrors     = mapErrors.WithValues(string(probes.EnhancedTLSTagsMap))
	budgetMapErrors   = mapErrors.WithValues(string(probes.QUICFlowBudgetMap))
	protocolMapErrors = mapErrors.WithValues(string(probes.ConnectionProtocolMap))
	// indexed by QUIC_RATE_LIMIT_QUIC and QUIC_RATE_LIMIT_DTLS, like rateLimitProtocols
	flowsRejectedBy    = [2]telemetry.SimpleCounter{flowsRejected.WithValues(rateLimitProtocols[0]), flowsRejected.WithValues(rateLimitProtocols[1])}
	datagramsSkippedBy = [2]telemetry.SimpleCounter{datagramsSkipped.WithValues(rateLimitProtocols[0]), datagramsSkipped.WithValues(rateLimitProtocols[1])}

	supportedOnce sync.Once
	supportedErr  error
)

// Enabled reports whether QUIC or DTLS TLS tagging is enabled.
func Enabled(c *config.Config) bool {
	return c.EnableQUICTLSTags || c.EnableDTLSTLSTags
}

// Supported reports whether QUIC or DTLS TLS tagging is enabled and the kernel lets socket filters copy packets with
// bpf_perf_event_output.
func Supported(c *config.Config) bool {
	if !Enabled(c) || !(c.CollectUDPv4Conns || c.CollectUDPv6Conns) {
		return false
	}
	supportedOnce.Do(func() {
		supportedErr = features.HaveProgramHelper(ebpf.SocketFilter, asm.FnPerfEventOutput)
		if supportedErr == nil {
			supportedErr = features.HaveMapType(ebpf.LRUHash)
		}
		if supportedErr == nil {
			supportedErr = features.HaveMapType(ebpf.PerCPUArray)
		}
		if supportedErr != nil {
			log.Warnf("QUIC and DTLS TLS tags are not supported on this kernel: %s", supportedErr)
		}
	})
	return supportedErr == nil
}

// AddConstants sets the eBPF constants the QUIC program reads, and sizes its budget map.
func AddConstants(o *manager.Options, c *config.Config) {
	// Always written, since the editors are shared by each loader attempt and an earlier one may have shrunk the map.
	o.MapSpecEditors[probes.QUICFlowBudgetMap] = manager.MapSpecEditor{
		Type:       ebpf.LRUHash,
		MaxEntries: uint32(budgetEntries(c)),
		EditorFlag: manager.EditType | manager.EditMaxEntries,
	}
	o.MapSpecEditors[probes.QUICSkippedMap] = manager.MapSpecEditor{
		Type:       ebpf.PerCPUArray,
		EditorFlag: manager.EditType,
	}
	o.ConstantEditors = append(o.ConstantEditors,
		manager.ConstantEditor{Name: "quic_new_flows_per_second", Value: newFlowsPerSecond(c)},
		manager.ConstantEditor{Name: "udp_tls_tags_enabled", Value: uint64(1)},
		manager.ConstantEditor{Name: "quic_tags_enabled", Value: boolConst(c.EnableQUICTLSTags)},
		manager.ConstantEditor{Name: "dtls_tags_enabled", Value: boolConst(c.EnableDTLSTLSTags)},
	)
}

// budgetEntries sizes the budget map for every protocol on, so DTLS flows don't evict QUIC flows' entries before they
// expire, or the other way around.
func budgetEntries(c *config.Config) int {
	protocols := 0
	if c.EnableQUICTLSTags {
		protocols++
	}
	if c.EnableDTLSTLSTags {
		protocols++
	}
	return max(protocols, 1) * max(minBudgetEntries, 256*onlineCPUs())
}

func boolConst(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

// newFlowsPerSecond is each protocol's limit. It is lower for small connection maps, so the entries written within
// sharedEntryTTL plus purgeInterval stay about a tenth of them, and halved when both protocols are on, since they share
// those entries and maxWritten.
func newFlowsPerSecond(c *config.Config) uint64 {
	limit := min(NewFlowsPerSecond, c.MaxTrackedConnections/64)
	if c.EnableQUICTLSTags && c.EnableDTLSTLSTags {
		limit /= 2
	}
	return uint64(max(limit, 1))
}

func onlineCPUs() int {
	if online, err := kernel.OnlineCPUs(); err == nil && len(online) > 0 {
		return len(online)
	}
	return 1
}

// LoadFallingBack runs load, and when it fails with QUIC or DTLS TLS tags on, turns them off in c and runs it again.
// They are optional, so a kernel that rejects their program shouldn't cost the tracer or move it to another tracer
// type. Any failure other than unavailable retries, since an error may not name the program a verifier rejected. If
// load fails without them too, they are turned back on for the next tracer type to try.
func LoadFallingBack(c *config.Config, name string, load func() (*ddebpf.Manager, func(), error), unavailable ...error) (*ddebpf.Manager, func(), error) {
	m, closeFn, err := load()
	if err == nil || !Enabled(c) {
		return m, closeFn, err
	}
	for _, u := range unavailable {
		if errors.Is(err, u) {
			return m, closeFn, err
		}
	}
	log.Warnf("%s tracer failed to load with QUIC or DTLS TLS tags, loading without them until system-probe restarts: %s", name, err)
	quicOn, dtlsOn := c.EnableQUICTLSTags, c.EnableDTLSTLSTags
	c.EnableQUICTLSTags, c.EnableDTLSTLSTags = false, false
	m, closeFn, retryErr := load()
	if retryErr != nil {
		c.EnableQUICTLSTags, c.EnableDTLSTLSTags = quicOn, dtlsOn
		// the first error isn't wrapped: a verifier rejection of the QUIC program would stop the next fallback
		return nil, nil, fmt.Errorf("%w (with QUIC or DTLS TLS tags: %v)", retryErr, err)
	}
	return m, closeFn, nil
}

// ShrinkMaps sizes the QUIC maps down for a tracer that doesn't load the QUIC program. The budget map becomes a plain
// hash and the skipped counts a plain array, because kernels before 4.10 can't create an LRU map, kernels before 4.6
// can't create a per-CPU array, and every map in the object is created.
func ShrinkMaps(o *manager.Options) {
	o.MapSpecEditors[probes.QUICFlowBudgetMap] = manager.MapSpecEditor{
		Type:       ebpf.Hash,
		MaxEntries: 1,
		EditorFlag: manager.EditType | manager.EditMaxEntries,
	}
	o.MapSpecEditors[probes.QUICSkippedMap] = manager.MapSpecEditor{
		Type:       ebpf.Array,
		EditorFlag: manager.EditType,
	}
}

// TailCall returns the classifier route to the QUIC program.
func TailCall(uid string) manager.TailCallRoute {
	return manager.TailCallRoute{
		ProgArrayName: probes.ClassificationProgsMap,
		Key:           netebpf.ClassificationQUIC,
		ProbeIdentificationPair: manager.ProbeIdentificationPair{
			EBPFFuncName: probes.ProtocolClassifierQUICSocketFilter,
			UID:          uid,
		},
	}
}

// Monitor reads the QUIC and DTLS datagrams the kernel copies, and writes each flow's TLS tags to the map the
// connection stats read them from.
type Monitor struct {
	reader    *perf.Reader
	tags      *maps.GenericMap[netebpf.ConnTuple, netebpf.TLSTagsWrapper]
	protocols *maps.GenericMap[netebpf.ConnTuple, netebpf.ProtocolStackWrapper]
	// written holds the shared map entries each flow wrote
	written    map[netebpf.ConnTuple]sharedEntries
	maxWritten int
	budget     *maps.GenericMap[netebpf.ConnTuple, netebpf.QUICFlowBudget]
	cleaner    *ddebpf.MapCleaner[netebpf.ConnTuple, netebpf.QUICFlowBudget]
	tracker    *Tracker[netebpf.ConnTuple]
	dtls       *DTLSTracker[netebpf.ConnTuple]
	rateLimit  *maps.GenericMap[uint32, rateLimit]
	// skippedMap is the kernel's per-CPU count of skipped datagrams per protocol
	skippedMap *ebpf.Map
	// rejected is the kernel's count of rate-limited datagrams per protocol at the last purge
	rejected [2]uint32
	// skipped is the kernel's count of skipped datagrams per protocol at the last purge, summed over CPUs
	skipped [2]uint64
	// clock converts time.Now readings to bpf_ktime_get_ns time
	clock   ktimeClock
	wg      sync.WaitGroup
	started bool
}

// ktimeClock converts a time.Time to bpf_ktime_get_ns time, CLOCK_MONOTONIC, from one reading of both clocks. Go's
// monotonic clock is CLOCK_MONOTONIC on Linux, so the readings stay in step, and the per-datagram path makes no clock
// syscall: time.Now uses the vDSO, while ddebpf.NowNanoseconds is a system call.
type ktimeClock struct {
	base  time.Time
	ktime int64
}

func newKtimeClock() (ktimeClock, error) {
	base := time.Now()
	ktime, err := ddebpf.NowNanoseconds()
	if err != nil {
		return ktimeClock{}, err
	}
	return ktimeClock{base: base, ktime: ktime}, nil
}

// at returns now in bpf_ktime_get_ns time. now must hold a monotonic clock reading, as time.Now's do.
func (c ktimeClock) at(now time.Time) int64 {
	return c.ktime + int64(now.Sub(c.base))
}

// RemoveTailCall clears the QUIC program's tail-call slot, so a tracer without a Monitor doesn't copy datagrams nobody
// reads. The manager installs tail calls in Start, so this must run after it.
func RemoveTailCall(m *manager.Manager) error {
	progs, ok, err := m.GetMap(probes.ClassificationProgsMap)
	if err != nil {
		return fmt.Errorf("getting %s: %w", probes.ClassificationProgsMap, err)
	} else if !ok {
		return fmt.Errorf("%s not found", probes.ClassificationProgsMap)
	}
	return progs.Delete(uint32(netebpf.ClassificationQUIC))
}

// NewMonitor opens the QUIC perf buffer of a loaded tracer.
func NewMonitor(m *manager.Manager, c *config.Config) (*Monitor, error) {
	events, ok, err := m.GetMap(probes.QUICInitialEventsMap)
	if err != nil {
		return nil, fmt.Errorf("getting %s: %w", probes.QUICInitialEventsMap, err)
	} else if !ok {
		return nil, fmt.Errorf("%s not found", probes.QUICInitialEventsMap)
	}
	tags, err := maps.GetMap[netebpf.ConnTuple, netebpf.TLSTagsWrapper](m, probes.EnhancedTLSTagsMap)
	if err != nil {
		return nil, err
	}
	protocols, err := maps.GetMap[netebpf.ConnTuple, netebpf.ProtocolStackWrapper](m, probes.ConnectionProtocolMap)
	if err != nil {
		return nil, err
	}
	budgetMap, ok, err := m.GetMap(probes.QUICFlowBudgetMap)
	if err != nil {
		return nil, fmt.Errorf("getting %s: %w", probes.QUICFlowBudgetMap, err)
	} else if !ok {
		return nil, fmt.Errorf("%s not found", probes.QUICFlowBudgetMap)
	}
	budget, err := maps.Map[netebpf.ConnTuple, netebpf.QUICFlowBudget](budgetMap)
	if err != nil {
		return nil, err
	}
	rateLimitMap, err := maps.GetMap[uint32, rateLimit](m, probes.QUICRateLimitMap)
	if err != nil {
		return nil, err
	}
	skippedMap, ok, err := m.GetMap(probes.QUICSkippedMap)
	if err != nil {
		return nil, fmt.Errorf("getting %s: %w", probes.QUICSkippedMap, err)
	} else if !ok {
		return nil, fmt.Errorf("%s not found", probes.QUICSkippedMap)
	}
	clock, err := newKtimeClock()
	if err != nil {
		return nil, fmt.Errorf("reading the monotonic clock: %w", err)
	}
	reader, err := perf.NewReader(events, max(perCPUBufferBytes/os.Getpagesize(), 1)*os.Getpagesize())
	if err != nil {
		return nil, fmt.Errorf("opening QUIC perf reader: %w", err)
	}
	cleaner, err := ddebpf.NewMapCleaner[netebpf.ConnTuple, netebpf.QUICFlowBudget](budgetMap, 1024, probes.QUICFlowBudgetMap, "npm_tracer")
	if err != nil {
		reader.Close()
		return nil, err
	}
	return &Monitor{
		reader:    reader,
		tags:      tags,
		protocols: protocols,
		written:   make(map[netebpf.ConnTuple]sharedEntries),
		// the kernel's rate limit keeps it far lower; this only guards the shared maps
		maxWritten: max(int(c.MaxTrackedConnections/8), 1),
		budget:     budget,
		cleaner:    cleaner,
		tracker:    NewTracker[netebpf.ConnTuple](maxFlows, flowIdle),
		dtls:       NewDTLSTracker[netebpf.ConnTuple](maxFlows, flowIdle),
		rateLimit:  rateLimitMap,
		skippedMap: skippedMap,
		clock:      clock,
	}, nil
}

// Start reads datagrams until Stop is called.
func (m *Monitor) Start() {
	m.cleaner.Start(10*time.Second, nil, nil, func(now int64, _ netebpf.ConnTuple, v netebpf.QUICFlowBudget) bool {
		ttl := budgetTTL
		if v.Client_count == flowDone && v.Server_count == flowDone {
			ttl = doneBudgetTTL
		}
		return now-int64(v.Updated) > ttl.Nanoseconds()
	})
	m.started = true
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.run()
	}()
}

// Stop closes the perf reader and waits for the reading goroutine to exit.
func (m *Monitor) Stop() {
	if m == nil {
		return
	}
	_ = m.reader.Close()
	m.wg.Wait()
	if m.started {
		// the cleaner's Stop blocks unless Start ran
		m.cleaner.Stop()
	}
}

func (m *Monitor) run() {
	lastPurge := time.Now()
	var rec perf.Record
	for {
		// the deadline wakes the reader so idle flows expire when no datagrams arrive
		m.reader.SetDeadline(lastPurge.Add(purgeInterval))
		err := m.reader.ReadInto(&rec)
		now := time.Now()
		if now.Sub(lastPurge) >= purgeInterval {
			m.purge(now)
			m.tracker.Expire(now)
			m.dtls.Expire(now)
			lastPurge = now
		}
		if err != nil {
			if errors.Is(err, perf.ErrClosed) {
				return
			}
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				log.Debugf("reading QUIC perf buffer: %s", err)
			}
			continue
		}
		if rec.LostSamples > 0 {
			datagramsLost.Add(float64(rec.LostSamples))
			continue
		}
		m.handle(rec.RawSample, now)
	}
}

func (m *Monitor) handle(sample []byte, now time.Time) {
	if len(sample) < netebpf.SizeofQUICInitialEvent {
		return
	}
	event := (*netebpf.QUICInitialEvent)(unsafe.Pointer(&sample[0]))
	data := sample[netebpf.SizeofQUICInitialEvent:]
	if event.Off > event.Len || int(event.Len) > len(data) {
		return
	}
	datagramsRead.Inc()
	key := event.Tup
	payload := data[event.Off:event.Len]
	// a QUIC long header's first bit is set, and a DTLS record's isn't
	isDTLS := IsDTLS(payload)
	var res Result
	if isDTLS {
		res = m.dtls.Datagram(key, event.Flipped != 0, payload, now)
	} else {
		res = m.tracker.Datagram(key, event.Client != 0, event.Flipped != 0, payload, now)
	}
	if res.Evicted {
		flowsEvicted.Inc()
		if isDTLS {
			ts := m.clock.at(now)
			for _, k := range m.dtls.TakeEvicted() {
				m.markDone(&k, ts)
			}
		}
	}
	if res.Dropped {
		dtlsDropped.Inc()
	}
	if !res.Rejected && !res.Failed && !res.Started && !res.Done && !res.Finished {
		return
	}
	ts := m.clock.at(now)
	if res.Rejected || res.Failed || res.Finished {
		// a finished flow's budget entry may have been evicted and restarted
		m.markDone(&key, ts)
		return
	}
	if _, ok := m.written[key]; !ok && len(m.written) >= m.maxWritten {
		sharedMapsFull.Inc()
		if isDTLS {
			m.dtls.Forget(key)
		} else {
			m.tracker.Forget(key)
		}
		m.markDone(&key, ts)
		return
	}
	if res.Started {
		m.markEncrypted(&key, ts, now)
	}
	// Tags are written once both hellos were read, so datagrams from one side alone never write the map
	if !res.Done {
		return
	}
	info := netebpf.TLSTags{
		Chosen_version:     res.Tags.ChosenVersion,
		Cipher_suite:       res.Tags.CipherSuite,
		Offered_versions:   res.Tags.OfferedVersions,
		Key_exchange_group: res.Tags.KeyExchangeGroup,
	}
	// a handshake read again, such as from a retransmitted ClientHello, only fills fields still missing
	var existing netebpf.TLSTagsWrapper
	merged := m.tags.Lookup(&key, &existing) == nil
	if merged {
		mergeTags(&info, &existing.Info)
	}
	wrapper := netebpf.TLSTagsWrapper{Updated: uint64(ts), Info: info}
	if err := m.tags.Put(&key, &wrapper); err != nil {
		tagsMapErrors.Inc()
		log.Debugf("writing QUIC or DTLS TLS tags: %s", err)
		return
	}
	w := m.written[key]
	w.at, w.tags = now, w.tags || !merged
	m.written[key] = w
	if isDTLS {
		dtlsHandshakes.Inc()
	} else {
		handshakesRead.Inc()
	}
	m.markDone(&key, ts)
}

// markDone stops the kernel copying the flow's datagrams.
func (m *Monitor) markDone(key *netebpf.ConnTuple, ts int64) {
	done := netebpf.QUICFlowBudget{Updated: uint64(ts), Client_count: flowDone, Server_count: flowDone}
	if err := m.budget.Put(key, &done); err != nil {
		budgetMapErrors.Inc()
		log.Debugf("marking QUIC flow done: %s", err)
	}
}

// markEncrypted adds TLS to the flow's protocol stack once the flow is known to be QUIC, which always runs TLS 1.3
// whether or not its handshake is read, or once its DTLS ClientHello was read.
func (m *Monitor) markEncrypted(key *netebpf.ConnTuple, ts int64, now time.Time) {
	var w netebpf.ProtocolStackWrapper
	merged := m.protocols.Lookup(key, &w) == nil
	w.Stack.Encryption = protocols.FromProtocolType(protocols.TLS)
	w.Updated = uint64(ts)
	if err := m.protocols.Put(key, &w); err != nil {
		protocolMapErrors.Inc()
		log.Debugf("writing QUIC protocol stack: %s", err)
		return
	}
	e := m.written[*key]
	e.at, e.protocols = now, e.protocols || !merged
	m.written[*key] = e
}

// rateLimitProtocols names the protocol of each quic_rate_limit entry, by QUIC_RATE_LIMIT_QUIC and QUIC_RATE_LIMIT_DTLS.
var rateLimitProtocols = [2]string{"quic", "dtls"}

// rateLimit is quic_rate_limit_t.
type rateLimit struct {
	WindowStart uint64
	NewFlows    uint32
	Rejected    uint32
}

// sharedEntries records when a flow last wrote the shared maps, and which entries it created. An entry it only added
// to belongs to whoever created it, so it isn't deleted.
type sharedEntries struct {
	at        time.Time
	protocols bool
	tags      bool
}

// purge deletes the shared map entries the monitor created, once sharedEntryTTL has passed since they were last
// written, and reports the datagrams the kernel rate-limited or skipped since the last purge.
func (m *Monitor) purge(now time.Time) {
	for i := range rateLimitProtocols {
		key := uint32(i)
		var rl rateLimit
		if m.rateLimit.Lookup(&key, &rl) == nil {
			// unsigned subtraction keeps the delta right when the kernel's count wraps
			flowsRejectedBy[i].Add(float64(rl.Rejected - m.rejected[i]))
			m.rejected[i] = rl.Rejected
		}
		var perCPU []uint64
		if m.skippedMap.Lookup(&key, &perCPU) == nil {
			var total uint64
			for _, n := range perCPU {
				total += n
			}
			datagramsSkippedBy[i].Add(float64(total - m.skipped[i]))
			m.skipped[i] = total
		}
	}
	for k, e := range m.written {
		if now.Sub(e.at) < sharedEntryTTL {
			continue
		}
		if e.protocols {
			_ = m.protocols.Delete(&k)
		}
		if e.tags {
			_ = m.tags.Delete(&k)
		}
		delete(m.written, k)
	}
}

// mergeTags keeps the fields already in existing, and takes the rest from info.
func mergeTags(info, existing *netebpf.TLSTags) {
	if existing.Chosen_version != 0 {
		info.Chosen_version = existing.Chosen_version
	}
	if existing.Cipher_suite != 0 {
		info.Cipher_suite = existing.Cipher_suite
	}
	if existing.Offered_versions != 0 {
		info.Offered_versions = existing.Offered_versions
	}
	if existing.Key_exchange_group != 0 {
		info.Key_exchange_group = existing.Key_exchange_group
	}
	if existing.Alert_description != 0 {
		info.Alert_description = existing.Alert_description
	}
}
