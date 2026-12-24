#ifndef __PROTOCOL_CLASSIFICATION_H
#define __PROTOCOL_CLASSIFICATION_H

#include "bpf_builtins.h"
#include "bpf_telemetry.h"
#include "ip.h"
#include "port_range.h"

#include "protocols/amqp/helpers.h"
#include "protocols/classification/classification-context.h"
#include "protocols/classification/common.h"
#include "protocols/classification/defs.h"
#include "protocols/classification/maps.h"
#include "protocols/classification/structs.h"
#include "protocols/classification/stack-helpers.h"
#include "protocols/classification/routing.h"
#include "protocols/grpc/defs.h"
#include "protocols/grpc/helpers.h"
#include "protocols/http/classification-helpers.h"
#include "protocols/http2/helpers.h"
#include "protocols/quic/quic.h"
#include "protocols/kafka/kafka-classification.h"
#include "protocols/mongo/helpers.h"
#include "protocols/mysql/helpers.h"
#include "protocols/redis/helpers.h"
#include "protocols/postgres/helpers.h"
#include "protocols/tls/tls.h"

// Some considerations about multiple protocol classification:
//
// * There are 3 protocol layers: API, Application and Encryption
//
// * Each protocol belongs to a specific layer (a `protocol_t` value encodes both the
// protocol ID itself and the protocol layer it belongs to)
//
// * Once a layer is "known" (for example, the application-layer protocol is
// classified), we only attempt to classify the remaining layers;
//
// * Protocol classification can be sliced/grouped into multiple BPF tail call
// programs (this is what we currently have now, but it is worth noting that in the
// new design all protocols from a given program must belong to the same layer)
//
// * If all 3 layers of a connection are known we don't do anything; In addition to
// that, there is a helper `mark_as_fully_classified` that works as a sort of
// special-case for this. For example, if we're in a socket filter context and we
// have classified a connection as a MySQL (application-level), we can call this
// helper to indicate that no further classification attempts are necessary (there
// won't be any api-level protocols above MySQL and if we were able to determine
// the application-level protocol from a socket filter context, it means we're not
// dealing with encrypted traffic).
// Calling this helper is optional and it works mostly as an optimization;
//
// * The tail-call jumping between different programs is completely abstracted by the
// `classification_next_program` helper. This helper knows how to either select the
// next program from a given layer, or to skip a certain layer if the protocol is
// already known;
//
// So, for example, if we have a connection that doesn't have any classified
// protocols yet calling `classification_next_program multiple` times will result in
// traversing all programs from all layers in the sequence defined in the routing.h
// file.  If, for example, application-layer is known, calling this helper multiple
// times will result in traversing only the api and encryption-layer programs

// updates the the protocol stack and adds the current layer to the routing skip list
static __always_inline void update_protocol_information(classification_context_t *classification_ctx, protocol_stack_t *stack, protocol_t proto) {
    set_protocol(stack, proto);
    classification_ctx->routing_skip_layers |= proto;
}

// Check if the connections is used for gRPC traffic.
static __always_inline void classify_grpc(classification_context_t *classification_ctx, protocol_stack_t *protocol_stack, struct __sk_buff *skb, skb_info_t *skb_info) {
    grpc_status_t status = is_grpc(skb, skb_info);
    if (status == PAYLOAD_UNDETERMINED) {
        return;
    }

    if (status == PAYLOAD_GRPC) {
        update_protocol_information(classification_ctx, protocol_stack, PROTOCOL_GRPC);
    }

    // Whether the traffic is gRPC or not, we can mark the stack as fully
    // classified now.
    mark_as_fully_classified(protocol_stack);
}

// Checks if a given buffer is http, http2, gRPC.
static __always_inline protocol_t classify_applayer_protocols(const char *buf, __u32 size) {
    if (is_http(buf, size)) {
        return PROTOCOL_HTTP;
    }
    if (is_http2(buf, size)) {
        return PROTOCOL_HTTP2;
    }

    return PROTOCOL_UNKNOWN;
}

// Checks if a given buffer is redis, mongo, postgres, or mysql.
static __always_inline protocol_t classify_db_protocols(conn_tuple_t *tup, const char *buf, __u32 size) {
    if (is_redis(buf, size)) {
        return PROTOCOL_REDIS;
    }

    if (is_mongo(tup, buf, size)) {
        return PROTOCOL_MONGO;
    }

    if (is_postgres(buf, size)) {
        return PROTOCOL_POSTGRES;
    }

    if (is_mysql(tup, buf, size)) {
        return PROTOCOL_MYSQL;
    }

    return PROTOCOL_UNKNOWN;
}

// Checks if a given buffer is amqp, and soon - kafka..
static __always_inline protocol_t classify_queue_protocols(struct __sk_buff *skb, skb_info_t *skb_info, const char *buf, __u32 size) {
    if (is_amqp(buf, size)) {
        return PROTOCOL_AMQP;
    }
    if (is_kafka(skb, skb_info, buf, size)) {
        return PROTOCOL_KAFKA;
    }

    return PROTOCOL_UNKNOWN;
}

