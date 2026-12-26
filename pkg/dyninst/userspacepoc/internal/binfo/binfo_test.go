//go:build linux

package binfo

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDWARFLimits opens a Go executable, whose DWARF the Go linker
// compresses, under limits it does and does not meet.
func TestDWARFLimits(t *testing.T) {
	// The test's own executable has no symbols or DWARF: go test strips it.
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	require.NoError(t, os.WriteFile(src, []byte("package main\n\nfunc main() {}\n"), 0o644))
	exe := filepath.Join(dir, "prog")
	cmd := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", exe, src)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)

	b, err := Open(exe, 0 /* bias */)
	require.NoError(t, err)
	require.NoError(t, b.Close())

	defer func(m, r uint64) { MaxDWARF, MaxDWARFRatio = m, r }(MaxDWARF, MaxDWARFRatio)
	MaxDWARF = 1 << 10
	_, err = Open(exe, 0 /* bias */)
	require.ErrorContains(t, err, "bytes of DWARF")
	MaxDWARF, MaxDWARFRatio = 4<<30, 1
	_, err = Open(exe, 0 /* bias */)
	require.ErrorContains(t, err, "decompresses from")
}
