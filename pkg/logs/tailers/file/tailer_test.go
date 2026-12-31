// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package file

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.uber.org/goleak"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	kubehealthmock "github.com/DataDog/datadog-agent/comp/logs-library/kubehealth/mock"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	auditorimpl "github.com/DataDog/datadog-agent/comp/logs/auditor/impl"
	auditor "github.com/DataDog/datadog-agent/comp/logs/auditor/mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/decoder"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	status "github.com/DataDog/datadog-agent/pkg/logs/status/utils"
	"github.com/DataDog/datadog-agent/pkg/logs/util/opener"
)

var chanSize = 10
var closeTimeout = 1 * time.Second

// TailerTestSuite contains unit tests for the file tailer.
// These tests are focused on verifying the core functionality of the file tailer
// with minimal external dependencies. The goal moving forward is to move
// all of these tests over to file mocks or the integration test suite.
type TailerTestSuite struct {
	suite.Suite
	testDir  string
	testPath string
	testFile *os.File

	tailer     *Tailer
	outputChan chan *message.Message
	source     *sources.ReplaceableSource
}

// createTailerOptions creates TailerOptions with common defaults.
// Parameters that vary between tests can be customized via the opts parameter.
type tailerTestOptions struct {
	source     *sources.LogSource
	isWildcard bool
}

func (suite *TailerTestSuite) createTailerOptions(opts *tailerTestOptions) *TailerOptions {
	if opts == nil {
		opts = &tailerTestOptions{}
	}

	// Default to suite.source if no source provided
	source := opts.source
	if source == nil {
		source = suite.source.UnderlyingSource()
	}

	sleepDuration := 10 * time.Millisecond
	info := status.NewInfoRegistry()

	return &TailerOptions{
		OutputChan:      suite.outputChan,
		File:            NewFile(suite.testPath, source, opts.isWildcard),
		SleepDuration:   sleepDuration,
		Decoder:         decoder.NewDecoderFromSource(suite.source, info),
		Info:            info,
		CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
		Registry:        auditor.NewMockRegistry(),
		FileOpener:      opener.NewFileOpener(),
	}
}

func TestSuite(t *testing.T) {
	suite.Run(t, new(TailerTestSuite))
}

func (suite *TailerTestSuite) SetupTest() {
	var err error
	suite.testDir = suite.T().TempDir()

	suite.testPath = filepath.Join(suite.testDir, "tailer.log")
	f, err := os.Create(suite.testPath)
	suite.NotNil(f)
	suite.Nil(err)
	suite.testFile = f
	suite.outputChan = make(chan *message.Message, chanSize)
	suite.source = sources.NewReplaceableSource(sources.NewLogSource("", &config.LogsConfig{
		Type: config.FileType,
		Path: suite.testPath,
	}))

	suite.tailer = NewTailer(suite.createTailerOptions(nil))
	suite.tailer.closeTimeout = closeTimeout
}

func (suite *TailerTestSuite) TearDownTest() {
	suite.tailer.Stop()
	suite.testFile.Close()
}

// TestSetupCachesFileSize asserts that starting the tailer caches the file's current size (used by
// the rotation-mismatch detector). A regression here would leave the cached size at 0.
func (suite *TailerTestSuite) TestSetupCachesFileSize() {
	content := "0123456789\n"
	_, err := suite.testFile.WriteString(content)
	suite.Nil(err)

	err = suite.tailer.StartFromBeginning()
	suite.Nil(err)

	suite.Equal(int64(len(content)), suite.tailer.cachedFileSize.Load())
}

func (suite *TailerTestSuite) TestStopAfterFileRotationWhenStuck() {
	// Write more messages than the output channel capacity
	for i := 0; i < chanSize+2; i++ {
		_, err := suite.testFile.WriteString(fmt.Sprintf("line %d\n", i))
		suite.Nil(err)
	}

	// Start to tail and ensure it has read the file
	// At this point the tailer is stuck because the channel is full
	// and it tries to write in it
	err := suite.tailer.StartFromBeginning()
	suite.Nil(err)
	<-suite.tailer.outputChan

	// Ask the tailer to stop after a file rotation
	suite.tailer.StopAfterFileRotation()

	// Ensure the tailer is effectively closed
	select {
	case <-suite.tailer.done:
	case <-time.After(closeTimeout + 10*time.Second):
		suite.Fail("timeout")
	}
}

func (suite *TailerTestSuite) TestTailerTimeDurationConfig() {
	mockConfig := configmock.New(suite.T())
	// To satisfy the suite level tailer
	suite.tailer.StartFromBeginning()

	mockConfig.SetInTest("logs_config.close_timeout", 42)

	tailer := NewTailer(suite.createTailerOptions(nil))
	tailer.StartFromBeginning()

	suite.Equal(tailer.closeTimeout, time.Duration(42)*time.Second)
	tailer.Stop()
}

// The unread-bytes warning must name the setting that actually bounded the drain.
func (suite *TailerTestSuite) TestTailerCloseTimeoutSetting() {
	// To satisfy the suite level tailer
	suite.tailer.StartFromBeginning()
	suite.Equal("DD_LOGS_CONFIG_CLOSE_TIMEOUT", NewTailer(suite.createTailerOptions(nil)).closeTimeoutSetting)

	suite.T().Setenv("DD_LOGS_CONFIG_UNRELIABLE_MOUNT_ENABLED", "true")
	suite.T().Setenv("DD_LOGS_CONFIG_UNRELIABLE_MOUNT_ROTATION_DRAIN_TIMEOUT", "9")
	configmock.New(suite.T())
	tailer := NewTailer(suite.createTailerOptions(nil))
	suite.Equal("DD_LOGS_CONFIG_UNRELIABLE_MOUNT_ROTATION_DRAIN_TIMEOUT", tailer.closeTimeoutSetting)
	suite.Equal(9*time.Second, tailer.closeTimeout)
}

