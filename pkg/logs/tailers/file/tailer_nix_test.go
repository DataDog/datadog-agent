// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test && !windows

package file

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	auditor "github.com/DataDog/datadog-agent/comp/logs/auditor/mock"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/decoder"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	status "github.com/DataDog/datadog-agent/pkg/logs/status/utils"
	"github.com/DataDog/datadog-agent/pkg/logs/util/opener"
)

// statCountingFile witnesses that the accounting ran: only a loss stats the file.
type statCountingFile struct {
	*opener.MockFile
	stats atomic.Int64
}

func (f *statCountingFile) Stat() (os.FileInfo, error) {
	f.stats.Add(1)
	return f.MockFile.Stat()
}

// A tailer with no filesystem or pipeline behind it; callers drive
// StopAfterFileRotation directly. fileSize backs the handle that path stats to
// size the loss.
func newMissedBytesTailer(t *testing.T, readOffset, fileSize int64) (*Tailer, *statCountingFile) {
	t.Helper()

	const path = "rotated.log"
	source := sources.NewReplaceableSource(sources.NewLogSource("", &config.LogsConfig{
		Type:    config.FileType,
		Path:    path,
		Source:  "missed-bytes-source",
		Service: "missed-bytes-service",
	}))
	info := status.NewInfoRegistry()

	tailer := NewTailer(&TailerOptions{
		OutputChan:      make(chan *message.Message, 1),
		File:            NewFile(path, source.UnderlyingSource(), false),
		SleepDuration:   time.Millisecond,
		Decoder:         decoder.NewDecoderFromSource(source, info),
		Info:            info,
		CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
		Registry:        auditor.NewMockRegistry(),
		FileOpener:      opener.NewMockFileOpener(),
	})
	tailer.lastReadOffset.Store(readOffset)
	// Post-rotation reads land after StopAfterFileRotation returns, inside this window.
	tailer.closeTimeout = 500 * time.Millisecond
	osFile := &statCountingFile{MockFile: opener.NewMockFile(path, [][]byte{make([]byte, fileSize)})}
	tailer.osFile = osFile

	return tailer, osFile
}

// The loss-is-recorded case lives in TestStopAfterFileRotationRealFileMissedBytes,
// which covers it with a real file. These are the ways a rotation records nothing.
func TestStopAfterFileRotationNoMissedBytes(t *testing.T) {
	tests := []struct {
		name       string
		readOffset int64
		fileSize   int64
		// Read between the rotation and the close timeout. Non-zero is the
		// pre-existing condition for a loss to be accounted at all.
		readAfterRotation int64
		// Keeps these cases from passing on an unrun path.
		wantFileSized bool
	}{
		{"a fully read file lost nothing", 4096, 4096, 512, true},
		{"a truncated file is unquantifiable, not lossless", 4096, 0, 512, true},
		{"nothing read after the rotation leaves the loss unreported", 1024, 4096, 0, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			metrics.ResetMissedBytesForTest()
			t.Cleanup(metrics.ResetMissedBytesForTest)

			tailer, osFile := newMissedBytesTailer(t, tc.readOffset, tc.fileSize)
			tailer.StopAfterFileRotation()
			tailer.bytesRead.Add(tc.readAfterRotation)

			// The goroutine signals stop after the accounting, so this synchronizes
			// rather than polls.
			select {
			case <-tailer.stop:
			case <-time.After(10 * time.Second):
				t.Fatal("rotation close goroutine never finished")
			}

			if tc.wantFileSized {
				require.NotZero(t, osFile.stats.Load(), "close path never sized the file, so the assertions below prove nothing")
			} else {
				require.Zero(t, osFile.stats.Load(), "close path sized the file even though nothing was read after the rotation")
			}

			require.Empty(t, metrics.MissedBytesSnapshot())
		})
	}
}

