#ifndef __DN_BPF_TRACING_H__
#define __DN_BPF_TRACING_H__

#include "bpf_helpers.h"

#if defined(bpf_target_x86)
#define DWARF_REGISTER_0 ax
#define DWARF_REGISTER_1 dx
#define DWARF_REGISTER_2 cx
#define DWARF_REGISTER_3 bx
#define DWARF_REGISTER_4 si
#define DWARF_REGISTER_5 di
#define DWARF_REGISTER_6 bp
#define DWARF_REGISTER_7 sp
#define DWARF_REGISTER_8 r8
#define DWARF_REGISTER_9 r9
#define DWARF_REGISTER_10 r10
#define DWARF_REGISTER_11 r11
#define DWARF_REGISTER_12 r12
#define DWARF_REGISTER_13 r13
#define DWARF_REGISTER_14 r14
#define DWARF_REGISTER_15 r15
#define DWARF_REGISTER_16 ip
#define DWARF_REGISTER(num) DWARF_REGISTER_##num
#define DWARF_BP_REG bp
#define DWARF_SP_REG sp
#define DWARF_PC_REG ip
#else
#define DWARF_REGISTER(num) regs[num]
#define DWARF_BP_REG DWARF_REGISTER(29)
#define DWARF_SP_REG sp
#define DWARF_PC_REG pc
#endif

#endif
