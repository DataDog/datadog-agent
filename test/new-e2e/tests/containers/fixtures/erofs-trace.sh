#!/bin/sh
# Records every filesystem-modifying syscall that fails with EROFS, system-wide,
# in a private tracefs instance. On the read-only-rootfs Agent container, such a
# failure is a write attempt outside the writable mounts, even when the Agent
# swallows the error. Used by TestReadOnlyRootfsSuite; run as root.
# usage: erofs-trace.sh start|dump|stop
set -eu
T=/sys/kernel/tracing
[ -d "$T/events" ] || T=/sys/kernel/debug/tracing
I=$T/instances/dd-e2e-erofs
# Syscalls that can modify the filesystem; the arm64 kernel only has the *at variants.
SYSCALLS="open openat openat2 creat mkdir mkdirat rename renameat renameat2 unlink unlinkat rmdir link linkat symlink symlinkat truncate ftruncate bind chmod fchmodat chown fchownat utimensat mknod mknodat"

case "$1" in
start)
  mkdir -p "$I"
  for s in $SYSCALLS; do
    e=$I/events/syscalls/sys_exit_$s
    [ -d "$e" ] || continue
    echo 'ret == -30' > "$e/filter"
    echo 1 > "$e/enable"
  done
  echo > "$I/trace"
  echo 1 > "$I/tracing_on"
  ;;
dump)
  grep -v '^#' "$I/trace" || true
  ;;
stop)
  [ -d "$I" ] || exit 0
  echo 0 > "$I/tracing_on"
  for s in $SYSCALLS; do
    e=$I/events/syscalls/sys_exit_$s
    [ -d "$e" ] && echo 0 > "$e/enable"
  done
  rmdir "$I"
  ;;
esac
