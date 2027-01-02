#ifndef _DENTRY_RESOLVER_TEST_H_
#define _DENTRY_RESOLVER_TEST_H_

static __always_inline void insert_test_leaf(
    struct path_key_t map_key,
    struct path_key_t value_key,
    struct path_key_t parent,
    const char *name,
    u16 len,
    u32 tag
) {
    struct path_leaf_t *leaf = baloum_malloc(sizeof(struct path_leaf_t));
    if (!leaf) {
        return;
    }
    leaf->key = value_key;
    leaf->parent = parent;
    leaf->len = len;
    leaf->__pad = 0;
    leaf->key_tag = tag;
    bpf_probe_read(leaf->name, len, name);
    bpf_map_update_elem(&pathnames, &map_key, leaf, BPF_ANY);
}

SEC("test/run_erpc_mmap")
int test_run_erpc_mmap(ctx_t *ctx) {
    return dentry_resolver_erpc_mmap(ctx, KPROBE_OR_FENTRY_TYPE);
}

SEC("test/run_erpc_write_user")
int test_run_erpc_write_user(ctx_t *ctx) {
    return dentry_resolver_erpc_write_user(ctx, KPROBE_OR_FENTRY_TYPE);
}

static __always_inline int run_erpc_test(struct path_key_t start_key, u32 challenge, const char *section, char **out_buf, struct dr_erpc_state_t **out_state) {
    u32 zero = 0;
    struct dr_erpc_state_t *state = bpf_map_lookup_elem(&dr_erpc_state, &zero);
    assert_not_null(state, "dr_erpc_state lookup failed");

    char *buf = bpf_map_lookup_elem(&dr_erpc_buffer, &zero);
    assert_not_null(buf, "dr_erpc_buffer lookup failed");

    for (int i = 0; i < 64; i++) {
        ((u64 *)buf)[i] = 0;
    }

    u32 miss_key = DR_ERPC_CACHE_MISS;
    struct dr_erpc_stats_t *stats = bpf_map_lookup_elem(&dr_erpc_stats_fb, &miss_key);
    assert_not_null(stats, "dr_erpc_stats_fb lookup failed");
    stats->count = 0;

    u32 mismatch_key = DR_ERPC_KEY_MISMATCH;
    struct dr_erpc_stats_t *mismatch_stats = bpf_map_lookup_elem(&dr_erpc_stats_fb, &mismatch_key);
    assert_not_null(mismatch_stats, "dr_erpc_stats_fb key_mismatch lookup failed");
    mismatch_stats->count = 0;

    u32 buf_err_key = DR_ERPC_BUFFER_SIZE;
    struct dr_erpc_stats_t *buf_err_stats = bpf_map_lookup_elem(&dr_erpc_stats_fb, &buf_err_key);
    assert_not_null(buf_err_stats, "dr_erpc_stats_fb buffer_size lookup failed");
    buf_err_stats->count = 0;

    state->userspace_buffer = buf;
    state->key = start_key;
    state->buffer_size = DR_ERPC_BUFFER_LENGTH;
    state->challenge = challenge;
    state->cursor = 0;
    state->iteration = 0;
    state->ret = 0;

    struct baloum_ctx bctx = {};
    baloum_call(&bctx, section);

    *out_buf = buf;
    *out_state = state;
    return 0;
}

