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
    u64 event_approved_by_regex;
};

// automaton of the regular expression approvers, see pkg/security/probe/kfilters/regexdfa
struct regex_dfa_t {
    u64 event_mask; // event types having regular expression approvers
    u32 start; // initial state, state 0 rejects everything
    u32 padding;
    u64 accept[REGEX_DFA_MAX_STATES]; // event types each state accepts
    u16 next[REGEX_DFA_MAX_STATES][256]; // transitions, indexed by byte, byte 0 being the end of the name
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
    char value[BASENAME_FILTER_SIZE]; // including \0
};

struct event_mask_filter_t {
    u64 event_mask;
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