// A shared implementation for the runtime & prebuilt socket filter that classifies the protocols of the connections.
__maybe_unused static __always_inline void protocol_classifier_entrypoint(struct __sk_buff *skb) {
    skb_info_t skb_info = {0};
    conn_tuple_t skb_tup = {0};
    // The QUIC and TLS tail calls share one call site: each inlined site costs program size.
    __u32 tail_prog = CLASSIFICATION_QUIC_PROG;

    // Exporting the conn tuple from the skb, alongside couple of relevant fields from the skb.
    if (!read_conn_tuple_skb(skb, &skb_info, &skb_tup)) {
        return;
    }

    if (is_payload_empty(&skb_info)) {
        return;
    }

    if (!is_tcp(&skb_tup)) {
        // UDP payloads go to the QUIC program, which matches a QUIC long header and copies a flow's Initials to
        // userspace. It reads the header itself: a check here would cost this program's size (see classification_progs).
        __u64 quic_enabled = 0;
        LOAD_CONSTANT("quic_tls_tags_enabled", quic_enabled);
        if (quic_enabled) {
            goto tail_call;
        }
        return;
    }

    // Normalize the tuple once for all the map lookups and updates below. The helpers that take an unnormalized tuple
    // would each inline their own copy of normalize_tuple, and this program's size is limited (see classification_progs).
    conn_tuple_t normalized_tup = skb_tup;
    // The side that sent this segment: TLS_SIDE_SOURCE, or TLS_SIDE_DESTINATION if the tuple was flipped
    const __u8 tls_sender = 1 << normalize_tuple(&normalized_tup);

    // Snapshot the stack by value so all reads below share this one lookup. Older verifiers (e.g. 4.14) lose track
    // of a nullable map-value pointer that is held live across helper calls; a copy in our own frame has no such issue.
    // Writes still go through __get_or_create_protocol_stack.
    protocol_stack_wrapper_t *stack_entry = __get_protocol_stack_wrapper_if_exists(&normalized_tup);
    const bool stack_exists = stack_entry != NULL;
    protocol_stack_t stack = {0};
    __u8 tls_upgrade_budget = 0;
    __u8 tls_encrypted_sides = 0;
    if (stack_exists) {
        stack = stack_entry->stack;
        tls_upgrade_budget = stack_entry->tls_upgrade_budget;
        tls_encrypted_sides = stack_entry->tls_encrypted_sides;
    }

    const bool encryption_layer_known = is_protocol_layer_known(&stack, LAYER_ENCRYPTION);
    // A fully classified stack has nothing left to classify, but if it is TLS, its handshake records still go through
    // below: a new connection that reuses a leaked entry's tuple must get its own handshake parsed.
    if (is_fully_classified(&stack) && !encryption_layer_known) {
        return;
    }

    protocol_t app_layer_proto = get_protocol_from_stack(&stack, LAYER_APPLICATION);
    // A budget means the application layer was classified on a plaintext exchange that TLS may follow in the same
    // connection (an HTTP CONNECT, a MySQL server greeting).
    const bool app_layer_may_be_tls = app_layer_proto == PROTOCOL_UNKNOWN || app_layer_proto == PROTOCOL_POSTGRES ||
        tls_upgrade_budget > 0;
    tls_record_header_t tls_hdr = {0};
    // The handshake type of the hello that starts a handshake record
    __u8 hello_type = 0;
    bool is_tls_record = false;

    // Parse the TLS record header once, up front, for both checks below (a second inlined copy costs program size).
    if (encryption_layer_known || app_layer_may_be_tls) {
        // On a TLS connection, an application data record is often larger than its segment, which is_tls rejects. Its
        // validated header is enough (read_tls_record_header clears content_type on an invalid version or a length past
        // TLS_MAX_CIPHERTEXT_LENGTH) to send it to the TLS server program, so that its sender is marked encrypted even
        // if it never sends a record that fits.
        is_tls_record = is_tls(skb, skb_info.data_off, skb_info.data_end, &tls_hdr, &hello_type) ||
            (encryption_layer_known && tls_hdr.content_type == TLS_APPLICATION_DATA);
    }

    // Records for the TLS server program once the encryption layer is known: plaintext alerts, and each side's
    // ChangeCipherSpec and first application data records, which tell it that the side's records are encrypted from
    // then on. The server program sets the side's bit in tls_encrypted_sides once it has nothing left to learn from
    // them. Encrypted alerts, such as the close_notify that ends a TLS 1.2 connection, are longer and skipped. The
    // server program checks the other lengths: checks here would cost this program's size (see classification_progs).
    // A segment of a hello or server flight that continues from an earlier one is never one of them, even if its bytes
    // look like a record header.
    const bool tls_continues = stack.flags & FLAG_TLS_CONTINUATION;
    const bool tls_server_record = tls_hdr.content_type != TLS_HANDSHAKE && !tls_continues &&
        (tls_hdr.content_type == TLS_ALERT ? tls_hdr.length == TLS_ALERT_LENGTH : !(tls_encrypted_sides & tls_sender));
    bool continues_tls_hello = false;
    if (encryption_layer_known) {
        // The socket filter can't see past the encryption layer (USM's uprobes classify the inner protocol on
        // decrypted data in a separate program), so the only thing left to do here is extract ClientHello/ServerHello
        // tags. Let those records through and skip everything else, whatever the application layer: a new connection
        // that reuses a leaked connection_protocol entry's tuple must get its own handshake parsed.
        // Plaintext alerts are let through too, to record a peer rejecting the handshake, and so are each side's
        // ChangeCipherSpec and first application data records, after which that side's alerts are encrypted, and the
        // segments of a connection with a ClientHello, ServerHello or server flight that continues in a later segment.
        if (!is_tls_record || (tls_hdr.content_type != TLS_HANDSHAKE && !tls_server_record)) {
            if (!tls_continues) {
                return;
            }
            continues_tls_hello = true;
        }
    } else if (tls_upgrade_budget > 0 && (!is_tls_record || tls_hdr.content_type != TLS_HANDSHAKE)) {
        // The application layer is known and only a TLS handshake is still looked for. The upgrade starts with a
        // ClientHello, so other record types are counted as plaintext: their header alone is too weak a match. Spend
        // one packet of the budget, and stop looking once it runs out. The entry is looked up again because older
        // verifiers lose track of a map-value pointer held across helper calls. There is no atomic for a byte, so a
        // lost decrement can cost a packet. A ClientHello on another CPU can race with the budget running out, so
        // this side re-reads the encryption layer after marking, and the TLS side clears the mark after setting the
        // layer. Without atomics this narrows the race but can't close it: if the re-read runs before the other CPU's
        // store is visible, the mark stays and only the ServerHello tags are lost.
        protocol_stack_wrapper_t *wrapper = bpf_map_lookup_elem(&connection_protocol, &normalized_tup);
        if (wrapper) {
            const __u8 budget = wrapper->tls_upgrade_budget;
            if (budget > 0) {
                wrapper->tls_upgrade_budget = budget - 1;
            }
            if (budget <= 1 && !wrapper->stack.layer_encryption) {
                mark_as_fully_classified(&wrapper->stack);
                // Keep the compiler from reusing the read above.
                barrier();
                if (wrapper->stack.layer_encryption) {
                    unmark_as_fully_classified(&wrapper->stack);
                }
            }
        }
        return;
    }

    // The TLS programs read only the owner, tuple, skb_info and TLS fields of the context. The buffer and the routing
    // cache are filled below, after the TLS records have been sent on, for the plaintext classification programs.
    classification_context_t *classification_ctx = __get_classification_context(skb);
    if (!classification_ctx) {
        return;
    }
    classification_ctx->owner = skb;
    classification_ctx->tuple = skb_tup;
    classification_ctx->skb_info = skb_info;
    // The TLS client and server programs set the encryption layer (see classify_tls_layer), to keep this program
    // within its size budget. Set for every program this one sends the packet to, as any of them may hand it on to one.
    classification_ctx->tls_upgrade_budget = tls_upgrade_budget;
    classification_ctx->tls_layer_known = encryption_layer_known;
    if (continues_tls_hello) {
        tail_prog = CLASSIFICATION_TLS_HELLO_CONTINUATION_PROG;
        goto tail_call;
    }

    if ((app_layer_may_be_tls || encryption_layer_known) && is_tls_record) {
        // The packet is a TLS record, so trigger tail calls to extract metadata from the payload. Those programs
        // create the tags entry, to keep this program within its size budget. is_tls accepts a handshake record only
        // if it starts with a ClientHello or a ServerHello, and sets hello_type only for one.
        // The other records go to the server program: once the encryption layer is known, only those it needs get
        // here (see tls_server_record). On the record that classifies the connection as TLS, the header of a TLS 1.0 or
        // 1.1 application data record shows the version, which the server program checks for, to keep this program
        // within its size budget (see TestProtocolClassifierEntrySize).
        tail_prog = hello_type == TLS_HANDSHAKE_CLIENT_HELLO ? CLASSIFICATION_TLS_CLIENT_PROG :
                                                               CLASSIFICATION_TLS_SERVER_PROG;
        goto tail_call;
    }

    // If we have already classified the encryption layer, we can skip the rest of the classification
    if (encryption_layer_known) {
        return;
    }

    __init_buffer(skb, &skb_info, &classification_ctx->buffer);
    // Load information that will be later on used to route tail-calls
    if (stack_exists) {
        init_routing_cache(classification_ctx, &stack);
    } else {
        init_routing_cache(classification_ctx, NULL);
    }

    const char *buffer = &(classification_ctx->buffer.data[0]);

    if (app_layer_proto != PROTOCOL_UNKNOWN && app_layer_proto != PROTOCOL_HTTP2) {
        goto next_program;
    }

    bool http_connect = false;
    if (app_layer_proto == PROTOCOL_UNKNOWN) {
        app_layer_proto =  classify_applayer_protocols(buffer, classification_ctx->buffer.size);
        if (app_layer_proto == PROTOCOL_UNKNOWN && is_http_connect(buffer, classification_ctx->buffer.size)) {
            app_layer_proto = PROTOCOL_HTTP;
            http_connect = true;
        }
    }

    if (app_layer_proto != PROTOCOL_UNKNOWN) {
        protocol_stack_wrapper_t *wrapper = __get_or_create_protocol_stack_wrapper(&normalized_tup);
        if (!wrapper) {
            return;
        }
        update_protocol_information(classification_ctx, &wrapper->stack, app_layer_proto);

        if (app_layer_proto == PROTOCOL_HTTP2) {
            // If we found HTTP2, then we try to classify its content.
            goto next_program;
        }

        if (http_connect) {
            // Once the proxy accepts the CONNECT, the client usually runs a TLS handshake through the tunnel.
            wrapper->tls_upgrade_budget = TLS_UPGRADE_BUDGET;
        } else {
            mark_as_fully_classified(&wrapper->stack);
        }
        return;
    }

 next_program:
    classification_next_program(skb, classification_ctx);
    return;

 tail_call:
    bpf_tail_call_compat(skb, &classification_progs, tail_prog);
}

