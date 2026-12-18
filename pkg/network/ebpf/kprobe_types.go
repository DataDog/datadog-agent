// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build ignore

package ebpf

/*
#include "./c/pid_fd.h"
#include "./c/tracer/tracer.h"
#include "./c/tcp_states.h"
#include "./c/prebuilt/offset-guess.h"
#include "./c/protocols/classification/defs.h"
#include "./c/protocols/tls/tls-certs-types.h"

*/
import "C"

type ConnTuple C.conn_tuple_t
type TCPEventStats C.tcp_event_stats_t
type TCPStats C.tcp_stats_t
type ConnStats C.conn_stats_ts_t
type Conn C.conn_t
type SkpConn C.skp_conn_tuple_t
type PidTs C.pid_ts_t
type Telemetry C.telemetry_t
type PortBinding C.port_binding_t
type PIDFD C.pid_fd_t
type UDPRecvSock C.udp_recv_sock_t
type BindSyscallArgs C.bind_syscall_args_t
type ProtocolStack C.protocol_stack_t
type ProtocolStackWrapper C.protocol_stack_wrapper_t
type TLSTags C.tls_info_t
type TLSTagsWrapper C.tls_info_wrapper_t
type TLSHelloResume C.tls_hello_resume_t
type TLSFlightProgress C.tls_flight_progress_t
type TLSHandshakeContinuation C.tls_handshake_continuation_t
type QUICFlowBudget C.quic_flow_budget_t
type QUICInitialEvent C.quic_initial_event_t
type CertItem C.cert_item_t
type CertSerial C.cert_serial_t
type CertDomain C.cert_domain_t
type CertValidity C.cert_validity_t
type CertOID C.cert_oid_t
type CertAlgs C.cert_algs_t
type SSLHandshakeKey C.ssl_handshake_key_t
type SSLHandshakeState C.ssl_handshake_state_t
type CertKeyID C.cert_key_id_t

// udp_recv_sock_t have *sock and *msghdr struct members, we make them opaque here
type _Ctype_struct_sock uint64
type _Ctype_struct_msghdr uint64
type _Ctype_struct_sockaddr uint64

type TCPState uint8

const (
	Established TCPState = C.TCP_ESTABLISHED
	Close       TCPState = C.TCP_CLOSE
)

type ConnFlags uint32

const (
	LInit   ConnFlags = C.CONN_L_INIT
	RInit   ConnFlags = C.CONN_R_INIT
	Assured ConnFlags = C.CONN_ASSURED
)

// CertIDNone in a connection's cert slot means its handshake's leaf couldn't be parsed
const CertIDNone uint64 = C.CERT_ID_NONE

const SizeofConn = C.sizeof_conn_t

// TLSTagsServerFlightWalked is a bit of TLSTagsWrapper.Flags
const TLSTagsServerFlightWalked = C.TLS_TAGS_SERVER_FLIGHT_WALKED

// TLSTagsClientHelloParsed is a bit of TLSTagsWrapper.Flags
const TLSTagsClientHelloParsed = C.TLS_TAGS_CLIENT_HELLO_PARSED

// TLSServerHelloSeenAny is a bit of TLSTagsWrapper.Flags
const TLSServerHelloSeenAny = C.TLS_SERVER_HELLO_SEEN_ANY

// TLSServerHelloSeenFinal is a bit of TLSTagsWrapper.Flags
const TLSServerHelloSeenFinal = C.TLS_SERVER_HELLO_SEEN_FINAL

const SizeofQUICInitialEvent = C.sizeof_quic_initial_event_t

type ClassificationProgram = uint32
type ClassificationTLSProgram = uint32

const (
	ClassificationTLSClient                  ClassificationTLSProgram = C.CLASSIFICATION_TLS_CLIENT_PROG
	ClassificationTLSServer                  ClassificationTLSProgram = C.CLASSIFICATION_TLS_SERVER_PROG
	ClassificationTLSHelloContinuation       ClassificationTLSProgram = C.CLASSIFICATION_TLS_HELLO_CONTINUATION_PROG
	ClassificationTLSServerHelloContinuation ClassificationTLSProgram = C.CLASSIFICATION_TLS_SERVER_HELLO_CONTINUATION_PROG
	ClassificationTLSClientHelloGroups       ClassificationTLSProgram = C.CLASSIFICATION_TLS_CLIENT_HELLO_GROUPS_PROG
	ClassificationTLSServerFlight            ClassificationTLSProgram = C.CLASSIFICATION_TLS_SERVER_FLIGHT_PROG
	ClassificationQUIC                       ClassificationTLSProgram = C.CLASSIFICATION_QUIC_PROG
	ClassificationQueues                     ClassificationProgram    = C.CLASSIFICATION_QUEUES_PROG
	ClassificationDBs                        ClassificationProgram    = C.CLASSIFICATION_DBS_PROG
	ClassificationGRPC                       ClassificationProgram    = C.CLASSIFICATION_GRPC_PROG
)
