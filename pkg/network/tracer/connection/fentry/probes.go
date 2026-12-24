// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package fentry

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/cilium/ebpf/btf"

	ddbtf "github.com/DataDog/datadog-agent/pkg/ebpf/btf"
	ddfeatures "github.com/DataDog/datadog-agent/pkg/ebpf/features"
	"github.com/DataDog/datadog-agent/pkg/ebpf/ksyms"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/quic"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/util"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// inetCskListenStop traces the inet_csk_listen_stop system call (called for both ipv4 and ipv6)
	inetCskListenStop = "inet_csk_listen_stop_enter"

	// tcpConnect traces the connect() system call
	tcpConnect = "tcp_connect"
	// tcpFinishConnect traces tcp_finish_connect() kernel function. This is
	// used to know when a TCP connection switches to the ESTABLISHED state
	tcpFinishConnect = "tcp_finish_connect"

	// tcpSendMsgReturn traces the return value for the tcp_sendmsg() system call
	tcpSendMsgReturn  = "tcp_sendmsg_exit"
	tcpSendPageReturn = "tcp_sendpage_exit"
	udpSendPageReturn = "udp_sendpage_exit"

	// tcpRecvMsgReturn traces the return value for the tcp_recvmsg() system call
	tcpRecvMsgReturn          = "tcp_recvmsg_exit"
	tcpRecvMsgNoAddrLenReturn = "tcp_recvmsg_exit_no_addr_len"
	tcpRecvMsgPre5190Return   = "tcp_recvmsg_exit_pre_5_19_0"
	// tcpClose traces the tcp_close() system call
	tcpClose = "tcp_close"
	// tcpCloseReturn traces the return of tcp_close(); it cleans protocol
	// classification after the socket filter has seen the termination packets
	// (mirrors kretprobe__tcp_close in the kprobe tracer)
	tcpCloseReturn = "tcp_close_exit"

	// tcpDone traces the tcp_done() kernel function for failed connection tracking
	tcpDone = "tcp_done"
	// tcpDisconnect traces the tcp_disconnect() kernel function
	tcpDisconnect = "tcp_disconnect"

	// tcpReadSockReturn traces the return of tcp_read_sock() — only fexit is needed
	tcpReadSockReturn = "tcp_read_sock_exit"

	// We use the following two probes for UDP
	udpRecvMsg                = "udp_recvmsg"
	udpRecvMsgPre5190         = "udp_recvmsg_pre_5_19_0"
	udpRecvMsgReturn          = "udp_recvmsg_exit"
	udpRecvMsgNoAddrLenReturn = "udp_recvmsg_exit_no_addr_len"
	udpRecvMsgPre5190Return   = "udp_recvmsg_exit_pre_5_19_0"
	udpSendMsgReturn          = "udp_sendmsg_exit"
	udpSendSkb                = "udp_send_skb_entry"

	skbFreeDatagramLocked   = "skb_free_datagram_locked"
	__skbFreeDatagramLocked = "__skb_free_datagram_locked" // nolint:revive
	skbConsumeUDP           = "skb_consume_udp"

	udpv6RecvMsg                = "udpv6_recvmsg"
	udpv6RecvMsgPre5190         = "udpv6_recvmsg_pre_5_19_0"
	udpv6RecvMsgReturn          = "udpv6_recvmsg_exit"
	udpv6RecvMsgNoAddrLenReturn = "udpv6_recvmsg_exit_no_addr_len"
	udpv6RecvMsgPre5190Return   = "udpv6_recvmsg_exit_pre_5_19_0"
	udpv6SendMsgReturn          = "udpv6_sendmsg_exit"
	udpv6SendSkb                = "udp_v6_send_skb_entry"

	// udpDestroySock traces the udp_destroy_sock() function
	udpDestroySock = "udp_destroy_sock"

	udpv6DestroySock = "udpv6_destroy_sock"

	// tcpRetransmitRet traces the return of the tcp_retransmit_skb() system call
	tcpRetransmitRet = "tcp_retransmit_skb_exit"

	// tcpEnterLoss traces tcp_enter_loss() to count RTO loss events.
	// kprobe because the function is static (not exported via BTF).
	tcpEnterLoss = "kprobe__tcp_enter_loss"
	// tcpEnterRecovery traces tcp_enter_recovery() to count fast-recovery events.
	tcpEnterRecovery = "kprobe__tcp_enter_recovery"
	// tcpSendProbe0 traces tcp_send_probe0() to count zero-window probe events.
	tcpSendProbe0 = "kprobe__tcp_send_probe0"

	// inetCskAcceptReturn traces the return value for inet_csk_accept
	inetCskAcceptReturn        = "inet_csk_accept_exit"
	inetCskAcceptReturnPre6100 = "inet_csk_accept_exit_pre_6_10_0"

	// inetBind traces the bind() syscall for IPv4
	inetBind = "inet_bind_enter"
	// inet6Bind traces the bind() syscall for IPv6
	inet6Bind = "inet6_bind_enter"
	// inetBindRet traces the bind() syscall for IPv4
	inetBindRet = "inet_bind_exit"
	// inet6BindRet traces the bind() syscall for IPv6
	inet6BindRet = "inet6_bind_exit"

	// Protocol classification socket filters
	protocolClassifierEntry                      = "socket__classifier_entry"
	protocolClassifierTLSClient                  = "socket__classifier_tls_handshake_client"
	protocolClassifierTLSServer                  = "socket__classifier_tls_handshake_server"
	protocolClassifierTLSHelloContinuation       = "socket__classifier_tls_hello_continuation"
	protocolClassifierTLSServerHelloContinuation = "socket__classifier_tls_server_hello_continuation"
	protocolClassifierTLSClientHelloGroups       = "socket__classifier_tls_client_hello_groups"
	protocolClassifierQueues                     = "socket__classifier_queues"
	protocolClassifierDBs                        = "socket__classifier_dbs"
	protocolClassifierGRPC                       = "socket__classifier_grpc"
	protocolClassifierQUIC                       = "socket__classifier_quic"

	// net_dev_queue raw tracepoint for protocol classification (fentry requires 5.8+ so raw tracepoints are always available)
	netDevQueueRawTracepoint = "raw_tracepoint__net__net_dev_queue"
	// netDevQueueTPBTF is preferred over netDevQueueRawTracepoint when it loads
	netDevQueueTPBTF = "tp_btf__net__net_dev_queue"

	// SocketCountersSyncIter writes the TCP socket counters of every tracked socket into conn_stats.
	// Userspace attaches it with the tcp_sk_counters map and runs it before each poll.
	SocketCountersSyncIter = "sk_counters_sync_iter"
	// SocketCountersInitIter starts tracking pre-existing TCP connections; run once at startup
	SocketCountersInitIter = "sk_counters_init_iter"
	// socketCountersTCPConnectReturn starts tracking active opens once tcp_connect has queued the SYN
	socketCountersTCPConnectReturn = "sk_counters_tcp_connect_exit"
	// socketCountersTCPDestroySock flushes tracked connections whose close was missed
	socketCountersTCPDestroySock = "sk_counters_tcp_destroy_sock"
	// socketCountersTCPClose and socketCountersTCPDisconnect replace tcpClose and tcpDisconnect in this
	// mode: they flush a connection with its final socket counters, under the key it was tracked with
	socketCountersTCPClose      = "sk_counters_tcp_close"
	socketCountersTCPDisconnect = "sk_counters_tcp_disconnect"
	// SocketCountersMap holds the per-socket tracking records of socket-counters mode
	SocketCountersMap = "tcp_sk_counters"
)