func (suite *TailerTestSuite) TestTailFromBeginning() {
	lines := []string{"hello world\n", "hello again\n", "good bye\n"}

	var msg *message.Message
	var err error

	// this line should be tailed
	_, err = suite.testFile.WriteString(lines[0])
	suite.Nil(err)

	suite.tailer.StartFromBeginning()

	// those lines should be tailed
	_, err = suite.testFile.WriteString(lines[1])
	suite.Nil(err)
	_, err = suite.testFile.WriteString(lines[2])
	suite.Nil(err)

	msg = <-suite.outputChan
	suite.Equal("hello world", string(msg.GetContent()))
	suite.Equal(len(lines[0]), toInt(msg.Origin.Offset))

	msg = <-suite.outputChan
	suite.Equal("hello again", string(msg.GetContent()))
	suite.Equal(len(lines[0])+len(lines[1]), toInt(msg.Origin.Offset))

	msg = <-suite.outputChan
	suite.Equal("good bye", string(msg.GetContent()))
	suite.Equal(len(lines[0])+len(lines[1])+len(lines[2]), toInt(msg.Origin.Offset))

	suite.Equal(len(lines[0])+len(lines[1])+len(lines[2]), int(suite.tailer.decodedOffset.Load()))
}

func (suite *TailerTestSuite) TestInterleavedPartialStreamsAdvanceOnlySafeCheckpoint() {
	lines := []string{
		"2024-01-01T00:00:00.000000000Z stderr P stderr part 1\n",
		"2024-01-01T00:00:00.000000001Z stdout F stdout full\n",
		"2024-01-01T00:00:00.000000002Z stderr F stderr part 2\n",
	}

	suite.source.UnderlyingSource().SetSourceType(sources.KubernetesSourceType)
	suite.tailer = NewTailer(suite.createTailerOptions(nil))

	_, err := suite.testFile.WriteString(strings.Join(lines, ""))
	suite.Require().NoError(err)
	suite.Require().NoError(suite.tailer.StartFromBeginning())

	stdout := <-suite.outputChan
	suite.Equal("stdout full", string(stdout.GetContent()))
	// stderr began first and is still buffered. Persisting an offset inside its
	// source range could skip it after a crash, so retain the previous checkpoint.
	suite.Equal(0, toInt(stdout.Origin.Offset))

	stderr := <-suite.outputChan
	suite.Equal("stderr part 1stderr part 2", string(stderr.GetContent()))
	totalLen := len(lines[0]) + len(lines[1]) + len(lines[2])
	suite.Equal(totalLen, toInt(stderr.Origin.Offset))
	suite.Equal(totalLen, int(suite.tailer.decodedOffset.Load()))
}

func (suite *TailerTestSuite) TestTailFromEnd() {
	lines := []string{"hello world\n", "hello again\n", "good bye\n"}

	var msg *message.Message
	var err error

	// this line should be tailed
	_, err = suite.testFile.WriteString(lines[0])
	suite.Nil(err)

	suite.tailer.Start(0, io.SeekEnd)

	// those lines should be tailed
	_, err = suite.testFile.WriteString(lines[1])
	suite.Nil(err)
	_, err = suite.testFile.WriteString(lines[2])
	suite.Nil(err)

	msg = <-suite.outputChan
	suite.Equal("hello again", string(msg.GetContent()))
	suite.Equal(len(lines[0])+len(lines[1]), toInt(msg.Origin.Offset))

	msg = <-suite.outputChan
	suite.Equal("good bye", string(msg.GetContent()))
	suite.Equal(len(lines[0])+len(lines[1])+len(lines[2]), toInt(msg.Origin.Offset))

	suite.Equal(len(lines[0])+len(lines[1])+len(lines[2]), int(suite.tailer.decodedOffset.Load()))
}

func (suite *TailerTestSuite) TestRecoverTailing() {
	lines := []string{"hello world\n", "hello again\n", "good bye\n"}

	var msg *message.Message
	var err error

	// those line should be skipped
	_, err = suite.testFile.WriteString(lines[0])
	suite.Nil(err)

	// this line should be tailed
	_, err = suite.testFile.WriteString(lines[1])
	suite.Nil(err)

	suite.tailer.Start(int64(len(lines[0])), io.SeekStart)

	// this line should be tailed
	_, err = suite.testFile.WriteString(lines[2])
	suite.Nil(err)

	msg = <-suite.outputChan
	suite.Equal("hello again", string(msg.GetContent()))
	suite.Equal(len(lines[0])+len(lines[1]), toInt(msg.Origin.Offset))

	msg = <-suite.outputChan
	suite.Equal("good bye", string(msg.GetContent()))
	suite.Equal(len(lines[0])+len(lines[1])+len(lines[2]), toInt(msg.Origin.Offset))

	suite.Equal(len(lines[0])+len(lines[1])+len(lines[2]), int(suite.tailer.decodedOffset.Load()))
}

func (suite *TailerTestSuite) TestWithBlanklinesSingleLineHandler() {
	lines := "\t\t\t     \t\t\n    \n\n   \n\n\r\n\r\n\r\n"
	lines += "message 1\n"
	lines += "\n\n\n\n\n\n\n\n\n\t\n"
	lines += "message 2\n"
	lines += "\n\t\r\n"
	lines += "message 3\n"

	var msg *message.Message
	var err error

	_, err = suite.testFile.WriteString(lines)
	suite.Nil(err)

	suite.tailer.Start(0, io.SeekStart)

	msg = <-suite.outputChan
	suite.Equal("message 1", string(msg.GetContent()))

	msg = <-suite.outputChan
	suite.Equal("message 2", string(msg.GetContent()))

	msg = <-suite.outputChan
	suite.Equal("message 3", string(msg.GetContent()))

	suite.Equal(len(lines), int(suite.tailer.decodedOffset.Load()))
}

func (suite *TailerTestSuite) TestTailerIdentifier() {
	suite.tailer.StartFromBeginning()
	suite.Equal(
		"file:"+filepath.Join(suite.testDir, "tailer.log"),
		suite.tailer.Identifier())
}

func (suite *TailerTestSuite) TestOriginTagsWhenTailingFiles() {

	suite.tailer.StartFromBeginning()

	_, err := suite.testFile.WriteString("foo\n")
	suite.Nil(err)

	msg := <-suite.outputChan
	tags := msg.Tags()
	suite.ElementsMatch([]string{
		"filename:" + filepath.Base(suite.testFile.Name()),
		"dirname:" + filepath.Dir(suite.testFile.Name()),
	}, tags)
}