// The mock file cannot show a real rotation: the tailer stats an already-renamed
// path through a handle opened before the rename.
func TestStopAfterFileRotationRealFileMissedBytes(t *testing.T) {
	metrics.ResetMissedBytesForTest()
	t.Cleanup(metrics.ResetMissedBytesForTest)

	const fileSize, readOffset = 4096, 1024
	path := filepath.Join(t.TempDir(), "real-rotated.log")
	require.NoError(t, os.WriteFile(path, make([]byte, fileSize), 0o600))

	source := sources.NewReplaceableSource(sources.NewLogSource("", &config.LogsConfig{
		Type:    config.FileType,
		Path:    path,
		Source:  "real-file-source",
		Service: "real-file-service",
	}))
	info := status.NewInfoRegistry()
	tailer := NewTailer(&TailerOptions{
		OutputChan:      make(chan *message.Message, 1),
		File:            NewFile(path, source.UnderlyingSource(), false),
		SleepDuration:   time.Millisecond,
		Decoder:         decoder.NewDecoderFromSource(source, info),
		Info:            info,
		CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
		Registry:        auditor.NewMockRegistry(),
		FileOpener:      opener.NewFileOpener(),
	})
	require.NoError(t, tailer.setup(readOffset, io.SeekStart))
	tailer.closeTimeout = 500 * time.Millisecond

	require.NoError(t, os.Rename(path, path+".1"))
	tailer.StopAfterFileRotation()
	tailer.bytesRead.Add(512)

	select {
	case <-tailer.stop:
	case <-time.After(10 * time.Second):
		t.Fatal("rotation close goroutine never finished")
	}

	summaries := metrics.MissedBytesSnapshot()
	require.Len(t, summaries, 1)
	require.Equal(t, "real-file-source", summaries[0].Source)
	require.Equal(t, "real-file-service", summaries[0].Service)
	require.Equal(t, int64(fileSize-readOffset), summaries[0].Bytes)
	require.Equal(t, int64(1), summaries[0].Rotations)
}

// A handoff drain ends once the file goes idle; a plain rotation drain waits out
// the close timeout.
func TestStopAfterFileRotationForHandoffEndsWhenIdle(t *testing.T) {
	for _, handoff := range []bool{true, false} {
		tailer, _ := newMissedBytesTailer(t, 0, 0)
		tailer.closeTimeout = 2 * time.Second
		tailer.rotationHandoffQuietPeriod = 50 * time.Millisecond

		if handoff {
			tailer.StopAfterFileRotationForHandoff()
		} else {
			tailer.StopAfterFileRotation()
		}
		require.Equal(t, handoff, tailer.IsHandoffDrain())

		select {
		case <-tailer.stop:
			require.True(t, handoff, "a plain rotation drain must wait out the close timeout")
		case <-time.After(time.Second):
			require.False(t, handoff, "a handoff drain must end once the file goes idle")
		}
	}
}

// Stopping immediately after an in-place copytruncate rotation finishes a running
// tailer promptly without waiting out close_timeout, hides its open handle from
// shared-file diagnostics immediately, records no false bytes_missed, and allows
// a subsequent Stop() to return cleanly with no goroutine leaks.
func TestStopImmediatelyAfterFileRotation(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	metrics.ResetMissedBytesForTest()
	t.Cleanup(metrics.ResetMissedBytesForTest)

	path := filepath.Join(t.TempDir(), "copytruncate.log")
	f, err := os.Create(path)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	_, err = f.WriteString("before-truncate\n")
	require.NoError(t, err)
	require.NoError(t, f.Sync())
	outputChan := make(chan *message.Message, 4)
	source := sources.NewReplaceableSource(sources.NewLogSource("", &config.LogsConfig{
		Type:    config.FileType,
		Path:    path,
		Source:  "copytruncate-source",
		Service: "copytruncate-service",
	}))
	info := status.NewInfoRegistry()
	tailer := NewTailer(&TailerOptions{
		OutputChan:      outputChan,
		File:            NewFile(path, source.UnderlyingSource(), false),
		SleepDuration:   10 * time.Millisecond,
		Decoder:         decoder.NewDecoderFromSource(source, info),
		Info:            info,
		CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
		Registry:        auditor.NewMockRegistry(),
		FileOpener:      opener.NewFileOpener(),
	})
	tailer.closeTimeout = 10 * time.Second
	require.NoError(t, tailer.StartFromBeginning())

	select {
	case msg := <-outputChan:
		require.Equal(t, "before-truncate", string(msg.GetContent()))
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial line")
	}

	// Truncate in place and grow past the pre-truncation read offset so a normal
	// rotation drain would see fileSize > lastReadOffset and record false bytes_missed.
	require.NoError(t, f.Truncate(0))
	_, err = f.Seek(0, io.SeekStart)
	require.NoError(t, err)
	_, err = f.WriteString("after-truncate-line-growing-past-old-offset\n")
	require.NoError(t, err)
	require.NoError(t, f.Sync())

	tailer.StopImmediatelyAfterFileRotation()

	_, hasOpenInfo := tailer.OpenFileInfo()
	require.False(t, hasOpenInfo, "immediate rotation stop must immediately hide open file info from shared-file diagnostics")

	select {
	case <-tailer.done:
	case <-time.After(2 * time.Second):
		t.Fatal("immediate rotation stop did not finish promptly without waiting for close_timeout")
	}

	require.True(t, tailer.IsFinished())
	require.Empty(t, metrics.MissedBytesSnapshot())

	// Calling Stop() after StopImmediatelyAfterFileRotation() (as launcher.cleanup does)
	// must return immediately without deadlocking or leaking goroutines.
	tailer.Stop()
}