static __always_inline int run_valid_path_case(const char *section) {
    const u32 mount_id = 76;
    const u32 high_id = 0x00010000;
    struct path_key_t tmp_key = { .ino = 1001, .mount_id = mount_id, .path_id = high_id | 1 };
    struct path_key_t run_key = { .ino = 1002, .mount_id = mount_id, .path_id = high_id };
    struct path_key_t dd_key = { .ino = 1003, .mount_id = mount_id, .path_id = high_id };
    struct path_key_t opt_key = { .ino = 1004, .mount_id = mount_id, .path_id = high_id };
    struct path_key_t root_key = { .ino = 128, .mount_id = mount_id, .path_id = high_id };
    struct path_key_t zero_key = {};

    char s_tmp[] = "registry.json.tmp1436701283";
    char s_run[] = "run";
    char s_dd[] = "datadog-agent";
    char s_opt[] = "opt";
    char s_root[] = "/";

    insert_test_leaf(tmp_key, tmp_key, run_key, s_tmp, sizeof(s_tmp), path_key_tag(tmp_key));
    insert_test_leaf(run_key, run_key, dd_key, s_run, sizeof(s_run), path_key_tag(run_key));
    insert_test_leaf(dd_key, dd_key, opt_key, s_dd, sizeof(s_dd), path_key_tag(dd_key));
    insert_test_leaf(opt_key, opt_key, root_key, s_opt, sizeof(s_opt), path_key_tag(opt_key));
    insert_test_leaf(root_key, root_key, zero_key, s_root, sizeof(s_root), path_key_tag(root_key));

    const u32 challenge = 0x12345678;
    char *buf = NULL;
    struct dr_erpc_state_t *state = NULL;
    if (run_erpc_test(tmp_key, challenge, section, &buf, &state) < 0) {
        return -1;
    }

    assert_equals(state->key.ino, 0, "valid walk should terminate at root");

    u32 miss_key = DR_ERPC_CACHE_MISS;
    struct dr_erpc_stats_t *stats = bpf_map_lookup_elem(&dr_erpc_stats_fb, &miss_key);
    assert_not_null(stats, "stats lookup failed");
    assert_equals(stats->count, 0, "valid walk should not record cache_miss");

    u32 mismatch_key = DR_ERPC_KEY_MISMATCH;
    struct dr_erpc_stats_t *mismatch_stats = bpf_map_lookup_elem(&dr_erpc_stats_fb, &mismatch_key);
    assert_not_null(mismatch_stats, "mismatch stats lookup failed");
    assert_equals(mismatch_stats->count, 0, "valid walk should not record key_mismatch");

    // Offset of root segment: (16+28) + (16+4) + (16+14) + (16+4) = 114
    const u32 root_offset = 114;
    u32 got_challenge = *(u32 *)(buf + root_offset + 12);
    assert_equals(got_challenge, challenge, "root segment should carry challenge");
    assert_equals(buf[root_offset + 16], '/', "root segment should contain '/'");

    return 1;
}

