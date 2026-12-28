// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package file

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/spf13/afero"
	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	auditor "github.com/DataDog/datadog-agent/comp/logs/auditor/def"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/decoder"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/tag"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/util"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	status "github.com/DataDog/datadog-agent/pkg/logs/status/utils"
	logstypes "github.com/DataDog/datadog-agent/pkg/logs/types"
	"github.com/DataDog/datadog-agent/pkg/logs/util/opener"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// handoffQuietPeriod is how long a rotated file must go without new reads before a
// drain that a replacement tailer is waiting on ends, under the unreliable-mount
// profile. It is long enough to ride out short pipeline stalls, which also stop reads.
const handoffQuietPeriod = 30 * time.Second

// Tailer tails a file, decodes the messages it contains, and passes them to a
// supplied output channel for further processing.
//
// # Operational Overview
//
// Tailers have three components, organized as a pipeline.  The first,
// readForever, polls the file, trying to read more data.  That data is passed
// to the second component, the decoder.  The decoder produces
// decoder.Messages, which are passed to the third component, forwardMessages.
// This component translates the decoder.Messages into message.Messages and
// sends them to the tailer's output channel.
type Tailer struct {
	// lastReadOffset is the last file offset that was read.
	lastReadOffset *atomic.Int64

	// decodedOffset is the offset in the file at which the latest decoded message
	// ends.
	decodedOffset *atomic.Int64

	// file contains the logs configuration for the file to parse (path, source, ...)
	// If you are looking for the os.file use to read on the FS, see osFile.
	file *File

	// fullpath is the absolute path to file.Path.
	fullpath string

	// osFile is the afero.File object from which log data is read.  The read implementation
	// is platform-specific, and not every platform will have a non-nil value here.
	osFile afero.File

	// tags are the tags to be attached to each log message, excluding tags provided
	// by the tag provider.
	tags []string

	// tagProvider provides additional tags to be attached to each log message.  It
	// is called once for each log message.
	tagProvider tag.Provider

	tagSnapshots *message.TagSnapshotter

	// outputChan is the channel to which fully-decoded messages are written.
	outputChan chan *message.Message

	// decoder handles decoding the raw bytes read from the file into log messages.
	decoder decoder.Decoder

	// sleepDuration is the time between polls of the underlying file.
	sleepDuration time.Duration

	// closeTimeout (UNIX only) is the duration the tailer will remain active
	// after its file has been rotated.  This allows the tailer to complete
	// reading and processing any remaining log lines in the file.
	closeTimeout time.Duration
	// closeTimeoutSetting names the environment variable that sets closeTimeout,
	// for the warning logged when a drain ends with bytes still unread.
	closeTimeoutSetting string

	// rotationHandoffQuietPeriod is how long a rotated file must stop producing
	// data before a drain that another tailer is waiting on treats it as fully
	// read. closeTimeout still bounds the drain.
	rotationHandoffQuietPeriod time.Duration

	// windowsOpenFileTimeout (Windows only) is the duration the tailer will
	// hold a file open while waiting for the downstream logs pipeline to
	// clear.  Setting this to too short a time may result in data in rotated
	// logfiles being lost when the pipeline is briefly stalled; setting this
	// to too long a value may result in the agent holding a rotated file open
	// at a time that the application producing the logs would like to delete
	// it.
	windowsOpenFileTimeout time.Duration

	// isFinished is true when the tailer has closed its input and flushed all messages.
	isFinished *atomic.Bool
	// handoffDrain is set when this rotated tailer drains while a replacement waits
	// for the path. It is only written and read on the launcher goroutine.
	handoffDrain bool

	// didFileRotate is true when we are tailing a file after it has been rotated
	didFileRotate *atomic.Bool
	// stopImmediately is true when an in-place rotation cancelled further reads
	stopImmediately *atomic.Bool
	// readMu serializes Unix immediate stops with osFile.Read; it is released before decoder.InputChan().
	readMu sync.Mutex
	// cachedFileSize stores the file size from the last scan, used for rotation detection metrics
	cachedFileSize *atomic.Int64

	// rotation mismatch flags ensure we only report telemetry once per continuous mismatch condition
	rotationMismatchCacheActive  *atomic.Bool
	rotationMismatchOffsetActive *atomic.Bool

	// stop is closed to signal readForever to stop reading and close the channel
	// to the decoder.
	stop     chan struct{}
	stopOnce sync.Once
	// done is closed when the forwardMessages component has forwarded all messages.
	done chan struct{}

	// forwardContext is the context for attempts to send completed messages to
	// the tailer's output channel.  Once this context is finished, messages may
	// be discarded.
	forwardContext context.Context

	// stopForward is the cancellation function for forwardContext.  This will
	// force the forwardMessages goroutine to stop, even if it is currently
	// blocked sending to the tailer's outputChan.
	stopForward context.CancelFunc

	info            *status.InfoRegistry
	bytesRead       *status.CountInfo
	movingSum       *util.MovingSum
	fingerprint     *logstypes.Fingerprint
	fingerprinter   Fingerprinter
	registry        auditor.Registry
	CapacityMonitor *metrics.CapacityMonitor
	fileOpener      opener.FileOpener
	baseFileOpener  opener.FileOpener
}