// When downstream forwarding is blocked, StopImmediatelyAfterFileRotation bounds
// cleanup by closeTimeout and exits cleanly without leaking goroutines.
func TestStopImmediatelyAfterFileRotationWhenStuck(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	path := filepath.Join(t.TempDir(), "stuck.log")

	var content strings.Builder
	for i := range 8 {
		fmt.Fprintf(&content, "line %d\n", i)
	}
	require.NoError(t, os.WriteFile(path, []byte(content.String()), 0o600))

	outputChan := make(chan *message.Message, 1)
	source := sources.NewReplaceableSource(sources.NewLogSource("", &config.LogsConfig{
		Type: config.FileType,
		Path: path,
	}))
	info := status.NewInfoRegistry()
	tailer := NewTailer(&TailerOptions{
		OutputChan:      outputChan,
		File:            NewFile(path, source.UnderlyingSource(), false),
		SleepDuration:   10 * time.Millisecond,
		Decoder:         decoder.NewDecoderFromSource(source, info),
		Info:            info,
		CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
		Registry:        auditor.NewMockRegistry(),
		FileOpener:      opener.NewFileOpener(),
	})
	tailer.closeTimeout = 50 * time.Millisecond
	require.NoError(t, tailer.StartFromBeginning())

	// Wait until the first message fills outputChan and the pipeline stalls on the rest.
	select {
	case <-outputChan:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first line")
	}

	tailer.StopImmediatelyAfterFileRotation()

	select {
	case <-tailer.done:
	case <-time.After(2 * time.Second):
		t.Fatal("stuck tailer did not exit after closeTimeout")
	}

	require.True(t, tailer.IsFinished())
	tailer.Stop()
}

// blockingReadFile pauses an in-flight Read until the test releases it, letting
// tests exercise the interleaving where StopImmediatelyAfterFileRotation arrives
// while osFile.Read is already executing.
type blockingReadFile struct {
	*opener.MockFile
	started chan struct{}
	release chan struct{}
	reads   atomic.Int64
}

func (f *blockingReadFile) Read(p []byte) (int, error) {
	if f.reads.Add(1) == 1 {
		close(f.started)
		<-f.release
	}
	return f.MockFile.Read(p)
}

type signalingInputDecoder struct {
	decoder.Decoder
	inputRequested chan struct{}
}

func (d *signalingInputDecoder) InputChan() chan *message.Message {
	close(d.inputRequested)
	return d.Decoder.InputChan()
}

