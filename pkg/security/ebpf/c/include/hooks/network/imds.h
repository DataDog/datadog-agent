#ifndef _HOOKS_NETWORK_IMDS_H_
#define _HOOKS_NETWORK_IMDS_H_

#include "helpers/network/imds.h"
#include "helpers/network/parser.h"
#include "helpers/network/utils.h"
#include "perf_ring.h"

TAIL_CALL_CLASSIFIER_FNC(imds_request, struct __sk_buff *skb) {
    struct packet_t *pkt = get_packet();
    if (pkt == NULL) {
        // should never happen
        return TC_ACT_UNSPEC;
    }

    struct imds_event_t *evt = reset_imds_event(skb, pkt);
    if (evt == NULL || skb == NULL) {
        // should never happen
        return TC_ACT_UNSPEC;
    }

    u32 len = pkt->payload_len;
    evt->body_truncated = 0;
    if (len > sizeof(evt->body)) {
        len = sizeof(evt->body);
        evt->body_truncated = 1;
    }

    if (len > 1) {
        // copy IMDS request
        u64 size;
        SKB_LOAD_BYTES_SIZE(size, len, evt->body, sizeof(evt->body));
        if (bpf_skb_load_bytes(skb, pkt->offset, evt->body, size) < 0) {
            return TC_ACT_UNSPEC;
        }
        evt->body_len = size;

        send_event_with_size_ptr(skb, EVENT_IMDS, evt, offsetof(struct imds_event_t, body) + size);
    }

    // done
    return TC_ACT_UNSPEC;
}

#endif
