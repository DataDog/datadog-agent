#ifndef _NETWORK_STATS_TEST_H_
#define _NETWORK_STATS_TEST_H_

#include "helpers/network/stats.h"
#include "baloum.h"

// differs from the pid of the VM so that the process context fill doesn't read the current task
#define NETWORK_STATS_TEST_PID 4243
#define NETWORK_STATS_TEST_NETNS 0x1234
#define NETWORK_STATS_TEST_IFINDEX 7
#define NETWORK_STATS_TEST_SPORT_BASE 1000

static __always_inline int network_stats_test_flush(void *ctx, u32 flows_count) {
    struct active_flows_t *entry = get_empty_active_flows();
    assert_not_null(entry, "unable to get active flows entry");

    entry->netns = NETWORK_STATS_TEST_NETNS;
    entry->ifindex = NETWORK_STATS_TEST_IFINDEX;
    entry->cursor = flows_count;
    for (u32 i = 0; i < ACTIVE_FLOWS_MAX_SIZE; i++) {
        entry->flows[i].tcp_udp.sport = htons(NETWORK_STATS_TEST_SPORT_BASE + i);
        entry->flows[i].l3_protocol = ETH_P_IP;
        entry->flows[i].l4_protocol = IPPROTO_UDP;
    }

    flush_network_stats(NETWORK_STATS_TEST_PID, entry, ctx, PID_EXIT);

    return 1;
}

SEC("test/network_stats_flush_1")
int test_network_stats_flush_1(void *ctx) {
    return network_stats_test_flush(ctx, 1);
}

SEC("test/network_stats_flush_127")
int test_network_stats_flush_127(void *ctx) {
    return network_stats_test_flush(ctx, ACTIVE_FLOWS_MAX_SIZE - 1);
}

SEC("test/network_stats_flush_128")
int test_network_stats_flush_128(void *ctx) {
    return network_stats_test_flush(ctx, ACTIVE_FLOWS_MAX_SIZE);
}

#endif
