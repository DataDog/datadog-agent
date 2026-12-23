#ifndef _STRUCTS_DENTRY_RESOLVER_H_
#define _STRUCTS_DENTRY_RESOLVER_H_

#include "constants/custom.h"

struct path_key_t {
    u64 ino;
    u32 mount_id;
    u32 path_id;
};

struct pid_path_key_t {
    u32 pid;
    struct path_key_t path_key;
};

// open_dpath_t is the path of an open, resolved with bpf_d_path
struct open_dpath_t {
    u32 len; // NUL included
    u32 padding;
    char path[OPEN_DPATH_MAX];
};

struct path_leaf_t {
    struct path_key_t key;
    struct path_key_t parent;
    char name[DR_MAX_SEGMENT_LENGTH + 1];
    u16 len;
    u16 __pad;
    u32 key_tag;
};

// path_key_tag mixes all fields of a path_key_t into a 32-bit tail tag so readers can
// detect concurrent BPF_MAP_TYPE_LRU_HASH slot reuse even across partial or backward copies.
// Note: eRPC readers use a compiler barrier only (no portable smp_rmb() on older eBPF kernels),
// so mid-copy tear detection relies on x86 TSO and is best-effort on arm64.
static __always_inline u32 path_key_tag(struct path_key_t key) {
    return ((u32)key.ino ^ (u32)(key.ino >> 32)) ^
           (key.mount_id * 2246822519U) ^
           (key.path_id * 3266489917U) ^
           0x9e3779b9U;
}

struct process_path_key_t {
    u32 ppid;
    u32 padding;
    struct path_key_t process_path_key;
    struct path_key_t file_path_key;
    char comm[TASK_COMM_LEN];
};

struct bind_connect_sample_key_t {
    u32 pid;
    u16 family;
    u16 port;
    u16 protocol;
    u16 padding;
    u64 addr[2];
};

struct sample_entry_t {
    u64 cookie;
    u64 last_refresh_ns;
};

struct dr_erpc_state_t {
    char *userspace_buffer;
    struct path_key_t key;
    int ret;
    int iteration;
    u32 buffer_size;
    u32 challenge;
    u16 cursor;
};

struct dr_erpc_stats_t {
    u64 count;
};

struct dentry_resolver_input_t {
    struct path_key_t key;
    struct path_key_t original_key;
    struct dentry *dentry;
    u64 event_type;
    struct {
        u32 cgroup_write_pid;
        s32 cgroup_write_retval;
    } cgroup_write_ctx;
    int callback;
    int ret;
    int iteration;
    u32 flags;
};

#endif