// netDevQueueTPBTFSupported trial-loads a tp_btf program on net_dev_queue that makes a BPF_PROBE_MEM load.
var netDevQueueTPBTFSupported = func() bool {
	err := ddfeatures.SupportsTPBTFProbeMem("net_dev_queue")
	if err != nil {
		log.Debugf("tp_btf/net_dev_queue not supported, using raw tracepoint: %s", err)
	}
	return err == nil
}

var programs = map[string]struct{}{
	inetBind:                       {},
	inet6Bind:                      {},
	inet6BindRet:                   {},
	inetBindRet:                    {},
	inetCskAcceptReturn:            {},
	inetCskAcceptReturnPre6100:     {},
	inetCskListenStop:              {},
	tcpRecvMsgReturn:               {},
	tcpClose:                       {},
	tcpCloseReturn:                 {},
	tcpConnect:                     {},
	tcpFinishConnect:               {},
	tcpRetransmitRet:               {},
	tcpEnterLoss:                   {},
	tcpEnterRecovery:               {},
	tcpSendProbe0:                  {},
	tcpSendMsgReturn:               {},
	tcpSendPageReturn:              {},
	tcpDone:                        {},
	tcpDisconnect:                  {},
	tcpReadSockReturn:              {},
	udpDestroySock:                 {},
	udpRecvMsg:                     {},
	udpRecvMsgPre5190:              {},
	udpRecvMsgReturn:               {},
	udpSendMsgReturn:               {},
	udpSendPageReturn:              {},
	udpSendSkb:                     {},
	udpv6RecvMsg:                   {},
	udpv6RecvMsgPre5190:            {},
	udpv6RecvMsgReturn:             {},
	udpv6SendMsgReturn:             {},
	udpv6SendSkb:                   {},
	udpv6DestroySock:               {},
	skbFreeDatagramLocked:          {},
	__skbFreeDatagramLocked:        {},
	skbConsumeUDP:                  {},
	tcpRecvMsgPre5190Return:        {},
	tcpRecvMsgNoAddrLenReturn:      {},
	udpRecvMsgPre5190Return:        {},
	udpv6RecvMsgPre5190Return:      {},
	SocketCountersSyncIter:         {},
	SocketCountersInitIter:         {},
	socketCountersTCPConnectReturn: {},
	socketCountersTCPDestroySock:   {},
	socketCountersTCPClose:         {},
	socketCountersTCPDisconnect:    {},
	// udp_recvmsg and udpv6_recvmsg without addr_len
	udpRecvMsgNoAddrLenReturn:   {},
	udpv6RecvMsgNoAddrLenReturn: {},
	// Protocol classification
	protocolClassifierEntry:                      {},
	protocolClassifierTLSClient:                  {},
	protocolClassifierTLSServer:                  {},
	protocolClassifierTLSHelloContinuation:       {},
	protocolClassifierTLSServerHelloContinuation: {},
	protocolClassifierTLSClientHelloGroups:       {},
	protocolClassifierQueues:                     {},
	protocolClassifierDBs:                        {},
	protocolClassifierGRPC:                       {},
	protocolClassifierQUIC:                       {},
	// Note: netDevQueueRawTracepoint and netDevQueueTPBTF are NOT in this map — they're added separately
	// in manager.go, and enabled directly in enabledPrograms() to avoid duplicate probe registration.
}

