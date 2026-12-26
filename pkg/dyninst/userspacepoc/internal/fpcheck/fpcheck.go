// Package fpcheck reads the frame pointer that a Go function saved on entry.
//
// On arm64 Go saves the caller's frame pointer at -8(SP), below the stack
// pointer, and the epilogue reloads it from there. Code that runs at a
// function's entry, before the callee's frame exists, must not write to
// that slot. The test program checks this around calls to a probed
// function.
package fpcheck

// SavedFP returns the frame pointer that its caller saved in its prologue,
// read through the caller's frame pointer, as an offset from the caller's
// frame pointer: stack copies move both. It is implemented in assembly and
// has no frame of its own.
func SavedFP() int64
