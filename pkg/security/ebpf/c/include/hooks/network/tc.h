#ifndef _HOOKS_NETWORK_TC_H_
#define _HOOKS_NETWORK_TC_H_

#include "helpers/network/parser.h"
#include "helpers/network/router.h"
#include "helpers/network/pid_resolver.h"
#include "raw.h"

SEC("classifier/ingress")
int classifier_ingress(struct __sk_buff *skb) {
    struct packet_t *pkt = parse_packet(skb, INGRESS);
    if (!pkt) {
        return TC_ACT_UNSPEC;
    }
    resolve_pid(skb, pkt, PID_RESOLUTION_DEFAULT);

    return route_pkt(skb, pkt, INGRESS);
};

SEC("classifier/egress")
int classifier_egress(struct __sk_buff *skb) {
    struct packet_t *pkt = parse_packet(skb, EGRESS);
    if (!pkt) {
        return TC_ACT_UNSPEC;
    }
    resolve_pid(skb, pkt, PID_RESOLUTION_DEFAULT);

    return route_pkt(skb, pkt, EGRESS);
};

// RAW_PACKET_COPY_SIZE sets size to len, which must be in [1, max] with max a constant not above the size of the raw
// packet data, with instructions the verifier can bound to [1, max] on their own. Written in C, the compiler is free to
// test the bounds on a copy of the length, which the verifier can't relate to the length passed to bpf_skb_load_bytes.
// It uses __asm__ __volatile__ since asm_goto_workaround.h turns asm volatile(...) into an empty statement.
#define RAW_PACKET_COPY_SIZE(size, len, max)                                                  \
    do {                                                                                     \
        size = len;                                                                          \
        __asm__ __volatile__(                                                                \
            /* equals len, and in [1, sizeof(data)] for the verifier */                      \
            "%[size] += -1\n\t"                                                              \
            "%[size] &= %[mask]\n\t"                                                         \
            "%[size] += 1\n\t"                                                               \
            "if %[size] > %[max_size] goto +1\n\t"                                           \
            "goto +1\n\t"                                                                    \
            "%[size] = %[max_size]\n\t"                                                      \
            : [size] "+r"(size)                                                              \
            : [mask] "i"(sizeof(((struct raw_packet_event_t *)0)->data) - 1),                \
              [max_size] "i"(max));                                                          \
    } while (0)

static __always_inline int prepare_raw_packet_event(struct __sk_buff *skb, struct packet_t *pkt) {
    struct raw_packet_event_t *evt = get_raw_packet_event();
    if (evt == NULL) {
        // should never happen
        return 0;
    }

    evt->process.pid = pkt->pid;
    evt->cgroup.path_key.ino = pkt->cgroup_id;

    u32 len = *(u32 *)(skb + offsetof(struct __sk_buff, len));

    if (is_l3_device()) {
        // The raw packet filters and the user space decoder expect an Ethernet frame. Devices without a link layer
        // header (WireGuard, tun, ...) get a synthetic Ethernet header with zeroed MAC addresses.
        struct ethhdr eth = {
            .h_proto = skb->protocol,
        };
        __builtin_memcpy(evt->data, &eth, sizeof(eth));

        if (len > sizeof(evt->data) - sizeof(eth)) {
            len = sizeof(evt->data) - sizeof(eth);
        }

        if (len > 1) {
            u64 size;
            RAW_PACKET_COPY_SIZE(size, len, sizeof(evt->data) - sizeof(eth));
            if (bpf_skb_load_bytes(skb, 0, evt->data + sizeof(eth), size) < 0) {
                return 0;
            }
            evt->len = skb->len + sizeof(eth);
        } else {
            evt->len = 0;
        }

        return 1;
    }

    if (len > sizeof(evt->data)) {
        len = sizeof(evt->data);
    }

    if (len > 1) {
        u64 size;
        RAW_PACKET_COPY_SIZE(size, len, sizeof(evt->data));
        if (bpf_skb_load_bytes(skb, 0, evt->data, size) < 0) {
            return 0;
        }
        evt->len = skb->len;
    } else {
        evt->len = 0;
    }

    return 1;
}

static __always_inline int is_raw_packet_enabled() {
    u32 key = 0;
    u32 *enabled = bpf_map_lookup_elem(&raw_packet_enabled, &key);
    return enabled && *enabled;
}

SEC("classifier/ingress")
int classifier_raw_packet_ingress(struct __sk_buff *skb) {
    if (!is_raw_packet_enabled()) {
        return TC_ACT_UNSPEC;
    }

    struct packet_t *pkt = parse_packet(skb, INGRESS);
    if (!pkt) {
        return TC_ACT_UNSPEC;
    }
    resolve_pid(skb, pkt, PID_RESOLUTION_DEFAULT);

    if (!is_raw_packet_allowed(pkt)) {
        return TC_ACT_UNSPEC;
    }

    if (!prepare_raw_packet_event(skb, pkt)) {
        return TC_ACT_UNSPEC;
    }

    tail_call_raw_packet_router(skb, RAW_PACKET_FILTER);

    return TC_ACT_UNSPEC;
};

SEC("classifier/egress")
int classifier_raw_packet_egress(struct __sk_buff *skb) {
    if (!is_raw_packet_enabled()) {
        return TC_ACT_UNSPEC;
    }

    struct packet_t *pkt = parse_packet(skb, EGRESS);
    if (!pkt) {
        // drop actions must not fail open on packets the parser doesn't handle (unknown L4 protocols,
        // IPv6 extension headers, ...). Drop filters match on the raw packet data, so fall back on the
        // partially parsed packet: the pid is resolved from the socket cookie or the current task.
        pkt = get_packet();
        if (!pkt) {
            return TC_ACT_UNSPEC;
        }
        pkt->network_direction = EGRESS;
    }
    resolve_pid(skb, pkt, PID_RESOLUTION_DEFAULT);

    if (pkt->pid) {
        pkt->cgroup_id = get_cgroup_id(pkt->pid);
    }

    if (!prepare_raw_packet_event(skb, pkt)) {
        return TC_ACT_UNSPEC;
    }

    // call the drop action
    if (pkt->pid > 0 || pkt->cgroup_id > 0) {
        tail_call_raw_packet_router(skb, RAW_PACKET_DROP_ACTION);
    }

    // mostly a rate limiter
    if (!is_raw_packet_allowed(pkt)) {
        return TC_ACT_UNSPEC;
    }

    // call regular filter
    tail_call_raw_packet_router(skb, RAW_PACKET_FILTER);

    return TC_ACT_UNSPEC;
};

#endif
