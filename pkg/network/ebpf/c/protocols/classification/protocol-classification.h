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
        // A SYN starts a connection (or answers one), so the connection_protocol entry of its tuple, if any, is from
        // an earlier connection whose entry leaked. Delete it, so the new connection gets its own handshake parsed even
        // though the early return below skips a classified connection's packets. A SYN-ACK counts too: a tuple can see
        // the server's packets but not the client's, where load balancing rewrites the client's packets after the
        // socket filter saw them. Only TCP segments have flags. This branch ends here and normalizes its own copy of
        // the tuple: a flag kept live through the rest of the program doubles the states the verifier explores, which
        // took kernel 4.19 past its limits. A SYN with data (TCP Fast Open) is left out.
        if (skb_info.tcp_flags & TCPHDR_SYN) {
            conn_tuple_t syn_tup = skb_tup;
            normalize_tuple(&syn_tup);
            bpf_map_delete_elem(&connection_protocol, &syn_tup);
        }
        return;
    }

    if (!is_tcp(&skb_tup)) {
        // UDP payloads go to the QUIC program, which matches a QUIC long header or a DTLS handshake record and copies
        // a flow's first datagrams to userspace. It reads the header itself: a check here would cost this program's
        // size (see classification_progs).
        __u64 udp_tags_enabled = 0;
        LOAD_CONSTANT("udp_tls_tags_enabled", udp_tags_enabled);
        if (udp_tags_enabled) {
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
    __u8 tls_continuation = 0;
    if (stack_exists) {
        // A TLS connection the TLS programs have nothing left to learn from (see mark_tls_sides_encrypted). A new
        // connection on the tuple starts with a SYN, which deletes the entry (see above). Checked here, on the map
        // value: a check on the snapshot below takes the verifier through about half as many states again.
        if (stack_entry->tls_encrypted_sides & TLS_CLASSIFICATION_DONE) {
            return;
        }
        stack = stack_entry->stack;
        tls_upgrade_budget = stack_entry->tls_upgrade_budget;
        tls_encrypted_sides = stack_entry->tls_encrypted_sides;
        tls_continuation = stack_entry->tls_continuation;
    }

    // A fully classified stack has nothing left to classify. A new connection on the tuple starts with a SYN, which
    // deletes the entry (see above).
    if (is_fully_classified(&stack)) {
        return;
    }

    const bool encryption_layer_known = is_protocol_layer_known(&stack, LAYER_ENCRYPTION);

    protocol_t app_layer_proto = get_protocol_from_stack(&stack, LAYER_APPLICATION);
    // A budget means the application layer was classified on a plaintext exchange that TLS may follow in the same
    // connection (an HTTP CONNECT, a MySQL server greeting).
    const bool app_layer_may_be_tls = app_layer_proto == PROTOCOL_UNKNOWN || app_layer_proto == PROTOCOL_POSTGRES ||
        tls_upgrade_budget > 0;
    // In a slot that's copied to the classification context in one store. Zeroed as a whole, since the copy reads the
    // padding after the header.
    tls_record_header_slot_t tls_record = { .raw = 0 };
    // The handshake type of the hello that starts a handshake record
    __u8 hello_type = 0;
    bool is_tls_record = false;

    // Parse the TLS record header once, up front, for both checks below (a second inlined copy costs program size).
    if (encryption_layer_known || app_layer_may_be_tls) {
        is_tls_record = is_tls(skb, skb_info.data_off, skb_info.data_end, &tls_record.hdr, &hello_type);
    }

    // The records other than handshakes that the TLS server program needs once the encryption layer is known:
    // plaintext alerts, and each side's ChangeCipherSpec and first application data records, which tell it that the
    // side's records are encrypted from then on. The server program sets the side's bit in tls_encrypted_sides once it
    // has nothing left to learn from them. Encrypted alerts, such as the close_notify that ends a TLS 1.2 connection,
    // are longer and skipped. A handshake record is never one of these.
    const bool tls_server_record = tls_record.hdr.content_type == TLS_ALERT ? tls_record.hdr.length == TLS_ALERT_LENGTH :
        !(tls_encrypted_sides & tls_sender);
    bool continues_tls_hello = false;
    if (encryption_layer_known) {
        // The socket filter can't see past the encryption layer (USM's uprobes classify the inner protocol on
        // decrypted data in a separate program), so the only thing left to do here is extract ClientHello/ServerHello
        // tags. Let those records through and skip everything else, whatever the application layer.
        // Plaintext alerts are let through too, to record a peer rejecting the handshake, and so are each side's
        // ChangeCipherSpec and first application data records, after which that side's alerts are encrypted, and the
        // segments that continue a hello or a TLS 1.2 server flight whose parse goes on across segments. Those go
        // straight to the program that resumes the parse, and the other side's segments are skipped (see
        // tls_continuation_route). The resuming program still checks the continuation entry's sender and sequence.
        if (!is_tls_record || (tls_record.hdr.content_type != TLS_HANDSHAKE && !tls_server_record)) {
            if (!(tls_continuation & tls_sender)) {
                return;
            }
            tail_prog = tls_continuation >> TLS_CONTINUATION_PROG_SHIFT;
            continues_tls_hello = true;
        }
    } else if (tls_upgrade_budget > 0 && (!is_tls_record || tls_record.hdr.content_type != TLS_HANDSHAKE)) {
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

    // The TLS programs read only the owner, tuple and skb_info of the context, and the TLS fields set below. The buffer
    // and the routing cache are filled below, after the TLS records have been sent on, for the plaintext classification
    // programs.
    classification_context_t *classification_ctx = __get_classification_context(skb);
    if (!classification_ctx) {
        return;
    }
    classification_ctx->owner = skb;
    classification_ctx->tuple = skb_tup;
    classification_ctx->skb_info = skb_info;
    if (continues_tls_hello) {
        // The server flight program counts the calls it makes to itself on a packet from here.
        classification_ctx->tls_flight_reentries = 0;
        goto tail_call;
    }

    if ((app_layer_may_be_tls || encryption_layer_known) && is_tls_record) {
        // The TLS program sets the encryption layer (see classify_tls_layer), to keep this program within its size
        // budget.
        classification_ctx->tls_upgrade_budget = tls_upgrade_budget;
        classification_ctx->tls_layer_known = encryption_layer_known;
        // The TLS programs take the record header from here, rather than reading it again.
        classification_ctx->tls_hdr.raw = tls_record.raw;
        // The packet is a TLS handshake, so trigger tail calls to extract metadata from the payload. Those programs
        // create the tags entry, to keep this program within its size budget. is_tls accepts a handshake record only
        // if it starts with a ClientHello or a ServerHello.
        // The other records go to the server program: once the encryption layer is known, only those it needs get
        // here (see tls_server_record). On the record that classifies the connection as TLS, the header of a TLS 1.0 or
        // 1.1 application data record shows the version, which the server program checks for, to keep this program
        // within its size budget (see TestProtocolClassifierEntrySize).
        // hello_type is only set for a handshake record.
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
// next extension header, skipping the extension data in between, or in an extension header, supported_versions list
// or selected_version that the boundary splits, carrying the few bytes read so far. The state is keyed by the
// normalized tuple, and FLAG_TLS_CONTINUATION lets the connection's next segments reach the program that resumes the
// parse: protocol_classifier_entrypoint_tls_hello_continuation for a ClientHello,
// protocol_classifier_entrypoint_tls_server_hello_continuation for a ServerHello, and
// protocol_classifier_entrypoint_tls_server_flight for a TLS 1.2 server flight. The tls_continuation of the
// connection_protocol entry tells the entry program which one, and which side's segments to send it (see
// set_tls_continuation).
#define TLS_HELLO_MAX_CONTINUATION_SEGMENTS 3

// set_tls_continuation marks the connection as having a handshake parse that continues in sender's next segments, and
// prog as the program that resumes it, once its tls_handshake_continuation entry is stored. It returns false if the
// connection has no connection_protocol entry.
__maybe_unused static __always_inline bool set_tls_continuation(conn_tuple_t *normalized_tup, __u8 sender, __u8 prog) {
    protocol_stack_wrapper_t *wrapper = __get_protocol_stack_wrapper_if_exists(normalized_tup);
    if (!wrapper) {
        return false;
    }
    wrapper->stack.flags |= FLAG_TLS_CONTINUATION;
    wrapper->tls_continuation = tls_continuation_route(sender, prog);
    return true;
}

__maybe_unused static __always_inline void clear_tls_continuation(conn_tuple_t *normalized_tup) {
    bpf_map_delete_elem(&tls_handshake_continuation, normalized_tup);
    protocol_stack_wrapper_t *wrapper = __get_protocol_stack_wrapper_if_exists(normalized_tup);
    if (wrapper) {
        wrapper->stack.flags &= ~(FLAG_TLS_CONTINUATION);
        wrapper->tls_continuation = 0;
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
__maybe_unused static __always_inline void set_tls_version_from_record(classification_context_t *classification_ctx, __u16 version) {
    conn_tuple_t normalized_tup = classification_ctx->tuple;
    normalize_tuple(&normalized_tup);
    tls_info_t *tags = __get_or_create_tls_enhanced_tags(&normalized_tup);
    if (tags && tags->chosen_version == 0) {
        tags->chosen_version = version;
    }
}

// end_tls_hello_continuation_truncated ends a continued hello as truncated. The cipher suite and group carried for a
// ServerHello are published: its first segment read them, and only the version is missing.
__maybe_unused static __always_inline void end_tls_hello_continuation_truncated(conn_tuple_t *normalized_tup, __u16 key_exchange_group, __u16 cipher_suite, bool server_hello) {
    if (server_hello) {
        tls_info_wrapper_t *wrapper = __get_tls_enhanced_tags_wrapper(normalized_tup);
        if (wrapper) {
            tls_info_t hello = {0};
            hello.key_exchange_group = key_exchange_group;
            publish_server_hello(wrapper, cipher_suite, &hello);
        }
    }
    end_tls_hello_continuation(normalized_tup, TLS_HELLO_TRUNCATED);
}

// parse_tls_hello_segment parses the ClientHello or ServerHello that starts the segment, which sender sent, and saves
// where its parse resumes if it continues in the next segment. bounds tells where the hello and its record end.
__maybe_unused static __always_inline tls_hello_status_t parse_tls_hello_segment(struct __sk_buff *skb, classification_context_t *classification_ctx, conn_tuple_t *normalized_tup, tls_info_wrapper_t *tls_info, bool is_client_hello, __u8 sender, tls_hello_bounds_t *bounds) {
    skb_info_t skb_info = classification_ctx->skb_info;
    // The parse fills only the fields of the resume point it stops at, so the rest start at zero.
    tls_hello_resume_t resume;
    bpf_memset(&resume, 0, sizeof(resume));
    tls_hello_status_t status = parse_tls_hello(skb, skb_info.data_off, skb_info.data_end, classification_ctx->tls_hdr.hdr.length, tls_info, is_client_hello, &resume, bounds);
    if (resume.mode == TLS_HELLO_RESUME_NONE) {
        return status;
    }

    // Built only for a hello that continues, which few do. Zeroed as a whole: old verifiers reject padding left
    // uninitialized in a map value on the stack. The kind, TLS_CONTINUATION_CLIENT_HELLO, covers both hello types.
    tls_handshake_continuation_t pending;
    bpf_memset(&pending, 0, sizeof(pending));
    pending.started = bpf_ktime_get_ns();
    pending.expected_seq = skb_info.tcp_seq + (skb_info.data_end - skb_info.data_off);
    pending.sport = classification_ctx->tuple.sport;
    pending.resume = resume;

    if (bpf_map_update_elem(&tls_handshake_continuation, normalized_tup, &pending, BPF_ANY) < 0) {
        increment_telemetry_count(tls_continuation_insert_failed);
        increment_telemetry_count(tls_hello_truncated);
        return status;
    }
    const __u8 prog = is_client_hello ? CLASSIFICATION_TLS_HELLO_CONTINUATION_PROG : CLASSIFICATION_TLS_SERVER_HELLO_CONTINUATION_PROG;
    if (!set_tls_continuation(normalized_tup, sender, prog)) {
        bpf_map_delete_elem(&tls_handshake_continuation, normalized_tup);
        increment_telemetry_count(tls_hello_truncated);
    }
    return status;
}

// classify_tls_layer classifies the connection of a TLS record that the entry program sent to the TLS client or server
// program as TLS, before the program parses the record. It returns false if the connection_protocol entry can't be
// created, and the record is then left alone. The entry program's snapshot of the stack decides what to do: a known
// encryption layer is TLS, the only one, so there is nothing to set unless an upgrade budget is still open.
// encrypted_sides is set to the entry's tls_encrypted_sides if it was looked up, and to TLS_ENCRYPTED_SIDES_UNKNOWN
// otherwise.
#define TLS_ENCRYPTED_SIDES_UNKNOWN 0xff
__maybe_unused static __always_inline bool classify_tls_layer(classification_context_t *classification_ctx, conn_tuple_t *normalized_tup, __u8 *encrypted_sides) {
    *encrypted_sides = TLS_ENCRYPTED_SIDES_UNKNOWN;
    const __u8 tls_upgrade_budget = classification_ctx->tls_upgrade_budget;
    if (classification_ctx->tls_layer_known && tls_upgrade_budget == 0) {
        return true;
    }
    protocol_stack_wrapper_t *wrapper = __get_or_create_protocol_stack_wrapper(normalized_tup);
    if (!wrapper) {
        return false;
    }
    *encrypted_sides = wrapper->tls_encrypted_sides;
    protocol_stack_t *protocol_stack = &wrapper->stack;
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

// mark_tls_sides_encrypted marks the sides in sides as encrypted for the entry program, which then stops sending their
// ChangeCipherSpec and application data records to the TLS server program. Once both sides are encrypted, the
// connection has nothing left for the socket filter to learn if tags_exist (its handshake was seen: a connection that
// started before the tracer has no tags, and only the record version left to learn), no hello or server flight is
// still being parsed, and no upgrade budget is open. It is then marked TLS_CLASSIFICATION_DONE, so the entry program
// skips its packets before reading their record header: an alert either side sends from then on is encrypted, and
// parse_tls_alert would ignore it. A new connection on the tuple starts with a SYN, which deletes the entry.
__maybe_unused static __always_inline void mark_tls_sides_encrypted(conn_tuple_t *normalized_tup, __u8 sides, bool tags_exist) {
    protocol_stack_wrapper_t *wrapper = __get_protocol_stack_wrapper_if_exists(normalized_tup);
    if (!wrapper) {
        return;
    }
    __u8 encrypted_sides = wrapper->tls_encrypted_sides | sides;
    if (tags_exist && (encrypted_sides & TLS_SIDES) == TLS_SIDES && wrapper->tls_upgrade_budget == 0 &&
        !(wrapper->stack.flags & FLAG_TLS_CONTINUATION)) {
        encrypted_sides |= TLS_CLASSIFICATION_DONE;
    }
    wrapper->tls_encrypted_sides = encrypted_sides;
}

// The last 4 bytes of the random of a HelloRetryRequest (RFC 8446 Section 4.1.3), in network byte order. A ServerHello
// shares them with a probability of 1 in 2^32, and is then handled as a HelloRetryRequest, which only costs the tail
// calls that its first encrypted records then make.
#define TLS_HELLO_RETRY_REQUEST_RANDOM_TAIL bpf_htonl(0xc8a8339c)

// is_tls_hello_retry_request tells whether the ServerHello that starts the record at record_offset is a
// HelloRetryRequest.
__maybe_unused static __always_inline bool is_tls_hello_retry_request(struct __sk_buff *skb, __u32 record_offset) {
    __u32 random_tail = 0;
    const __u32 offset = record_offset + sizeof(tls_record_header_t) + TLS_HELLO_MESSAGE_HEADER_SIZE + PROTOCOL_VERSION_LENGTH +
        RANDOM_LENGTH - sizeof(random_tail);
    if (bpf_skb_load_bytes(skb, offset, &random_tail, sizeof(random_tail)) < 0) {
        return true;
    }
    return random_tail == TLS_HELLO_RETRY_REQUEST_RANDOM_TAIL;
}

__maybe_unused static __always_inline void protocol_classifier_entrypoint_tls_handshake_client(struct __sk_buff *skb) {
    classification_context_t *classification_ctx = classification_context(skb);
    if (!classification_ctx) {
        return;
    }
    conn_tuple_t normalized_tup = classification_ctx->tuple;
    // The side that sent this segment, as in protocol_classifier_entrypoint
    const __u8 sender = 1 << normalize_tuple(&normalized_tup);
    // The sides that the entry program stops sending to the server program, if classify_tls_layer looked them up
    __u8 encrypted_sides;
    if (!classify_tls_layer(classification_ctx, &normalized_tup, &encrypted_sides)) {
        return;
    }
    tls_info_wrapper_t* tls_info = __get_or_create_tls_enhanced_tags_wrapper(&normalized_tup);
    if (!tls_info) {
        return;
    }
    tls_hello_bounds_t bounds = {0};
    const __u32 previous_random = tls_info->client_random;
    parse_tls_hello_segment(skb, classification_ctx, &normalized_tup, tls_info, true, sender, &bounds);
    // The entry isn't looked up again if classify_tls_layer found no sides to clear, as on the ClientHello of a new
    // connection, which is the one that classifies it.
    if (tls_info->client_random != previous_random && encrypted_sides != 0) {
        // A new handshake, whose tags parse_tls_hello cleared: clear the sides that the entry program stops sending
        // to the server program with them, which a new connection on a reused tuple would otherwise inherit.
        protocol_stack_wrapper_t *stack = __get_protocol_stack_wrapper_if_exists(&normalized_tup);
        if (stack) {
            stack->tls_encrypted_sides = 0;
        }
    }
}

// resume_tls_hello resumes the extension walk of a ClientHello, or of a ServerHello if is_client_hello is false, in the
// segment from the same sender that follows it. Retransmits of earlier data are ignored. A missing segment, or more
// than TLS_HELLO_MAX_CONTINUATION_SEGMENTS, ends the parse as truncated. Each hello type has its own program, so that
// is_client_hello is a constant: one program walking both types would be close to the 4,096-instruction limit of
// kernels before 5.2. The entry program tail calls the one that the connection's tls_continuation names (see
// set_tls_continuation); the ClientHello one still hands on an entry that was replaced since.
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
    // The entry program tail calls the program that tls_continuation names. If the entry was replaced since that was
    // read, a server flight walk is handed on, and the ClientHello program hands a ServerHello parse on.
    if (pending.kind == TLS_CONTINUATION_SERVER_FLIGHT) {
        classification_ctx->tls_flight_reentries = 0;
        bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_SERVER_FLIGHT_PROG);
        return;
    }
    if (pending.sport != classification_ctx->tuple.sport) {
        // A segment from the peer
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
        end_tls_hello_continuation_truncated(&normalized_tup, pending.resume.key_exchange_group, pending.resume.cipher_suite, server_hello);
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
                end_tls_hello_continuation_truncated(&normalized_tup, resume.key_exchange_group, resume.cipher_suite, server_hello);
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
            // A ServerHello key_share whose header the boundary splits is skipped: the server's first segment would have
            // to be shorter than about 100 bytes.
            walk_offset = extension_end;
        }
    }

    if (!in_versions && walk_offset >= data_end && walk_offset < extensions_end) {
        // The whole segment is extension data, and more extensions follow. A walk that reached the end of the
        // extensions is finished below.
        pending.expected_seq += payload_length;
        pending.resume.mode = TLS_HELLO_RESUME_EXTENSIONS;
        pending.resume.skip = walk_offset - data_end;
        pending.resume.remaining = extensions_end - data_end;
        bpf_map_update_elem(&tls_handshake_continuation, &normalized_tup, &pending, BPF_EXIST);
        return;
    }

    tls_info_t found = {0};
    found.offered_versions = resume.offered_versions;
    found.key_exchange_group = resume.key_exchange_group;
    bool supported_versions_found = in_versions;
    tls_hello_resume_t next = {0};
    tls_hello_status_t status;
    if (in_versions) {
        status = parse_offered_versions(skb, versions_offset, data_end, &found, &progress, tls_max_versions(is_client_hello));
        if (status == TLS_HELLO_TRUNCATED) {
            tls_hello_resume_versions(&progress, data_end, &found, &next);
        }
    } else {
        // supported_groups isn't read here: parsing it too would take this program past the instruction limit of
        // older kernels.
        status = parse_tls_extensions(skb, walk_offset, extensions_end, data_end, &found, &supported_versions_found, is_client_hello, false, &next);
    }
    if (next.mode != TLS_HELLO_RESUME_NONE) {
        pending.expected_seq += payload_length;
        next.server_hello = server_hello;
        next.key_exchange_group = found.key_exchange_group;
        next.cipher_suite = resume.cipher_suite;
        pending.resume = next;
        bpf_map_update_elem(&tls_handshake_continuation, &normalized_tup, &pending, BPF_EXIST);
        return;
    }

    // As in parse_client_hello and parse_server_hello_version: the walk only reaches the extensions of a hello whose
    // legacy version is TLS 1.2.
    bool partial_versions = status == TLS_HELLO_EXTENSION_LIMIT && supported_versions_found;
    tls_info_wrapper_t *wrapper = NULL;
    if (status != TLS_HELLO_MALFORMED) {
        wrapper = __get_tls_enhanced_tags_wrapper(&normalized_tup);
    }
    tls_info_t *tags = wrapper ? &wrapper->info : NULL;
    if (wrapper && server_hello && status == TLS_HELLO_PARSED && supported_versions_found &&
        found.chosen_version != TLS_VERSION13) {
        // As in parse_server_hello_version: a ServerHello can only select TLS 1.3 in supported_versions, so one that
        // selects anything else is not a real one, and publishes nothing.
        status = TLS_HELLO_MALFORMED;
    } else if (wrapper && server_hello) {
        // The cipher suite and group read in the first segment, and a group read in a later one, were carried until
        // now.
        tls_info_t hello = {0};
        hello.key_exchange_group = found.key_exchange_group;
        if (status == TLS_HELLO_PARSED) {
            hello.chosen_version = supported_versions_found ? found.chosen_version : TLS_VERSION12;
        }
        publish_server_hello(wrapper, resume.cipher_suite, &hello);
    } else if (tags && (status == TLS_HELLO_PARSED || partial_versions)) {
        if (!supported_versions_found) {
            set_tls_offered_version(&found, TLS_VERSION12);
        }
        tags->offered_versions |= found.offered_versions;
    }
    end_tls_hello_continuation(&normalized_tup, status);
}

__maybe_unused static __always_inline void protocol_classifier_entrypoint_tls_hello_continuation(struct __sk_buff *skb) {
    resume_tls_hello(skb, true);
}

__maybe_unused static __always_inline void protocol_classifier_entrypoint_tls_server_hello_continuation(struct __sk_buff *skb) {
    resume_tls_hello(skb, false);
}

// end_tls_server_flight counts the outcome of a TLS 1.2 server flight walk and drops its state.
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

// start_tls_server_flight starts the walk of a TLS 1.2 server flight from the end of its ServerHello to the
// ServerKeyExchange, in this segment if the flight goes on in it.
__maybe_unused static __always_inline void start_tls_server_flight(struct __sk_buff *skb, classification_context_t *classification_ctx, conn_tuple_t *normalized_tup, tls_hello_bounds_t *bounds, __u8 key_exchange, __u8 sender) {
    // A server flight entry left here is from an earlier connection on the tuple, since copies of this ServerHello
    // don't get here, and is replaced.
    tls_handshake_continuation_t *existing = bpf_map_lookup_elem(&tls_handshake_continuation, normalized_tup);
    if (existing && existing->kind != TLS_CONTINUATION_SERVER_FLIGHT) {
        // The server answered, so the rest of the ClientHello was missed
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
    if (!set_tls_continuation(normalized_tup, sender, CLASSIFICATION_TLS_SERVER_FLIGHT_PROG)) {
        bpf_map_delete_elem(&tls_handshake_continuation, normalized_tup);
        increment_telemetry_count(tls_ske_truncated);
        return;
    }
    if (walk_now) {
        classification_ctx->tls_flight_reentries = 0;
        bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_SERVER_FLIGHT_PROG);
    }
}

// Parses a ServerHello, and the alert, ChangeCipherSpec, and first application data records that the entry program
// routes here. It creates the tags for a handshake record, and only updates existing ones for the others, except for
// the version that a TLS 1.0 or 1.1 application data record header shows. It marks the connection
// TLS_CLASSIFICATION_DONE once both sides are encrypted (see mark_tls_sides_encrypted).
__maybe_unused static __always_inline void protocol_classifier_entrypoint_tls_handshake_server(struct __sk_buff *skb) {
    classification_context_t *classification_ctx = classification_context(skb);
    if (!classification_ctx) {
        return;
    }
    conn_tuple_t normalized_tup = classification_ctx->tuple;
    // The side that sent this segment, as in protocol_classifier_entrypoint
    const __u8 sender = 1 << normalize_tuple(&normalized_tup);
    __u8 encrypted_sides;
    if (!classify_tls_layer(classification_ctx, &normalized_tup, &encrypted_sides)) {
        return;
    }
    skb_info_t skb_info = classification_ctx->skb_info;
    // The record header that the entry program's is_tls read and validated, in host byte order
    tls_record_header_t tls_hdr = classification_ctx->tls_hdr.hdr;
    if (tls_hdr.content_type != TLS_HANDSHAKE) {
        // The side to mark encrypted for the entry program, which then stops sending its records here
        __u8 encrypted = 0;
        if (tls_hdr.content_type == TLS_APPLICATION_DATA) {
            // Marked even without tags, such as on a connection that started before the tracer. A ClientHello with a
            // new random clears it (see protocol_classifier_entrypoint_tls_handshake_client).
            encrypted = sender;
            // The header of a TLS 1.0 or 1.1 application data record shows the version, for a connection whose
            // handshake was not observed.
            const __u16 version = tls_version_from_record(&tls_hdr);
            if (version != 0) {
                set_tls_version_from_record(classification_ctx, version);
            }
        }
        tls_info_wrapper_t* record_tags = __get_tls_enhanced_tags_wrapper(&normalized_tup);
        const bool tags_exist = record_tags != NULL;
        if (record_tags) {
            switch (tls_hdr.content_type) {
            case TLS_ALERT:
                parse_tls_alert(skb, skb_info.data_off + sizeof(tls_record_header_t), skb_info.data_end, &tls_hdr, record_tags, sender);
                return;
            case TLS_CHANGE_CIPHER_SPEC: {
                if (tls_hdr.length != TLS_CHANGE_CIPHER_SPEC_LENGTH) {
                    return;
                }
                // A TLS 1.3 ChangeCipherSpec is only for middlebox compatibility (RFC 8446 Appendix D.4) and doesn't
                // encrypt what follows: after a HelloRetryRequest, a fatal alert is still plaintext.
                const __u16 chosen_version = record_tags->info.chosen_version;
                if (chosen_version == TLS_VERSION13) {
                    return;
                }
                record_tags->encrypted_sides |= sender;
                if (chosen_version != 0) {
                    // The version is known and isn't TLS 1.3, so the side's later ChangeCipherSpec and first
                    // application data records have nothing left to tell this program: the side is marked encrypted,
                    // and a version from an application data record header is only taken when none is known.
                    encrypted = sender;
                }
                break;
            }
            case TLS_APPLICATION_DATA:
                record_tags->encrypted_sides |= sender;
                break;
            }
        }
        if (encrypted) {
            mark_tls_sides_encrypted(&normalized_tup, encrypted, tags_exist);
        }
        return;
    }
    tls_info_wrapper_t* tls_info = __get_or_create_tls_enhanced_tags_wrapper(&normalized_tup);
    if (!tls_info) {
        return;
    }
    // A ServerHello that continues in the next segment is parsed there, and isn't TLS_HELLO_PARSED here, so the server
    // flight walk below only starts once a ServerHello parse ends in its first segment.
    tls_hello_bounds_t bounds = {0};
    tls_hello_status_t status = parse_tls_hello_segment(skb, classification_ctx, &normalized_tup, tls_info, false, sender, &bounds);

    if (status == TLS_HELLO_PARSED && tls_info->info.chosen_version == TLS_VERSION13) {
        // Everything the server sends after a TLS 1.3 ServerHello is encrypted, its alerts included (RFC 8446 Section
        // 5): its ChangeCipherSpec is only for middlebox compatibility. Mark the server encrypted now, rather than on
        // its first application data record. The client isn't: if it rejects the ServerHello, its alert is plaintext.
        // A HelloRetryRequest is answered by another ClientHello, which the server can still refuse in plaintext.
        // A ServerHello that continues in the next segment is left to the records that follow it.
        if (!is_tls_hello_retry_request(skb, skb_info.data_off)) {
            tls_info->encrypted_sides |= sender;
            mark_tls_sides_encrypted(&normalized_tup, sender, true);
        }
        return;
    }

    // Only a TLS 1.2 (EC)DHE key exchange has its parameters in a ServerKeyExchange. The ServerHello must end in its
    // record, which the next handshake message then starts or follows.
    if (status != TLS_HELLO_PARSED || tls_info->info.chosen_version != TLS_VERSION12 || bounds.hello_end > bounds.record_end) {
        return;
    }
    __u8 key_exchange = tls12_key_exchange(tls_info->info.cipher_suite);
    if (key_exchange == TLS_KEY_EXCHANGE_NONE) {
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
    start_tls_server_flight(skb, classification_ctx, &normalized_tup, &bounds, key_exchange, sender);
}

// protocol_classifier_entrypoint_tls_server_flight walks a TLS 1.2 server flight to its ServerKeyExchange, from the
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
