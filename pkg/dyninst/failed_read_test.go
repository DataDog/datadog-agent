// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package dyninst_test

import (
	"context"
	"errors"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/cilium/ebpf/ringbuf"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/dyninst/dyninsttest"
	"github.com/DataDog/datadog-agent/pkg/dyninst/irgen"
	"github.com/DataDog/datadog-agent/pkg/dyninst/output"
	"github.com/DataDog/datadog-agent/pkg/dyninst/process"
	"github.com/DataDog/datadog-agent/pkg/dyninst/testprogs"
	"github.com/DataDog/datadog-agent/pkg/dyninst/uprobe"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

// TestFailedReadStaysInEvent checks that a pointer whose target cannot be read
// is recorded as a failed-read data item inside the event, rather than being
// treated like a full scratch buffer, which would split the event into
// continuation fragments.
func TestFailedReadStaysInEvent(t *testing.T) {
	dyninsttest.SkipIfKernelNotSupported(t)
	cfgs := testprogs.MustGetCommonConfigs(t)
	for _, cfg := range cfgs {
		t.Run(cfg.String(), func(t *testing.T) {
			if cfg.GOARCH != runtime.GOARCH {
				t.Skipf("cross-execution is not supported, running on %s", runtime.GOARCH)
			}
			bin := testprogs.MustGetBinary(t, "fault", cfg)
			testFailedReadStaysInEvent(t, bin)
		})
	}
}

func testFailedReadStaysInEvent(t *testing.T, faultPath string) {
	tempDir, cleanup := dyninsttest.PrepTmpDir(t, "dyninst-failed-read-test-")
	defer cleanup()

	// The fault program calls main.callMe with a string whose data lives in
	// a file mapping that was never touched, so BPF cannot read it.
	_, irp := dyninsttest.GenerateIr(
		t, tempDir, faultPath, "fault", irgen.WithSkipReturnEvents(true),
	)
	program, cleanup := dyninsttest.CompileAndLoadBPF(t, tempDir, irp)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	proc, stdin := dyninsttest.StartProcess(ctx, t, tempDir, faultPath)
	defer func() {
		_ = proc.Process.Kill()
		_ = proc.Wait()
	}()
	pid := process.ID{PID: int32(proc.Process.Pid)}
	exe, err := process.ResolveExecutable(kernel.ProcFSRoot(), pid.PID)
	require.NoError(t, err)
	attached, err := uprobe.Attach(program, exe, pid)
	require.NoError(t, err)
	defer func() { require.NoError(t, attached.Detach(nil)) }()

	rd, err := ringbuf.NewReader(program.Collection.Maps["out_ringbuf"])
	require.NoError(t, err)
	defer rd.Close()

	_, err = stdin.Write([]byte("\n"))
	require.NoError(t, err)
	require.NoError(t, proc.Wait())

	// The program has exited, so every record it caused is in the ring
	// buffer by now.
	var records [][]byte
	rd.SetDeadline(time.Now().Add(10 * time.Second))
	for {
		rec, err := rd.Read()
		if errors.Is(err, os.ErrDeadlineExceeded) {
			break
		}
		require.NoError(t, err)
		records = append(records, rec.RawSample)
		rd.SetDeadline(time.Now().Add(time.Second))
	}

	if len(records) != 1 {
		t.Fatalf("expected the call to produce a single record, got %d",
			len(records))
	}
	ev := output.Event(records[0])
	header, err := ev.Header()
	require.NoError(t, err)
	require.False(t, header.IsContinuation(),
		"the event should not be split into fragments")
	var failedReads int
	for item, err := range ev.DataItems() {
		require.NoError(t, err)
		if item.IsFailedRead() {
			failedReads++
		}
	}
	require.Equal(t, 1, failedReads,
		"the unreadable string data should be recorded once as a failed read")
}