static __always_inline int run_recycled_lru_slot_case(const char *section) {
    const u32 mount_id = 76;
    const u32 high_id = 0x00010000;
    struct path_key_t tmp_key = { .ino = 1001, .mount_id = mount_id, .path_id = high_id | 1 };
    struct path_key_t run_key = { .ino = 1002, .mount_id = mount_id, .path_id = high_id };
    struct path_key_t dd_key = { .ino = 1003, .mount_id = mount_id, .path_id = high_id };
    struct path_key_t opt_key = { .ino = 1004, .mount_id = mount_id, .path_id = high_id };
    struct path_key_t root_key = { .ino = 128, .mount_id = mount_id, .path_id = high_id };

    struct path_key_t passwd_key = { .ino = 2001, .mount_id = mount_id, .path_id = high_id | 2 };
    struct path_key_t etc_key = { .ino = 2002, .mount_id = mount_id, .path_id = high_id };
    struct path_key_t root_key_2 = { .ino = 128, .mount_id = mount_id, .path_id = high_id | 2 };
    struct path_key_t zero_key = {};

    char s_tmp[] = "registry.json.tmp1436701283";
    char s_run[] = "run";
    char s_dd[] = "datadog-agent";
    char s_opt[] = "opt";
    char s_passwd[] = "passwd";
    char s_etc[] = "etc";
    char s_root[] = "/";

    insert_test_leaf(tmp_key, tmp_key, run_key, s_tmp, sizeof(s_tmp), path_key_tag(tmp_key));
    insert_test_leaf(run_key, run_key, dd_key, s_run, sizeof(s_run), path_key_tag(run_key));
    insert_test_leaf(dd_key, dd_key, opt_key, s_dd, sizeof(s_dd), path_key_tag(dd_key));
    insert_test_leaf(opt_key, opt_key, root_key, s_opt, sizeof(s_opt), path_key_tag(opt_key));

    // Simulate concurrent BPF_MAP_TYPE_LRU_HASH slot reuse: looking up root_key returns
    // a slot already overwritten in-place by /etc/passwd.
    insert_test_leaf(root_key, passwd_key, etc_key, s_passwd, sizeof(s_passwd), path_key_tag(passwd_key));
    insert_test_leaf(etc_key, etc_key, root_key_2, s_etc, sizeof(s_etc), path_key_tag(etc_key));
    insert_test_leaf(root_key_2, root_key_2, zero_key, s_root, sizeof(s_root), path_key_tag(root_key_2));

    const u32 challenge = 0x12345678;
    char *buf = NULL;
    struct dr_erpc_state_t *state = NULL;
    if (run_erpc_test(tmp_key, challenge, section, &buf, &state) < 0) {
        return -1;
    }

    u32 miss_key = DR_ERPC_CACHE_MISS;
    struct dr_erpc_stats_t *stats = bpf_map_lookup_elem(&dr_erpc_stats_fb, &miss_key);
    assert_not_null(stats, "stats lookup failed");
    assert_equals(stats->count, 0, "recycled LRU slot must not report DR_ERPC_CACHE_MISS");

    u32 mismatch_key = DR_ERPC_KEY_MISMATCH;
    struct dr_erpc_stats_t *mismatch_stats = bpf_map_lookup_elem(&dr_erpc_stats_fb, &mismatch_key);
    assert_not_null(mismatch_stats, "mismatch stats lookup failed");
    assert_equals(mismatch_stats->count, 1, "recycled LRU slot must report DR_ERPC_KEY_MISMATCH");

    // Must stop at root_key (128) and NOT follow passwd's parent (etc_key -> root_key_2 -> 0)
    assert_equals(state->key.ino, 128, "walk must abort at recycled root_key");

    // Challenge must NOT be written at root_offset (114) so userspace rejects the eRPC response
    const u32 root_offset = 114;
    u32 got_challenge = *(u32 *)(buf + root_offset + 12);
    assert_not_equals(got_challenge, challenge, "recycled slot must not stamp challenge in eRPC buffer");

    return 1;
}

static __always_inline int run_torn_tail_tag_case(const char *section) {
    const u32 mount_id = 76;
    const u32 high_id = 0x00010000;
    struct path_key_t opt_key = { .ino = 1004, .mount_id = mount_id, .path_id = high_id | 3 };
    struct path_key_t root_key = { .ino = 128, .mount_id = mount_id, .path_id = high_id };
    struct path_key_t passwd_key = { .ino = 2001, .mount_id = mount_id, .path_id = high_id | 2 };
    struct path_key_t etc_key = { .ino = 2002, .mount_id = mount_id, .path_id = high_id };
    struct path_key_t root_key_2 = { .ino = 128, .mount_id = mount_id, .path_id = high_id | 2 };
    struct path_key_t zero_key = {};

    char s_opt[] = "opt";
    char s_passwd[] = "passwd";
    char s_etc[] = "etc";
    char s_root[] = "/";

    insert_test_leaf(opt_key, opt_key, root_key, s_opt, sizeof(s_opt), path_key_tag(opt_key));

    // Simulate torn backward copy: head key still matches root_key while tail key_tag and
    // payload belong to passwd_key.
    insert_test_leaf(root_key, root_key, etc_key, s_passwd, sizeof(s_passwd), path_key_tag(passwd_key));
    insert_test_leaf(etc_key, etc_key, root_key_2, s_etc, sizeof(s_etc), path_key_tag(etc_key));
    insert_test_leaf(root_key_2, root_key_2, zero_key, s_root, sizeof(s_root), path_key_tag(root_key_2));

    const u32 challenge = 0x23456789;
    char *buf = NULL;
    struct dr_erpc_state_t *state = NULL;
    if (run_erpc_test(opt_key, challenge, section, &buf, &state) < 0) {
        return -1;
    }

    u32 miss_key = DR_ERPC_CACHE_MISS;
    struct dr_erpc_stats_t *stats = bpf_map_lookup_elem(&dr_erpc_stats_fb, &miss_key);
    assert_not_null(stats, "stats lookup failed");
    assert_equals(stats->count, 0, "torn tail tag must not report DR_ERPC_CACHE_MISS");

    u32 mismatch_key = DR_ERPC_KEY_MISMATCH;
    struct dr_erpc_stats_t *mismatch_stats = bpf_map_lookup_elem(&dr_erpc_stats_fb, &mismatch_key);
    assert_not_null(mismatch_stats, "mismatch stats lookup failed");
    assert_equals(mismatch_stats->count, 1, "torn tail tag must report DR_ERPC_KEY_MISMATCH");

    const u32 root_offset = 20; // 16 + 4 for "opt\0"
    u32 got_challenge = *(u32 *)(buf + root_offset + 12);
    assert_not_equals(got_challenge, challenge, "torn slot must not stamp challenge in eRPC buffer");

    return 1;
}