// A ClientHello with a post-quantum key share is often longer than a segment, and so can be a ServerHello: its
// X25519MLKEM768 share is 1,120 bytes, and BoringSSL and rustls put key_share before supported_versions. When the
// extensions continue in the next segment before supported_versions has been read, the parse resumes there: at the
// next extension header, skipping the extension data in between, or in an extension header, supported_versions list,
// selected_version or ServerHello key_share group that the boundary splits, carrying the few bytes read so far. A
// ClientHello whose supported_versions was parsed also resumes, for supported_groups only, if it hasn't found it yet.
// The state is keyed by the normalized tuple, and FLAG_TLS_CONTINUATION lets the connection's next segments reach
// protocol_classifier_entrypoint_tls_hello_continuation, which hands those of a ServerHello to
// protocol_classifier_entrypoint_tls_server_hello_continuation, and those of a server flight to
// protocol_classifier_entrypoint_tls_server_flight.
#define TLS_HELLO_MAX_CONTINUATION_SEGMENTS 3

__maybe_unused static __always_inline void clear_tls_continuation(conn_tuple_t *normalized_tup) {
    bpf_map_delete_elem(&tls_handshake_continuation, normalized_tup);
    protocol_stack_t *stack = __get_protocol_stack_if_exists(normalized_tup);
    if (stack) {
        stack->flags &= ~(FLAG_TLS_CONTINUATION);
    }
}

// end_tls_hello_continuation counts the outcome of a continued hello and drops its state.
__maybe_unused static __always_inline void end_tls_hello_continuation(conn_tuple_t *normalized_tup, tls_hello_status_t status) {
    count_tls_hello_status(status);
    clear_tls_continuation(normalized_tup);
}

// set_tls_version_from_record records the version that the header of a TLS 1.0 or 1.1 application data record shows,
// unless a hello already set one. This tags a connection whose handshake predates system-probe: the record that first
// classifies it as TLS is application data. Such a connection is never fully classified (that needs gRPC, which needs
// TLS 1.2 or later), so the stats merge in update_protocol_classification_information still picks the version up.
__maybe_unused static __always_inline void set_tls_version_from_record(conn_tuple_t *normalized_tup, __u16 version) {
    tls_info_t *tags = __get_or_create_tls_enhanced_tags(normalized_tup);
    if (tags && tags->chosen_version == 0) {
        tags->chosen_version = version;
    }
}

// end_tls_hello_continuation_truncated ends a continued hello as truncated. With publish_group, set for the first
// ServerHello of a handshake, a group read in an earlier continuation segment is published, as the first segment
// publishes one it read, unless another handshake's ServerHello, told by its cipher suite, has reached the tags entry
// since.
__maybe_unused static __always_inline void end_tls_hello_continuation_truncated(conn_tuple_t *normalized_tup, __u16 key_exchange_group, __u16 cipher_suite, bool publish_group) {
    if (publish_group && key_exchange_group != 0) {
        tls_info_t *tags = __get_tls_enhanced_tags(normalized_tup);
        if (tags && tags->cipher_suite == cipher_suite) {
            tags->key_exchange_group = key_exchange_group;
        }
    }
    end_tls_hello_continuation(normalized_tup, TLS_HELLO_TRUNCATED);
}

// classify_tls_layer classifies the connection of a TLS record that the entry program sent to the TLS client or server
// program as TLS, before the program parses the record. It returns false if the connection_protocol entry can't be
// created, and the record is then left alone. The entry program's snapshot of the stack decides what to do: a known
// encryption layer is TLS, the only one, so there is nothing to set unless an upgrade budget is still open.
__maybe_unused static __always_inline bool classify_tls_layer(classification_context_t *classification_ctx, conn_tuple_t *normalized_tup) {
    const __u8 tls_upgrade_budget = classification_ctx->tls_upgrade_budget;
    if (classification_ctx->tls_layer_known && tls_upgrade_budget == 0) {
        return true;
    }
    protocol_stack_t *protocol_stack = __get_or_create_protocol_stack(normalized_tup);
    if (!protocol_stack) {
        return false;
    }
    // The routing cache isn't updated: the TLS programs don't route.
    set_protocol(protocol_stack, PROTOCOL_TLS);
    if (tls_upgrade_budget > 0) {
        // The budget may have run out on another CPU since the snapshot; keep the entry open for the ServerHello.
        // The barrier keeps the compiler from moving this before the layer is set.
        barrier();
        unmark_as_fully_classified(protocol_stack);
    }
    return true;
}

