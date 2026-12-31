#ifndef _CAPABILITIES_USAGE_TEST_H_
#define _CAPABILITIES_USAGE_TEST_H_

#include "baloum.h"

// differs from the pid of the VM so that the process context fill doesn't read the current task
#define CAPABILITIES_USAGE_TEST_TGID 4243
#define CAPABILITIES_USAGE_TEST_COOKIE 43
#define CAPABILITIES_USAGE_TEST_CAP_SYS_PTRACE (1ULL << 19)
#define CAPABILITIES_USAGE_TEST_CAP_SYS_CHROOT (1ULL << 18)

// a capability first obtained with a successful CAP_OPT_NOAUDIT check, then checked again with an audited check
// after the event that reports it: the audited check adds nothing to the attempted capabilities sent
SEC("test/capabilities_usage_noaudit_then_audited")
int test_capabilities_usage_noaudit_then_audited() {
    u32 tgid = CAPABILITIES_USAGE_TEST_TGID;
    struct pid_cache_t pid_entry = {
        .cookie = CAPABILITIES_USAGE_TEST_COOKIE,
    };
    bpf_map_update_elem(&pid_cache, &tgid, &pid_entry, BPF_ANY);

    struct capabilities_usage_key_t key = {
        .cookie = CAPABILITIES_USAGE_TEST_COOKIE,
        .tgid = tgid,
    };

    // successful CAP_OPT_NOAUDIT checks, from the host user namespace or not
    struct capabilities_usage_entry_t *entry = get_or_create_capabilities_usage(&key);
    assert_not_null(entry, "entry not created");
    record_used_cap(entry, CAPABILITIES_USAGE_TEST_CAP_SYS_PTRACE, CAPABILITIES_USAGE_TEST_CAP_SYS_PTRACE);
    assert_not_zero(is_dirty(entry), "successful noaudit check not reported");

    send_capabilities_usage_event(NULL, &key, entry);
    assert_zero(is_dirty(entry), "entry still dirty after its event");

    // audited checks of the same capability, from the host user namespace or not
    record_attempted_cap(&key, CAPABILITIES_USAGE_TEST_CAP_SYS_PTRACE, 0);
    assert_zero(is_dirty(entry), "audited check of a capability already reported as used flagged as new");
    record_attempted_cap(&key, CAPABILITIES_USAGE_TEST_CAP_SYS_PTRACE, CAPABILITIES_USAGE_TEST_CAP_SYS_PTRACE);
    assert_zero(is_dirty(entry), "host user namespace check of a capability already reported as used flagged as new");

    // another capability is still new
    record_attempted_cap(&key, CAPABILITIES_USAGE_TEST_CAP_SYS_CHROOT, 0);
    assert_not_zero(is_dirty(entry), "audited check of a new capability not flagged as new");

    bpf_map_delete_elem(&capabilities_usage, &key);
    bpf_map_delete_elem(&pid_cache, &tgid);

    return 1;
}

#endif