SEC("test/dentry_erpc_valid_path")
int test_dentry_erpc_valid_path() {
    return run_valid_path_case("test/run_erpc_mmap");
}

SEC("test/dentry_erpc_recycled_lru_slot")
int test_dentry_erpc_recycled_lru_slot() {
    return run_recycled_lru_slot_case("test/run_erpc_mmap");
}

SEC("test/dentry_erpc_torn_tail_tag")
int test_dentry_erpc_torn_tail_tag() {
    return run_torn_tail_tag_case("test/run_erpc_mmap");
}

SEC("test/dentry_erpc_write_user_valid_path")
int test_dentry_erpc_write_user_valid_path() {
    return run_valid_path_case("test/run_erpc_write_user");
}

SEC("test/dentry_erpc_write_user_recycled_lru_slot")
int test_dentry_erpc_write_user_recycled_lru_slot() {
    return run_recycled_lru_slot_case("test/run_erpc_write_user");
}

SEC("test/dentry_erpc_write_user_torn_tail_tag")
int test_dentry_erpc_write_user_torn_tail_tag() {
    return run_torn_tail_tag_case("test/run_erpc_write_user");
}

SEC("test/dentry_erpc_write_user_buffer_bounds")
int test_dentry_erpc_write_user_buffer_bounds() {
    const u32 mount_id = 76;
    const u32 high_id = 0x00010000;
    struct path_key_t root_key = { .ino = 128, .mount_id = mount_id, .path_id = high_id };
    struct path_key_t zero_key = {};
    char s_root[] = "/";

    insert_test_leaf(root_key, root_key, zero_key, s_root, sizeof(s_root), path_key_tag(root_key));

    u32 zero = 0;
    struct dr_erpc_state_t *state = bpf_map_lookup_elem(&dr_erpc_state, &zero);
    assert_not_null(state, "dr_erpc_state lookup failed");

    char *buf = bpf_map_lookup_elem(&dr_erpc_buffer, &zero);
    assert_not_null(buf, "dr_erpc_buffer lookup failed");

    u32 buf_err_key = DR_ERPC_BUFFER_SIZE;
    struct dr_erpc_stats_t *buf_err_stats = bpf_map_lookup_elem(&dr_erpc_stats_fb, &buf_err_key);
    assert_not_null(buf_err_stats, "dr_erpc_stats_fb buffer_size lookup failed");
    buf_err_stats->count = 0;

    // Buffer has room for sizeof(key) + len (16 + 2 = 18 < 64), but NOT for the fixed
    // (DR_MAX_SEGMENT_LENGTH + 1)-byte name copy (16 + 256 = 272 > 64).
    state->userspace_buffer = buf;
    state->key = root_key;
    state->buffer_size = 64;
    state->challenge = 0x3456789a;
    state->cursor = 0;
    state->iteration = 0;
    state->ret = 0;

    struct baloum_ctx bctx = {};
    baloum_call(&bctx, "test/run_erpc_write_user");

    assert_equals(buf_err_stats->count, 1, "short buffer must report DR_ERPC_BUFFER_SIZE instead of overflowing");
    assert_equals(state->cursor, 0, "cursor must not advance on buffer size rejection");
    return 1;
}

