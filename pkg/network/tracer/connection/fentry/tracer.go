// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package fentry

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"syscall"

	manager "github.com/DataDog/ebpf-manager"

	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/bytecode"
	ddfeatures "github.com/DataDog/datadog-agent/pkg/ebpf/features"
	"github.com/DataDog/datadog-agent/pkg/ebpf/perf"
	ebpftelemetry "github.com/DataDog/datadog-agent/pkg/ebpf/telemetry"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/network/filter"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/quic"
	ssluprobes "github.com/DataDog/datadog-agent/pkg/network/tracer/connection/ssl-uprobes"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/util"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const probeUID = "net"

// ErrorDisabled is the error that occurs when enable_fentry is false
var ErrorDisabled = errors.New("fentry tracer is disabled")

// ErrorUnsupported is the error that occurs when the fentry tracer is enabled but
// cannot run on this system because of a known kernel limitation (as opposed to an
// unexpected load failure). Callers fall back to the kprobe tracer for this error,
// same as any other load failure (including verifier errors), unless
// network_config.allow_kprobe_fallback disables that.
var ErrorUnsupported = errors.New("fentry tracer is not supported on this system")

// LoadTracer loads a new tracer
func LoadTracer(config *config.Config, mgrOpts manager.Options, connCloseEventHandler *perf.EventHandler) (*ddebpf.Manager, func(), error) {
	if !config.EnableFentry {
		return nil, nil, ErrorDisabled
	}

	if err := ddfeatures.SupportsFentry("tcp_recvmsg"); err != nil {
		return nil, nil, fmt.Errorf("%w: %s", ErrorUnsupported, err)
	}

	return loadTracer(config, mgrOpts, connCloseEventHandler)
}

func loadTracer(cfg *config.Config, mgrOpts manager.Options, connCloseEventHandler *perf.EventHandler) (*ddebpf.Manager, func(), error) {
	var m *ddebpf.Manager
	var closeFn func()
	err := ddebpf.LoadCOREAsset("tracer-fentry.o", func(ar bytecode.AssetReader, o manager.Options) error {
		o.RemoveRlimit = mgrOpts.RemoveRlimit
		o.MapSpecEditors = mgrOpts.MapSpecEditors
		o.MapEditors = mgrOpts.MapEditors
		o.ConstantEditors = mgrOpts.ConstantEditors
		o.DefaultKProbeMaxActive = mgrOpts.DefaultKProbeMaxActive
		o.DefaultKprobeAttachMethod = mgrOpts.DefaultKprobeAttachMethod
		o.BypassEnabled = mgrOpts.BypassEnabled
		load := func(c *config.Config) error {
			// The tp_btf trial load can pass while the verifier rejects the full program.
			return util.RetryWithoutTPBTF(netDevQueueTPBTF, func() error {
				m = ddebpf.NewManagerWithDefault(&manager.Manager{}, "network", &ebpftelemetry.ErrorsTelemetryModifier{}, connCloseEventHandler)
				var initErr error
				closeFn, initErr = fentryTracerInit(ar, o, c, m)
				return initErr
			})
		}
		err := load(cfg)
		if err != nil && useSocketCounters(cfg) {
			// The feature probe can't catch everything, e.g. a verifier rejection of the socket-counters programs on
			// an untested kernel: fall back to the syscall probes rather than lose the fentry tracer. Retried inside
			// the asset load, like the tp_btf retry, so that a recovered failure isn't counted as a load error.
			err = load(withoutSocketCounters(cfg, err))
		}
		return err
	})

	if err != nil {
		return nil, nil, err
	}

	return m, closeFn, nil
}

// fentryTracerInit exists for mocking out in tests
var fentryTracerInit = initFentryTracer

