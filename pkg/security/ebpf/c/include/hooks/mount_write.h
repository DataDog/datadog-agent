#ifndef _HOOKS_MOUNT_WRITE_H_
#define _HOOKS_MOUNT_WRITE_H_

#include "constants/fentry_macro.h"
#include "helpers/mount_write.h"

HOOK_EXIT("mnt_want_write")
int rethook_mnt_want_write(ctx_t *ctx) {
    if (!is_mount_write_sampling_enabled()) {
        return 0;
    }
    if ((int)CTX_PARMRET(ctx) != 0) {
        clear_pending_mount_write_if_present(bpf_get_current_pid_tgid());
    }
    return 0;
}

HOOK_EXIT("mnt_want_write_file")
int rethook_mnt_want_write_file(ctx_t *ctx) {
    if (!is_mount_write_sampling_enabled()) {
        return 0;
    }
    if ((int)CTX_PARMRET(ctx) != 0) {
        clear_pending_mount_write_if_present(bpf_get_current_pid_tgid());
    }
    return 0;
}

HOOK_EXIT("mnt_want_write_file_path")
int rethook_mnt_want_write_file_path(ctx_t *ctx) {
    if (!is_mount_write_sampling_enabled()) {
        return 0;
    }
    if ((int)CTX_PARMRET(ctx) != 0) {
        clear_pending_mount_write_if_present(bpf_get_current_pid_tgid());
    }
    return 0;
}

HOOK_ENTRY("mnt_drop_write")
int hook_mnt_drop_write(ctx_t *ctx) {
    struct vfsmount *mnt = (struct vfsmount *)CTX_PARM1(ctx);
    drop_pending_mount_write(mnt);
    return 0;
}

HOOK_ENTRY("mnt_drop_write_file")
int hook_mnt_drop_write_file(ctx_t *ctx) {
    if (!is_mount_write_sampling_enabled()) {
        return 0;
    }
    struct file *file = (struct file *)CTX_PARM1(ctx);
    if (file == NULL) {
        return 0;
    }
    drop_pending_mount_write(get_path_vfsmount(get_file_f_path_addr(file)));
    return 0;
}

HOOK_ENTRY("mnt_get_write_access")
int hook_mnt_get_write_access(ctx_t *ctx) {
    struct vfsmount *mnt = (struct vfsmount *)CTX_PARM1(ctx);
    on_open_mnt_write_access_entry(mnt);
    return 0;
}

HOOK_EXIT("mnt_get_write_access")
int rethook_mnt_get_write_access(ctx_t *ctx) {
    on_open_mnt_write_access_exit((int)CTX_PARMRET(ctx));
    return 0;
}

HOOK_ENTRY("__mnt_want_write")
int hook___mnt_want_write(ctx_t *ctx) {
    struct vfsmount *mnt = (struct vfsmount *)CTX_PARM1(ctx);
    on_open_mnt_write_access_entry(mnt);
    return 0;
}

HOOK_EXIT("__mnt_want_write")
int rethook___mnt_want_write(ctx_t *ctx) {
    on_open_mnt_write_access_exit((int)CTX_PARMRET(ctx));
    return 0;
}

HOOK_EXIT("security_inode_create")
int rethook_security_inode_create(ctx_t *ctx) {
    if ((int)CTX_PARMRET(ctx) == 0) {
        arm_open_create_mount_write();
    }
    return 0;
}

HOOK_EXIT("path_openat")
int rethook_path_openat(ctx_t *ctx) {
    if (is_mount_write_sampling_enabled()) {
        clear_pending_open_mount_write_if_present(bpf_get_current_pid_tgid());
    }
    return 0;
}

HOOK_EXIT("do_dentry_open")
int rethook_do_dentry_open(ctx_t *ctx) {
    commit_or_clear_pending_open_mount_write(ctx, (int)CTX_PARMRET(ctx));
    return 0;
}

HOOK_EXIT("do_truncate")
int rethook_do_truncate(ctx_t *ctx) {
    if (is_mount_write_sampling_enabled()) {
        clear_pending_mount_write_if_present(bpf_get_current_pid_tgid());
    }
    return 0;
}

