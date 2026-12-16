#ifndef __TRACER_MAPS_H
#define __TRACER_MAPS_H

#include "map-defs.h"
#include "bpf_helpers.h"

#include "conn_tuple.h"
#include "conntrack/types.h"
#include "tracer.h"

/* This is a key/value store with the keys being a conn_tuple_t for send & recv calls
 * and the values being conn_stats_ts_t *.
 */
BPF_HASH_MAP(conn_stats, conn_tuple_t, conn_stats_ts_t, 0)

/* This is a key/value store with the keys being a conn_tuple_t
 * and the values being a tcp_stats_t *.
 */
BPF_HASH_MAP(tcp_stats, conn_tuple_t, tcp_stats_t, 0)

/*
 * Hash map to store conn_tuple_t to retransmits. We use a separate map
 * for retransmits from tcp_stats above since we don't normally
 * have the pid in the tcp_retransmit_skb kprobe
*/
BPF_HASH_MAP(tcp_retransmits, conn_tuple_t, __u32, 0)

/* Per-connection event counters for discrete TCP events (RTO timeouts, fast recovery,
 * zero-window probes). Keyed by zero-PID conn_tuple_t because these kprobes fire in
 * kernel context without a reliable userspace PID.
 */
BPF_HASH_MAP(tcp_event_stats, conn_tuple_t, tcp_event_stats_t, 0)

/* Will hold the PIDs initiating TCP connections keyed by socket + tuple. PIDs have a timestamp attached so they can age out */
BPF_HASH_MAP(tcp_ongoing_connect_pid, skp_conn_tuple_t, pid_ts_t, 0)

/* Will hold the tcp/udp close events
 * The keys are the cpu number and the values a perf file descriptor for a perf event
 */
BPF_PERF_EVENT_ARRAY_MAP(conn_close_event, __u32)

/*
 * Map to hold struct sock parameter for tcp_sendmsg calls
 * to be used in kretprobe/tcp_sendmsg
 */
BPF_HASH_MAP(tcp_sendmsg_args, __u64, struct sock *, 1024)

/*
 * Map to hold struct sock parameter for tcp_sendpage calls
 * to be used in kretprobe/tcp_sendpage
 */
BPF_HASH_MAP(tcp_sendpage_args, __u64, struct sock *, 1024)

/*
 * Map to hold struct sock parameter for udp_sendpage calls
 * to be used in kretprobe/udp_sendpage
 */
BPF_HASH_MAP(udp_sendpage_args, __u64, struct sock *, 1024)

/*
 * Map to hold struct sock parameter for tcp_recvmsg/tcp_read_sock calls
 * to be used in kretprobe/tcp_recvmsg/tcp_read_sock
 */
BPF_HASH_MAP(tcp_recvmsg_args, __u64, struct sock *, 0)

/* This map is used to match the kprobe & kretprobe of udp_recvmsg */
/* This is a key/value store with the keys being a pid
 * and the values being a udp_recv_sock_t
 */
BPF_HASH_MAP(udp_recv_sock, __u64, udp_recv_sock_t, 1024)

/* This map is used to match the kprobe & kretprobe of udpv6_recvmsg */
/* This is a key/value store with the keys being a pid
 * and the values being a udp_recv_sock_t
 */
BPF_HASH_MAP(udpv6_recv_sock, __u64, udp_recv_sock_t, 1024)

/* This maps tracks listening TCP ports. Entries are added to the map via tracing the inet_csk_accept syscall.  The
 * key in the map is the network namespace inode together with the port and the value is a flag that
 * indicates if the port is listening or not. When the socket is destroyed (via tcp_v4_destroy_sock), we set the
 * value to be "port closed" to indicate that the port is no longer being listened on.  We leave the data in place
 * for the userspace side to read and clean up
 */
BPF_HASH_MAP(port_bindings, port_binding_t, __u32, 0)

/* This behaves the same as port_bindings, except it tracks UDP ports.
 * Key: a port
 * Value: one of PORT_CLOSED, and PORT_OPEN
 */
BPF_HASH_MAP(udp_port_bindings, port_binding_t, __u32, 0)

/* Similar to pending_sockets this is used for capturing state between the call and return of the bind() system call.
 *
 * Keys: the PID returned by bpf_get_current_pid_tgid()
 * Values: the args of the bind call  being instrumented.
 */
