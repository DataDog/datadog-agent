package main

import "syscall"

func syscallKill0(pid int) bool { return syscall.Kill(pid, 0) == nil }
