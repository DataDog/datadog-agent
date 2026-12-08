#ifndef _STRUCTS_FILTER_H_
#define _STRUCTS_FILTER_H_

#include "constants/custom.h"
#include "constants/enums.h"
#include "dentry_resolver.h"

struct policy_t {
    char mode;
};

// Approvers

struct approver_stats_t {
    u64 event_rejected;
    u64 event_approved_by_policy;
    u64 event_approved_by_basename;
    u64 event_approved_by_flag;
    u64 event_approved_by_auid;
    u64 event_approved_by_in_upper_layer;
    u64 event_approved_by_basename_flags;
    u64 event_approved_by_ancestor;
    u64 event_approved_by_ancestor_flags;
    u64 event_approved_by_ancestor_fallback;
};

struct event_sample_stats_t {
    u64 events_total;
    u64 events_sampled;
    u64 max_pressure;
    u64 sent_below_threshold;
    u64 allowed_between;
    u64 dropped_between;
    u64 dropped_above_critical;
};

struct basename_t {
    u8 type; // enum BASENAME_APPROVER_TYPE
    u8 depth; // depth of the folder from the root for the ancestor types, 0 for the others
    char value[BASENAME_FILTER_SIZE]; // including \0
};

struct event_mask_filter_t {
    u64 event_mask;
};

// has to be in sync with basenameFilter on the userspace side
struct basename_filter_t {
    u64 event_mask; // event types approved on the basename alone
    u32 open_flags; // an open is also approved if it has one of these flags
    u8 open_rdonly; // an open is also approved if it is read-only
    u8 padding[3];
};

struct u32_flags_filter_t {
    u32 flags;
    u8 is_set;
};

struct u64_flags_filter_t {
    u64 flags;
    u8 is_set;
};

struct u32_range_filter_t {
    u32 min;
    u32 max;
};

// Discarders

struct discarder_stats_t {
    u64 discarders_added;
    u64 event_discarded;
};

struct discarder_params_t {
    u64 event_mask;
    u64 timestamps[EVENT_LAST_DISCARDER + 1 - EVENT_FIRST_DISCARDER];
    u64 expire_at;
    u32 is_retained;
    u32 revision;
};

struct inode_discarder_params_t {
    struct discarder_params_t params;
    u32 mount_revision;
};

struct inode_discarder_t {
    struct path_key_t path_key;
    u32 is_leaf;
    u32 padding;
};

struct is_discarded_by_inode_t {
    u64 event_type;
    struct inode_discarder_t discarder;
    u64 now;
};

struct auid_discarder_params_t {
    u64 event_mask;
    u32 revision;
};

#endif