// Synthetic kernel layout matching the constants rewritten by newDentryVM in Go:
// dentry_d_parent_offset=0, dentry_d_inode_offset=8, dentry_d_name_offset=16, qstr_name_offset=0, inode_ino_offset=0.
struct test_fake_inode_t {
    unsigned long ino;
};

struct test_fake_dentry_t {
    struct test_fake_dentry_t *d_parent;
    struct test_fake_inode_t *d_inode;
    const char *d_name_ptr;
};

static __always_inline struct test_fake_dentry_t *alloc_fake_dentry(
    struct test_fake_dentry_t *parent,
    unsigned long ino,
    const char *name,
    u32 name_len
) {
    struct test_fake_inode_t *inode = baloum_malloc(sizeof(struct test_fake_inode_t));
    struct test_fake_dentry_t *d = baloum_malloc(sizeof(struct test_fake_dentry_t));
    char *name_buf = baloum_malloc(name_len);
    if (!inode || !d || !name_buf) {
        return NULL;
    }
    inode->ino = ino;
    bpf_probe_read(name_buf, name_len, name);
    d->d_parent = parent ? parent : d;
    d->d_inode = inode;
    d->d_name_ptr = name_buf;
    return d;
}

SEC("test/run_resolve_dentry")
int test_run_resolve_dentry(ctx_t *ctx) {
    struct dentry_resolver_input_t *input = peek_resolver_inputs(EVENT_ANY);
    if (!input) {
        return -1;
    }
    return resolve_dentry_tail_call(ctx, input);
}

SEC("test/resolve_dentry_populates_key_and_tag")
int test_resolve_dentry_populates_key_and_tag() {
    char s_root[] = "/";
    char s_opt[] = "opt";
    char s_file[] = "file";

    struct test_fake_dentry_t *d_root = alloc_fake_dentry(NULL, 128, s_root, sizeof(s_root));
    struct test_fake_dentry_t *d_opt = alloc_fake_dentry(d_root, 1004, s_opt, sizeof(s_opt));
    struct test_fake_dentry_t *d_file = alloc_fake_dentry(d_opt, 1001, s_file, sizeof(s_file));
    assert_not_null(d_root, "alloc d_root failed");
    assert_not_null(d_opt, "alloc d_opt failed");
    assert_not_null(d_file, "alloc d_file failed");

    const u32 mount_id = 76;
    const u32 high_id = 0x00020000;
    struct path_key_t file_key = { .ino = 1001, .mount_id = mount_id, .path_id = high_id | 5 };
    struct path_key_t opt_key = { .ino = 1004, .mount_id = mount_id, .path_id = high_id };
    struct path_key_t root_key = { .ino = 128, .mount_id = mount_id, .path_id = high_id };

    struct dentry_resolver_input_t input = {
        .key = file_key,
        .original_key = file_key,
        .dentry = (struct dentry *)d_file,
        .iteration = 1,
        .flags = 0,
    };
    cache_dentry_resolver_input(&input);

    struct baloum_ctx bctx = {};
    int ret = baloum_call(&bctx, "test/run_resolve_dentry");
    assert_equals(ret, 3, "resolve_dentry_tail_call should walk 3 segments");

    struct path_leaf_t *leaf = bpf_map_lookup_elem(&pathnames, &file_key);
    assert_not_null(leaf, "file_key missing from pathnames");
    // Cross-language golden value shared with TestPathLeafLayoutAndMarshal in Go.
    assert_equals(leaf->key_tag, 0x75c00635U, "file_key tag must match Go PathKeyTag golden value");
    assert_equals(path_leaf_matches_key(leaf, &file_key, path_key_tag(file_key)), 1, "file_key leaf key/tag mismatch");
    assert_equals(leaf->parent.ino, 1004, "file_key parent ino mismatch");
    assert_equals(leaf->parent.path_id, high_id, "file_key parent path_id should mask low bits");

    struct path_key_t key64 = { .ino = 0x0102030405060708ULL, .mount_id = mount_id, .path_id = 0x00010002 };
    assert_equals(path_key_tag(key64), 0x6b913a9bU, "64-bit inode tag must match Go PathKeyTag golden value");

    leaf = bpf_map_lookup_elem(&pathnames, &opt_key);
    assert_not_null(leaf, "opt_key missing from pathnames");
    assert_equals(path_leaf_matches_key(leaf, &opt_key, path_key_tag(opt_key)), 1, "opt_key leaf key/tag mismatch");
    assert_equals(leaf->parent.ino, 128, "opt_key parent ino mismatch");

    leaf = bpf_map_lookup_elem(&pathnames, &root_key);
    assert_not_null(leaf, "root_key missing from pathnames");
    assert_equals(path_leaf_matches_key(leaf, &root_key, path_key_tag(root_key)), 1, "root_key leaf key/tag mismatch");
    assert_equals(leaf->parent.ino, 0, "root_key parent ino should be 0");

    return 1;
}

