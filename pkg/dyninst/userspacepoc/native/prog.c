// The dyninst program (pkg/dyninst/ebpf/event.c), compiled natively against
// the headers in shim/, plus a table of its maps and load-time constants for
// native.c. Everything here has hidden visibility.
#include "event.c"

#include "native.h"

#define DN_MAP_ENTRY(m)                                                        \
  {#m,                                                                         \
   &(m).dn_state,                                                              \
   DN_MAP_TYPE(&(m)),                                                          \
   sizeof(*(m).key),                                                           \
   sizeof(*(m).value),                                                         \
   DN_MAP_MAX(&(m))},
#define DN_RINGBUF_ENTRY(m)                                                    \
  {#m, &(m).dn_state, DN_MAP_TYPE(&(m)), 0, 0, DN_MAP_MAX(&(m))},

const struct dn_map_desc dn_map_descs[] = {
    DN_MAP_ENTRY(filter_loop_state_buf)
    DN_MAP_ENTRY(stack_machine_buf)
    DN_MAP_ENTRY(walk_stack_ctx_buf)
    DN_MAP_ENTRY(in_progress_calls)
    DN_MAP_ENTRY(decision_by_trace)
    DN_MAP_ENTRY(coord_scratch_buf)
    DN_MAP_ENTRY(stack_machine_code)
    DN_MAP_ENTRY(type_ids)
    DN_MAP_ENTRY(type_info)
    DN_MAP_ENTRY(throttler_params)
    DN_MAP_ENTRY(probe_params)
    DN_MAP_ENTRY(stats_buf)
    DN_MAP_ENTRY(metrics_buf)
    DN_MAP_ENTRY(go_runtime_types)
    DN_MAP_ENTRY(go_runtime_type_ids)
    DN_MAP_ENTRY(go_runtime_type_direct_ids)
    DN_MAP_ENTRY(pointers_queue_shards_map)
    DN_RINGBUF_ENTRY(out_ringbuf)
    DN_RINGBUF_ENTRY(drop_notify_ringbuf)
    DN_MAP_ENTRY(drop_notify_lost_at)
    DN_MAP_ENTRY(drop_notify_scratch)
    DN_MAP_ENTRY(events_scratch_buf_map)
    DN_MAP_ENTRY(moduledata_buf)
    DN_MAP_ENTRY(throttler_buf)
    DN_MAP_ENTRY(thread_regs)
    DN_MAP_ENTRY(target_stack_hash_set)
    DN_MAP_ENTRY(in_progress_calls_buf)
    {0},
};

#define DN_VAR_ENTRY(v) {#v, (void*)&(v), sizeof(v)},

const struct dn_var_desc dn_var_descs[] = {
    DN_VAR_ENTRY(VARIABLE_runtime_dot_firstmoduledata)
    DN_VAR_ENTRY(OFFSET_runtime_dot_moduledata__types)
    DN_VAR_ENTRY(OFFSET_runtime_dot_moduledata__etypes)
    DN_VAR_ENTRY(OFFSET_runtime_dot_g__goid)
    DN_VAR_ENTRY(OFFSET_runtime_dot_g__stack)
    DN_VAR_ENTRY(OFFSET_runtime_dot_g__m)
    DN_VAR_ENTRY(OFFSET_runtime_dot_m__curg)
    DN_VAR_ENTRY(OFFSET_runtime_dot_stack__hi)
    DN_VAR_ENTRY(OFFSET_runtime_dot_g___panic)
    DN_VAR_ENTRY(OFFSET_runtime_dot__panic__arg)
    DN_VAR_ENTRY(OFFSET_runtime_dot__panic__startSP)
    DN_VAR_ENTRY(OFFSET_runtime_dot__panic__sp)
    DN_VAR_ENTRY(OFFSET_runtime_dot__panic__recovered)
    DN_VAR_ENTRY(OFFSET_runtime_dot__panic__goexit)
    DN_VAR_ENTRY(prog_id)
    DN_VAR_ENTRY(stack_machine_code_len)
    DN_VAR_ENTRY(stack_machine_code_max_op)
    DN_VAR_ENTRY(chase_pointers_entrypoint)
    DN_VAR_ENTRY(num_types)
    DN_VAR_ENTRY(num_throttlers)
    DN_VAR_ENTRY(num_probe_params)
    DN_VAR_ENTRY(num_go_runtime_types)
    DN_VAR_ENTRY(trace_context_type_id)
    DN_VAR_ENTRY(VARIABLE_runtime_dot_useAeshash)
    DN_VAR_ENTRY(VARIABLE_runtime_dot_aeskeysched)
    DN_VAR_ENTRY(is_arm64)
    DN_VAR_ENTRY(session_throttler_idx)
    {0},
};

int dn_prog_entry(struct pt_regs* regs) { return probe_run_with_cookie(regs); }

// Each binary search over a map (DEFINE_BINARY_SEARCH) caches its iteration
// count, which it computes from the constant bounding the map on its first
// call. Under eBPF, every load of the program starts with fresh globals.
// Here the globals outlive a load: a count cached for an earlier program
// with fewer types stops a later program's search before it reaches its
// entry, and the search returns a neighbor's, so the program captures
// objects with another type's size and enqueue code.
void dn_reset_caches(void) {
  lookup_type_info_by_type_id_n = UNINITIALIZED_N;
  lookup_type_id_by_go_runtime_type_n = UNINITIALIZED_N;
}