func enableProgram(enabled map[string]struct{}, name string) {
	if _, ok := programs[name]; ok {
		enabled[name] = struct{}{}
	}
}

// ClassificationSupported returns true if protocol classification is supported.
// Note: fentry requires kernel 5.8+ which is well above the 4.11 minimum for
// bpf_skb_load_bytes in socket filters, so no kernel version check is needed.
func ClassificationSupported(c *config.Config) bool {
	if !c.ProtocolClassificationEnabled {
		return false
	}
	return c.CollectTCPv4Conns || c.CollectTCPv6Conns
}

// enabledPrograms returns the programs to attach. With natFromConntrack, the eBPF conntracker's map supplies NAT'd
// connections' packet tuples, so the net_dev_queue raw tracepoint isn't needed. With socketCounters, TCP byte,
// packet and retransmit counts come from the kernel's socket counters, so the TCP send, receive and retransmit
// programs are replaced by the socket-counters iterators.
func enabledPrograms(c *config.Config, isClassificationSupported, natFromConntrack, socketCounters bool) (map[string]struct{}, error) {
	enabled := make(map[string]struct{}, 0)
	kv, err := kernel.HostVersion()
	if err != nil {
		return nil, err
	}

	hasSendPage := util.HasTCPSendPage(kv)

	if c.CollectTCPv4Conns || c.CollectTCPv6Conns {
		n, err := vmlinuxFuncArgCount("tcp_recvmsg")
		if err != nil {
			return nil, fmt.Errorf("%w: could not determine tcp_recvmsg signature: %w", ErrorUnsupported, err)
		}
		tcpRecvMsgProbe, err := selectTCPRecvMsgReturn(n)
		if err != nil {
			return nil, err
		}
		if socketCounters {
			enableProgram(enabled, SocketCountersSyncIter)
			enableProgram(enabled, SocketCountersInitIter)
			enableProgram(enabled, socketCountersTCPConnectReturn)
			enableProgram(enabled, socketCountersTCPDestroySock)
			enableProgram(enabled, socketCountersTCPClose)
			enableProgram(enabled, socketCountersTCPDisconnect)
		} else {
			enableProgram(enabled, tcpClose)
			enableProgram(enabled, tcpDisconnect)
			enableProgram(enabled, tcpSendMsgReturn)
			enableProgram(enabled, tcpRecvMsgProbe)
			enableProgram(enabled, tcpRetransmitRet)
			enableProgram(enabled, tcpReadSockReturn)
			if hasSendPage {
				enableProgram(enabled, tcpSendPageReturn)
			}
		}
		enableProgram(enabled, tcpCloseReturn)
		enableProgram(enabled, tcpConnect)
		enableProgram(enabled, tcpFinishConnect)
		n, err = vmlinuxFuncArgCount("inet_csk_accept")
		if err != nil {
			return nil, fmt.Errorf("%w: could not determine inet_csk_accept signature: %w", ErrorUnsupported, err)
		}
		inetCskAcceptProbe, err := selectInetCskAcceptReturn(n)
		if err != nil {
			return nil, err
		}
		enableProgram(enabled, inetCskAcceptProbe)
		enableProgram(enabled, inetCskListenStop)
		enableProgram(enabled, tcpEnterLoss)
		enableProgram(enabled, tcpEnterRecovery)
		enableProgram(enabled, tcpSendProbe0)
		enableProgram(enabled, tcpDone)

		// Protocol classification probes
		if isClassificationSupported {
			enableProgram(enabled, protocolClassifierEntry)
			enableProgram(enabled, protocolClassifierTLSClient)
			enableProgram(enabled, protocolClassifierTLSServer)
			enableProgram(enabled, protocolClassifierTLSHelloContinuation)
			enableProgram(enabled, protocolClassifierTLSServerHelloContinuation)
			enableProgram(enabled, protocolClassifierTLSClientHelloGroups)
			enableProgram(enabled, protocolClassifierQueues)
			enableProgram(enabled, protocolClassifierDBs)
			enableProgram(enabled, protocolClassifierGRPC)
			if quic.Supported(c) {
				enableProgram(enabled, protocolClassifierQUIC)
			}

			// fentry requires 5.8+ which always supports raw tracepoints (4.17+)
			// Directly insert — not in programs map since manager.go adds them
			if !natFromConntrack {
				if !util.NetDevQueueTPBTFRejected.Load() && netDevQueueTPBTFSupported() {
					enabled[netDevQueueTPBTF] = struct{}{}
				} else {
					enabled[netDevQueueRawTracepoint] = struct{}{}
				}
			}
		}
	}

	if c.CollectUDPv4Conns {
		enableProgram(enabled, udpDestroySock)
		enableProgram(enabled, inetBind)
		enableProgram(enabled, inetBindRet)
		entry, exit, err := selectUDPRecvMsg("udp_recvmsg", "", kv,
			udpRecvMsgVariants{udpRecvMsg, udpRecvMsgReturn},
			udpRecvMsgVariants{udpRecvMsg, udpRecvMsgNoAddrLenReturn},
			udpRecvMsgVariants{udpRecvMsgPre5190, udpRecvMsgPre5190Return})
		if err != nil {
			return nil, err
		}
		enableProgram(enabled, entry)
		enableProgram(enabled, exit)
		enableProgram(enabled, udpSendMsgReturn)
		enableProgram(enabled, udpSendSkb)
	}

	if c.CollectUDPv6Conns {
		enableProgram(enabled, udpv6DestroySock)
		enableProgram(enabled, inet6Bind)
		enableProgram(enabled, inet6BindRet)
		entry, exit, err := selectUDPRecvMsg("udpv6_recvmsg", "ipv6", kv,
			udpRecvMsgVariants{udpv6RecvMsg, udpv6RecvMsgReturn},
			udpRecvMsgVariants{udpv6RecvMsg, udpv6RecvMsgNoAddrLenReturn},
			udpRecvMsgVariants{udpv6RecvMsgPre5190, udpv6RecvMsgPre5190Return})
		if err != nil {
			return nil, err
		}
		enableProgram(enabled, entry)
		enableProgram(enabled, exit)
		enableProgram(enabled, udpv6SendMsgReturn)
		enableProgram(enabled, udpv6SendSkb)
	}

	if c.CollectUDPv4Conns || c.CollectUDPv6Conns {
		if hasSendPage {
			enableProgram(enabled, udpSendPageReturn)
		}
		if err := enableAdvancedUDP(enabled); err != nil {
			return nil, err
		}
	}

	return enabled, nil
}