// TailerOptions holds all possible parameters that NewTailer requires in addition to optional parameters that can be optionally passed into. This can be used for more optional parameters if required in future
type TailerOptions struct {
	OutputChan      chan *message.Message    // Required
	File            *File                    // Required
	SleepDuration   time.Duration            // Required
	Decoder         decoder.Decoder          // Required
	Info            *status.InfoRegistry     // Required
	Rotated         bool                     // Optional
	TagAdder        tag.EntityTagAdder       // Required
	Fingerprint     *logstypes.Fingerprint   // Optional
	Fingerprinter   Fingerprinter            // Required
	Registry        auditor.Registry         // Required
	CapacityMonitor *metrics.CapacityMonitor // Required
	FileOpener      opener.FileOpener        // Required
}

// NewTailer returns an initialized Tailer, read to be started.
//
// The resulting Tailer will read from the given `file`, decode the content
// with the given `decoder`, and send the resulting log messages to outputChan.
// The Tailer takes ownership of the decoder and will start and stop it as
// necessary.
//
// The Tailer must poll for content in the file.  The `sleepDuration` parameter
// specifies how long the tailer should wait between polls.
func NewTailer(opts *TailerOptions) *Tailer {
	var tagProvider tag.Provider
	if opts.File.Source.Config().Identifier != "" {
		tagProvider = tag.NewProvider(types.NewEntityID(types.ContainerID, opts.File.Source.Config().Identifier), opts.TagAdder)
	} else {
		tagProvider = tag.NewLocalProvider([]string{})
	}

	forwardContext, stopForward := context.WithCancel(context.Background())
	closeTimeout := pkgconfigsetup.Datadog().GetDuration("logs_config.close_timeout") * time.Second
	// On an unreliable mount (CIFS/SMB, e.g. Azure Files) a rotated file may keep
	// draining through its already-open descriptor while a fresh open of the path
	// fails with a stale file handle. Give that drain its own, typically longer,
	// budget so those trailing bytes are not dropped at the shorter close_timeout.
	closeTimeoutSetting := "DD_LOGS_CONFIG_CLOSE_TIMEOUT"
	if drain := config.UnreliableMountDrainTimeout(pkgconfigsetup.Datadog()); drain > 0 {
		closeTimeout = drain
		closeTimeoutSetting = "DD_LOGS_CONFIG_UNRELIABLE_MOUNT_ROTATION_DRAIN_TIMEOUT"
	}
	windowsOpenFileTimeout := pkgconfigsetup.Datadog().GetDuration("logs_config.windows_open_file_timeout") * time.Second

	bytesRead := status.NewCountInfo("Bytes Read")
	fileRotated := opts.Rotated
	opts.Info.Register(bytesRead)

	timeWindow := 24 * time.Hour
	totalBucket := 24
	bucketSize := timeWindow / time.Duration(totalBucket)
	movingSum := util.NewMovingSum(timeWindow, bucketSize, clock.New())
	opts.Info.Register(movingSum)

	t := &Tailer{
		file:                         opts.File,
		outputChan:                   opts.OutputChan,
		decoder:                      opts.Decoder,
		tagProvider:                  tagProvider,
		tagSnapshots:                 message.NewTagSnapshotter(config.QuotaEnforcementEnabled(pkgconfigsetup.Datadog())),
		lastReadOffset:               atomic.NewInt64(0),
		decodedOffset:                atomic.NewInt64(0),
		sleepDuration:                opts.SleepDuration,
		closeTimeout:                 closeTimeout,
		closeTimeoutSetting:          closeTimeoutSetting,
		rotationHandoffQuietPeriod:   handoffQuietPeriod,
		windowsOpenFileTimeout:       windowsOpenFileTimeout,
		stop:                         make(chan struct{}),
		done:                         make(chan struct{}, 1),
		forwardContext:               forwardContext,
		stopForward:                  stopForward,
		isFinished:                   atomic.NewBool(false),
		didFileRotate:                atomic.NewBool(false),
		stopImmediately:              atomic.NewBool(false),
		cachedFileSize:               atomic.NewInt64(0),
		rotationMismatchCacheActive:  atomic.NewBool(false),
		rotationMismatchOffsetActive: atomic.NewBool(false),
		info:                         opts.Info,
		bytesRead:                    bytesRead,
		movingSum:                    movingSum,
		fingerprint:                  opts.Fingerprint,
		fingerprinter:                opts.Fingerprinter,
		CapacityMonitor:              opts.CapacityMonitor,
		registry:                     opts.Registry,
		fileOpener:                   opener.ForSource(opts.FileOpener, opts.File.Source),
		baseFileOpener:               opts.FileOpener,
	}

	if fileRotated {
		addToTailerInfo("Last Rotation Date", getFormattedTime(), t.info)
	}
	return t
}

