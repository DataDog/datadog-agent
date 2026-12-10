#ifndef __DYNINST_STRING_EXPRESSIONS_H__
#define __DYNINST_STRING_EXPRESSIONS_H__

// Keep these limits in sync with exprlang/regex.go and ir/expression.go.
#define STRING_EXPR_MAX_BYTES 255
#define STRING_REGEX_MAX_STATES 128
#define STRING_REGEX_MAX_CLASSES 256
#define STRING_REGEX_ACCEPT 255

typedef struct string_contains_ctx {
  scratch_buf_t* buf;
  buf_offset_t source;
  buf_offset_t needle;
  uint32_t needle_len;
  bool matched;
} string_contains_ctx_t;

static long string_contains_loop(unsigned long i, void* opaque) {
  string_contains_ctx_t* ctx = opaque;
  if (sm_cmp_eq_bytes(ctx->buf, ctx->source + i, ctx->needle,
                      ctx->needle_len)) {
    ctx->matched = true;
    return 1;
  }
  return 0;
}

typedef struct string_regex_ctx {
  scratch_buf_t* buf;
  buf_offset_t source;
  uint32_t len;
  uint32_t pos;
  uint32_t table;
  uint32_t table_end;
  uint32_t classes;
  uint32_t states;
  uint32_t state;
  bool matched;
  bool failed;
} string_regex_ctx_t;

// Decode exactly as Go's utf8.DecodeRune: invalid encodings consume one byte
// and yield RuneError. The regex class partition includes Unicode runes, not
// UTF-8 bytes, so dot, character classes, and case folding keep RE2 semantics.
static __always_inline uint32_t string_regex_rune(string_regex_ctx_t* ctx) {
  buf_offset_t off = ctx->source + ctx->pos;
  if (!scratch_buf_bounds_check(&off, 4)) {
    ctx->failed = true;
    return 0;
  }
  uint8_t b = (*ctx->buf)[off];
  uint32_t width = b < 0x80 ? 1 : b >= 0xc2 && b <= 0xdf ? 2
                              : b >= 0xe0 && b <= 0xef   ? 3
                              : b >= 0xf0 && b <= 0xf4   ? 4
                                                         : 0;
  uint32_t rune = width == 1 ? b : width == 2 ? b & 0x1f
                               : width == 3   ? b & 0x0f
                                              : b & 0x07;
  if (width == 0 || ctx->pos + width > ctx->len)
    goto invalid;
#pragma clang loop unroll(disable)
  for (int i = 1; i < 4; i++) {
    if ((uint32_t)i >= width)
      break;
    uint8_t c = (*ctx->buf)[off + i];
    if ((c & 0xc0) != 0x80)
      goto invalid;
    rune = (rune << 6) | (c & 0x3f);
  }
  if ((width == 2 && rune < 0x80) || (width == 3 && rune < 0x800) ||
      (width == 4 && rune < 0x10000) || rune > 0x10ffff ||
      (rune >= 0xd800 && rune <= 0xdfff))
    goto invalid;
  ctx->pos += width;
  return rune;
invalid:
  ctx->pos++;
  return 0xfffd;
}

static long string_regex_loop(unsigned long unused, void* opaque) {
  string_regex_ctx_t* ctx = opaque;
  if (ctx->pos >= ctx->len || ctx->failed)
    return 1;
  uint32_t rune = string_regex_rune(ctx);
  if (ctx->failed)
    return 1;
  uint32_t zero = 0;
  uint8_t* code = bpf_map_lookup_elem(&stack_machine_code, &zero);
  if (!code)
    goto failed;
  uint32_t lo = 0, hi = ctx->classes;
  // At most 256 classes; lower_bound needs nine steps for the first class.
#pragma clang loop unroll(disable)
  for (int i = 0; i < 9; i++) {
    if (lo >= hi)
      break;
    uint32_t mid = (lo + hi) / 2;
    uint64_t off = (uint64_t)ctx->table + 4 + (uint64_t)mid * 4;
    if (off + 4 > ctx->table_end || off + 4 > stack_machine_code_len)
      goto failed;
    if (rune > read_uint32(&code[off]))
      lo = mid + 1;
    else
      hi = mid;
  }
  if (lo >= ctx->classes || ctx->state >= ctx->states)
    goto failed;
  uint64_t off = (uint64_t)ctx->table + 4 + (uint64_t)ctx->classes * 4 +
                 (uint64_t)ctx->state * (ctx->classes + 1) + 1 + lo;
  if (off >= ctx->table_end || off >= stack_machine_code_len)
    goto failed;
  uint32_t dest = code[off];
  if (dest == STRING_REGEX_ACCEPT) {
    ctx->matched = true;
    return 1;
  }
  if (dest >= ctx->states)
    goto failed;
  ctx->state = dest;
  return 0;
failed:
  ctx->failed = true;
  return 1;
}

// Called only after the caller validates the complete table's layout.
// Keep this local so the verifier retains the caller's stack provenance for
// bpf_loop's callback context instead of verifying a generic global argument.
static __attribute__((noinline)) bool string_regex_match(string_regex_ctx_t* ctx) {
  bpf_loop(STRING_EXPR_MAX_BYTES, string_regex_loop, ctx, 0);
  if (ctx->failed || ctx->matched)
    return !ctx->failed;
  uint32_t zero = 0;
  uint8_t* code = bpf_map_lookup_elem(&stack_machine_code, &zero);
  if (!code || ctx->state >= ctx->states)
    return false;
  uint64_t off = (uint64_t)ctx->table + 4 + (uint64_t)ctx->classes * 4 +
                 (uint64_t)ctx->state * (ctx->classes + 1);
  if (off >= ctx->table_end || off >= stack_machine_code_len)
    return false;
  ctx->matched = code[off] != 0;
  return true;
}

static __always_inline int string_expr_abort(stack_machine_t* sm,
                                             scratch_buf_t* buf, uint32_t status_idx, uint8_t status) {
  if (status_idx == EXPR_STATUS_IDX_NONE)
    sm->condition_eval_error = true;
  else
    expr_status_write(buf, sm->expr_results_offset, status_idx, status);
  scratch_buf_set_len(buf, sm->expr_results_end_offset);
  return sm_return(sm) ? 0 : 1;
}

#endif
