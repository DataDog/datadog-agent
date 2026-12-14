#ifndef _HOOKS_NETWORK_RAW_H_
#define _HOOKS_NETWORK_RAW_H_

#include "helpers/network/parser.h"
#include "helpers/network/raw.h"
#include "perf_ring.h"

static __always_inline int send_raw_packet_event(struct __sk_buff *skb, struct packet_t *pkt, u32 event_type, u32 action) {
    struct raw_packet_event_t *evt = get_raw_packet_event();
    if (evt == NULL || skb == NULL || evt->len == 0) {
        // should never happen
        return TC_ACT_UNSPEC;
    }

    // process context
    fill_network_process_context_from_pkt(&evt->process, pkt);

    // reset and fill span context unconditionally
    reset_span_context(&evt->span, &evt->go_labels);

    u64 sched_cls_has_current_pid_tgid_helper = 0;
    LOAD_CONSTANT("sched_cls_has_current_pid_tgid_helper", sched_cls_has_current_pid_tgid_helper);
    if (sched_cls_has_current_pid_tgid_helper) {
        fill_span_context(&evt->span, &evt->go_labels);
    }

    fill_network_device_context_from_pkt(&evt->device, skb, pkt);

    u64 len = evt->len + offsetof(struct raw_packet_event_t, data);
    if (len > offsetof(struct raw_packet_event_t, filter_index)) {
        len = offsetof(struct raw_packet_event_t, filter_index);
    }

    send_event_with_size_ptr(skb, event_type, evt, len);

    return action;
}

TAIL_CALL_CLASSIFIER_FNC(raw_packet_sender, struct __sk_buff *skb) {
    struct packet_t *pkt = get_packet();
    if (pkt == NULL) {
        // should never happen
        return TC_ACT_UNSPEC;
    }

    // mostly a rate limiter
    if (!is_raw_packet_allowed(pkt)) {
        return TC_ACT_UNSPEC;
    }

    struct raw_packet_event_t *evt = get_raw_packet_event();
    if (evt == NULL) {
        // should never happen
        return TC_ACT_UNSPEC;
    }

    u64 rate = 10;
    LOAD_CONSTANT("raw_packet_limiter_rate", rate);

    u32 index = evt->filter_index;
    if (!array_limiter_allow(&raw_packet_filter_rate_limiters, index, rate, 1)) {
        // a following filter may match this packet too and still have budget (at most ~15 resumes, 2 of the 33 tail calls each)
        evt->next_filter = index + 1;
        tail_call_raw_packet_router(skb, RAW_PACKET_FILTER);
        return TC_ACT_UNSPEC;
    }

    return send_raw_packet_event(skb, pkt, EVENT_RAW_PACKET_FILTER, TC_ACT_UNSPEC);
}

TAIL_CALL_CLASSIFIER_FNC(raw_packet_drop_action_cb, struct __sk_buff *skb) {
    struct packet_t *pkt = get_packet();
    if (pkt == NULL) {
        // should never happen
        return TC_ACT_UNSPEC;
    }

    if (!global_limiter_allow(RAW_PACKET_ACTION_LIMITER, 1, 1)) {
        return TC_ACT_SHOT;
    }

    return send_raw_packet_event(skb, pkt, EVENT_RAW_PACKET_ACTION, TC_ACT_SHOT);
}

#endif
