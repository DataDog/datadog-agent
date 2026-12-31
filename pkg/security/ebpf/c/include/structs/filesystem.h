#ifndef _STRUCTS_FILESYSTEM_H_
#define _STRUCTS_FILESYSTEM_H_

#include "constants/custom.h"
#include "events_context.h"

struct mount_released_event_t {
    struct kevent_t event;
    u32 mount_id;
    u32 __pad;
    u64 mount_id_unique;
};

struct mount_fields_t {
    struct path_key_t root_key;
    struct path_key_t mountpoint_key;
    dev_t device;
    u32 bind_src_mount_id;
    u64 mount_id_unique;
    u64 parent_mount_id_unique;
    u64 bind_src_mount_id_unique;
    char fstype[FSTYPE_LEN];
    u16   visible;   // Is mount visible in the VFS?
    u16   detached;  // A detached mount is always not visible, but an invisible mount isn't always detached
    u32   ns_inum;
    u32   mnt_flags; // raw vfsmount mnt_flags; normalized in userspace
};

struct mount_write_sample_key_t {
    u64 cgroup_id;
    u64 mount_id_unique;
    u32 mount_id;
    u32 mount_release_gen;
};

struct pending_open_mount_write_t {
    struct mount_write_sample_key_t sample_key;
    u8 in_do_dentry_open;
    u8 armed;
    u8 pad[6];
};

#endif