func (suite *TailerTestSuite) TestDirTagWhenTailingFiles() {

	dirTaggedSource := sources.NewLogSource("", &config.LogsConfig{
		Type: config.FileType,
		Path: suite.testPath,
	})

	suite.tailer = NewTailer(suite.createTailerOptions(&tailerTestOptions{
		source:     dirTaggedSource,
		isWildcard: true,
	}))
	suite.tailer.StartFromBeginning()

	_, err := suite.testFile.WriteString("foo\n")
	suite.Nil(err)

	msg := <-suite.outputChan
	tags := msg.Tags()
	suite.ElementsMatch([]string{
		"filename:" + filepath.Base(suite.testFile.Name()),
		"dirname:" + filepath.Dir(suite.testFile.Name()),
	}, tags)
}

func (suite *TailerTestSuite) TestBuildTagsFileOnly() {
	dirTaggedSource := sources.NewLogSource("", &config.LogsConfig{
		Type: config.FileType,
		Path: suite.testPath,
	})

	suite.tailer = NewTailer(suite.createTailerOptions(&tailerTestOptions{
		source:     dirTaggedSource,
		isWildcard: false,
	}))

	suite.tailer.StartFromBeginning()

	tags := suite.tailer.buildTailerTags()
	suite.ElementsMatch([]string{
		"filename:" + filepath.Base(suite.testFile.Name()),
		"dirname:" + filepath.Dir(suite.testFile.Name()),
	}, tags)
}

func (suite *TailerTestSuite) TestBuildTagsFileDir() {
	dirTaggedSource := sources.NewLogSource("", &config.LogsConfig{
		Type: config.FileType,
		Path: suite.testPath,
	})

	suite.tailer = NewTailer(suite.createTailerOptions(&tailerTestOptions{
		source:     dirTaggedSource,
		isWildcard: true,
	}))
	suite.tailer.StartFromBeginning()

	tags := suite.tailer.buildTailerTags()
	suite.ElementsMatch([]string{
		"filename:" + filepath.Base(suite.testFile.Name()),
		"dirname:" + filepath.Dir(suite.testFile.Name()),
	}, tags)
}

func (suite *TailerTestSuite) TestTruncatedTagAutoMultilineHandler() {
	mockConfig := configmock.New(suite.T())
	mockConfig.SetInTest("logs_config.max_message_size_bytes", 100)     // Small size to force truncation when aggregated
	mockConfig.SetInTest("logs_config.tag_truncated_logs", true)        // Enable truncation tagging
	mockConfig.SetInTest("logs_config.tag_multi_line_logs", true)       // Enable multiline tagging
	mockConfig.SetInTest("logs_config.auto_multi_line_detection", true) // Enable multiline tagging

	defer mockConfig.SetInTest("logs_config.max_message_size_bytes", constants.DefaultMaxMessageSizeBytes)
	defer mockConfig.SetInTest("logs_config.tag_truncated_logs", false)
	defer mockConfig.SetInTest("logs_config.tag_multi_line_logs", false)

	autoML := true
	source := sources.NewLogSource("", &config.LogsConfig{
		Type:          config.FileType,
		Path:          suite.testPath,
		AutoMultiLine: &autoML, // Enable auto multiline aggregation
	})

	suite.tailer = NewTailer(suite.createTailerOptions(&tailerTestOptions{
		source:     source,
		isWildcard: true,
	}))
	suite.tailer.StartFromBeginning()

	// Write multiline logs that will exceed the size limit when combined
	// Use a recognized timestamp format with time component
	// Line 1: ~60 bytes, Line 2: ~50 bytes, Combined: ~112 bytes (exceeds 100 byte limit)
	_, err := suite.testFile.WriteString("2024-01-01 10:00:00 [ERROR] First line of multiline log message\n")
	suite.Nil(err)
	_, err = suite.testFile.WriteString("  continuation line that should be aggregated here\n") // This should be aggregated with the first line
	suite.Nil(err)
	// Write a new log with timestamp to trigger flush of the previous multiline group
	_, err = suite.testFile.WriteString("2024-01-01 10:00:01 [INFO] Next log\n")
	suite.Nil(err)

	// The overflowed multiline group should fall back to standalone messages.
	msg := <-suite.outputChan
	tags := msg.Tags()
	content := string(msg.GetContent())
	suite.Equal("2024-01-01 10:00:00 [ERROR] First line of multiline log message", content)
	suite.NotContains(tags, message.TruncatedReasonTag("auto_multiline"))
	suite.NotContains(tags, message.MultiLineSourceTag("auto_multiline"))

	msg2 := <-suite.outputChan
	tags2 := msg2.Tags()
	content2 := string(msg2.GetContent())
	suite.Equal("continuation line that should be aggregated here", content2)
	suite.NotContains(tags2, message.TruncatedReasonTag("auto_multiline"))
	suite.NotContains(tags2, message.MultiLineSourceTag("auto_multiline"))

	// Third message should be the next single-line log.
	msg3 := <-suite.outputChan
	suite.Equal("2024-01-01 10:00:01 [INFO] Next log", string(msg3.GetContent()))
}

func (suite *TailerTestSuite) TestTruncatedTagSingleLineHandler() {
	mockConfig := configmock.New(suite.T())
	mockConfig.SetInTest("logs_config.max_message_size_bytes", 3)
	mockConfig.SetInTest("logs_config.tag_truncated_logs", true)
	defer mockConfig.SetInTest("logs_config.max_message_size_bytes", constants.DefaultMaxMessageSizeBytes)
	defer mockConfig.SetInTest("logs_config.tag_truncated_logs", false)

	source := sources.NewLogSource("", &config.LogsConfig{
		Type: config.FileType,
		Path: suite.testPath,
	})

	suite.tailer = NewTailer(suite.createTailerOptions(&tailerTestOptions{
		source:     source,
		isWildcard: true,
	}))
	suite.tailer.StartFromBeginning()

	_, err := suite.testFile.WriteString("1234\n")
	suite.Nil(err)

	msg := <-suite.outputChan
	tags := msg.Tags()
	suite.Contains(tags, message.TruncatedReasonTag("single_line"))
}

