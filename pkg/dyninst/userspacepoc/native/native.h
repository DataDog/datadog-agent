// Interface between the natively compiled dyninst program (prog.c), its
// map and helper runtime (native.c) and the probe runtime (runtime.c).
#ifndef DN_NATIVE_H
#define DN_NATIVE_H

#include <stdint.h>

struct dn_map;
struct pt_regs;

struct dn_map_desc {
  const char* name;
  struct dn_map** state;
  int type;
  uint32_t key_size;
  uint32_t value_size;
  uint32_t max_entries;
};

struct dn_var_desc {
  const char* name;
  void* addr;
  uint32_t size;
};

extern const struct dn_map_desc dn_map_descs[];
extern const struct dn_var_desc dn_var_descs[];

// Runs the program once for a probe hit. regs holds the registers in DWARF
// numbering: on amd64 0..16 (rax, rdx, rcx, rbx, rsi, rdi, rbp, rsp,
// r8..r15, rip), on arm64 0..30 (x0..x30), then sp, then pc.
//
// The probe fires before the prologue has run, but the program expects the
// state after it. stores lists the prologue's memory writes ([addr] =
// value); reads the program makes see them, without the stack being
// written (the per-probe stub's saved registers live in that memory).
struct dn_store {
  uint64_t addr;
  uint64_t value;
};
// tid identifies the thread, for bpf_get_current_pid_tgid and to give the
// thread the same run context as last time.
void dn_run(uint64_t cookie, const uint64_t* regs, const struct dn_store* stores,
            uint32_t nstores, uint32_t tid);

// Configuration, called from the control thread before any probe that uses
// the program is enabled. They return 0 or a negative errno.
struct dynpoc_shm;
void dn_init(struct dynpoc_shm* shm, int pid);
int dn_set_var(const char* name, uint64_t value);
int dn_map_create(const char* name, uint32_t value_size, uint32_t max_entries);
int dn_map_write(const char* name, uint64_t off, const void* data, uint32_t len);

#endif