// save_tls_hello_segment parses the ClientHello or ServerHello that starts the segment, and saves where its parse
// resumes if it continues in the next segment. For a ClientHello, it first classifies the connection as TLS (see
// classify_tls_layer): the TLS server program does so itself. groups is where the supported_groups of a ClientHello
// is. status is set to the outcome of a hello parsed in this segment, or TLS_HELLO_TRUNCATED for one that continues,
// and bounds to where the hello and its record end. It returns true if the continuation program must walk the rest of
// this segment, for the supported_groups of a ClientHello whose supported_versions was parsed.
__maybe_unused static __always_inline bool save_tls_hello_segment(struct __sk_buff *skb, bool is_client_hello, tls_extension_t *groups, tls_hello_bounds_t *bounds, tls_hello_status_t *status) {
    *status = TLS_HELLO_MALFORMED;
    classification_context_t *classification_ctx = classification_context(skb);
    if (!classification_ctx) {
        return false;
    }
    conn_tuple_t normalized_tup = classification_ctx->tuple;
    normalize_tuple(&normalized_tup);
    if (is_client_hello && !classify_tls_layer(classification_ctx, &normalized_tup)) {
        return false;
    }
    tls_info_wrapper_t* tls_info = __get_or_create_tls_enhanced_tags_wrapper(&normalized_tup);
    if (!tls_info) {
        return false;
    }
    const __u32 previous_random = tls_info->client_random;
    skb_info_t skb_info = classification_ctx->skb_info;
    __u16 sport = classification_ctx->tuple.sport;
    // Zeroed as a whole: old verifiers reject padding left uninitialized in a map value on the stack.
    tls_handshake_continuation_t pending;
    bpf_memset(&pending, 0, sizeof(pending));
    pending.started = bpf_ktime_get_ns();
    pending.expected_seq = skb_info.tcp_seq + (skb_info.data_end - skb_info.data_off);
    pending.sport = sport;
    pending.start_seq = skb_info.tcp_seq;
    // Where this segment ends, which the copy checks below compare with the pending hello
    __u32 segment_end = pending.expected_seq;
    pending.first_end_seq = segment_end;
    *status = parse_tls_hello(skb, skb_info.data_off, skb_info.data_end, tls_info, is_client_hello, groups, &pending.resume, bounds);
    if (is_client_hello && tls_info->client_random != previous_random) {
        // A new handshake, whose tags parse_tls_hello cleared: clear the sides that the entry program stops sending to
        // the server program with them, which a new connection on a reused tuple would otherwise inherit.
        protocol_stack_wrapper_t *stack_wrapper = __get_protocol_stack_wrapper_if_exists(&normalized_tup);
        if (stack_wrapper) {
            stack_wrapper->tls_encrypted_sides = 0;
        }
    }
    if (pending.resume.mode != TLS_HELLO_RESUME_NONE) {
        *status = TLS_HELLO_TRUNCATED;
    }

    // ClientHellos and ServerHellos share the entry of the normalized tuple. A server answers once it has the whole
    // ClientHello, so a ClientHello still pending when the ServerHello continues lost its next segments (they didn't
    // reach the continuation program): it ends as truncated, and the ServerHello takes the entry. A ClientHello never
    // replaces the peer's pending ServerHello, and ends as truncated instead.
    // A segment from the same sender that starts within the pending hello's bytes, before where its parse has reached,
    // is a copy of them: a retransmit, or the second view of a loopback packet. The first copy marked the ServerHello as
    // seen, so a copy is parsed as a later one, and a copy that replaces the pending hello keeps whether it publishes.
    // - A copy of the first segment, or a shorter one the sender re-segmented, replaces the pending hello only while
    //   its parse hasn't moved past the first segment; otherwise the next segments continue where the parse is.
    // - Any other copy that ends where the parse has reached, or before, leaves the pending hello alone.
    // - A copy that ends past it, such as a retransmit merged with the next segment, replaces it.
    // Any other segment from the same sender starts a new hello, which replaces the pending one. A replacement that ends
    // in this segment drops the pending hello instead. A server flight walk left on the tuple isn't a pending hello: a
    // new hello that continues replaces it, as it starts a new handshake.
    tls_handshake_continuation_t *existing = bpf_map_lookup_elem(&tls_handshake_continuation, &normalized_tup);
    if (existing) {
        // Copied before any helper call, which older verifiers mishandle with a map value pointer held across it
        __u8 existing_kind = existing->kind;
        __u16 existing_sport = existing->sport;
        __u32 existing_start = existing->start_seq;
        __u32 existing_first_end = existing->first_end_seq;
        __u32 existing_seq = existing->expected_seq;
        __u8 existing_publish = existing->resume.publish;
        if (existing_kind != TLS_CONTINUATION_HELLO) {
            // A server flight walk
        } else if (existing_sport == sport) {
            bool copy = (__s32)(skb_info.tcp_seq - existing_start) >= 0 && (__s32)(skb_info.tcp_seq - existing_seq) < 0;
            if (copy) {
                bool ignore;
                if (skb_info.tcp_seq == existing_start && (__s32)(segment_end - existing_first_end) <= 0) {
                    ignore = existing_seq != existing_first_end;
                } else {
                    ignore = (__s32)(segment_end - existing_seq) <= 0;
                }
                if (ignore) {
                    *status = TLS_HELLO_TRUNCATED;
                    return false;
                }
            }
            if (pending.resume.mode == TLS_HELLO_RESUME_NONE) {
                clear_tls_continuation(&normalized_tup);
                return false;
            }
            if (copy) {
                pending.resume.publish = existing_publish;
            }
        } else if (pending.resume.mode != TLS_HELLO_RESUME_NONE) {
            increment_telemetry_count(tls_hello_truncated);
            if (is_client_hello) {
                return false;
            }
        }
    }
    if (pending.resume.mode == TLS_HELLO_RESUME_NONE) {
        return false;
    }
    bool walk_again = is_client_hello && pending.resume.groups_only;
    if (walk_again) {
        // The walk goes on from where it stopped in this segment, so the offsets count from its start.
        pending.resume.skip -= skb_info.data_off;
        pending.resume.remaining -= skb_info.data_off;
        pending.expected_seq = skb_info.tcp_seq;
        // The run that walks the rest of this segment doesn't count as a continuation segment.
        pending.segments--;
    }
    if (bpf_map_update_elem(&tls_handshake_continuation, &normalized_tup, &pending, BPF_ANY) < 0) {
        increment_telemetry_count(tls_continuation_insert_failed);
        increment_telemetry_count(tls_hello_truncated);
        return false;
    }
    protocol_stack_t *stack = __get_protocol_stack_if_exists(&normalized_tup);
    if (!stack) {
        bpf_map_delete_elem(&tls_handshake_continuation, &normalized_tup);
        increment_telemetry_count(tls_hello_truncated);
        return false;
    }
    stack->flags |= FLAG_TLS_CONTINUATION;
    return walk_again;
}

// parse_tls_hello_segment parses the ClientHello that starts the segment, then tail calls the program that walks the
// rest of the segment for its supported_groups, or the one that reads them. Doing either here would take the verifier
// past its limit on 4.x kernels.
__maybe_unused static __always_inline void parse_tls_hello_segment(struct __sk_buff *skb) {
    tls_extension_t groups = {0};
    tls_hello_bounds_t bounds = {0};
    tls_hello_status_t status;
    if (save_tls_hello_segment(skb, true, &groups, &bounds, &status)) {
        bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_HELLO_CONTINUATION_PROG);
        return;
    }
    if (groups.end == 0) {
        return;
    }
    classification_context_t *classification_ctx = classification_context(skb);
    if (!classification_ctx) {
        return;
    }
    classification_ctx->tls_groups_start = groups.start;
    classification_ctx->tls_groups_end = groups.end;
    bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_CLIENT_HELLO_GROUPS_PROG);
}

__maybe_unused static __always_inline void protocol_classifier_entrypoint_tls_handshake_client(struct __sk_buff *skb) {
    parse_tls_hello_segment(skb);
}