func (suite *TailerTestSuite) TestMutliLineAutoDetect() {
	lines := "Jul 12, 2021 12:55:15 PM test message 1\n"
	lines += "Jul 12, 2021 12:55:15 PM test message 2\n"

	var err error

	aml := true
	suite.source.Config().AutoMultiLine = &aml
	suite.source.Config().AutoMultiLineSampleSize = 3

	suite.tailer = NewTailer(suite.createTailerOptions(&tailerTestOptions{
		isWildcard: true,
	}))

	_, err = suite.testFile.WriteString(lines)
	suite.Nil(err)

	suite.tailer.Start(0, io.SeekStart)
	<-suite.outputChan
	<-suite.outputChan

	suite.Nil(suite.tailer.GetDetectedPattern())
	_, err = suite.testFile.WriteString(lines)
	suite.Nil(err)

	<-suite.outputChan
	<-suite.outputChan

	expectedRegex := regexp.MustCompile(`^[A-Za-z_]+ \d+, \d+ \d+:\d+:\d+ (AM|PM)`)
	suite.Equal(suite.tailer.GetDetectedPattern(), expectedRegex)
}

// Unit test to see if agent would panic when tailer's file path is empty.
func (suite *TailerTestSuite) TestDidRotateNilFullpath() {
	suite.tailer.StartFromBeginning()

	tailer := NewTailer(suite.createTailerOptions(nil))
	tailer.fullpath = ""
	tailer.StartFromBeginning()

	suite.NotPanics(func() {
		_, err := suite.tailer.DidRotate()
		suite.Nil(err)
	}, "Agent should not have panicked due to empty file path")
}

func toInt(str string) int {
	if value, err := strconv.ParseInt(str, 10, 64); err == nil {
		return int(value)
	}
	return 0
}

// TestStructuredMessagePreserved verifies that forwardMessages preserves
// StateStructured messages (produced by the syslog file parser) instead of
// re-wrapping them as StateUnstructured. The output message must carry the
// full structured content (syslog metadata) and have a properly populated origin.
func TestStructuredMessagePreserved(t *testing.T) {
	testDir := t.TempDir()
	testPath := filepath.Join(testDir, "syslog.log")
	f, err := os.Create(testPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	outputChan := make(chan *message.Message, chanSize)
	// attribute_parsing gates whether the syslog parser is installed at all
	// (IsAttributeParsingEnabled); without it the decoder uses the noop parser
	// and the message stays StateUnstructured. debug_attr_parsing gates the
	// structured JSON envelope so the parser renders the "message"/"syslog"
	// object this test asserts on.
	attributeParsing := true
	debugAttrParsing := true
	source := sources.NewReplaceableSource(sources.NewLogSource("syslog-test", &config.LogsConfig{
		Type:             config.FileType,
		Path:             testPath,
		Format:           config.SyslogFormat,
		AttributeParsing: &attributeParsing,
		DebugAttrParsing: &debugAttrParsing,
	}))
	info := status.NewInfoRegistry()

	tailerOptions := &TailerOptions{
		OutputChan:      outputChan,
		File:            NewFile(testPath, source.UnderlyingSource(), false),
		SleepDuration:   10 * time.Millisecond,
		Decoder:         decoder.NewDecoderFromSource(source, info),
		Info:            info,
		CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
		Registry:        auditor.NewMockRegistry(),
		FileOpener:      opener.NewFileOpener(),
	}

	tailer := NewTailer(tailerOptions)

	syslogLine := "<165>1 2024-01-15T10:30:00Z myhost myapp 1234 - - Hello structured world\n"
	_, err = f.WriteString(syslogLine)
	if err != nil {
		t.Fatal(err)
	}

	err = tailer.StartFromBeginning()
	if err != nil {
		t.Fatal(err)
	}
	defer tailer.Stop()

	select {
	case msg := <-outputChan:
		if msg.State != message.StateStructured {
			t.Fatalf("expected StateStructured (%d), got state %d", message.StateStructured, msg.State)
		}

		rendered, err := msg.Render()
		if err != nil {
			t.Fatalf("failed to render structured message: %v", err)
		}

		renderedStr := string(rendered)
		if !strings.Contains(renderedStr, `"syslog"`) {
			t.Errorf("rendered output missing syslog metadata: %s", renderedStr)
		}
		if !strings.Contains(renderedStr, `"message"`) {
			t.Errorf("rendered output missing message field: %s", renderedStr)
		}
		if !strings.Contains(renderedStr, "Hello structured world") {
			t.Errorf("rendered output missing message body: %s", renderedStr)
		}
		if !strings.Contains(renderedStr, "myapp") {
			t.Errorf("rendered output missing appname: %s", renderedStr)
		}

		if msg.Origin == nil {
			t.Fatal("message origin is nil")
		}
		if msg.Origin.FilePath != testPath {
			t.Errorf("expected origin FilePath %q, got %q", testPath, msg.Origin.FilePath)
		}
		if msg.Origin.Offset == "" {
			t.Error("expected non-empty origin Offset")
		}

		if msg.Origin.Source() != "" {
			t.Errorf("expected empty origin Source (syslog does not override source directly), got %q", msg.Origin.Source())
		}
		if msg.Origin.Service() != "" {
			t.Errorf("expected empty origin Service (syslog does not override service), got %q", msg.Origin.Service())
		}

	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for message")
	}
}

// Test_RotationThenShutdownNoGoroutineLeak tests the following scenario:
//  1. File rotation is detected => StopAfterFileRotation() called (goroutine sleeps)
//  2. Agent shutdown happens => Stop() called on the rotated tailer
//  3. Stop() signals channel and waits for completion
//  4. StopAfterFileRotation goroutine wakes up and tries to send
//     to validate that if there is a race condition, the goroutine will exit cleanly
func TestNoGoLeakWithNonBlockingStop(t *testing.T) {
	// Ignore all goroutines that exist before the test starts (background workers from logging, caching, etc.)
	// On Windows, Go pools idle workers for synchronous file I/O.
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent(), goleak.IgnoreTopFunction("internal/poll.(*syncIOWorkerState).run"))

	testDir := t.TempDir()
	testPath := filepath.Join(testDir, "tailer.log")
	f, err := os.Create(testPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	outputChan := make(chan *message.Message, chanSize)
	source := sources.NewReplaceableSource(sources.NewLogSource("", &config.LogsConfig{
		Type: config.FileType,
		Path: testPath,
	}))
	sleepDuration := 10 * time.Millisecond
	info := status.NewInfoRegistry()

	tailerOptions := &TailerOptions{
		OutputChan:      outputChan,
		File:            NewFile(testPath, source.UnderlyingSource(), false),
		SleepDuration:   sleepDuration,
		Decoder:         decoder.NewDecoderFromSource(source, info),
		Info:            info,
		CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
		Registry:        auditor.NewMockRegistry(),
		FileOpener:      opener.NewFileOpener(),
	}

	tailer := NewTailer(tailerOptions)
	tailer.closeTimeout = 20 * time.Millisecond // Short timeout for test

	// Write some data and start tailer
	_, err = f.WriteString("line 1\nline 2\n")
	if err != nil {
		t.Fatal(err)
	}

	err = tailer.StartFromBeginning()
	if err != nil {
		t.Fatal(err)
	}

	// Drain messages
	<-outputChan
	<-outputChan

	// ROTATION DETECTED ...
	// StopAfterFileRotation spawns goroutine that sleeps for closeTimeout, tries to send to the stop channel
	tailer.StopAfterFileRotation()

	// RN...
	// - goroutine is sleeping for closeTimeout
	// - The tailer is still running (readForever is active)

	// Sleep briefly to make sure the goroutine is actually sleeping
	time.Sleep(10 * time.Millisecond)

	// Stop() is called on the rotated tailer (simulating launcher.cleanup())
	// This will signal the stop channel, readForever drains it and exits, forwardMessages finishes and closes done channel, Stop() returns after <-t.done
	tailer.Stop()

	// RN...
	// - tailer is fully stopped (readForever exited, done channel closed)
	// - stop channel is empty (0/1)
	// - StopAfterFileRotation goroutine is still sleeping (not woken up yet)

	// Wait for the closeTimeout to expire
	// The StopAfterFileRotation goroutine will wake up and try to send to the stop channel,
	// but since readForever has already exited, there's no reader.
	// The select/default in StopAfterFileRotation will hit the default case, allowing the goroutine to exit cleanly.

	// Wait long enough for the goroutine to wake up and complete
	// closeTimeout is 20ms, so 100ms gives us plenty of buffer for slow CI machines
	time.Sleep(100 * time.Millisecond)

	// The deferred goleak.VerifyNone() will detect if goroutine leaked
}

func TestMissedBytesIdentity(t *testing.T) {
	tests := []struct {
		name            string
		cfg             *config.LogsConfig
		source, service string
	}{
		{"nil config", nil, "unknown", "unknown"},
		{"only the required fields are set", &config.LogsConfig{Type: config.FileType, Path: "/var/log/app.log"}, "unknown", "unknown"},
		{"both set", &config.LogsConfig{Source: "nginx", Service: "web"}, "nginx", "web"},
		{"service falls back to source", &config.LogsConfig{Source: "nginx"}, "nginx", "nginx"},
		{"both fall back to the integration name", &config.LogsConfig{IntegrationName: "nginx-int"}, "nginx-int", "nginx-int"},
		{"source falls back while service is set", &config.LogsConfig{IntegrationName: "nginx-int", Service: "web"}, "nginx-int", "web"},
		{"source wins over the integration name", &config.LogsConfig{IntegrationName: "nginx-int", Source: "nginx"}, "nginx", "nginx"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			source, service := missedBytesIdentity(tc.cfg)
			require.Equal(t, tc.source, source)
			require.Equal(t, tc.service, service)
		})
	}
}