// protocolClassificationTailCalls returns the tail call routes for protocol classification
func protocolClassificationTailCalls() []manager.TailCallRoute {
	tcs := []manager.TailCallRoute{
		{
			ProgArrayName: probes.ClassificationProgsMap,
			Key:           netebpf.ClassificationTLSClient,
			ProbeIdentificationPair: manager.ProbeIdentificationPair{
				EBPFFuncName: protocolClassifierTLSClient,
				UID:          probeUID,
			},
		},
		{
			ProgArrayName: probes.ClassificationProgsMap,
			Key:           netebpf.ClassificationTLSServer,
			ProbeIdentificationPair: manager.ProbeIdentificationPair{
				EBPFFuncName: protocolClassifierTLSServer,
				UID:          probeUID,
			},
		},
		{
			ProgArrayName: probes.ClassificationProgsMap,
			Key:           netebpf.ClassificationTLSHelloContinuation,
			ProbeIdentificationPair: manager.ProbeIdentificationPair{
				EBPFFuncName: protocolClassifierTLSHelloContinuation,
				UID:          probeUID,
			},
		},
		{
			ProgArrayName: probes.ClassificationProgsMap,
			Key:           netebpf.ClassificationTLSServerHelloContinuation,
			ProbeIdentificationPair: manager.ProbeIdentificationPair{
				EBPFFuncName: protocolClassifierTLSServerHelloContinuation,
				UID:          probeUID,
			},
		},
		{
			ProgArrayName: probes.ClassificationProgsMap,
			Key:           netebpf.ClassificationTLSClientHelloGroups,
			ProbeIdentificationPair: manager.ProbeIdentificationPair{
				EBPFFuncName: protocolClassifierTLSClientHelloGroups,
				UID:          probeUID,
			},
		},
		{
			ProgArrayName: probes.ClassificationProgsMap,
			Key:           netebpf.ClassificationQueues,
			ProbeIdentificationPair: manager.ProbeIdentificationPair{
				EBPFFuncName: protocolClassifierQueues,
				UID:          probeUID,
			},
		},
		{
			ProgArrayName: probes.ClassificationProgsMap,
			Key:           netebpf.ClassificationDBs,
			ProbeIdentificationPair: manager.ProbeIdentificationPair{
				EBPFFuncName: protocolClassifierDBs,
				UID:          probeUID,
			},
		},
		{
			ProgArrayName: probes.ClassificationProgsMap,
			Key:           netebpf.ClassificationGRPC,
			ProbeIdentificationPair: manager.ProbeIdentificationPair{
				EBPFFuncName: protocolClassifierGRPC,
				UID:          probeUID,
			},
		},
	}
	// Note: unlike kprobe, fentry does NOT use bpf_tail_call into tcp_close_progs.
	// Protocol classification cleanup is handled directly by the fexit/tcp_close
	// handler (which runs post-socket-filter, mirroring kretprobe__tcp_close), so
	// no tcp_close_progs tail call route is added here.
	return tcs
}