// addToTailerInfo add a NewMappedInfo with a key value(message) pair into the tailer-info for displaying
func addToTailerInfo(k, m string, tailerInfo *status.InfoRegistry) {
	newInfo := status.NewMappedInfo(k)
	newInfo.SetMessage(k, m)
	tailerInfo.Register(newInfo)
}

// NewRotatedTailer creates a new tailer that replaces this one, writing
// messages to a new channel and using an updated file and decoder.
func (t *Tailer) NewRotatedTailer(
	file *File,
	outputChan chan *message.Message,
	capacityMonitor *metrics.CapacityMonitor,
	decoder decoder.Decoder,
	info *status.InfoRegistry,
	tagAdder tag.EntityTagAdder,
	fingerprint *logstypes.Fingerprint,
	fingerprinter Fingerprinter,
	registry auditor.Registry,
) *Tailer {
	options := &TailerOptions{
		OutputChan:      outputChan,
		File:            file,
		SleepDuration:   t.sleepDuration,
		Decoder:         decoder,
		Info:            info,
		Rotated:         true,
		TagAdder:        tagAdder,
		CapacityMonitor: capacityMonitor,
		Fingerprint:     fingerprint,
		Fingerprinter:   fingerprinter,
		Registry:        registry,
		FileOpener:      t.baseFileOpener,
	}

	return NewTailer(options)
}

// Identifier returns a string that identifies this tailer in the registry.
func (t *Tailer) Identifier() string {
	// FIXME(remy): during container rotation, this Identifier() method could return
	// the same value for different tailers. It is happening during container rotation
	// where the dead container still has a tailer running on the log file, and the tailer
	// of the freshly spawned container starts tailing this file as well.
	//
	// This is the identifier used in the registry, so changing it will invalidate existing
	// registry entries on upgrade.
	return t.file.Identifier()
}