func enableAdvancedUDP(enabled map[string]struct{}) error {
	missing, err := ksyms.VerifyKernelFuncs("skb_consume_udp", "__skb_free_datagram_locked", "skb_free_datagram_locked")
	if err != nil {
		return fmt.Errorf("error verifying kernel function presence: %s", err)
	}
	if _, miss := missing["skb_consume_udp"]; !miss {
		enableProgram(enabled, skbConsumeUDP)
	} else if _, miss := missing["__skb_free_datagram_locked"]; !miss {
		enableProgram(enabled, __skbFreeDatagramLocked)
	} else if _, miss := missing["skb_free_datagram_locked"]; !miss {
		enableProgram(enabled, skbFreeDatagramLocked)
	} else {
		return errors.New("missing desired UDP receive kernel functions")
	}
	return nil
}

// selectTCPRecvMsgReturn picks the fexit/tcp_recvmsg variant matching the
// kernel's tcp_recvmsg signature, given its parameter count from the kernel BTF.
// Since fexit programs read the return value from the slot after the last
// argument, the declared argument count must match exactly.
//
// The signature is detected from the kernel BTF rather than the kernel version,
// because the removal of addr_len was backported within a version series:
// upstream v7.0 and Ubuntu 7.0.0-28 still have it, while Ubuntu 7.0.0-38 does
// not. A count with no matching variant returns ErrorUnsupported instead of
// guessing: a variant declaring fewer arguments than the kernel would load and
// silently read an argument as the return value.
func selectTCPRecvMsgReturn(paramCount int) (string, error) {
	switch paramCount {
	case 6: // tcp_recvmsg(sk, msg, len, nonblock, flags, addr_len), pre-5.19
		return tcpRecvMsgPre5190Return, nil
	case 5: // tcp_recvmsg(sk, msg, len, flags, addr_len)
		return tcpRecvMsgReturn, nil
	case 4: // tcp_recvmsg(sk, msg, len, flags)
		return tcpRecvMsgNoAddrLenReturn, nil
	default:
		return "", fmt.Errorf("%w: no fexit variant for tcp_recvmsg with %d parameters", ErrorUnsupported, paramCount)
	}
}

