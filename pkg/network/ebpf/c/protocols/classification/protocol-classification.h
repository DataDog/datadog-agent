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

    // Exporting the conn tuple from the skb, alongside couple of relevant fields from the skb.
    if (!read_conn_tuple_skb(skb, &skb_info, &skb_tup)) {
        return;
    }

    // We support non empty TCP payloads for classification at the moment.
    if (!is_tcp(&skb_tup) || is_payload_empty(&skb_info)) {
        return;
    }

    // Normalize the tuple once for all the map lookups and updates below. The helpers that take an unnormalized tuple
    // would each inline their own copy of normalize_tuple, and this program's size is limited (see classification_progs).
    conn_tuple_t normalized_tup = skb_tup;
    normalize_tuple(&normalized_tup);

    // Snapshot the stack by value so all reads below share this one lookup. Older verifiers (e.g. 4.14) lose track
    // of a nullable map-value pointer that is held live across helper calls; a copy in our own frame has no such issue.
    // Writes still go through __get_or_create_protocol_stack.
    protocol_stack_wrapper_t *stack_entry = __get_protocol_stack_wrapper_if_exists(&normalized_tup);
    const bool stack_exists = stack_entry != NULL;
    protocol_stack_t stack = {0};
    __u8 tls_upgrade_budget = 0;
    if (stack_exists) {
        stack = stack_entry->stack;
        tls_upgrade_budget = stack_entry->tls_upgrade_budget;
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
    bool is_tls_record = false;

    // Parse the TLS record header once, up front, for both checks below (a second inlined copy costs program size).
    if (encryption_layer_known || app_layer_may_be_tls) {
        is_tls_record = is_tls(skb, skb_info.data_off, skb_info.data_end, &tls_hdr);
    }

    if (encryption_layer_known) {
        // The socket filter can't see past the encryption layer (USM's uprobes classify the inner protocol on
        // decrypted data in a separate program), so the only thing left to do here is extract ClientHello/ServerHello
        // tags. Let those records through and skip everything else, whatever the application layer: a new connection
        // that reuses a leaked connection_protocol entry's tuple must get its own handshake parsed.
        // Plaintext alerts are let through too, to record a server rejecting the ClientHello. Encrypted alerts, such
        // as the close_notify that ends a TLS 1.2 connection, are longer and skipped here.
        if (!is_tls_record || (tls_hdr.content_type != TLS_HANDSHAKE &&
                               !(tls_hdr.content_type == TLS_ALERT && tls_hdr.length == TLS_ALERT_LENGTH))) {
            return;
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

    classification_context_t *classification_ctx = classification_context_init(skb, &skb_tup, &skb_info);
    if (!classification_ctx) {
        return;
    }

    // Load information that will be later on used to route tail-calls
    if (stack_exists) {
        init_routing_cache(classification_ctx, &stack);
    } else {
        init_routing_cache(classification_ctx, NULL);
    }

    const char *buffer = &(classification_ctx->buffer.data[0]);

    protocol_stack_t *protocol_stack = NULL;

    if ((app_layer_may_be_tls || encryption_layer_known) && is_tls_record) {
        protocol_stack = __get_or_create_protocol_stack(&normalized_tup);
        if (!protocol_stack) {
            return;
        }
        // TLS classification
        update_protocol_information(classification_ctx, protocol_stack, PROTOCOL_TLS);
        if (tls_upgrade_budget > 0) {
            // The budget may have run out on another CPU since the snapshot; keep the entry open for the ServerHello.
            // The barrier keeps the compiler from moving this before the layer is set.
            barrier();
            unmark_as_fully_classified(protocol_stack);
        }
        if (tls_hdr.content_type == TLS_ALERT) {
            tls_info_t *alert_tags = __get_tls_enhanced_tags(&normalized_tup);
            if (alert_tags) {
                parse_tls_alert(skb, classification_ctx->skb_info.data_off + sizeof(tls_record_header_t), classification_ctx->skb_info.data_end, &tls_hdr, alert_tags);
            }
            return;
        }
        if (tls_hdr.content_type != TLS_HANDSHAKE) {
            // There are no handshake tags to extract, but the header of a TLS 1.0 or 1.1 application data record shows
            // the version. The server program records it, to keep this program within its size budget (see
            // TestProtocolClassifierEntrySize).
            if (tls_version_from_record(&tls_hdr) != 0) {
                bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_SERVER_PROG);
            }
            return;
        }

        // Parse TLS handshake payload
        tls_info_t *tags = __get_or_create_tls_enhanced_tags(&normalized_tup);
        if (tags) {
            // The packet is a TLS handshake, so trigger tail calls to extract metadata from the payload
            __u32 offset = classification_ctx->skb_info.data_off + sizeof(tls_record_header_t);
            __u32 data_end = classification_ctx->skb_info.data_end;
            // is_tls accepts a handshake record only if it starts with a ClientHello or a ServerHello
            if (is_tls_handshake_client_hello(skb, offset, data_end)) {
                bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_CLIENT_PROG);
            } else {
                bpf_tail_call_compat(skb, &classification_progs, CLASSIFICATION_TLS_SERVER_PROG);
            }
            return;
        }
        return;
    }

    // If we have already classified the encryption layer, we can skip the rest of the classification
    if (encryption_layer_known) {
        return;
    }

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

__maybe_unused static __always_inline void protocol_classifier_entrypoint_tls_handshake_client(struct __sk_buff *skb) {
    classification_context_t *classification_ctx = classification_context(skb);
    if (!classification_ctx) {
        return;
    }
    tls_info_wrapper_t* tls_info = get_tls_enhanced_tags_wrapper(&classification_ctx->tuple);
    if (!tls_info) {
        return;
    }
    parse_tls_hello(skb, classification_ctx->skb_info.data_off, classification_ctx->skb_info.data_end, tls_info, true);
}

__maybe_unused static __always_inline void protocol_classifier_entrypoint_tls_handshake_server(struct __sk_buff *skb) {
    classification_context_t *classification_ctx = classification_context(skb);
    if (!classification_ctx) {
        return;
    }
    // The entry program also sends TLS 1.0 and 1.1 application data records here.
    tls_record_header_t tls_hdr;
    if (read_tls_record_header(skb, classification_ctx->skb_info.data_off, classification_ctx->skb_info.data_end, &tls_hdr)) {
        const __u16 version = tls_version_from_record(&tls_hdr);
        if (version != 0) {
            set_tls_version_from_record(classification_ctx, version);
            return;
        }
    }
    tls_info_wrapper_t* tls_info = get_tls_enhanced_tags_wrapper(&classification_ctx->tuple);
    if (!tls_info) {
        return;
    }
    parse_tls_hello(skb, classification_ctx->skb_info.data_off, classification_ctx->skb_info.data_end, tls_info, false);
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