// resume_tls_hello resumes the extension walk of a ClientHello, or of a ServerHello if is_client_hello is false, in the
// segment from the same sender that follows it. Retransmits of earlier data are ignored. A missing segment, or more
// than TLS_HELLO_MAX_CONTINUATION_SEGMENTS, ends the parse as truncated. Each hello type has its own program, so that
// is_client_hello is a constant: one program walking both types would be close to the 4,096-instruction limit of
// kernels before 5.2. The entry program tail calls the ClientHello one, which tail calls the ServerHello one, or the
// one that reads a ClientHello supported_groups found in the segment.
__maybe_unused static __always_inline void resume_tls_hello(struct __sk_buff *skb, bool is_client_hello) {
    classification_context_t *classification_ctx = classification_context(skb);
    if (!classification_ctx) {
        return;
    }
    conn_tuple_t normalized_tup = classification_ctx->tuple;
    normalize_tuple(&normalized_tup);
    // Copied so that no map value pointer is held across the helper calls below, which older verifiers mishandle.
    tls_handshake_continuation_t pending = {0};
    tls_handshake_continuation_t *entry = bpf_map_lookup_elem(&tls_handshake_continuation, &normalized_tup);
    if (!entry) {
        // Deleted when the connection closed
        clear_tls_continuation(&normalized_tup);
        return;
    }
    pending = *entry;
    if (pending.sport != classification_ctx->tuple.sport) {
        // A segment from the peer. The entry program sent it here only because something continues: its alerts,
        // ChangeCipherSpec and application data records go to the TLS server program, as when nothing does.
        bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_SERVER_PROG);
        return;
    }
    if (pending.kind == TLS_CONTINUATION_SERVER_FLIGHT) {
        classification_ctx->tls_flight_reentries = 0;
        bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_SERVER_FLIGHT_PROG);
        return;
    }
    bool server_hello = !is_client_hello;
    if (pending.resume.server_hello != server_hello) {
        if (is_client_hello) {
            bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_SERVER_HELLO_CONTINUATION_PROG);
        }
        return;
    }

    skb_info_t skb_info = classification_ctx->skb_info;
    __s32 seq_delta = (__s32)(skb_info.tcp_seq - pending.expected_seq);
    if (seq_delta < 0) {
        return;
    }
    pending.segments++;
    if (seq_delta > 0 || pending.segments > TLS_HELLO_MAX_CONTINUATION_SEGMENTS) {
        end_tls_hello_continuation_truncated(&normalized_tup, pending.resume.key_exchange_group, pending.resume.cipher_suite, server_hello && pending.resume.publish);
        return;
    }

    __u32 data_off = skb_info.data_off;
    __u32 data_end = skb_info.data_end;
    __u32 payload_length = data_end - data_off;
    tls_hello_resume_t resume = pending.resume;
    __u32 extensions_end = data_off + resume.remaining;
    // Where the extension walk resumes, unless the parse resumes in supported_versions
    __u32 walk_offset = data_off + resume.skip;
    bool in_versions = resume.mode == TLS_HELLO_RESUME_SUPPORTED_VERSIONS;
    __u32 versions_offset = data_off;
    tls_versions_progress_t progress = {
        .end = data_off + resume.versions_end,
        .need_length = resume.versions_need_length,
        .versions_read = resume.versions_read,
        .has_carry = resume.versions_has_carry,
        .carry = resume.versions_carry,
    };
    // A ClientHello supported_groups found in this segment
    tls_extension_t groups = {0};

    if (resume.mode == TLS_HELLO_RESUME_EXTENSION_HEADER) {
        // The rest of the header starts the segment
        __u8 header[MIN_EXTENSION_HEADER_LENGTH] = {0};
        __u32 header_length = resume.header_length;
        header[0] = resume.header[0];
        header[1] = resume.header[1];
        header[2] = resume.header[2];
        __u32 header_read = header_length;
        #pragma unroll(MIN_EXTENSION_HEADER_LENGTH)
        for (int i = 1; i < MIN_EXTENSION_HEADER_LENGTH; i++) {
            if (i < header_length) {
                continue;
            }
            if (data_off + i - header_length >= data_end) {
                break;
            }
            if (bpf_skb_load_bytes(skb, data_off + i - header_length, &header[i], 1) < 0) {
                end_tls_hello_continuation_truncated(&normalized_tup, resume.key_exchange_group, resume.cipher_suite, server_hello && resume.publish);
                return;
            }
            header_read = i + 1;
        }
        if (header_read < MIN_EXTENSION_HEADER_LENGTH) {
            // The header continues in the next segment too
            if (extensions_end <= data_end) {
                end_tls_hello_continuation(&normalized_tup, TLS_HELLO_MALFORMED);
                return;
            }
            pending.expected_seq += payload_length;
            pending.resume.remaining = extensions_end - data_end;
            pending.resume.header_length = header_read;
            pending.resume.header[0] = header[0];
            pending.resume.header[1] = header[1];
            pending.resume.header[2] = header[2];
            bpf_map_update_elem(&tls_handshake_continuation, &normalized_tup, &pending, BPF_EXIST);
            return;
        }
        __u16 extension_type = (__u16)header[0] << 8 | header[1];
        __u32 extension_start = data_off + MIN_EXTENSION_HEADER_LENGTH - header_length;
        __u32 extension_end = extension_start + ((__u16)header[2] << 8 | header[3]);
        if (extension_end > extensions_end) {
            end_tls_hello_continuation(&normalized_tup, TLS_HELLO_MALFORMED);
            return;
        }
        if (extension_type == SUPPORTED_VERSIONS_EXTENSION) {
            // As in parse_supported_versions_extension
            in_versions = true;
            versions_offset = extension_start;
            progress.end = server_hello ? extension_start + PROTOCOL_VERSION_LENGTH : extension_end;
            progress.need_length = !server_hello;
            if (progress.end > extension_end) {
                end_tls_hello_continuation(&normalized_tup, TLS_HELLO_MALFORMED);
                return;
            }
        } else {
            if (is_client_hello && extension_type == SUPPORTED_GROUPS_EXTENSION) {
                groups.start = extension_start;
                groups.end = extension_end;
            }
            if (server_hello && extension_type == KEY_SHARE_EXTENSION) {
                // A ServerHello key_share whose header the boundary splits: its group follows the header.
                __u16 group = 0;
                if (extension_start + NAMED_GROUP_LENGTH > extension_end) {
                    end_tls_hello_continuation(&normalized_tup, TLS_HELLO_MALFORMED);
                    return;
                }
                if (extension_start + NAMED_GROUP_LENGTH <= data_end &&
                    bpf_skb_load_bytes(skb, extension_start, &group, NAMED_GROUP_LENGTH) == 0) {
                    resume.key_exchange_group = bpf_ntohs(group);
                    pending.resume.key_exchange_group = resume.key_exchange_group;
                }
            }
            walk_offset = extension_end;
        }
    } else if (server_hello && resume.mode == TLS_HELLO_RESUME_KEY_SHARE_GROUP) {
        // The rest of the ServerHello key_share group starts the segment, and the walk goes on after key_share.
        __u8 group[NAMED_GROUP_LENGTH] = {0};
        long err = -1;
        if (resume.header_length == 1) {
            group[0] = resume.header[0];
            if (data_off + 1 <= data_end) {
                err = bpf_skb_load_bytes(skb, data_off, &group[1], 1);
            }
        } else if (data_off + NAMED_GROUP_LENGTH <= data_end) {
            err = bpf_skb_load_bytes(skb, data_off, group, NAMED_GROUP_LENGTH);
        }
        if (err == 0) {
            resume.key_exchange_group = (__u16)group[0] << 8 | group[1];
            pending.resume.key_exchange_group = resume.key_exchange_group;
        }
    }

    if (!in_versions && walk_offset >= data_end && walk_offset < extensions_end) {
        // The rest of the segment is extension data, and more extensions follow. A walk that reached the end of the
        // extensions is finished below. A supported_groups whose split header was completed here is read, which
        // ends a walk for supported_groups only.
        bool groups_here = is_client_hello && groups.end != 0;
        if (groups_here) {
            classification_ctx->tls_groups_start = groups.start;
            classification_ctx->tls_groups_end = groups.end;
        }
        if (groups_here && resume.groups_only) {
            end_tls_hello_continuation(&normalized_tup, TLS_HELLO_PARSED);
        } else {
            pending.expected_seq += payload_length;
            pending.resume.mode = TLS_HELLO_RESUME_EXTENSIONS;
            pending.resume.skip = walk_offset - data_end;
            pending.resume.remaining = extensions_end - data_end;
            pending.resume.groups_seen |= groups_here;
            bpf_map_update_elem(&tls_handshake_continuation, &normalized_tup, &pending, BPF_EXIST);
        }
        if (groups_here) {
            bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_CLIENT_HELLO_GROUPS_PROG);
        }
        return;
    }

    tls_info_t found = {0};
    found.offered_versions = resume.offered_versions;
    found.key_exchange_group = resume.key_exchange_group;
    bool supported_versions_found = in_versions;
    tls_hello_resume_t next = {0};
    tls_hello_status_t status;
    // The walk for supported_groups goes on in this segment, in another run of this program
    bool walk_again = false;
    if (in_versions) {
        status = parse_offered_versions(skb, versions_offset, data_end, &found, &progress, tls_max_versions(is_client_hello));
        if (status == TLS_HELLO_TRUNCATED) {
            tls_hello_resume_versions(&progress, data_end, &found, &next);
            next.remaining = extensions_end - data_end;
            next.groups_seen = resume.groups_seen;
        } else if (is_client_hello && status == TLS_HELLO_PARSED && !resume.groups_seen && progress.end < extensions_end) {
            // supported_groups can come after supported_versions. The walk resumes after the list, which fills the
            // extension, for supported_groups only. Walking here too would take this program past the instruction
            // limit of kernels before 5.2, so a list that ends in this segment is walked in another run of it.
            __u32 next_start = data_end;
            if (progress.end < data_end) {
                next_start = data_off;
                walk_again = true;
            }
            next.mode = TLS_HELLO_RESUME_EXTENSIONS;
            next.groups_only = 1;
            next.skip = progress.end - next_start;
            next.remaining = extensions_end - next_start;
        }
    } else {
        status = parse_tls_extensions(skb, walk_offset, extensions_end, data_end, &found, &supported_versions_found, is_client_hello, !resume.groups_seen, false, &groups, &next);
    }
    // Like those of a first segment, the groups are published once read, unless the hello is malformed. They are read
    // in their own program, as reading them here too would take this one past the instruction limit of kernels
    // before 5.2. Their offsets are passed in the classification context, written before the helper calls below.
    bool read_groups = is_client_hello && groups.end != 0 && status != TLS_HELLO_MALFORMED;
    if (read_groups) {
        classification_ctx->tls_groups_start = groups.start;
        classification_ctx->tls_groups_end = groups.end;
    }
    if (is_client_hello && resume.groups_only) {
        // supported_versions was parsed in an earlier segment, which published the versions. The walk goes on until it
        // finds supported_groups.
        if (groups.end != 0 || next.mode == TLS_HELLO_RESUME_NONE) {
            next.mode = TLS_HELLO_RESUME_NONE;
            if (status == TLS_HELLO_TRUNCATED) {
                status = TLS_HELLO_PARSED;
            }
        }
        next.groups_only = 1;
    }
    // The versions are published once supported_versions is parsed, or the walk ends without it. A ClientHello whose
    // walk goes on for supported_groups only has its versions published now.
    bool publish_versions = next.mode == TLS_HELLO_RESUME_NONE || (next.groups_only && !resume.groups_only);

    // As in parse_client_hello and parse_server_hello_version: the walk only reaches the extensions of a hello whose
    // legacy version is TLS 1.2, and a ServerHello can only select TLS 1.3.
    if (server_hello && status == TLS_HELLO_PARSED && supported_versions_found && found.chosen_version != TLS_VERSION13) {
        status = TLS_HELLO_MALFORMED;
    }
    bool partial_versions = status == TLS_HELLO_EXTENSION_LIMIT && supported_versions_found;
    tls_info_t *tags = NULL;
    if (publish_versions && status != TLS_HELLO_MALFORMED && (!server_hello || resume.publish)) {
        tags = __get_tls_enhanced_tags(&normalized_tup);
    }
    if (tags && server_hello) {
        // The first segment published the cipher suite, and the group if key_share was in it. A group read in a
        // later segment was carried until now. A later ServerHello of the handshake publishes nothing here (see
        // tls_hello_resume_t.publish). Another handshake's ServerHello, told by its cipher suite, can have reached the
        // tags entry since the first segment: as in parse_server_hello, this one's tags then replace its together,
        // rather than add a version to its cipher suite.
        if (tags->cipher_suite != resume.cipher_suite) {
            tags->cipher_suite = resume.cipher_suite;
            tags->chosen_version = 0;
            tags->key_exchange_group = 0;
            tags->dhe_prime_size = 0;
            tags->alert_description = 0;
        }
        if (found.key_exchange_group != 0) {
            tags->key_exchange_group = found.key_exchange_group;
        }
        if (status == TLS_HELLO_PARSED) {
            tags->chosen_version = supported_versions_found ? found.chosen_version : TLS_VERSION12;
        }
    } else if (tags && !resume.groups_only && (status == TLS_HELLO_PARSED || partial_versions)) {
        if (!supported_versions_found) {
            set_tls_offered_version(&found, TLS_VERSION12);
        }
        tags->offered_versions |= found.offered_versions;
    }

    if (next.mode != TLS_HELLO_RESUME_NONE) {
        if (walk_again) {
            // The run that walks the rest of this segment doesn't count as another segment.
            pending.segments--;
        } else {
            pending.expected_seq += payload_length;
        }
        next.server_hello = server_hello;
        next.publish = resume.publish;
        next.key_exchange_group = found.key_exchange_group;
        next.cipher_suite = resume.cipher_suite;
        pending.resume = next;
        bpf_map_update_elem(&tls_handshake_continuation, &normalized_tup, &pending, BPF_EXIST);
    } else {
        end_tls_hello_continuation(&normalized_tup, status);
    }

    if (walk_again) {
        bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_HELLO_CONTINUATION_PROG);
    }
    if (read_groups) {
        bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_CLIENT_HELLO_GROUPS_PROG);
    }
}