func TestStopImmediatelyLinearizesRead(t *testing.T) {
	t.Run("in-flight read is preserved and later reads are blocked", func(t *testing.T) {
		const path = "pre-stop-read.log"
		const content = "pre-stop-generation-line\n"
		source := sources.NewReplaceableSource(sources.NewLogSource("", &config.LogsConfig{
			Type: config.FileType,
			Path: path,
		}))
		info := status.NewInfoRegistry()
		dec := decoder.NewDecoderFromSource(source, info)
		tailer := NewTailer(&TailerOptions{
			OutputChan:      make(chan *message.Message, 1),
			File:            NewFile(path, source.UnderlyingSource(), false),
			SleepDuration:   10 * time.Millisecond,
			Decoder:         dec,
			Info:            info,
			CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
			Registry:        auditor.NewMockRegistry(),
			FileOpener:      opener.NewMockFileOpener(),
		})
		tailer.closeTimeout = time.Second
		t.Cleanup(func() { close(tailer.done) })
		blockingFile := &blockingReadFile{
			MockFile: opener.NewMockFile(path, [][]byte{[]byte(content)}),
			started:  make(chan struct{}),
			release:  make(chan struct{}),
		}
		tailer.osFile = blockingFile

		type readResult struct {
			n   int
			err error
		}
		readDone := make(chan readResult, 1)
		go func() {
			n, err := tailer.read()
			readDone <- readResult{n: n, err: err}
		}()
		select {
		case <-blockingFile.started:
		case <-time.After(time.Second):
			t.Fatal("read() did not enter osFile.Read()")
		}

		inputReceived := make(chan *message.Message, 1)
		go func() { inputReceived <- <-dec.InputChan() }()
		stopStarted := make(chan struct{})
		stopDone := make(chan struct{})
		go func() {
			close(stopStarted)
			tailer.StopImmediatelyAfterFileRotation()
			close(stopDone)
		}()
		<-stopStarted
		select {
		case <-stopDone:
			t.Fatal("StopImmediatelyAfterFileRotation returned while osFile.Read was still in flight")
		default:
		}

		close(blockingFile.release)
		select {
		case res := <-readDone:
			require.NoError(t, res.err)
			require.Equal(t, len(content), res.n)
		case <-time.After(time.Second):
			t.Fatal("read() did not finish after releasing osFile.Read()")
		}
		select {
		case msg := <-inputReceived:
			require.Equal(t, content, string(msg.GetContent()))
		case <-time.After(time.Second):
			t.Fatal("pre-stop read was not submitted to the decoder")
		}
		require.Equal(t, int64(len(content)), tailer.lastReadOffset.Load())
		select {
		case <-stopDone:
		case <-time.After(time.Second):
			t.Fatal("immediate stop did not return after the in-flight read completed")
		}

		n, err := tailer.read()
		require.NoError(t, err)
		require.Zero(t, n)
		require.Equal(t, int64(1), blockingFile.reads.Load())
	})

	t.Run("stop before read prevents osFile.Read", func(t *testing.T) {
		const path = "stop-before-read.log"
		source := sources.NewReplaceableSource(sources.NewLogSource("", &config.LogsConfig{
			Type: config.FileType,
			Path: path,
		}))
		info := status.NewInfoRegistry()
		tailer := NewTailer(&TailerOptions{
			OutputChan:      make(chan *message.Message, 1),
			File:            NewFile(path, source.UnderlyingSource(), false),
			SleepDuration:   10 * time.Millisecond,
			Decoder:         decoder.NewDecoderFromSource(source, info),
			Info:            info,
			CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
			Registry:        auditor.NewMockRegistry(),
			FileOpener:      opener.NewMockFileOpener(),
		})
		tailer.closeTimeout = time.Second
		t.Cleanup(func() { close(tailer.done) })
		blockingFile := &blockingReadFile{
			MockFile: opener.NewMockFile(path, [][]byte{[]byte("must-not-read\n")}),
			started:  make(chan struct{}),
			release:  make(chan struct{}),
		}
		tailer.osFile = blockingFile

		tailer.StopImmediatelyAfterFileRotation()
		n, err := tailer.read()
		require.NoError(t, err)
		require.Zero(t, n)
		require.Zero(t, tailer.lastReadOffset.Load())
		require.Zero(t, blockingFile.reads.Load())
	})

	t.Run("stop does not hold read lock while decoder input is blocked", func(t *testing.T) {
		const path = "input-gated-read.log"
		const content = "pre-stop-generation-line\n"
		source := sources.NewReplaceableSource(sources.NewLogSource("", &config.LogsConfig{
			Type: config.FileType,
			Path: path,
		}))
		info := status.NewInfoRegistry()
		dec := decoder.NewDecoderFromSource(source, info)
		gatedDecoder := &signalingInputDecoder{
			Decoder:        dec,
			inputRequested: make(chan struct{}),
		}
		tailer := NewTailer(&TailerOptions{
			OutputChan:      make(chan *message.Message, 1),
			File:            NewFile(path, source.UnderlyingSource(), false),
			SleepDuration:   10 * time.Millisecond,
			Decoder:         gatedDecoder,
			Info:            info,
			CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
			Registry:        auditor.NewMockRegistry(),
			FileOpener:      opener.NewMockFileOpener(),
		})
		tailer.closeTimeout = time.Second
		t.Cleanup(func() { close(tailer.done) })
		tailer.osFile = opener.NewMockFile(path, [][]byte{[]byte(content)})

		type readResult struct {
			n   int
			err error
		}
		readDone := make(chan readResult, 1)
		go func() {
			n, err := tailer.read()
			readDone <- readResult{n: n, err: err}
		}()
		select {
		case <-gatedDecoder.inputRequested:
		case <-time.After(time.Second):
			t.Fatal("read() did not reach the gated decoder input")
		}
		require.Equal(t, int64(len(content)), tailer.lastReadOffset.Load())

		stopDone := make(chan struct{})
		go func() {
			tailer.StopImmediatelyAfterFileRotation()
			close(stopDone)
		}()
		select {
		case <-stopDone:
		case <-time.After(2 * time.Second):
			t.Fatal("immediate stop blocked on decoder.InputChan()")
		}

		select {
		case msg := <-dec.InputChan():
			require.Equal(t, content, string(msg.GetContent()))
		case <-time.After(time.Second):
			t.Fatal("pre-stop bytes were not accepted by the decoder after the stop")
		}
		select {
		case res := <-readDone:
			require.NoError(t, res.err)
			require.Equal(t, len(content), res.n)
		case <-time.After(time.Second):
			t.Fatal("read() did not finish after decoder input was accepted")
		}
	})
}