HOOK_EXIT("notify_change")
int rethook_notify_change(ctx_t *ctx) {
    if ((int)CTX_PARMRET(ctx) == 0) {
        commit_pending_mount_write(ctx);
    }
    return 0;
}

HOOK_EXIT("vfs_create")
int rethook_vfs_create(ctx_t *ctx) {
    if (!is_mount_write_sampling_enabled()) {
        return 0;
    }
    clear_pending_open_mount_write_if_present(bpf_get_current_pid_tgid());
    if ((int)CTX_PARMRET(ctx) == 0) {
        commit_pending_mount_write(ctx);
    }
    return 0;
}

HOOK_EXIT("vfs_mkdir")
int rethook_vfs_mkdir(ctx_t *ctx) {
    if (!is_mount_write_sampling_enabled()) {
        return 0;
    }
    u64 ret = CTX_PARMRET(ctx);
    u64 vfs_mkdir_returns_dentry = 0;
    LOAD_CONSTANT("vfs_mkdir_returns_dentry", vfs_mkdir_returns_dentry);
    if (vfs_mkdir_returns_dentry) {
        if ((u64)ret < (u64)-4095ULL) {
            commit_pending_mount_write(ctx);
        }
    } else if ((int)ret == 0) {
        commit_pending_mount_write(ctx);
    }
    return 0;
}

HOOK_EXIT("vfs_mknod")
int rethook_vfs_mknod(ctx_t *ctx) {
    if ((int)CTX_PARMRET(ctx) == 0) {
        commit_pending_mount_write(ctx);
    }
    return 0;
}

HOOK_EXIT("vfs_symlink")
int rethook_vfs_symlink(ctx_t *ctx) {
    if ((int)CTX_PARMRET(ctx) == 0) {
        commit_pending_mount_write(ctx);
    }
    return 0;
}

HOOK_EXIT("vfs_unlink")
int rethook_vfs_unlink(ctx_t *ctx) {
    if ((int)CTX_PARMRET(ctx) == 0) {
        commit_pending_mount_write(ctx);
    }
    return 0;
}

HOOK_EXIT("vfs_rmdir")
int rethook_vfs_rmdir(ctx_t *ctx) {
    if ((int)CTX_PARMRET(ctx) == 0) {
        commit_pending_mount_write(ctx);
    }
    return 0;
}

HOOK_EXIT("vfs_link")
int rethook_vfs_link(ctx_t *ctx) {
    if ((int)CTX_PARMRET(ctx) == 0) {
        commit_pending_mount_write(ctx);
    }
    return 0;
}

HOOK_EXIT("vfs_rename")
int rethook_vfs_rename(ctx_t *ctx) {
    if ((int)CTX_PARMRET(ctx) == 0) {
        commit_pending_mount_write(ctx);
    }
    return 0;
}

HOOK_EXIT("vfs_setxattr")
int rethook_vfs_setxattr(ctx_t *ctx) {
    if ((int)CTX_PARMRET(ctx) == 0) {
        commit_pending_mount_write(ctx);
    }
    return 0;
}

HOOK_EXIT("vfs_removexattr")
int rethook_vfs_removexattr(ctx_t *ctx) {
    if ((int)CTX_PARMRET(ctx) == 0) {
        commit_pending_mount_write(ctx);
    }
    return 0;
}

HOOK_ENTRY("vfs_fallocate")
int hook_vfs_fallocate(ctx_t *ctx) {
    struct file *file = (struct file *)CTX_PARM1(ctx);
    record_pending_mount_write_from_file(file);
    return 0;
}

HOOK_EXIT("vfs_fallocate")
int rethook_vfs_fallocate(ctx_t *ctx) {
    if ((int)CTX_PARMRET(ctx) == 0) {
        commit_pending_mount_write(ctx);
    } else if (is_mount_write_sampling_enabled()) {
        clear_pending_mount_write_if_present(bpf_get_current_pid_tgid());
    }
    return 0;
}

#endif