func TestFileOpenerUsesCurrentSourcePolicy(t *testing.T) {
	const testPath = "tailer.log"
	makeSource := func(noFollow bool) *sources.LogSource {
		return sources.NewLogSource("", &config.LogsConfig{
			Type:     config.FileType,
			Path:     testPath,
			NoFollow: noFollow,
		})
	}

	fileOpener := opener.NewMockFileOpener()
	fileOpener.AddMockFile(opener.NewMockFile(testPath, [][]byte{[]byte("line\n")}))
	file := NewFile(testPath, makeSource(false), false)
	tailer := NewTailer(&TailerOptions{
		File:       file,
		Info:       status.NewInfoRegistry(),
		FileOpener: fileOpener,
	})

	f, err := tailer.fileOpener.OpenLogFile(testPath)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	tailer.ReplaceSource(makeSource(true))
	f, err = tailer.fileOpener.OpenLogFile(testPath)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	tailer.ReplaceSource(makeSource(false))
	f, err = tailer.fileOpener.OpenLogFile(testPath)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Equal(t, []opener.LogFileOpen{
		{Path: testPath},
		{Path: testPath, NoFollow: true},
		{Path: testPath},
	}, fileOpener.Opens())
}

func TestRotatedTailerUsesNewSourceOpenPolicy(t *testing.T) {
	const testPath = "tailer.log"
	makeFile := func(noFollow bool) *File {
		return NewFile(testPath, sources.NewLogSource("", &config.LogsConfig{
			Type:     config.FileType,
			Path:     testPath,
			NoFollow: noFollow,
		}), false)
	}

	fileOpener := opener.NewMockFileOpener()
	fileOpener.AddMockFile(opener.NewMockFile(testPath, [][]byte{[]byte("line\n")}))
	tailer := NewTailer(&TailerOptions{
		File:       makeFile(true),
		Info:       status.NewInfoRegistry(),
		FileOpener: fileOpener,
	})
	rotatedTailer := tailer.NewRotatedTailer(
		makeFile(false),
		nil,
		nil,
		nil,
		status.NewInfoRegistry(),
		nil,
		nil,
		nil,
		nil,
	)

	f, err := rotatedTailer.fileOpener.OpenLogFile(testPath)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Equal(t, []opener.LogFileOpen{{Path: testPath}}, fileOpener.Opens())
}