SEC("test/resolve_dentry_max_tail_call_sentinel")
int test_resolve_dentry_max_tail_call_sentinel() {
    char s_seg[] = "a";

    // Build a chain deeper than DR_MAX_ITERATION_DEPTH so resolve_dentry_tail_call hits the
    // DR_MAX_TAIL_CALL truncation sentinel path after DR_MAX_ITERATION_DEPTH iterations.
    struct test_fake_dentry_t *parent = alloc_fake_dentry(NULL, 5000, s_seg, sizeof(s_seg));
    assert_not_null(parent, "alloc sentinel parent failed");

    struct test_fake_dentry_t *cur = parent;
    for (int i = 0; i < DR_MAX_ITERATION_DEPTH; i++) {
        cur = alloc_fake_dentry(cur, 5001 + i, s_seg, sizeof(s_seg));
        assert_not_null(cur, "alloc chain dentry failed");
    }

    const u32 mount_id = 76;
    const u32 high_id = 0x00030000;
    struct path_key_t start_key = { .ino = 5000 + DR_MAX_ITERATION_DEPTH, .mount_id = mount_id, .path_id = high_id | 7 };
    struct path_key_t sentinel_key = { .ino = 5000, .mount_id = mount_id, .path_id = high_id };

    struct dentry_resolver_input_t input = {
        .key = start_key,
        .original_key = start_key,
        .dentry = (struct dentry *)cur,
        .iteration = DR_MAX_TAIL_CALL,
        .flags = 0,
    };
    cache_dentry_resolver_input(&input);

    struct baloum_ctx bctx = {};
    int ret = baloum_call(&bctx, "test/run_resolve_dentry");
    assert_equals(ret, DR_MAX_ITERATION_DEPTH, "resolve_dentry_tail_call should stop at DR_MAX_ITERATION_DEPTH");

    struct path_leaf_t *sentinel = bpf_map_lookup_elem(&pathnames, &sentinel_key);
    assert_not_null(sentinel, "truncation sentinel missing from pathnames");
    assert_equals(path_leaf_matches_key(sentinel, &sentinel_key, path_key_tag(sentinel_key)), 1, "sentinel key/tag mismatch");
    assert_equals(sentinel->name[0], 0, "sentinel name must be empty");
    assert_equals(sentinel->len, 1, "sentinel len must be 1");
    assert_equals(sentinel->parent.ino, 0, "sentinel parent ino must be 0");

    return 1;
}

#endif