// read_tls_client_hello_groups reads the supported_groups extension of a ClientHello that parse_tls_hello_segment or
// resume_tls_hello found in the segment, and publishes its post-quantum groups.
__maybe_unused static __always_inline void read_tls_client_hello_groups(struct __sk_buff *skb) {
    classification_context_t *classification_ctx = classification_context(skb);
    if (!classification_ctx) {
        return;
    }
    __u32 start = classification_ctx->tls_groups_start;
    __u32 end = classification_ctx->tls_groups_end;
    __u32 data_end = classification_ctx->skb_info.data_end;
    conn_tuple_t normalized_tup = classification_ctx->tuple;
    normalize_tuple(&normalized_tup);

    tls_info_t found = {0};
    parse_supported_groups_extension(skb, start, end, data_end, &found);
    if (found.offered_pq_groups == 0) {
        return;
    }
    tls_info_t *tags = __get_tls_enhanced_tags(&normalized_tup);
    if (tags) {
        tags->offered_pq_groups |= found.offered_pq_groups;
    }
}

// end_tls_server_flight counts the outcome of a server flight walk and drops its state.
__maybe_unused static __always_inline void end_tls_server_flight(conn_tuple_t *normalized_tup, tls_flight_status_t status) {
    switch (status) {
    case TLS_FLIGHT_PARSED:
        increment_telemetry_count(tls_ske_parsed);
        break;
    case TLS_FLIGHT_ABSENT:
        increment_telemetry_count(tls_ske_absent);
        break;
    case TLS_FLIGHT_TRUNCATED:
        increment_telemetry_count(tls_ske_truncated);
        break;
    case TLS_FLIGHT_LIMIT:
        increment_telemetry_count(tls_ske_limit);
        break;
    case TLS_FLIGHT_MALFORMED:
        increment_telemetry_count(tls_ske_malformed);
        break;
    default:
        break;
    }
    clear_tls_continuation(normalized_tup);
}

// end_stale_tls_server_flight drops a server flight walk that a ServerHello starting no walk finds: it is from an
// earlier connection on the tuple, and would otherwise take this connection's server records until the cleaner runs.
__maybe_unused static __always_inline void end_stale_tls_server_flight(conn_tuple_t *normalized_tup) {
    tls_handshake_continuation_t *existing = bpf_map_lookup_elem(&tls_handshake_continuation, normalized_tup);
    if (existing && existing->kind == TLS_CONTINUATION_SERVER_FLIGHT) {
        increment_telemetry_count(tls_ske_truncated);
        clear_tls_continuation(normalized_tup);
    }
}

// start_tls_server_flight starts the walk of a TLS 1.0 to 1.2 server flight from the end of its ServerHello to the
// ServerKeyExchange, in this segment if the flight goes on in it.
__maybe_unused static __always_inline void start_tls_server_flight(struct __sk_buff *skb, classification_context_t *classification_ctx, conn_tuple_t *normalized_tup, tls_hello_bounds_t *bounds, __u8 key_exchange) {
    // An entry left here is replaced: a server flight walk from an earlier connection on the tuple, since copies of
    // this ServerHello don't get here, a ClientHello whose rest was missed, since the server answered, or this
    // ServerHello, pending from an earlier copy.
    tls_handshake_continuation_t *existing = bpf_map_lookup_elem(&tls_handshake_continuation, normalized_tup);
    if (existing && existing->kind == TLS_CONTINUATION_HELLO && existing->sport != classification_ctx->tuple.sport) {
        count_tls_hello_status(TLS_HELLO_TRUNCATED);
    }

    skb_info_t skb_info = classification_ctx->skb_info;
    bool walk_now = bounds->hello_end < skb_info.data_end;
    // Zeroed as a whole: old verifiers reject padding left uninitialized in a map value on the stack.
    tls_handshake_continuation_t pending;
    bpf_memset(&pending, 0, sizeof(pending));
    pending.started = bpf_ktime_get_ns();
    pending.expected_seq = skb_info.tcp_seq + (bounds->hello_end - skb_info.data_off);
    pending.sport = classification_ctx->tuple.sport;
    // The walk counts the segments it walks, and this one only if the flight goes on in it.
    pending.segments = walk_now ? 0 : 1;
    pending.kind = TLS_CONTINUATION_SERVER_FLIGHT;
    pending.flight.record_remaining = bounds->record_end - bounds->hello_end;
    pending.flight.phase = TLS_FLIGHT_MSG_HEADER;
    pending.flight.key_exchange = key_exchange;
    if (bpf_map_update_elem(&tls_handshake_continuation, normalized_tup, &pending, BPF_ANY) < 0) {
        increment_telemetry_count(tls_continuation_insert_failed);
        increment_telemetry_count(tls_ske_truncated);
        return;
    }
    protocol_stack_t *stack = __get_protocol_stack_if_exists(normalized_tup);
    if (!stack) {
        bpf_map_delete_elem(&tls_handshake_continuation, normalized_tup);
        increment_telemetry_count(tls_ske_truncated);
        return;
    }
    stack->flags |= FLAG_TLS_CONTINUATION;
    if (walk_now) {
        classification_ctx->tls_flight_reentries = 0;
        bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_SERVER_FLIGHT_PROG);
    }
}