// TestWaitForRotationDrain exercises the drain timing without a file or a
// running pipeline. Upper bounds carry seconds of slack for loaded CI hosts, and
// cases with a growing file use quiet periods well above a scheduler stall.
func TestWaitForRotationDrain(t *testing.T) {
	const poll = 20 * time.Millisecond
	const untilDrainEnds = -1

	tests := []struct {
		name                      string
		closeTimeout, quietPeriod time.Duration
		endWhenIdle               bool
		produceFor                time.Duration // how long the file keeps growing
		wantTimedOut              bool
		wantMin, wantMax          time.Duration
	}{
		{"ends once the file goes idle", 30 * time.Second, 40 * time.Millisecond, true, 0, false, 40 * time.Millisecond, 5 * time.Second},
		{"honors a longer quiet period", 30 * time.Second, time.Second, true, 0, false, time.Second, 6 * time.Second},
		{"keeps reading while the file grows", 30 * time.Second, 250 * time.Millisecond, true, 600 * time.Millisecond, false, 600 * time.Millisecond, 6 * time.Second},
		{"is bounded by the close timeout", 600 * time.Millisecond, 250 * time.Millisecond, true, untilDrainEnds, true, 600 * time.Millisecond, 6 * time.Second},
		{"close timeout outranks the quiet period", 300 * time.Millisecond, 30 * time.Second, true, 0, true, 300 * time.Millisecond, 5 * time.Second},
		{"without idle end waits out the close timeout", 300 * time.Millisecond, 40 * time.Millisecond, false, 0, true, 300 * time.Millisecond, 5 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tailer := &Tailer{
				closeTimeout:               tt.closeTimeout,
				sleepDuration:              poll,
				rotationHandoffQuietPeriod: tt.quietPeriod,
				bytesRead:                  status.NewCountInfo("Bytes Read"),
			}

			// Grow the file far more often than it is polled, so every poll in
			// that window sees new data.
			done := make(chan struct{})
			defer close(done)
			if tt.produceFor != 0 {
				stopAt := time.Now().Add(tt.produceFor)
				go func() {
					for tt.produceFor == untilDrainEnds || time.Now().Before(stopAt) {
						select {
						case <-done:
							return
						case <-time.After(poll / 10):
							tailer.bytesRead.Add(1)
						}
					}
				}()
			}

			start := time.Now()
			timedOut := tailer.waitForRotationDrain(tt.endWhenIdle)
			elapsed := time.Since(start)

			require.Equal(t, tt.wantTimedOut, timedOut)
			require.GreaterOrEqual(t, elapsed, tt.wantMin)
			require.LessOrEqual(t, elapsed, tt.wantMax)
		})
	}
}

func TestForwardMessagesMessageTagsAliasEncodedTags(t *testing.T) {
	configmock.New(t).SetInTest("logs_config.quota_enforcement.enabled", true)
	source := sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Tags: []string{"env:prod"}})
	dec := decoder.NewMockDecoder()
	outputChan := make(chan *message.Message, 1)
	tailer := NewTailer(&TailerOptions{
		OutputChan:      outputChan,
		File:            NewFile("/tmp/x.log", source, false),
		Decoder:         dec,
		Info:            status.NewInfoRegistry(),
		CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
		Registry:        auditor.NewMockRegistry(),
		FileOpener:      opener.NewFileOpener(),
	})
	parsingTags := []string{"stream:stdout"}
	dec.OutputChan() <- message.NewMessageWithParsingExtra([]byte("hello"), nil, message.StatusInfo, 0,
		message.ParsingExtra{Tags: parsingTags})
	close(dec.OutputChan())
	tailer.forwardMessages()

	msg := <-outputChan
	parsingTags[0] = "stream:stderr"
	require.NoError(t, message.CheckTagSnapshot(msg.Origin))
	_, msgTags, _ := msg.Origin.TagSnapshot()
	require.Equal(t, []string{"stream:stdout"}, msgTags)
}

func TestForwardMessagesWithoutSnapshotWhenQuotaEnforcementDisabled(t *testing.T) {
	configmock.New(t)
	source := sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Tags: []string{"env:prod"}})
	dec := decoder.NewMockDecoder()
	outputChan := make(chan *message.Message, 1)
	tailer := NewTailer(&TailerOptions{
		OutputChan:      outputChan,
		File:            NewFile("/tmp/x.log", source, false),
		Decoder:         dec,
		Info:            status.NewInfoRegistry(),
		CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
		Registry:        auditor.NewMockRegistry(),
		FileOpener:      opener.NewFileOpener(),
	})
	dec.OutputChan() <- message.NewMessageWithParsingExtra([]byte("hello"), nil, message.StatusInfo, 0,
		message.ParsingExtra{Tags: []string{"stream:stdout"}})
	close(dec.OutputChan())
	tailer.forwardMessages()

	msg := <-outputChan
	_, _, ok := msg.Origin.TagSnapshot()
	require.False(t, ok)
	require.Equal(t, []string{"stream:stdout", "env:prod"}, msg.Origin.Tags())
}