// selectInetCskAcceptReturn picks the fexit/inet_csk_accept variant matching the kernel's inet_csk_accept signature,
// given its parameter count from the kernel BTF. The 6.10 signature was backported to older kernels (RHEL 9.6 has it
// on 5.14), so the kernel version can't decide.
func selectInetCskAcceptReturn(paramCount int) (string, error) {
	switch paramCount {
	case 4: // inet_csk_accept(sk, flags, err, kern), pre-6.10
		return inetCskAcceptReturnPre6100, nil
	case 2: // inet_csk_accept(sk, arg)
		return inetCskAcceptReturn, nil
	default:
		return "", fmt.Errorf("%w: no fexit variant for inet_csk_accept with %d parameters", ErrorUnsupported, paramCount)
	}
}

// udpRecvMsgVariants names the fentry and fexit programs for one udp_recvmsg or udpv6_recvmsg signature.
type udpRecvMsgVariants struct {
	entry, exit string
}

// selectUDPRecvMsg picks the udp_recvmsg or udpv6_recvmsg programs matching the kernel's signature, given the
// function's parameter count from the kernel BTF: 5.19 dropped the noblock argument, some later kernels drop
// addr_len, and distributions backport such changes. The fexit program declares exactly the kernel's parameters, so
// that reading the return value (the slot after the last one) stays correct if the exit handler ever needs it. When
// the BTF has no entry for the function (udpv6_recvmsg is in the ipv6 module when IPv6 isn't built in, and module
// BTF is searched too), the kernel version decides, as it did before. Any other lookup failure returns
// ErrorUnsupported rather than deciding by version: it isn't evidence the function is missing, and the version-based
// choice may pick a variant the kernel's signature rejects.
func selectUDPRecvMsg(funcName, moduleName string, kv kernel.Version, current, noAddrLen, pre5190 udpRecvMsgVariants) (string, string, error) {
	n, err := kernelFuncArgCount(funcName, moduleName)
	if err != nil {
		if !errors.Is(err, btf.ErrNotFound) {
			return "", "", fmt.Errorf("%w: could not determine %s signature: %w", ErrorUnsupported, funcName, err)
		}
		log.Debugf("no BTF entry for %s, selecting its programs by kernel version: %s", funcName, err)
		if kv < kernel.VersionCode(5, 19, 0) {
			return pre5190.entry, pre5190.exit, nil
		}
		return current.entry, current.exit, nil
	}
	switch n {
	case 6: // (sk, msg, len, noblock, flags, addr_len), pre-5.19
		return pre5190.entry, pre5190.exit, nil
	case 5: // (sk, msg, len, flags, addr_len)
		return current.entry, current.exit, nil
	case 4: // (sk, msg, len, flags): some kernels drop addr_len from struct proto's recvmsg
		return noAddrLen.entry, noAddrLen.exit, nil
	default:
		return "", "", fmt.Errorf("%w: no fexit variant for %s with %d parameters", ErrorUnsupported, funcName, n)
	}
}