// Start begins the tailer's operation in a dedicated goroutine.
func (t *Tailer) Start(offset int64, whence int) error {
	err := t.setup(offset, whence)
	if err != nil {
		t.file.Source.Status().Error(err)
		return err
	}
	t.file.Source.Status().Success()
	t.file.Source.AddInput(t.file.Path)
	t.registry.SetTailed(t.Identifier(), true)
	go t.forwardMessages()
	t.decoder.Start()
	go t.readForever()

	return nil
}

// StartFromBeginning is a shortcut to start the tailer at the beginning of the
// file.
func (t *Tailer) StartFromBeginning() error {
	return t.Start(0, io.SeekStart)
}

// signalStop closes t.stop exactly once so readForever exits promptly.
func (t *Tailer) signalStop() {
	t.stopOnce.Do(func() {
		close(t.stop)
	})
}

// Stop stops the tailer and returns only after all in-flight messages have
// been flushed to the output channel.
func (t *Tailer) Stop() {
	t.registry.SetTailed(t.Identifier(), false)
	t.signalStop()
	t.file.Source.RemoveInput(t.file.Path)
	// wait for the decoder to be flushed
	<-t.done
}

// StopAfterFileRotation prepares the tailer to stop after a timeout
// to finish reading its file that has been log-rotated
func (t *Tailer) StopAfterFileRotation() {
	t.stopAfterFileRotation(false)
}

// StopImmediatelyAfterFileRotation stops the tailer immediately without waiting
// out closeTimeout. Use this after an in-place copytruncate rotation where the
// tailer's open descriptor still points to the same truncated file: there is no
// separate rotated file left to drain, and continuing to read at the
// pre-truncation offset would emit mid-line fragments and duplicate lines once
// new writes grow past that offset.
func (t *Tailer) StopImmediatelyAfterFileRotation() {
	t.readMu.Lock()
	t.stopImmediately.Store(true)
	t.didFileRotate.Store(true)
	t.signalStop()
	t.readMu.Unlock()
	t.file.Source.RemoveInput(t.file.Path)
	go func() {
		timer := time.NewTimer(t.closeTimeout)
		defer timer.Stop()
		select {
		case <-t.done:
		case <-timer.C:
			log.Warnf("After rotation close timeout (%s), stopping forwarding of remaining buffered messages for file %q. Consider increasing %s",
				t.closeTimeout, t.file.Path, t.closeTimeoutSetting)
			t.stopForward()
		}
	}()
}

// StopAfterFileRotationForHandoff prepares the tailer to stop after it has
// finished reading its file that has been log-rotated, for callers that hand the
// path over to a replacement tailer.
//
// The replacement tailer cannot open the path until this tailer releases its
// descriptor, so the drain ends once the rotated file has been quiet for
// rotationHandoffQuietPeriod rather than always waiting out closeTimeout.
func (t *Tailer) StopAfterFileRotationForHandoff() {
	t.stopAfterFileRotation(true)
}

func (t *Tailer) stopAfterFileRotation(endWhenIdle bool) {
	t.handoffDrain = endWhenIdle
	t.didFileRotate.Store(true)
	bytesReadAtRotationTime := t.bytesRead.Get()
	// Resolved before the goroutine, which first waits out the rotation drain, to
	// keep the source lock off that path.
	missedSource, missedService := missedBytesIdentity(t.file.Source.Config())
	go func() {
		// Name whichever limit ended the drain and, for the timeout, the setting that raises it.
		limit, advice := fmt.Sprintf("rotation close timeout (%s)", t.closeTimeout), " Consider increasing "+t.closeTimeoutSetting
		timedOut := t.waitForRotationDrain(endWhenIdle)
		if !timedOut {
			limit, advice = fmt.Sprintf("rotation handoff quiet period (%s) without new reads", t.rotationHandoffQuietPeriod), ""
		}
		newBytesRead := t.bytesRead.Get() - bytesReadAtRotationTime
		if newBytesRead > 0 {
			log.Infof("After the %s, an additional %d bytes were read from file %q", limit, newBytesRead, t.file.Path)
		}
		// A drain that ended on the quiet period may have stopped while reads were
		// blocked on the pipeline, so it is checked even when nothing was read.
		if newBytesRead > 0 || !timedOut {
			if t.osFile != nil {
				fileStat, err := t.osFile.Stat()
				if err != nil {
					log.Warnf("During rotation close, unable to determine total file size for %q, err: %v", t.file.Path, err)
				} else {
					fileSize := fileStat.Size()
					lastOffset := t.lastReadOffset.Load()
					remainingBytes := fileSize - lastOffset

					if remainingBytes > 0 {
						metrics.BytesMissed.Add(remainingBytes)
						metrics.TlmBytesMissed.Add(float64(remainingBytes))
						metrics.RecordMissedBytes(missedSource, missedService, remainingBytes)
						log.Warnf("After the %s, there were %d bytes remaining unread for file %q. These unread logs are now lost.%s", limit, remainingBytes, t.file.Path, advice)
					}
				}
			}
		}
		t.stopForward()
		t.signalStop()
	}()
	t.file.Source.RemoveInput(t.file.Path)
}