func TestAdaptiveSamplerFileCheckpoint(t *testing.T) {
	const prefix = "already acknowledged\n"
	const first = "repeat job\n"
	const dropped = "repeat job extra\nrepeat job extra words\n"
	const second = "different log kept\n"
	const trailing = "repeat job last suffix\n"

	dir := t.TempDir()
	path := filepath.Join(dir, "sampled.log")
	require.NoError(t, os.WriteFile(path, []byte(prefix), 0600))
	conf := coreconfig.NewMock(t)
	conf.SetInTest("logs_config.run_path", dir)
	conf.SetInTest("logs_config.auditor_ttl", 8760)
	registry := auditorimpl.NewComponent(auditorimpl.Dependencies{
		Config: conf, Log: logmock.New(t), KubeHealth: kubehealthmock.NewMockRegistrar(),
	}).Comp
	registry.Start()
	t.Cleanup(registry.Stop)
	output := make(chan *message.Message, 8)
	enabled, disabled, rate, burst, threshold := true, false, 0.0, 1.0, 1.0
	source := sources.NewLogSource("checkpoint-test", &config.LogsConfig{
		Type:          config.FileType,
		Path:          path,
		AutoMultiLine: &disabled,
		ExperimentalAdaptiveSampling: &config.SourceAdaptiveSamplingOptions{
			Enabled:        &enabled,
			RateLimit:      &rate,
			BurstSize:      &burst,
			MatchThreshold: &threshold,
			Include:        []*config.AdaptiveSamplingRule{{Regex: "^repeat job"}},
		},
	})
	runTailer := func(start int) *Tailer {
		eofOpener := newEOFSignalingOpener()
		info := status.NewInfoRegistry()
		tailer := NewTailer(&TailerOptions{
			OutputChan:    output,
			File:          NewFile(path, source, false),
			Decoder:       decoder.NewDecoderFromSource(sources.NewReplaceableSource(source), info),
			Info:          info,
			Registry:      registry,
			SleepDuration: 10 * time.Millisecond,
			FileOpener:    eofOpener,
		})
		require.NoError(t, tailer.Start(int64(start), io.SeekStart))
		var stopOnce sync.Once
		stop := func() { stopOnce.Do(tailer.Stop) }
		defer stop()
		select {
		case <-eofOpener.eof:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for tailer to reach EOF")
		}
		stop()
		return tailer
	}
	identifier := NewFile(path, source, false).Identifier()
	checkRegistry := func(offset int) {
		t.Helper()
		registry.Flush()
		require.Equal(t, strconv.Itoa(offset), registry.GetOffset(identifier))
		data, err := os.ReadFile(filepath.Join(dir, "registry.json"))
		require.NoError(t, err)
		var disk auditorimpl.JSONRegistry
		require.NoError(t, json.Unmarshal(data, &disk))
		require.Contains(t, disk.Registry, identifier)
		require.Equal(t, strconv.Itoa(offset), disk.Registry[identifier].Offset)
	}
	ack := func(m *message.Message) {
		registry.Channel() <- message.NewPayload([]*message.MessageMetadata{&m.MessageMetadata}, nil, "", 0)
	}
	runTailer(0)
	require.Len(t, output, 1)
	ack(<-output)
	a := len(prefix)
	checkRegistry(a)

	require.NoError(t, os.WriteFile(path, []byte(prefix+first+dropped+second+trailing), 0600))
	tailer := runTailer(a)
	require.Len(t, output, 2, "only the first sampled pattern and the excluded line should be kept")
	k, l := len(prefix+first), len(prefix+first+dropped+second)
	var held []*message.Message
	for _, want := range []struct {
		line   string
		offset int
	}{{first, k}, {second, l}} {
		msg := <-output
		require.Equal(t, strings.TrimSuffix(want.line, "\n"), string(msg.GetContent()))
		require.Equal(t, identifier, msg.Origin.Identifier)
		require.Equal(t, strconv.Itoa(want.offset), msg.Origin.Offset)
		held = append(held, msg)
	}
	require.EqualValues(t, l+len(trailing), tailer.decodedOffset.Load())
	require.EqualValues(t, 5, tailer.decoder.GetLineCount())
	checkRegistry(a) // neither kept log has been acknowledged, even after drain
	ack(held[0])
	checkRegistry(k)
	ack(held[1])
	checkRegistry(l)
	resume, err := strconv.Atoi(registry.GetOffset(identifier))
	require.NoError(t, err)
	runTailer(resume)
	require.Len(t, output, 1)
	require.Equal(t, strings.TrimSuffix(trailing, "\n"), string((<-output).GetContent()))
}

type eofSignalingOpener struct {
	opener.FileOpener
	eof  chan struct{}
	once *sync.Once
}

func newEOFSignalingOpener() *eofSignalingOpener {
	return &eofSignalingOpener{
		FileOpener: opener.NewFileOpener(),
		eof:        make(chan struct{}),
		once:       &sync.Once{},
	}
}

func (o *eofSignalingOpener) OpenLogFile(path string) (afero.File, error) {
	f, err := o.FileOpener.OpenLogFile(path)
	if err != nil {
		return nil, err
	}
	return &eofSignalingFile{File: f, eof: o.eof, once: o.once}, nil
}

func (o *eofSignalingOpener) NoFollow() opener.FileOpener {
	return &eofSignalingOpener{
		FileOpener: o.FileOpener.NoFollow(),
		eof:        o.eof,
		once:       o.once,
	}
}

type eofSignalingFile struct {
	afero.File
	eof  chan struct{}
	once *sync.Once
}

func (f *eofSignalingFile) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	if n == 0 && err == io.EOF {
		f.once.Do(func() { close(f.eof) })
	}
	return n, err
}

type countingFileTags struct{ calls int }

func (p *countingFileTags) GetTags() []string {
	p.calls++
	return []string{"test:tag"}
}