// initFentryTracer sets up and initializes the fentry tracer
func initFentryTracer(ar bytecode.AssetReader, o manager.Options, config *config.Config, m *ddebpf.Manager) (func(), error) {
	isClassificationSupported := ClassificationSupported(config)

	// Use the config to determine what kernel probes should be enabled
	socketCounters := useSocketCounters(config)
	enabledProbes, err := enabledPrograms(config, isClassificationSupported, o.MapEditors[probes.ConntrackMap] != nil, socketCounters)
	if err != nil {
		return nil, fmt.Errorf("error selecting fentry programs: %w", err)
	}
	util.AddBoolConst(&o, "tcp_socket_counters_enabled", socketCounters)
	if socketCounters {
		sentMode, recvMode := socketCountersModes(config)
		pidMode := socketCountersPidMode(config)
		o.ConstantEditors = append(o.ConstantEditors,
			manager.ConstantEditor{Name: "tcp_socket_counters_sent_mode", Value: sentMode},
			manager.ConstantEditor{Name: "tcp_socket_counters_recv_mode", Value: recvMode},
			manager.ConstantEditor{Name: "tcp_socket_counters_pid_mode", Value: pidMode})
		log.Infof("fentry tracer: TCP stats from socket counters (sent_bytes=%s, recv_bytes=%s, pid=%s)", config.TCPSocketCountersSentBytes, config.TCPSocketCountersRecvBytes, config.TCPSocketCountersPid)
		if config.EnableCertCollection {
			// SSL_report_cert joins a handshake to its connection through the task doing the TCP send or
			// receive, and nothing runs in that task with socket counters
			log.Warn("TLS certificate collection doesn't attach certificates to TCP connections with network_config.tcp_stats_source: socket_counters")
		}
	}

	initManager(m)

	// Add SSL uprobe declarations
	if config.EnableCertCollection {
		funcNameToSSLProbe := func(funcName probes.ProbeFuncName) *manager.Probe {
			return &manager.Probe{
				ProbeIdentificationPair: ssluprobes.IDPairFromFuncName(funcName),
			}
		}
		for _, funcName := range ssluprobes.OpenSSLUProbes {
			m.Probes = append(m.Probes, funcNameToSSLProbe(funcName))
		}
		m.Probes = append(m.Probes, ssluprobes.GetSchedExitProbeSSL())
	}

	file, err := os.Stat("/proc/self/ns/pid")
	if err != nil {
		return nil, fmt.Errorf("could not load sysprobe pid: %w", err)
	}
	pidStat := file.Sys().(*syscall.Stat_t)
	o.ConstantEditors = append(o.ConstantEditors, manager.ConstantEditor{
		Name:  "systemprobe_device",
		Value: pidStat.Dev,
	}, manager.ConstantEditor{
		Name:  "systemprobe_ino",
		Value: pidStat.Ino,
	})

	// Protocol classification setup
	var closeProtocolClassifierSocketFilterFn func()
	util.AddBoolConst(&o, "protocol_classification_enabled", isClassificationSupported)
	util.AddBoolConst(&o, "cert_collection_enabled", config.EnableCertCollection)
	var tailCallsIdentifiersSet map[manager.ProbeIdentificationPair]struct{}

	if !isClassificationSupported || !quic.Supported(config) {
		quic.ShrinkMaps(&o)
	}
	if isClassificationSupported {
		pcTailCalls := protocolClassificationTailCalls()
		if quic.Supported(config) {
			pcTailCalls = append(pcTailCalls, quic.TailCall(probeUID))
			quic.AddConstants(&o, config)
		}
		tailCallsIdentifiersSet = make(map[manager.ProbeIdentificationPair]struct{}, len(pcTailCalls))
		for _, tailCall := range pcTailCalls {
			tailCallsIdentifiersSet[tailCall.ProbeIdentificationPair] = struct{}{}
		}
		socketFilterProbe, _ := m.GetProbe(manager.ProbeIdentificationPair{
			EBPFFuncName: protocolClassifierEntry,
			UID:          probeUID,
		})
		if socketFilterProbe == nil {
			return nil, errors.New("error retrieving protocol classifier socket filter")
		}

		closeProtocolClassifierSocketFilterFn, err = filter.HeadlessSocketFilter(config, socketFilterProbe)
		if err != nil {
			return nil, fmt.Errorf("error enabling protocol classifier: %w", err)
		}

		o.TailCallRouter = append(o.TailCallRouter, pcTailCalls...)
	}

	// Failed connections support
	if config.FailedConnectionsSupported() {
		util.AddBoolConst(&o, "tcp_failed_connections_enabled", true)
	}

	// exclude all non-enabled probes to ensure we don't run into problems with unsupported probe types
	for _, p := range m.Probes {
		if _, enabled := enabledProbes[p.EBPFFuncName]; !enabled {
			// OpenSSLProbes and sched_process_exit will get used later by the uprobe attacher
			if config.EnableCertCollection && (slices.Contains(ssluprobes.OpenSSLUProbes, p.EBPFFuncName) ||
				p.EBPFFuncName == probes.RawTracepointSchedProcessExit) {
				continue
			}
			o.ExcludedFunctions = append(o.ExcludedFunctions, p.EBPFFuncName)
		}
	}
	o.ExcludedMaps = append(o.ExcludedMaps, "pending_tcp_retransmit_skb")

	for funcName := range enabledProbes {
		pid := manager.ProbeIdentificationPair{
			EBPFFuncName: funcName,
			UID:          probeUID,
		}
		if _, ok := tailCallsIdentifiersSet[pid]; ok {
			// tail calls should be enabled (a.k.a. not excluded) but not activated.
			continue
		}
		if funcName == SocketCountersSyncIter {
			// a map iterator: the manager can't attach it, since attaching needs the map
			continue
		}
		o.ActivatedProbes = append(
			o.ActivatedProbes,
			&manager.ProbeSelector{
				ProbeIdentificationPair: pid,
			})
	}

	// SSL sched_process_exit uses UID "ssl-certs", not "net" — activate with correct UID
	if config.EnableCertCollection {
		o.ActivatedProbes = append(o.ActivatedProbes, &manager.ProbeSelector{
			ProbeIdentificationPair: ssluprobes.IDPairFromFuncName(probes.RawTracepointSchedProcessExit),
		})
	}

	if err := m.InitWithOptions(ar, &o); err != nil {
		if closeProtocolClassifierSocketFilterFn != nil {
			closeProtocolClassifierSocketFilterFn()
		}
		// The caller may fall back to the kprobe tracer, which uses the same module name and
		// event handler, so release what this failed attempt loaded and registered. Stop is a
		// no-op if the load itself failed, and releases the maps and programs if init failed
		// later (e.g. in an AfterInit modifier).
		_ = m.Manager.Stop(manager.CleanAll)
		ebpftelemetry.ClearHelperErrorKeys(m.Name)
		ebpftelemetry.UnregisterTelemetry(m.Manager)
		return nil, fmt.Errorf("failed to init ebpf manager: %w", err)
	}

	return closeProtocolClassifierSocketFilterFn, nil
}