// waitForRotationDrain blocks until the rotated file is finished being read, or
// until closeTimeout elapses, whichever comes first. It reports whether it
// returned because closeTimeout elapsed rather than because the file stopped
// producing data, so callers can tell the operator which limit ended the drain.
func (t *Tailer) waitForRotationDrain(endWhenIdle bool) (timedOut bool) {
	quietPeriod := t.rotationHandoffQuietPeriod
	if !endWhenIdle {
		time.Sleep(t.closeTimeout)
		return true
	}

	pollInterval := t.sleepDuration
	// Only reachable for tailers constructed without a sleep duration.
	if pollInterval <= 0 {
		pollInterval = time.Second
	}

	deadline := time.Now().Add(t.closeTimeout)
	lastBytesRead := t.bytesRead.Get()
	lastChange := time.Now()

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return true
		}
		time.Sleep(min(remaining, pollInterval))

		if current := t.bytesRead.Get(); current != lastBytesRead {
			lastBytesRead = current
			lastChange = time.Now()
			continue
		}
		if time.Since(lastChange) >= quietPeriod {
			return false
		}
	}
}

// readForever lets the tailer tail the content of a file
// until it is closed or the tailer is stopped.
func (t *Tailer) readForever() {
	defer func() {
		if t.osFile != nil {
			t.osFile.Close()
		}
		t.decoder.Stop()
		log.Info("Closed", t.file.Path, "for tailer key", t.file.GetScanKey(), "read", t.Source().BytesRead.Load(), "bytes and", t.decoder.GetLineCount(), "lines")
	}()
	for {
		select {
		case <-t.stop:
			return
		default:
		}
		n, err := t.read()
		if err != nil {
			return
		}

		t.recordBytes(int64(n))
		t.movingSum.Add(int64(n))
		select {
		case <-t.stop:
			if n != 0 && t.didFileRotate.Load() && !t.stopImmediately.Load() {
				log.Warn("Tailer stopped after rotation with remaining unread data")
			}
			// stop reading data from file
			return
		default:
			if n == 0 {
				// wait for new data to come
				if t.wait() {
					return
				}
			}
		}
	}
}

// buildTailerTags groups the file tag, directory (if wildcard path) and user tags
func (t *Tailer) buildTailerTags() []string {
	tags := []string{
		"filename:" + filepath.Base(t.file.Path),
		"dirname:" + filepath.Dir(t.file.Path),
	}
	return tags
}

// IsFinished returns true if the tailer has flushed all messages to the output
// channel, either because it has been stopped or because of an error reading from
// the input file.
func (t *Tailer) IsFinished() bool {
	return t.isFinished.Load()
}

// Done returns a channel closed once the tailer has flushed all messages and exited.
func (t *Tailer) Done() <-chan struct{} {
	return t.done
}

// IsHandoffDrain reports whether this rotated tailer drains while a replacement
// waits for its path, as opposed to draining alongside one.
func (t *Tailer) IsHandoffDrain() bool {
	return t.handoffDrain
}