BPF_HASH_MAP(pending_bind, __u64, bind_syscall_args_t, 8192)

/* This map is used for telemetry in kernelspace
 * only key 0 is used
 * value is a telemetry object
 */
BPF_ARRAY_MAP(telemetry, telemetry_t, 1)

/* Similar to pending_sockets this is used for capturing state between the call and return of the tcp_retransmit_skb() system call.
 *
 * Keys: the PID returned by bpf_get_current_pid_tgid() and the CPU, see pending_retransmit_key
 * Values: the args of the tcp_retransmit_skb call being instrumented.
 */
BPF_HASH_MAP(pending_tcp_retransmit_skb, pending_retransmit_key_t, tcp_retransmit_skb_args_t, 8192)

// Used to store ip(6)_make_skb args to be used in the
// corresponding kretprobes
BPF_HASH_MAP(ip_make_skb_args, __u64, ip_make_skb_args_t, 1024)

// Maps a NAT'd socket's connection tuple to the tuple its packets carry, as recorded by tracepoint net/net_dev_queue.
// Some protocols can be classified in a single direction (for example HTTP/2 can be classified only by the first 24
// bytes sent on the handshake), and with NAT the conn tuple we extract from the sk_buff differs from the one we extract
// from the sock object, so the classification stored under the packets' tuple can only be found through this map.
// Key: the socket's own tuple, normalized, without netns and pid.
// Value: the egress packet's tuple after NAT, NOT normalized, so the socket's own end is the source. get_skb_tuple
// normalizes it, and uses whether that flipped it to tell which side of the connection the socket is. Don't normalize
// the value when storing it.
BPF_HASH_MAP(conn_tuple_to_socket_skb_conn_tuple, conn_tuple_t, conn_tuple_t, 0)

// The eBPF conntracker's map of NAT'd connections, original tuple to reply tuple and back. Userspace replaces this
// placeholder with the conntracker's map when it's loaded, and then the net_dev_queue probe isn't attached: a
// socket's packets' tuple is the inverse of the entry for its tuple.
BPF_HASH_MAP(conntrack, conntrack_tuple_t, conntrack_tuple_t, 1)

// Map to hold conn_tuple_t parameter for tcp_close calls
// to be used in kretprobe/tcp_close.
BPF_HASH_MAP(tcp_close_args, __u64, tcp_close_args_t, 1024)

// Map to store extra information about TLS connections like version, cipher, etc.
BPF_HASH_MAP(tls_enhanced_tags, conn_tuple_t, tls_info_wrapper_t, 0)

// ClientHellos whose extensions continue in a later segment. An entry lives until that segment arrives or the
// connection closes.
BPF_HASH_MAP(tls_handshake_continuation, conn_tuple_t, tls_handshake_continuation_t, 1024)

// QUIC Initial datagrams for userspace to decrypt (CLASSIFICATION_QUIC_PROG)
BPF_PERF_EVENT_ARRAY_MAP(quic_initial_events, __u32)

// Per-flow count of QUIC Initial datagrams copied to userspace, keyed like tls_enhanced_tags. Userspace sets its type
// (LRU when the QUIC program loads), since the headers that runtime compilation uses on older kernels lack the LRU type.
BPF_HASH_MAP(quic_flow_budget, conn_tuple_t, quic_flow_budget_t, 4096)

// One entry per protocol (QUIC_RATE_LIMIT_QUIC, QUIC_RATE_LIMIT_DTLS) shared by all CPUs, so traffic concentrated on a
// few CPUs gets the whole limit, and a burst of one protocol doesn't spend the other's
BPF_ARRAY_MAP(quic_rate_limit, quic_rate_limit_t, 2)

// Per protocol (QUIC_RATE_LIMIT_QUIC, QUIC_RATE_LIMIT_DTLS), the datagrams of flows still being copied that weren't,
// because userspace reads only QUIC Initial and Retry packets and DTLS hellos. Read by userspace for telemetry.
// Userspace makes it per CPU when the QUIC program loads: every map in the object is created, kernels before 4.6 can't
// create a per-CPU array, and the headers that runtime compilation uses on them lack the type.
BPF_ARRAY_MAP(quic_skipped, __u64, 2)

// Map to store telemetry for TCP failures [code -> count]
BPF_HASH_MAP(tcp_failure_telemetry, int, __u64, 1024)

#endif