// vmlinuxFuncArgCount returns the parameter count of funcName in the running kernel's vmlinux
// BTF, which the fentry/fexit programs are attached to and verified against. The CO-RE
// KernelTypes is usually the same spec, but it is a configured btf_path when one is set, which
// might not match the running kernel. It is a var for mocking in tests.
var vmlinuxFuncArgCount = func(funcName string) (int, error) {
	spec, err := ddbtf.GetKernelSpec()
	if err != nil {
		return 0, err
	}
	return ddbtf.GetKernelFuncArgCount(spec, funcName)
}

// moduleFuncArgCount returns the parameter count of funcName in the named kernel module's BTF.
// It is a var for mocking in tests.
var moduleFuncArgCount = func(moduleName, funcName string) (int, error) {
	spec, err := ddbtf.Cache().Module(moduleName)
	if err != nil {
		return 0, err
	}
	return ddbtf.GetKernelFuncArgCount(spec, funcName)
}

// kernelFuncArgCount returns the parameter count of funcName in the running kernel's BTF,
// searching the vmlinux spec and then the named kernel module's ("" for none): a function can
// live in a module's BTF (udpv6_recvmsg is in ipv6 when IPv6 isn't built into the kernel,
// CONFIG_IPV6=m), which is what the fentry/fexit programs are attached to and verified against.
// It is a var for mocking in tests.
var kernelFuncArgCount = func(funcName, moduleName string) (int, error) {
	n, err := vmlinuxFuncArgCount(funcName)
	if err == nil || moduleName == "" || !errors.Is(err, btf.ErrNotFound) {
		return n, err
	}
	moduleN, moduleErr := moduleFuncArgCount(moduleName, funcName)
	switch {
	case moduleErr == nil:
		return moduleN, nil
	case errors.Is(moduleErr, btf.ErrNotFound), errors.Is(moduleErr, fs.ErrNotExist):
		// the function is in neither spec, or the module isn't loaded: report the vmlinux
		// ErrNotFound so the caller decides by kernel version, as it did before this
		// lookup existed
		return n, err
	default:
		return 0, moduleErr
	}
}
