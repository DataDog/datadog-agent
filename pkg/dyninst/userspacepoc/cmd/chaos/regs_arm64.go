package main

import "syscall"

// regsPC returns the pc, the stack pointer and the link register (0 on
// amd64, which has none) of a thread's registers.
func regsPC(r *syscall.PtraceRegs) (pc, sp, lr uint64) {
	return r.Pc, r.Sp, r.Regs[30]
}