// start_tls_server_flight_after_hello starts the walk of the server flight to its ServerKeyExchange after a ServerHello
// parsed in one segment, if its key exchange has one. A ServerHello that continues in a later segment doesn't start
// one: it starts the server's first segment, so only a segment shorter than the ServerHello, about 100 bytes, splits
// it.
__maybe_unused static __always_inline void start_tls_server_flight_after_hello(struct __sk_buff *skb, classification_context_t *classification_ctx, conn_tuple_t *normalized_tup, tls_hello_bounds_t *bounds) {
    // network_config.enable_tls_server_key_exchange; the walk program isn't loaded when it is off.
    __u64 walk_enabled = 0;
    LOAD_CONSTANT("tls_server_key_exchange_enabled", walk_enabled);
    if (!walk_enabled) {
        return;
    }
    tls_info_wrapper_t* tls_info = __get_tls_enhanced_tags_wrapper(normalized_tup);
    if (!tls_info) {
        end_stale_tls_server_flight(normalized_tup);
        return;
    }

    // An (EC)DHE key exchange has its parameters in a ServerKeyExchange in TLS 1.0 to 1.2, which start it with the
    // same ServerDHParams or ServerECDHParams. TLS 1.3 has none. The ServerHello must end in its record, which the
    // next handshake message then starts or follows.
    __u16 version = tls_info->info.chosen_version;
    __u8 key_exchange = tls12_key_exchange(tls_info->info.cipher_suite);
    if (version < TLS_VERSION10 || version > TLS_VERSION12 || bounds->hello_end > bounds->record_end || key_exchange == TLS_KEY_EXCHANGE_NONE) {
        end_stale_tls_server_flight(normalized_tup);
        return;
    }
    if (tls_info->flags & TLS_TAGS_SERVER_FLIGHT_WALKED) {
        // A copy of this ServerHello, which may hold flight bytes not walked yet, such as a retransmit merged with
        // what follows. The walk, if still going, goes on from its next byte.
        classification_ctx->tls_flight_reentries = 0;
        bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_SERVER_FLIGHT_PROG);
        return;
    }
    tls_info->flags |= TLS_TAGS_SERVER_FLIGHT_WALKED;
    start_tls_server_flight(skb, classification_ctx, normalized_tup, bounds, key_exchange);
}

__maybe_unused static __always_inline void protocol_classifier_entrypoint_tls_hello_continuation(struct __sk_buff *skb) {
    resume_tls_hello(skb, true);
}

__maybe_unused static __always_inline void protocol_classifier_entrypoint_tls_server_hello_continuation(struct __sk_buff *skb) {
    resume_tls_hello(skb, false);
}

__maybe_unused static __always_inline void protocol_classifier_entrypoint_tls_client_hello_groups(struct __sk_buff *skb) {
    read_tls_client_hello_groups(skb);
}

// Parses a ServerHello, and the alert, ChangeCipherSpec, and application data records that the entry program routes
// here (see tls_server_record). Only a hello or a TLS 1.0 or 1.1 application data record creates tags.
__maybe_unused static __always_inline void protocol_classifier_entrypoint_tls_handshake_server(struct __sk_buff *skb) {
    classification_context_t *classification_ctx = classification_context(skb);
    if (!classification_ctx) {
        return;
    }
    conn_tuple_t normalized_tup = classification_ctx->tuple;
    // The side that sent this segment, as in protocol_classifier_entrypoint
    const __u8 sender = 1 << normalize_tuple(&normalized_tup);
    if (!classify_tls_layer(classification_ctx, &normalized_tup)) {
        return;
    }
    skb_info_t skb_info = classification_ctx->skb_info;
    // The entry program validated the header, but not the length of application data on a TLS connection.
    tls_record_header_t tls_hdr;
    if (!read_tls_record_header(skb, skb_info.data_off, skb_info.data_end, &tls_hdr)) {
        return;
    }
    if (tls_hdr.content_type == TLS_HANDSHAKE) {
        tls_extension_t groups = {0};
        tls_hello_bounds_t bounds = {0};
        tls_hello_status_t status;
        save_tls_hello_segment(skb, false, &groups, &bounds, &status);
        if (status == TLS_HELLO_PARSED) {
            start_tls_server_flight_after_hello(skb, classification_ctx, &normalized_tup, &bounds);
        }
        return;
    }
    if (tls_hdr.content_type == TLS_APPLICATION_DATA) {
        // Marked even without tags, such as on a connection that started before the tracer, so the entry program stops
        // sending this side's records here. A ClientHello with a new random clears it (see parse_tls_hello_segment).
        protocol_stack_wrapper_t *stack = __get_protocol_stack_wrapper_if_exists(&normalized_tup);
        if (stack) {
            stack->tls_encrypted_sides |= sender;
        }
        const __u16 version = tls_version_from_record(&tls_hdr);
        if (version != 0) {
            set_tls_version_from_record(&normalized_tup, version);
        }
    }
    tls_info_wrapper_t* tls_info = __get_tls_enhanced_tags_wrapper(&normalized_tup);
    if (!tls_info) {
        return;
    }
    switch (tls_hdr.content_type) {
    case TLS_ALERT:
        parse_tls_alert(skb, skb_info.data_off + sizeof(tls_record_header_t), skb_info.data_end, &tls_hdr, tls_info, sender);
        return;
    case TLS_CHANGE_CIPHER_SPEC: {
        // Best effort: a TLS 1.2 ChangeCipherSpec rarely starts a segment, so this and the application data case below
        // only narrow the window. The 2-byte length check in parse_tls_alert keeps encrypted alerts out.
        if (tls_hdr.length != TLS_CHANGE_CIPHER_SPEC_LENGTH) {
            return;
        }
        // A TLS 1.3 ChangeCipherSpec is only for middlebox compatibility (RFC 8446 Appendix D.4) and doesn't encrypt
        // what follows: after a HelloRetryRequest, a fatal alert is still plaintext.
        const __u16 chosen_version = tls_info->info.chosen_version;
        if (chosen_version == TLS_VERSION13) {
            return;
        }
        tls_info->encrypted_sides |= sender;
        if (chosen_version != 0) {
            // The version is known and isn't TLS 1.3, so the side's later ChangeCipherSpec and first application data
            // records have nothing left to tell this program: the side is marked encrypted, and a version from an
            // application data record header is only taken when none is known. Mark the side for the entry program,
            // which then stops sending them here.
            protocol_stack_wrapper_t *stack = __get_protocol_stack_wrapper_if_exists(&normalized_tup);
            if (stack) {
                stack->tls_encrypted_sides |= sender;
            }
        }
        return;
    }
    case TLS_APPLICATION_DATA:
        tls_info->encrypted_sides |= sender;
        return;
    }
}