func TestCheckpointOnlyFileTelemetry(t *testing.T) {
	const stamp = "2024-01-01T00:00:00.000000000Z "
	const criP = stamp + "stderr P  \n"
	const criHeld = stamp + "stdout F  \n"
	const criCatchup = stamp + "stderr F  \n"
	const criKeep = stamp + "stdout F kept\n"
	const dockerP = `{"log":" ","stream":"stderr","time":"2024-01-01T00:00:00Z"}` + "\n"
	const dockerHeld = `{"log":" \n","stream":"stdout","time":"2024-01-01T00:00:00Z"}` + "\n"
	const dockerCatchup = `{"log":" \n","stream":"stderr","time":"2024-01-01T00:00:00Z"}` + "\n"
	const dockerKeep = `{"log":"kept\n","stream":"stdout","time":"2024-01-01T00:00:00Z"}` + "\n"
	type blank struct{ raw, cp int }
	for _, tc := range []struct {
		name, wire string
		sourceType sources.SourceType
		combining  bool
		blanks     []blank
		keptRaw    int
	}{
		{"ordinary", " \t\nkept\n", "", false, []blank{{3, 3}}, 5},
		{"auto-multiline", " \t\nkept\n", "", true, []blank{{3, 3}}, 5},
		{"CRI", criP + criHeld + criCatchup + criKeep, sources.KubernetesSourceType, false,
			[]blank{{len(criHeld), 0}, {len(criP + criCatchup), len(criP + criHeld + criCatchup)}}, len(criKeep)},
		{"Docker", dockerP + dockerHeld + dockerCatchup + dockerKeep, sources.DockerSourceType, false,
			[]blank{{len(dockerHeld), 0}, {len(dockerP + dockerCatchup), len(dockerP + dockerHeld + dockerCatchup)}}, len(dockerKeep)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				enabled := true
				src := sources.NewLogSource("blank-checkpoint", &config.LogsConfig{
					AutoMultiLine:                &tc.combining,
					ExperimentalAdaptiveSampling: &config.SourceAdaptiveSamplingOptions{Enabled: &enabled},
				})
				src.SetSourceType(tc.sourceType)
				info := status.NewInfoRegistry()
				d := decoder.NewDecoderFromSource(sources.NewReplaceableSource(src), info)
				d.Start()
				d.InputChan() <- decoder.NewInput([]byte(tc.wire))
				d.Stop()
				mock := decoder.NewMockDecoder()
				const dropDelta = 321
				mock.OutputChan() <- message.NewCheckpointOnlyMessage(dropDelta)
				var decodedBlanks []blank
				for m := range d.OutputChan() {
					require.False(t, m.IsCheckpointOnly())
					if !m.HasContent() {
						decodedBlanks = append(decodedBlanks, blank{m.RawDataLen, m.RawDataLenForCheckpoint()})
					}
					mock.OutputChan() <- m
				}
				close(mock.OutputChan())
				require.Equal(t, tc.blanks, decodedBlanks)
				output := make(chan *message.Message, 8)
				monitor := metrics.NewTelemetryPipelineMonitor()
				capacity := monitor.GetCapacityMonitor("checkpoint-file", tc.name)
				tailer := NewTailer(&TailerOptions{File: NewFile("unused", src, false), Info: info, Decoder: mock, OutputChan: output, CapacityMonitor: capacity, FileOpener: opener.NewFileOpener()})
				tags := &countingFileTags{}
				tailer.tagProvider = tags
				hist := metrics.TlmLogLineSizes.WithValues()
				before := hist.Get()
				tailer.forwardMessages()
				after := hist.Get()
				require.Len(t, output, 1)
				kept := <-output
				require.Equal(t, "kept", string(kept.GetContent()))
				require.Equal(t, tc.keptRaw, kept.RawDataLen)
				require.Equal(t, 1, tags.calls)
				require.EqualValues(t, dropDelta+len(tc.wire), tailer.decodedOffset.Load())
				require.Equal(t, strconv.Itoa(dropDelta+len(tc.wire)), kept.Origin.Offset)
				sizes := []int{tc.keptRaw}
				sum := tc.keptRaw
				for _, b := range tc.blanks {
					sizes = append(sizes, b.raw)
					sum += b.raw
				}
				require.EqualValues(t, len(sizes), after.Count-before.Count)
				require.EqualValues(t, sum, after.Sum-before.Sum)
				for i, b := range after.Buckets {
					var count uint64
					for _, size := range sizes {
						if float64(size) <= b.UpperBound {
							count++
						}
					}
					require.Equal(t, count, b.Count-before.Buckets[i].Count)
				}
				assertFileCapacity(t, monitor, capacity, 1, int64(tc.keptRaw))
			})
		})
	}
}

func assertFileCapacity(t *testing.T, monitor *metrics.TelemetryPipelineMonitor, capacity *metrics.CapacityMonitor, count, bytes int64) {
	t.Helper()
	// Advance synctest's clock to the capacity sample; trigger it without changing ingress or egress.
	<-time.After(time.Second)
	capacity.AddEgress(&message.Payload{})
	s := monitor.Snapshots()
	require.Len(t, s, 1)
	require.Equal(t, count, s[0].RawItems)
	require.Equal(t, bytes, s[0].RawBytes)
}

func TestCheckpointOnlyRotatedFile(t *testing.T) {
	for _, mode := range []string{"marker only", "kept", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mock := decoder.NewMockDecoder()
				output := make(chan *message.Message, 1)
				if mode == "cancelled" {
					output = make(chan *message.Message)
				}
				src := sources.NewLogSource("rotated-checkpoint", &config.LogsConfig{})
				monitor := metrics.NewTelemetryPipelineMonitor()
				capacity := monitor.GetCapacityMonitor("checkpoint-rotation", mode)
				tailer := NewTailer(&TailerOptions{File: NewFile("unused", src, false), Info: status.NewInfoRegistry(), Decoder: mock, OutputChan: output, CapacityMonitor: capacity, FileOpener: opener.NewFileOpener()})
				tailer.didFileRotate.Store(true)
				tailer.decodedOffset.Store(20)
				hist := metrics.TlmLogLineSizes.WithValues()
				before := hist.Get()
				go tailer.forwardMessages()
				mock.OutputChan() <- message.NewCheckpointOnlyMessage(17)
				synctest.Wait()
				require.Zero(t, tailer.decodedOffset.Load())
				require.Empty(t, output)
				kept := message.NewMessage([]byte("kept"), nil, message.StatusInfo, 0)
				if mode != "marker only" {
					mock.OutputChan() <- kept
				}
				close(mock.OutputChan())
				if mode == "cancelled" {
					synctest.Wait()
					require.False(t, tailer.IsFinished(), "forward is waiting for pipeline capacity")
					tailer.stopForward()
				}
				<-tailer.done
				require.Zero(t, tailer.decodedOffset.Load())
				after := hist.Get()
				if mode == "marker only" {
					require.Equal(t, before, after)
				} else {
					require.EqualValues(t, 1, after.Count-before.Count)
					require.EqualValues(t, kept.RawDataLen, after.Sum-before.Sum)
				}
				if mode == "kept" {
					require.Len(t, output, 1)
					require.Same(t, kept, <-output)
					require.Empty(t, kept.Origin.Identifier)
					require.Equal(t, "0", kept.Origin.Offset)
					assertFileCapacity(t, monitor, capacity, 1, kept.Size())
				} else {
					require.Empty(t, output)
					assertFileCapacity(t, monitor, capacity, 0, 0)
				}
			})
		})
	}
}