type signalingFileOpener struct {
	opener.FileOpener
	chunkAccepted chan struct{}
}

func (o *signalingFileOpener) OpenLogFile(path string) (afero.File, error) {
	f, err := o.FileOpener.OpenLogFile(path)
	if err != nil {
		return nil, err
	}
	return &signalingReadFile{File: f, chunkAccepted: o.chunkAccepted}, nil
}

type signalingReadFile struct {
	afero.File
	chunkAccepted chan struct{}
	reads         atomic.Int64
}

func (f *signalingReadFile) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	if f.reads.Add(1) == 2 {
		close(f.chunkAccepted)
	}
	return n, err
}

// A chunk that already completed osFile.Read() before StopImmediatelyAfterFileRotation
// and is momentarily waiting on pipeline backpressure must still be delivered once
// the pipeline drains before closeTimeout, rather than silently lost.
func TestStopImmediatelyDeliversPreStopReadUnderBackpressure(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	path := filepath.Join(t.TempDir(), "backpressure.log")
	require.NoError(t, os.WriteFile(path, []byte("pre-stop-1\npre-stop-2\n"), 0o600))

	outputChan := make(chan *message.Message)
	source := sources.NewReplaceableSource(sources.NewLogSource("", &config.LogsConfig{
		Type: config.FileType,
		Path: path,
	}))
	info := status.NewInfoRegistry()
	chunkAccepted := make(chan struct{})
	tailer := NewTailer(&TailerOptions{
		OutputChan:      outputChan,
		File:            NewFile(path, source.UnderlyingSource(), false),
		SleepDuration:   10 * time.Millisecond,
		Decoder:         decoder.NewDecoderFromSource(source, info),
		Info:            info,
		CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
		Registry:        auditor.NewMockRegistry(),
		FileOpener: &signalingFileOpener{
			FileOpener:    opener.NewFileOpener(),
			chunkAccepted: chunkAccepted,
		},
	})
	tailer.closeTimeout = 2 * time.Second
	require.NoError(t, tailer.StartFromBeginning())

	select {
	case <-chunkAccepted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the decoder to accept the pre-stop chunk")
	}

	tailer.StopImmediatelyAfterFileRotation()
	var got []string
	deadline := time.After(2 * time.Second)
	for len(got) < 2 {
		select {
		case msg := <-outputChan:
			got = append(got, string(msg.GetContent()))
		case <-deadline:
			t.Fatalf("timed out waiting for pre-stop lines under backpressure; got=%v", got)
		}
	}
	require.Equal(t, []string{"pre-stop-1", "pre-stop-2"}, got)

	select {
	case <-tailer.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("tailer did not finish after draining pre-stop messages")
	}
}