// forwardMessages lets the Tailer forward log messages to the output channel
func (t *Tailer) forwardMessages() {
	defer func() {
		// the decoder has successfully been flushed
		t.isFinished.Store(true)
		close(t.done)
	}()
	for output := range t.decoder.OutputChan() {
		offset := t.decodedOffset.Load() + int64(output.RawDataLenForCheckpoint())
		// Track post-framer log line sizes, not internal checkpoint markers.
		if !output.IsCheckpointOnly() {
			metrics.TlmLogLineSizes.Observe(float64(output.RawDataLen))
		}
		rotated := t.didFileRotate.Load()
		if rotated {
			offset = 0
		}
		t.decodedOffset.Store(offset)
		if !output.HasContent() {
			continue
		}
		source := t.file.Source.UnderlyingSource()
		origin := message.NewOrigin(source)
		if !rotated {
			origin.Identifier = t.Identifier()
		}
		origin.Offset = strconv.FormatInt(offset, 10)
		origin.FilePath = t.file.Path
		origin.Fingerprint = t.fingerprint

		providerTags := t.tagProvider.GetTags()

		tags := make([]string, len(t.tags))
		copy(tags, t.tags)
		tags = append(tags, providerTags...)
		tags = append(tags, output.ParsingExtra.Tags...)
		origin.SetTagsWithSnapshot(tags, t.tagSnapshots.Get(source, t.tags, providerTags), tags[len(t.tags)+len(providerTags):])

		// Enrich the decoder output with the file-tailer origin.
		// This mutates in-place to preserve the message's content state
		// (e.g. StateStructured from syslog parser, StateUnstructured from
		// plain text) rather than destructively re-wrapping via NewMessage.
		output.Origin = origin
		// Make the write to the output chan cancellable to be able to stop the tailer
		// after a file rotation when it is stuck on it.
		// We don't return directly to keep the same shutdown sequence that in the
		// normal case.
		select {
		case t.outputChan <- output:
			t.CapacityMonitor.AddIngress(output)
		case <-t.forwardContext.Done():
		}
	}
}

// getFormattedTime return readable timestamp
func getFormattedTime() string {
	now := time.Now()
	local := now.Format("2006-01-02 15:04:05 MST")
	utc := now.UTC().Format("2006-01-02 15:04:05 UTC")
	milliseconds := now.UnixNano() / 1e6
	return fmt.Sprintf("%s / %s (%d)", local, utc, milliseconds)
}

// GetDetectedPattern returns the decoder's detected pattern.
func (t *Tailer) GetDetectedPattern() *regexp.Regexp {
	return t.decoder.GetDetectedPattern()
}

// wait lets the tailer sleep for a bit, returning true early if stopped.
func (t *Tailer) wait() bool {
	timer := time.NewTimer(t.sleepDuration)
	defer timer.Stop()
	select {
	case <-t.stop:
		return true
	case <-timer.C:
		return false
	}
}

func (t *Tailer) recordBytes(n int64) {
	t.Source().BytesRead.Add(n)
	t.bytesRead.Add(n)
}

// ReplaceSource replaces the current source
func (t *Tailer) ReplaceSource(newSource *sources.LogSource) {
	t.file.Source.Replace(newSource)
}

// Source gets the source (currently only used for testing)
func (t *Tailer) Source() *sources.LogSource {
	return t.file.Source.UnderlyingSource()
}

// File returns the tailer's own file, whose Source can differ from a freshly scanned one.
func (t *Tailer) File() *File {
	return t.file
}

// GetID returns the tailer's unique identifier
func (t *Tailer) GetID() string {
	return t.file.GetScanKey()
}

// GetType returns the tailer type
func (t *Tailer) GetType() string {
	return "file"
}

// GetInfo returns the tailer's status info registry
func (t *Tailer) GetInfo() *status.InfoRegistry {
	return t.info
}

// GetFingerprint returns the tailer's fingerprint
func (t *Tailer) GetFingerprint() *logstypes.Fingerprint {
	return t.fingerprint
}