// protocol_classifier_entrypoint_tls_server_flight walks a TLS 1.0 to 1.2 server flight to its ServerKeyExchange, from the
// segment that holds the ServerHello and the ones that follow it. It goes on from the next byte to walk, wherever
// it is in the segment, so data already walked, retransmitted or seen again on another interface, is skipped. A
// missing segment ends the walk as truncated.
__maybe_unused static __always_inline void protocol_classifier_entrypoint_tls_server_flight(struct __sk_buff *skb) {
    classification_context_t *classification_ctx = classification_context(skb);
    if (!classification_ctx) {
        return;
    }
    conn_tuple_t normalized_tup = classification_ctx->tuple;
    normalize_tuple(&normalized_tup);
    // The walk works on a copy in the per-CPU classification context (see tls_flight_walk).
    tls_handshake_continuation_t *pending = &classification_ctx->tls_continuation;
    skb_info_t skb_info = classification_ctx->skb_info;
    __u32 payload_length = skb_info.data_end - skb_info.data_off;

    // Whether a record header starts the segment, as it does for an alert or ChangeCipherSpec that ends the flight.
    bool record_at_start = false;
    // A call that goes on in the same packet finds the walk where the previous one left it.
    if (classification_ctx->tls_flight_reentries == 0) {
        tls_handshake_continuation_t *entry = bpf_map_lookup_elem(&tls_handshake_continuation, &normalized_tup);
        if (!entry) {
            // Deleted when the connection closed, or by the map cleaner
            clear_tls_continuation(&normalized_tup);
            return;
        }
        *pending = *entry;
        if (pending->kind != TLS_CONTINUATION_SERVER_FLIGHT || pending->sport != classification_ctx->tuple.sport) {
            return;
        }

        __s32 seq_delta = (__s32)(pending->expected_seq - skb_info.tcp_seq);
        if (seq_delta < 0) {
            end_tls_server_flight(&normalized_tup, TLS_FLIGHT_TRUNCATED);
            return;
        }
        if ((__u32)seq_delta >= payload_length) {
            return;
        }
        pending->segments++;
        if (pending->segments > TLS_FLIGHT_MAX_SEGMENTS) {
            end_tls_server_flight(&normalized_tup, TLS_FLIGHT_LIMIT);
            return;
        }
        if (pending->segments == 2) {
            increment_telemetry_count(tls_server_flight_continued);
        }
        classification_ctx->tls_flight_offset = skb_info.data_off + seq_delta;
        record_at_start = seq_delta == 0 && pending->flight.record_remaining == 0 && pending->flight.rec_read == 0;
    }

    tls_info_t found = {0};
    tls_flight_status_t status = tls_flight_walk(skb, &pending->flight, &classification_ctx->tls_flight_offset, skb_info.data_end, &found);
    if (status == TLS_FLIGHT_OUT_OF_STEPS) {
        if (classification_ctx->tls_flight_reentries < TLS_FLIGHT_MAX_REENTRIES) {
            classification_ctx->tls_flight_reentries++;
            bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_SERVER_FLIGHT_PROG);
        }
        status = TLS_FLIGHT_LIMIT;
    }
    if (status == TLS_FLIGHT_ABSENT && record_at_start && classification_ctx->tls_flight_offset == skb_info.data_off + sizeof(tls_record_header_t)) {
        // The segment starts with a record other than a handshake one, which the TLS server program parses.
        end_tls_server_flight(&normalized_tup, status);
        bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_SERVER_PROG);
        return;
    }
    if (status == TLS_FLIGHT_CONTINUES) {
        pending->expected_seq = skb_info.tcp_seq + payload_length;
        tls_handshake_continuation_t next = *pending;
        bpf_map_update_elem(&tls_handshake_continuation, &normalized_tup, &next, BPF_EXIST);
        return;
    }
    if (status == TLS_FLIGHT_PARSED) {
        tls_info_t *tags = __get_tls_enhanced_tags(&normalized_tup);
        if (tags) {
            if (found.key_exchange_group != 0) {
                tags->key_exchange_group = found.key_exchange_group;
            }
            if (found.dhe_prime_size != 0) {
                tags->dhe_prime_size = found.dhe_prime_size;
            }
        }
    }
    end_tls_server_flight(&normalized_tup, status);
}

// The only API-layer program (gRPC) needs an HTTP2 application layer, which queues and dbs never set,
// so routing from them skips the API layer.
static __always_inline void application_layer_next_program(struct __sk_buff *skb, classification_context_t *classification_ctx) {
    classification_ctx->routing_skip_layers |= LAYER_API_BIT;
    classification_next_program(skb, classification_ctx);
}

__maybe_unused static __always_inline void protocol_classifier_entrypoint_queues(struct __sk_buff *skb) {
    classification_context_t *classification_ctx = classification_context(skb);
    if (!classification_ctx) {
        return;
    }
    const char *buffer = &(classification_ctx->buffer.data[0]);
    protocol_t cur_fragment_protocol = classify_queue_protocols(skb, &classification_ctx->skb_info, buffer, classification_ctx->buffer.size);
    if (!cur_fragment_protocol) {
        goto next_program;
    }

    protocol_stack_t *protocol_stack = get_or_create_protocol_stack(&classification_ctx->tuple);
    if (!protocol_stack) {
        return;
    }
    update_protocol_information(classification_ctx, protocol_stack, cur_fragment_protocol);
    mark_as_fully_classified(protocol_stack);

 next_program:
    application_layer_next_program(skb, classification_ctx);
}

__maybe_unused static __always_inline void protocol_classifier_entrypoint_dbs(struct __sk_buff *skb) {
    classification_context_t *classification_ctx = classification_context(skb);
    if (!classification_ctx) {
        return;
    }

    const char *buffer = &classification_ctx->buffer.data[0];
    protocol_t cur_fragment_protocol = classify_db_protocols(&classification_ctx->tuple, buffer, classification_ctx->buffer.size);
    if (!cur_fragment_protocol) {
        goto next_program;
    }

    conn_tuple_t normalized_tup = classification_ctx->tuple;
    normalize_tuple(&normalized_tup);
    protocol_stack_wrapper_t *wrapper = __get_or_create_protocol_stack_wrapper(&normalized_tup);
    if (!wrapper) {
        return;
    }

    update_protocol_information(classification_ctx, &wrapper->stack, cur_fragment_protocol);
    if (cur_fragment_protocol == PROTOCOL_MYSQL && is_mysql_server_greeting(buffer, classification_ctx->buffer.size)) {
        // The client can answer the greeting with an SSL request and a TLS handshake.
        wrapper->tls_upgrade_budget = TLS_UPGRADE_BUDGET;
    } else {
        mark_as_fully_classified(&wrapper->stack);
    }
 next_program:
    application_layer_next_program(skb, classification_ctx);
}

__maybe_unused static __always_inline void protocol_classifier_entrypoint_grpc(struct __sk_buff *skb) {
    classification_context_t *classification_ctx = classification_context(skb);
    if (!classification_ctx) {
        return;
    }

    // gRPC classification can happen only if the application layer is known
    // So if we don't have a protocol stack, we can continue to the next program.
    protocol_stack_t *protocol_stack = get_protocol_stack_if_exists(&classification_ctx->tuple);
    if (protocol_stack) {
        // The GRPC classification program can be called without a prior
        // classification of HTTP2, which is a precondition.
        protocol_t app_layer_proto = get_protocol_from_stack(protocol_stack, LAYER_APPLICATION);
        if (app_layer_proto == PROTOCOL_HTTP2) {
            classify_grpc(classification_ctx, protocol_stack, skb, &classification_ctx->skb_info);
        }
    }

    classification_next_program(skb, classification_ctx);
}

#endif