func TestDetectRotationAndIsSameFileAsPath(t *testing.T) {
	t.Run("same inode truncated in place", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "app.log")
		f, err := os.Create(path)
		require.NoError(t, err)
		t.Cleanup(func() { f.Close() })
		_, err = f.WriteString("initial-content-long-line\n")
		require.NoError(t, err)

		source := sources.NewReplaceableSource(sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: path}))
		info := status.NewInfoRegistry()
		tailer := NewTailer(&TailerOptions{
			OutputChan:      make(chan *message.Message, 1),
			File:            NewFile(path, source.UnderlyingSource(), false),
			SleepDuration:   time.Millisecond,
			Decoder:         decoder.NewDecoderFromSource(source, info),
			Info:            info,
			CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
			Registry:        auditor.NewMockRegistry(),
			FileOpener:      opener.NewFileOpener(),
		})
		require.NoError(t, tailer.setup(0, io.SeekEnd))
		t.Cleanup(func() { tailer.osFile.Close() })

		require.True(t, tailer.IsSameFileAsPath())
		rot, err := tailer.DetectRotation()
		require.NoError(t, err)
		require.Equal(t, RotationNone, rot)

		require.NoError(t, f.Truncate(0))
		require.True(t, tailer.IsSameFileAsPath())
		rot, err = tailer.DetectRotation()
		require.NoError(t, err)
		require.Equal(t, RotationTruncatedInPlace, rot)
	})

	t.Run("renamed and recreated", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "app.log")
		require.NoError(t, os.WriteFile(path, []byte("old-file\n"), 0o600))

		source := sources.NewReplaceableSource(sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: path}))
		info := status.NewInfoRegistry()
		tailer := NewTailer(&TailerOptions{
			OutputChan:      make(chan *message.Message, 1),
			File:            NewFile(path, source.UnderlyingSource(), false),
			SleepDuration:   time.Millisecond,
			Decoder:         decoder.NewDecoderFromSource(source, info),
			Info:            info,
			CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
			Registry:        auditor.NewMockRegistry(),
			FileOpener:      opener.NewFileOpener(),
		})
		require.NoError(t, tailer.setup(0, io.SeekEnd))
		t.Cleanup(func() { tailer.osFile.Close() })

		require.NoError(t, os.Rename(path, filepath.Join(dir, "app.log.1")))
		require.NoError(t, os.WriteFile(path, []byte("new\n"), 0o600))

		require.False(t, tailer.IsSameFileAsPath())
		rot, err := tailer.DetectRotation()
		require.NoError(t, err)
		require.Equal(t, RotationRecreated, rot)
	})

	t.Run("missing path and nil osFile and mock opener", func(t *testing.T) {
		tailer, _ := newMissedBytesTailer(t, 0, 10)
		// MockFile FileInfo is not backed by OS dev/ino, so os.SameFile is false.
		require.False(t, tailer.IsSameFileAsPath())

		tailer.osFile = nil
		require.False(t, tailer.IsSameFileAsPath())

		path := filepath.Join(t.TempDir(), "missing.log")
		require.NoError(t, os.WriteFile(path, []byte("x\n"), 0o600))
		source := sources.NewReplaceableSource(sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: path}))
		info := status.NewInfoRegistry()
		realTailer := NewTailer(&TailerOptions{
			OutputChan:      make(chan *message.Message, 1),
			File:            NewFile(path, source.UnderlyingSource(), false),
			SleepDuration:   time.Millisecond,
			Decoder:         decoder.NewDecoderFromSource(source, info),
			Info:            info,
			CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
			Registry:        auditor.NewMockRegistry(),
			FileOpener:      opener.NewFileOpener(),
		})
		require.NoError(t, realTailer.setup(0, io.SeekEnd))
		t.Cleanup(func() { realTailer.osFile.Close() })
		require.NoError(t, os.Remove(path))
		require.False(t, realTailer.IsSameFileAsPath())
	})
}

// A handoff drain that ends on the quiet period while reads are stalled still
// reports what it left unread.
func TestStopAfterFileRotationForHandoffReportsStalledLoss(t *testing.T) {
	metrics.ResetMissedBytesForTest()
	t.Cleanup(metrics.ResetMissedBytesForTest)

	const readOffset, fileSize = 1024, 4096
	tailer, osFile := newMissedBytesTailer(t, readOffset, fileSize)
	tailer.closeTimeout = 10 * time.Second
	tailer.rotationHandoffQuietPeriod = 50 * time.Millisecond
	tailer.StopAfterFileRotationForHandoff()

	select {
	case <-tailer.stop:
	case <-time.After(5 * time.Second):
		t.Fatal("handoff drain never ended on the quiet period")
	}

	require.NotZero(t, osFile.stats.Load())
	summaries := metrics.MissedBytesSnapshot()
	require.Len(t, summaries, 1)
	require.Equal(t, int64(fileSize-readOffset), summaries[0].Bytes)
}
