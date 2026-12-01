// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !windows

package file

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggermock "github.com/DataDog/datadog-agent/comp/core/tagger/mock"
	"github.com/DataDog/datadog-agent/comp/logs-library/pipeline"
	"github.com/DataDog/datadog-agent/comp/logs-library/pipeline/mock"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	flareController "github.com/DataDog/datadog-agent/comp/logs/agent/flare"
	auditorMock "github.com/DataDog/datadog-agent/comp/logs/auditor/mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/logs/launchers"
	fileprovider "github.com/DataDog/datadog-agent/pkg/logs/launchers/file/provider"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	"github.com/DataDog/datadog-agent/pkg/logs/status"
	"github.com/DataDog/datadog-agent/pkg/logs/tailers"
	filetailer "github.com/DataDog/datadog-agent/pkg/logs/tailers/file"
	"github.com/DataDog/datadog-agent/pkg/logs/types"
	"github.com/DataDog/datadog-agent/pkg/logs/util/opener"
	"github.com/DataDog/datadog-agent/pkg/logs/util/testutils"
)

type RegularTestSetupStrategy struct{}

func (s *RegularTestSetupStrategy) Setup(t *testing.T) TestSetupResult {
	return TestSetupResult{TestDirs: []string{t.TempDir(), t.TempDir()},
		TestOps: TestOps{
			create:  os.Create,
			rename:  os.Rename,
			remove:  os.Remove,
			symlink: os.Symlink,
		}}
}

type LauncherTestSuite struct {
	BaseLauncherTestSuite
}

type oneShotErrorFingerprinter struct {
	filetailer.Fingerprinter
	err error
}

func (f *oneShotErrorFingerprinter) ComputeFingerprint(file *filetailer.File) (*types.Fingerprint, error) {
	if f.err != nil {
		err := f.err
		f.err = nil
		return nil, err
	}
	return f.Fingerprinter.ComputeFingerprint(file)
}

func (suite *LauncherTestSuite) SetupSuite() {
	suite.setupStrategy = &RegularTestSetupStrategy{}
}

func TestLauncherTestSuite(t *testing.T) {
	suite.Run(t, new(LauncherTestSuite))
}

func TestLauncherTestSuiteWithConfigID(t *testing.T) {
	s := new(LauncherTestSuite)
	s.configID = "123456789"
	suite.Run(t, s)
}

func TestLauncherScanStartNewTailer(t *testing.T) {
	runLauncherScanStartNewTailerTest(t, []string{t.TempDir(), t.TempDir()})
}

func TestLauncherWithConcurrentContainerTailer(t *testing.T) {
	runLauncherWithConcurrentContainerTailerTest(t, []string{t.TempDir()})
}

func TestLauncherTailFromTheBeginning(t *testing.T) {
	runLauncherTailFromTheBeginningTest(t, []string{t.TempDir()}, false)
}

func TestLauncherSetTail(t *testing.T) {
	runLauncherSetTailTest(t, []string{t.TempDir()})
}

func TestLauncherConfigIdentifier(t *testing.T) {
	runLauncherConfigIdentifierTest(t, []string{t.TempDir()})
}

func TestLauncherScanWithTooManyFiles(t *testing.T) {
	runLauncherScanWithTooManyFilesTest(t, []string{t.TempDir()})
}

func TestLauncherUpdatesSourceForExistingTailer(t *testing.T) {
	runLauncherUpdatesSourceForExistingTailerTest(t, []string{t.TempDir()})
}

func TestLauncherScanRecentFilesWithRemoval(t *testing.T) {
	runLauncherScanRecentFilesWithRemovalTest(t, []string{t.TempDir()})
}

func TestLauncherScanRecentFilesWithNewFiles(t *testing.T) {
	runLauncherScanRecentFilesWithNewFilesTest(t, []string{t.TempDir()})
}

func TestLauncherFileRotation(t *testing.T) {
	runLauncherFileRotationTest(t, []string{t.TempDir()})
}

func TestLauncherFileDetectionSingleScan(t *testing.T) {
	runLauncherFileDetectionSingleScanTest(t, []string{t.TempDir()})
}

type TestSetupStrategy interface {
	Setup(t *testing.T) TestSetupResult
}

type TestOps struct {
	create  func(name string) (*os.File, error)
	rename  func(oldPath, newPath string) error
	remove  func(name string) error
	symlink func(oldname, newname string) error
}

type TestSetupResult struct {
	TestDirs []string
	TestOps  TestOps
}

type BaseLauncherTestSuite struct {
	suite.Suite
	configID        string
	testDir         string
	testPath        string
	testFile        *os.File
	testRotatedPath string
	testRotatedFile *os.File

	outputChan       chan *message.Message
	pipelineProvider pipeline.Provider
	source           *sources.LogSource
	openFilesLimit   int
	s                *Launcher
	tagger           taggermock.Mock

	setupStrategy TestSetupStrategy
	setupResult   TestSetupResult

	ops TestOps
}

const DefaultFileLimit = 100

type launcherTestOptions struct {
	openFilesLimit    int
	wildcardMode      string
	fakeTagger        taggermock.Mock
	fingerprintConfig *types.FingerprintConfig
}

func createLauncher(t *testing.T, opts launcherTestOptions) *Launcher {
	sleepDuration := 20 * time.Millisecond
	fc := flareController.NewFlareController()

	openFilesLimit := opts.openFilesLimit
	if openFilesLimit == 0 {
		openFilesLimit = DefaultFileLimit
	}

	wildcardMode := opts.wildcardMode
	if wildcardMode == "" {
		wildcardMode = WildcardModeByName
	}

	fakeTagger := opts.fakeTagger
	if fakeTagger == nil {
		fakeTagger = taggerfxmock.SetupFakeTagger(t)
	}
	// Create default fingerprint config for tests
	fileOpener := opener.NewFileOpener()
	fingerprintConfig := opts.fingerprintConfig
	if opts.fingerprintConfig == nil {
		fingerprintConfig = &types.FingerprintConfig{
			FingerprintStrategy: types.FingerprintStrategyDisabled,
			Count:               1,
			CountToSkip:         0,
			MaxBytes:            10000,
		}
	}
	fingerprinter := filetailer.NewFingerprinter(*fingerprintConfig, fileOpener)

	return NewLauncher(openFilesLimit, sleepDuration, false, 10*time.Second, wildcardMode, fc, fakeTagger, fileOpener, fingerprinter)
}

func (suite *BaseLauncherTestSuite) SetupTest() {
	if suite.setupStrategy != nil {
		suite.setupResult = suite.setupStrategy.Setup(suite.T())
	}

	cfg := configmock.New(suite.T())
	suite.pipelineProvider = mock.NewMockProvider()
	suite.outputChan = suite.pipelineProvider.NextPipelineChan()
	suite.tagger = taggerfxmock.SetupFakeTagger(suite.T())

	var err error
	suite.testDir = suite.setupResult.TestDirs[0]

	suite.ops = suite.setupResult.TestOps

	suite.testPath = suite.testDir + "/launcher.log"
	suite.testRotatedPath = suite.testPath + ".1"

	f, err := suite.ops.create(suite.testPath)
	suite.Nil(err)
	suite.testFile = f
	f, err = suite.ops.create(suite.testRotatedPath)
	suite.Nil(err)
	suite.testRotatedFile = f

	suite.openFilesLimit = DefaultFileLimit
	suite.source = sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Identifier: suite.configID, Path: suite.testPath})
	suite.s = createLauncher(suite.T(), launcherTestOptions{})
	suite.s.pipelineProvider = suite.pipelineProvider
	suite.s.registry = auditorMock.NewMockRegistry()
	suite.s.activeSources = append(suite.s.activeSources, suite.source)
	status.InitStatus(cfg, testutils.CreateSources([]*sources.LogSource{suite.source}))
	suite.s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))
}

func (suite *BaseLauncherTestSuite) TearDownTest() {
	status.Clear()
	suite.testFile.Close()
	suite.testRotatedFile.Close()
	suite.s.cleanup()
}

func (suite *BaseLauncherTestSuite) TestLauncherStartsTailers() {
	_, err := suite.testFile.WriteString("hello world\n")
	suite.Nil(err)
	msg := <-suite.outputChan
	suite.Equal("hello world", string(msg.GetContent()))
}

func (suite *BaseLauncherTestSuite) TestLauncherScanWithoutLogRotation() {
	s := suite.s

	var tailer *filetailer.Tailer
	var newTailer *filetailer.Tailer
	var err error
	var msg *message.Message

	tailer, _ = s.tailers.Get(getScanKey(suite.testPath, suite.source))
	_, err = suite.testFile.WriteString("hello world\n")
	suite.Nil(err)
	msg = <-suite.outputChan
	suite.Equal("hello world", string(msg.GetContent()))

	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))
	newTailer, _ = s.tailers.Get(getScanKey(suite.testPath, suite.source))
	// testing that launcher did not have to create a new tailer
	suite.True(tailer == newTailer)

	_, err = suite.testFile.WriteString("hello again\n")
	suite.Nil(err)
	msg = <-suite.outputChan
	suite.Equal("hello again", string(msg.GetContent()))
}

func (suite *BaseLauncherTestSuite) TestLauncherScanWithLogRotation() {
	s := suite.s

	var tailer *filetailer.Tailer
	var newTailer *filetailer.Tailer
	var err error
	var msg *message.Message

	_, err = suite.testFile.WriteString("hello world\n")
	suite.Nil(err)
	msg = <-suite.outputChan
	suite.Equal("hello world", string(msg.GetContent()))

	tailer, _ = s.tailers.Get(getScanKey(suite.testPath, suite.source))
	err = suite.ops.rename(suite.testPath, suite.testRotatedPath)
	suite.Nil(err)
	f, err := suite.ops.create(suite.testPath)
	suite.Nil(err)
	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))
	newTailer, _ = s.tailers.Get(getScanKey(suite.testPath, suite.source))
	suite.True(tailer != newTailer)

	_, err = f.WriteString("hello again\n")
	suite.Nil(err)
	msg = <-suite.outputChan
	suite.Equal("hello again", string(msg.GetContent()))
}

func (suite *BaseLauncherTestSuite) TestLauncherScanWithLogRotationAndChecksum_RotationOccurs() {
	suite.s.cleanup()
	mockConfig := configmock.New(suite.T())
	mockConfig.SetInTest("logs_config.fingerprint_config.max_bytes", 256)
	mockConfig.SetInTest("logs_config.fingerprint_config.max_lines", 1)
	mockConfig.SetInTest("logs_config.fingerprint_config.to_skip", 0)

	// Create fingerprint config for this test
	launcherFingerprintConfig := &types.FingerprintConfig{
		FingerprintStrategy: types.FingerprintStrategyLineChecksum,
		Count:               1,
		CountToSkip:         0,
		MaxBytes:            256,
	}

	s := createLauncher(suite.T(), launcherTestOptions{
		fingerprintConfig: launcherFingerprintConfig,
	})
	s.pipelineProvider = suite.pipelineProvider
	s.registry = auditorMock.NewMockRegistry()
	s.activeSources = append(s.activeSources, suite.source)
	status.Clear()
	status.InitStatus(mockConfig, testutils.CreateSources([]*sources.LogSource{suite.source}))
	defer status.Clear()

	// Write initial content
	_, err := suite.testFile.WriteString("hello world\n")
	suite.Nil(err)
	suite.Nil(suite.testFile.Sync())

	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))

	// Read message to confirm tailer is working
	msg := <-suite.outputChan
	suite.Equal("hello world", string(msg.GetContent()))

	// Get tailer and manually update fingerprint in registry
	tailer, found := s.tailers.Get(getScanKey(suite.testPath, suite.source))
	suite.True(found, "tailer should be found")

	// Create fingerprint config - use the same values as the mock config
	maxLines := 1
	maxBytes := 256 // Match the mock config value
	toSkip := 0
	computeFingerprintConfig := &types.FingerprintConfig{
		Count:               maxLines,
		MaxBytes:            maxBytes,
		CountToSkip:         toSkip,
		FingerprintStrategy: types.FingerprintStrategyLineChecksum,
	}
	filePath := tailer.Identifier()[5:]
	fingerprint, err := s.fingerprinter.ComputeFingerprintFromConfig(filePath, computeFingerprintConfig, s.fileOpener)
	suite.Nil(err, "should be able to compute fingerprint")
	suite.NotNil(fingerprint, "fingerprint should not be nil")
	s.registry.(*auditorMock.Registry).SetFingerprint(fingerprint)

	// Rotate file
	err = suite.ops.rename(suite.testPath, suite.testRotatedPath)
	suite.Nil(err)
	f, err := suite.ops.create(suite.testPath)
	suite.Nil(err)

	// Write different content
	_, err = f.WriteString("hello again\n")
	suite.Nil(err)
	suite.Nil(f.Sync())
	defer f.Close()

	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))

	newTailer, _ := s.tailers.Get(getScanKey(suite.testPath, suite.source))
	suite.True(tailer != newTailer, "A new tailer should have been created due to content change")
	filePath = newTailer.Identifier()[5:]
	newFingerprint, err := s.fingerprinter.ComputeFingerprintFromConfig(filePath, computeFingerprintConfig, s.fileOpener)
	suite.Nil(err, "should be able to compute fingerprint")
	registryFingerprint := s.registry.GetFingerprint(newTailer.Identifier())
	suite.NotEqual(registryFingerprint.Value, newFingerprint.Value, "The fingerprint of the new file should be different")

	msg = <-suite.outputChan
	suite.Equal("hello again", string(msg.GetContent()))
}

func (suite *BaseLauncherTestSuite) TestLauncherScanWithLogRotationAndChecksum_NoRotationOccurs() {
	suite.s.cleanup()
	mockConfig := configmock.New(suite.T())
	mockConfig.SetInTest("logs_config.fingerprint_config.max_bytes", 256)

	// Create fingerprint config for this test
	fingerprintConfig := &types.FingerprintConfig{
		FingerprintStrategy: types.FingerprintStrategyLineChecksum,
		Count:               1,
		CountToSkip:         0,
		MaxBytes:            256,
	}

	s := createLauncher(suite.T(), launcherTestOptions{
		fingerprintConfig: fingerprintConfig,
	})
	s.pipelineProvider = suite.pipelineProvider
	s.registry = auditorMock.NewMockRegistry()
	s.activeSources = append(s.activeSources, suite.source)
	status.Clear()
	status.InitStatus(mockConfig, testutils.CreateSources([]*sources.LogSource{suite.source}))
	defer status.Clear()

	// Write initial content
	initialContent := "hello world\n"
	_, err := suite.testFile.WriteString(initialContent)
	suite.Nil(err)
	suite.Nil(suite.testFile.Sync())

	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))

	// Read message
	msg := <-suite.outputChan
	suite.Equal("hello world", string(msg.GetContent()))

	// Get tailer and verify it's working
	tailer, found := s.tailers.Get(getScanKey(suite.testPath, suite.source))
	suite.True(found, "tailer should be found")

	// Write more content to the same file (no rotation)
	additionalContent := "hello again\n"
	_, err = suite.testFile.WriteString(additionalContent)
	suite.Nil(err)
	suite.Nil(suite.testFile.Sync())

	// Verify rotation is NOT detected
	didRotate, err := tailer.DidRotateViaFingerprint(s.fingerprinter)
	suite.Nil(err)
	suite.False(didRotate, "Should not detect rotation when writing to the same file")

	// Scan again - should not trigger any rotation logic
	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))

	// Verify the same tailer is still being used
	newTailer, _ := s.tailers.Get(getScanKey(suite.testPath, suite.source))
	suite.True(tailer == newTailer, "The same tailer should continue as no rotation occurred")

	// Read the additional message
	msg = <-suite.outputChan
	suite.Equal("hello again", string(msg.GetContent()))
}

func (suite *BaseLauncherTestSuite) TestLauncherScanWithLogRotationCopyTruncate() {
	s := suite.s
	var tailer *filetailer.Tailer
	var newTailer *filetailer.Tailer
	var err error
	var msg *message.Message

	tailer, _ = s.tailers.Get(getScanKey(suite.testPath, suite.source))
	_, err = suite.testFile.WriteString("hello world\n")
	suite.Nil(err)
	msg = <-suite.outputChan
	suite.Equal("hello world", string(msg.GetContent()))

	suite.Nil(suite.testFile.Truncate(0))
	_, err = suite.testFile.Seek(0, 0)
	suite.Nil(err)
	suite.Nil(suite.testFile.Sync())

	_, err = suite.testFile.WriteString("third\n")
	suite.Nil(err)

	suite.Nil(suite.testFile.Sync())
	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))

	newTailer, _ = s.tailers.Get(getScanKey(suite.testPath, suite.source))
	suite.True(tailer != newTailer)

	msg = <-suite.outputChan
	suite.Equal("third", string(msg.GetContent()))
}

func (suite *BaseLauncherTestSuite) TestLauncherScanWithLogRotationCopyTruncateGrowsPastOldOffset() {
	s := suite.s
	scanKey := getScanKey(suite.testPath, suite.source)

	oldTailer, found := s.tailers.Get(scanKey)
	suite.Require().True(found)

	initialLine := "initial-line-before-copytruncate-1234567890"
	_, err := suite.testFile.WriteString(initialLine + "\n")
	suite.Require().NoError(err)
	suite.Require().NoError(suite.testFile.Sync())
	suite.Equal(initialLine, string((<-suite.outputChan).GetContent()))

	// Simulate logrotate copytruncate: truncate the same inode in place and start writing new lines.
	suite.Require().NoError(suite.testFile.Truncate(0))
	_, err = suite.testFile.Seek(0, 0)
	suite.Require().NoError(err)
	postLine1 := "after-truncate-1"
	_, err = suite.testFile.WriteString(postLine1 + "\n")
	suite.Require().NoError(err)
	suite.Require().NoError(suite.testFile.Sync())

	s.resolveActiveTailers(s.fileProvider.FilesToTail(context.Background(), s.validatePodContainerID, s.activeSources, s.registry))

	newTailer, found := s.tailers.Get(scanKey)
	suite.Require().True(found)
	suite.Require().NotSame(oldTailer, newTailer)

	// Grow the truncated file well past oldTailer's pre-truncation read offset.
	postLine2 := "after-truncate-2-crossing-old-read-offset-boundary"
	postLine3 := "after-truncate-3-past-old-read-offset"
	_, err = suite.testFile.WriteString(postLine2 + "\n" + postLine3 + "\n")
	suite.Require().NoError(err)
	suite.Require().NoError(suite.testFile.Sync())

	want := []string{postLine1, postLine2, postLine3}
	var got []string
	deadline := time.After(2 * time.Second)
	for len(got) < len(want) {
		select {
		case msg := <-suite.outputChan:
			got = append(got, string(msg.GetContent()))
		case <-deadline:
			suite.Require().Failf("timed out waiting for post-truncation lines", "got=%v want=%v", got, want)
		}
	}

	// Wait several tailer poll intervals to ensure oldTailer emits no mid-line fragments or duplicates.
	quiet := time.NewTimer(200 * time.Millisecond)
	defer quiet.Stop()
	for {
		select {
		case extra := <-suite.outputChan:
			got = append(got, string(extra.GetContent()))
		case <-quiet.C:
			suite.Equal(want, got)
			suite.Eventually(oldTailer.IsFinished, time.Second, 10*time.Millisecond,
				"old tailer should stop promptly after in-place copytruncate without waiting for close_timeout")
			return
		}
	}
}

func (suite *BaseLauncherTestSuite) TestLauncherScanWithLogRotationCopyTruncateFingerprintedGrowsPastOldOffset() {
	suite.s.cleanup()
	mockConfig := configmock.New(suite.T())
	mockConfig.SetInTest("logs_config.fingerprint_config.max_bytes", 256)

	fingerprintConfig := &types.FingerprintConfig{
		FingerprintStrategy: types.FingerprintStrategyLineChecksum,
		Count:               1,
		CountToSkip:         0,
		MaxBytes:            256,
	}

	s := createLauncher(suite.T(), launcherTestOptions{
		fingerprintConfig: fingerprintConfig,
	})
	s.pipelineProvider = suite.pipelineProvider
	s.registry = auditorMock.NewMockRegistry()
	s.activeSources = append(s.activeSources, suite.source)
	defer s.cleanup()

	status.Clear()
	status.InitStatus(mockConfig, testutils.CreateSources([]*sources.LogSource{suite.source}))
	defer status.Clear()

	scan := func() {
		s.resolveActiveTailers(s.fileProvider.FilesToTail(context.Background(), s.validatePodContainerID, s.activeSources, s.registry))
	}

	initialLine := "initial-fingerprinted-line-before-copytruncate-1234567890"
	_, err := suite.testFile.WriteString(initialLine + "\n")
	suite.Require().NoError(err)
	suite.Require().NoError(suite.testFile.Sync())

	scan()
	suite.Equal(initialLine, string((<-suite.outputChan).GetContent()))

	scanKey := getScanKey(suite.testPath, suite.source)
	oldTailer, found := s.tailers.Get(scanKey)
	suite.Require().True(found)

	// Copytruncate the same inode and write a new first line (different valid fingerprint).
	suite.Require().NoError(suite.testFile.Truncate(0))
	_, err = suite.testFile.Seek(0, 0)
	suite.Require().NoError(err)
	postLine1 := "after-fp-truncate-1"
	_, err = suite.testFile.WriteString(postLine1 + "\n")
	suite.Require().NoError(err)
	suite.Require().NoError(suite.testFile.Sync())

	scan()
	newTailer, found := s.tailers.Get(scanKey)
	suite.Require().True(found)
	suite.Require().NotSame(oldTailer, newTailer)

	postLine2 := "after-fp-truncate-2-crossing-old-read-offset-boundary-extra-bytes"
	postLine3 := "after-fp-truncate-3-completely-past-old-read-offset"
	_, err = suite.testFile.WriteString(postLine2 + "\n" + postLine3 + "\n")
	suite.Require().NoError(err)
	suite.Require().NoError(suite.testFile.Sync())

	want := []string{postLine1, postLine2, postLine3}
	var got []string
	deadline := time.After(2 * time.Second)
	for len(got) < len(want) {
		select {
		case msg := <-suite.outputChan:
			got = append(got, string(msg.GetContent()))
		case <-deadline:
			suite.Require().Failf("timed out waiting for post-truncation lines", "got=%v want=%v", got, want)
		}
	}

	quiet := time.NewTimer(200 * time.Millisecond)
	defer quiet.Stop()
	for {
		select {
		case extra := <-suite.outputChan:
			got = append(got, string(extra.GetContent()))
		case <-quiet.C:
			suite.Equal(want, got)
			suite.Eventually(oldTailer.IsFinished, time.Second, 10*time.Millisecond,
				"old tailer should stop promptly after fingerprinted in-place copytruncate")
			return
		}
	}
}

// After an in-place copytruncate rotation, the old tailer stops immediately rather
// than continuing to drain the same truncated file alongside its replacement.
func (suite *BaseLauncherTestSuite) TestStatusNoOverlapAfterCopyTruncate() {
	s := suite.s
	scanKey := getScanKey(suite.testPath, suite.source)
	oldTailer, found := s.tailers.Get(scanKey)
	suite.Require().True(found)

	_, err := suite.testFile.WriteString("hello world\n")
	suite.Require().NoError(err)
	suite.Equal("hello world", string((<-suite.outputChan).GetContent()))

	suite.Require().NoError(suite.testFile.Truncate(0))
	_, err = suite.testFile.Seek(0, 0)
	suite.Require().NoError(err)
	_, err = suite.testFile.WriteString("third\n")
	suite.Require().NoError(err)
	suite.Require().NoError(suite.testFile.Sync())
	s.resolveScan(s.fileProvider.FilesToTail(context.Background(), s.validatePodContainerID, s.activeSources, s.registry))
	suite.Equal("third", string((<-suite.outputChan).GetContent()))

	suite.Eventually(oldTailer.IsFinished, time.Second, 10*time.Millisecond, "the old tailer should finish immediately after copytruncate")
	s.resolveScan(s.fileProvider.FilesToTail(context.Background(), s.validatePodContainerID, s.activeSources, s.registry))
	suite.Empty(s.rotatedTailers)
	suite.Empty(suite.source.Messages.GetMessages())
}

func (suite *BaseLauncherTestSuite) TestLauncherScanWithFileRemovedAndCreated() {
	s := suite.s
	tailerLen := s.tailers.Count()

	var err error

	// remove file
	err = suite.ops.remove(suite.testPath)
	suite.Nil(err)
	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))
	suite.Equal(tailerLen-1, s.tailers.Count())

	// create file
	_, err = suite.ops.create(suite.testPath)
	suite.Nil(err)
	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))
	suite.Equal(tailerLen, s.tailers.Count())
}

func (suite *BaseLauncherTestSuite) TestLauncherLifeCycle() {
	s := suite.s
	suite.Equal(1, s.tailers.Count())
	s.Start(launchers.NewMockSourceProvider(), suite.pipelineProvider, auditorMock.NewMockRegistry(), tailers.NewTailerTracker())

	// all tailers should be stopped
	s.Stop()
	suite.Equal(0, s.tailers.Count())
}

func runLauncherScanStartNewTailerTest(t *testing.T, testDirs []string) {
	cfg := configmock.New(t)
	var path string
	var msg *message.Message

	IDs := []string{"", "123456789"}

	for i, configID := range IDs {
		testDir := testDirs[i]

		// create launcher
		path = testDir + "/*.log"

		launcher := createLauncher(t, launcherTestOptions{
			openFilesLimit: 2,
		})
		launcher.pipelineProvider = mock.NewMockProvider()
		launcher.registry = auditorMock.NewMockRegistry()
		outputChan := launcher.pipelineProvider.NextPipelineChan()
		source := sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Identifier: configID, Path: path})
		launcher.activeSources = append(launcher.activeSources, source)
		status.Clear()
		status.InitStatus(cfg, testutils.CreateSources([]*sources.LogSource{source}))
		defer status.Clear()

		// create file
		path = testDir + "/test.log"
		file, err := os.Create(path)
		assert.Nil(t, err)

		// add content
		_, err = file.WriteString("hello\n")
		assert.Nil(t, err)
		_, err = file.WriteString("world\n")
		assert.Nil(t, err)
		file.Close()

		// test scan from beginning
		launcher.resolveActiveTailers(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))

		assert.Equal(t, 1, launcher.tailers.Count())
		msg = <-outputChan
		assert.Equal(t, "hello", string(msg.GetContent()))
		msg = <-outputChan
		assert.Equal(t, "world", string(msg.GetContent()))
	}
}

func runLauncherNoFollowSymlinkTest(t *testing.T, ops TestOps, testDir string) {
	cfg := configmock.New(t)
	t.Cleanup(status.Clear)

	// Empty .log files avoid pipeline writes and pass the privileged-logs allow-list.
	createEmpty := func(path string) {
		f, err := ops.create(path)
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}

	targetPath := testDir + "/target.log"
	createEmpty(targetPath)

	swapToSymlink := func(path string) {
		require.NoError(t, ops.remove(path))
		require.NoError(t, ops.symlink(targetPath, path))
	}

	newLauncher := func(path string, noFollow bool) *Launcher {
		launcher := createLauncher(t, launcherTestOptions{openFilesLimit: 2})
		launcher.pipelineProvider = mock.NewMockProvider()
		launcher.registry = auditorMock.NewMockRegistry()
		source := sources.NewLogSource("", &config.LogsConfig{
			Type:     config.FileType,
			Path:     path,
			NoFollow: noFollow,
		})
		launcher.activeSources = append(launcher.activeSources, source)
		status.Clear()
		status.InitStatus(cfg, testutils.CreateSources([]*sources.LogSource{source}))
		return launcher
	}
	scan := func(l *Launcher) {
		l.resolveActiveTailers(l.fileProvider.FilesToTail(context.Background(), l.validatePodContainerID, l.activeSources, l.registry))
	}

	t.Run("initial open", func(t *testing.T) {
		realPath := testDir + "/init_real.log"
		createEmpty(realPath)
		l := newLauncher(realPath, true)
		scan(l)
		assert.Equal(t, 1, l.tailers.Count(), "noFollow source should tail a real file")
		assert.True(t, l.tailers.Contains(realPath))
		l.cleanup()

		symlinkPath := testDir + "/init_symlink.log"
		require.NoError(t, ops.symlink(targetPath, symlinkPath))

		l = newLauncher(symlinkPath, true)
		scan(l)
		assert.Equal(t, 0, l.tailers.Count(), "noFollow source must reject a symlinked path")
		l.cleanup()

		l = newLauncher(symlinkPath, false)
		scan(l)
		assert.Equal(t, 1, l.tailers.Count(), "follow-symlinks source should follow a symlink")
		assert.True(t, l.tailers.Contains(symlinkPath))
		l.cleanup()
	})

	t.Run("rotation", func(t *testing.T) {
		// A protected tailer must be dropped after its path becomes a symlink.
		plPath := testDir + "/rot_pl.log"
		createEmpty(plPath)
		l := newLauncher(plPath, true)
		scan(l)
		require.Equal(t, 1, l.tailers.Count(), "noFollow tailer should start on the real file")
		plTailer, ok := l.tailers.Get(plPath)
		require.True(t, ok)

		swapToSymlink(plPath)
		didRotate, err := plTailer.DidRotate()
		assert.Error(t, err, "DidRotate must fail when the path became a symlink")
		assert.False(t, didRotate)

		scan(l)
		assert.Equal(t, 0, l.tailers.Count(),
			"noFollow tailer must drop when the path becomes a symlink on rotation")
		l.cleanup()

		// Ordinary configured paths continue to support symlinks after rotation.
		nplPath := testDir + "/rot_npl.log"
		createEmpty(nplPath)
		l = newLauncher(nplPath, false)
		scan(l)
		require.Equal(t, 1, l.tailers.Count(), "follow-symlinks tailer should start on the real file")
		nplTailer, ok := l.tailers.Get(nplPath)
		require.True(t, ok)

		swapToSymlink(nplPath)
		didRotate, err = nplTailer.DidRotate()
		assert.NoError(t, err)
		assert.True(t, didRotate, "follow-symlinks rotation should be detected and followed")

		scan(l)
		assert.Equal(t, 1, l.tailers.Count(),
			"follow-symlinks tailer should follow the symlink across rotation")
		assert.True(t, l.tailers.Contains(nplPath))
		l.cleanup()
	})
}

func TestLauncherNoFollowSymlink(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("NoFollow symlink rejection is only supported on Linux")
	}
	res := (&RegularTestSetupStrategy{}).Setup(t)
	runLauncherNoFollowSymlinkTest(t, res.TestOps, res.TestDirs[0])
}

func runLauncherScanStartNewTailerForEmptyFileTest(t *testing.T, testDirs []string) {
	mockConfig := configmock.New(t)
	testDir := testDirs[0]

	// Temporarily set the global config for this test
	// create launcher
	path := testDir + "/*.log"

	// Create fingerprint config for this test
	fingerprintConfig := types.FingerprintConfig{
		FingerprintStrategy: types.FingerprintStrategyLineChecksum,
		Count:               1,
		CountToSkip:         0,
		MaxBytes:            10000,
	}

	launcher := createLauncher(t, launcherTestOptions{
		openFilesLimit:    2,
		fingerprintConfig: &fingerprintConfig,
	})
	launcher.pipelineProvider = mock.NewMockProvider()
	launcher.registry = auditorMock.NewMockRegistry()
	source := sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: path})
	launcher.activeSources = append(launcher.activeSources, source)
	status.Clear()
	status.InitStatus(mockConfig, testutils.CreateSources([]*sources.LogSource{source}))
	defer status.Clear()

	// create empty file
	_, err := os.Create(testDir + "/test.log")
	assert.Nil(t, err)

	launcher.resolveActiveTailers(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))

	assert.Equal(t, 0, launcher.tailers.Count())
}

func TestLauncherScanStartNewTailerForEmptyFile(t *testing.T) {
	runLauncherScanStartNewTailerForEmptyFileTest(t, []string{t.TempDir()})
}

func runLauncherScanStartNewTailerWithOneLineTest(t *testing.T, testDirs []string) {
	mockConfig := configmock.New(t)
	testDir := testDirs[0]

	// create launcher
	path := testDir + "/*.log"
	openFilesLimit := 2

	launcher := createLauncher(t, launcherTestOptions{
		openFilesLimit: openFilesLimit,
	})
	launcher.pipelineProvider = mock.NewMockProvider()
	launcher.registry = auditorMock.NewMockRegistry()
	source := sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: path, FingerprintConfig: &types.FingerprintConfig{Count: 1, MaxBytes: 256, CountToSkip: 0, FingerprintStrategy: types.FingerprintStrategyDisabled}})
	launcher.activeSources = append(launcher.activeSources, source)
	status.Clear()
	status.InitStatus(mockConfig, testutils.CreateSources([]*sources.LogSource{source}))
	defer status.Clear()

	// create file
	filePath := testDir + "/test.log"
	file, err := os.Create(filePath)
	assert.Nil(t, err)

	// add content
	_, err = file.WriteString("hello\n")
	assert.Nil(t, err)
	file.Close()

	// test scan from beginning
	launcher.resolveActiveTailers(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))

	assert.Equal(t, 1, launcher.tailers.Count())
}

func TestLauncherScanStartNewTailerWithOneLine(t *testing.T) {
	runLauncherScanStartNewTailerWithOneLineTest(t, []string{t.TempDir()})
}

func runLauncherScanStartNewTailerWithLongLineTest(t *testing.T, testDirs []string) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("logs_config.fingerprint_config.max_bytes", 256)
	testDir := testDirs[0]

	// Temporarily set the global config for this test
	// create launcher
	path := testDir + "/*.log"
	openFilesLimit := 2

	// Create fingerprint config for this test
	fingerprintConfig := types.FingerprintConfig{
		FingerprintStrategy: types.FingerprintStrategyByteChecksum,
		Count:               1,
		CountToSkip:         0,
		MaxBytes:            256,
	}

	launcher := createLauncher(t, launcherTestOptions{
		openFilesLimit:    openFilesLimit,
		fingerprintConfig: &fingerprintConfig,
	})
	launcher.pipelineProvider = mock.NewMockProvider()
	launcher.registry = auditorMock.NewMockRegistry()
	source := sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: path, FingerprintConfig: &types.FingerprintConfig{Count: 1, MaxBytes: 256, CountToSkip: 0, FingerprintStrategy: types.FingerprintStrategyByteChecksum}})
	launcher.activeSources = append(launcher.activeSources, source)
	status.Clear()
	status.InitStatus(mockConfig, testutils.CreateSources([]*sources.LogSource{source}))
	defer status.Clear()

	// create file
	filePath := testDir + "/test.log"
	file, err := os.Create(filePath)
	assert.Nil(t, err)

	// add content
	longLine := strings.Repeat("a", 3000)
	_, err = file.WriteString(longLine + "\n")
	assert.Nil(t, err)
	file.Close()

	// test scan from beginning
	launcher.resolveActiveTailers(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))

	assert.Equal(t, 1, launcher.tailers.Count())
}

func TestLauncherScanStartNewTailerWithLongLine(t *testing.T) {
	runLauncherScanStartNewTailerWithLongLineTest(t, []string{t.TempDir()})
}

func runLauncherWithConcurrentContainerTailerTest(t *testing.T, testDirs []string) {
	testDir := testDirs[0]
	path := testDir + "/container.log"
	// create launcher
	openFilesLimit := 3

	launcher := createLauncher(t, launcherTestOptions{
		openFilesLimit: openFilesLimit,
	})
	launcher.pipelineProvider = mock.NewMockProvider()
	launcher.registry = auditorMock.NewMockRegistry()
	outputChan := launcher.pipelineProvider.NextPipelineChan()
	firstSource := sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: testDir + "/*.log", TailingMode: "beginning", Identifier: "123456789"})
	secondSource := sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: testDir + "/*.log", TailingMode: "beginning", Identifier: "987654321"})

	// create/truncate file
	file, err := os.Create(path)
	assert.Nil(t, err)

	// add content before starting the tailer
	_, err = file.WriteString("Once\n")
	assert.Nil(t, err)
	_, err = file.WriteString("Upon\n")
	assert.Nil(t, err)

	// test scan from the beginning, it shall read previously written strings
	launcher.addSource(firstSource)
	assert.Equal(t, 1, launcher.tailers.Count())

	// add content after starting the tailer
	_, err = file.WriteString("A\n")
	assert.Nil(t, err)
	_, err = file.WriteString("Time\n")
	assert.Nil(t, err)

	msg := <-outputChan
	assert.Equal(t, "Once", string(msg.GetContent()))
	msg = <-outputChan
	assert.Equal(t, "Upon", string(msg.GetContent()))
	msg = <-outputChan
	assert.Equal(t, "A", string(msg.GetContent()))
	msg = <-outputChan
	assert.Equal(t, "Time", string(msg.GetContent()))

	// Add a second source, same file, different container ID, tailing twice the same file is supported in that case
	launcher.addSource(secondSource)
	assert.Equal(t, 2, launcher.tailers.Count())
}

func runLauncherTailFromTheBeginningTest(t *testing.T, testDirs []string, chmodFileIfExists bool) {
	testDir := testDirs[0]
	// create launcher
	launcher := createLauncher(t, launcherTestOptions{
		openFilesLimit: 3,
	})
	launcher.pipelineProvider = mock.NewMockProvider()
	launcher.registry = auditorMock.NewMockRegistry()
	outputChan := launcher.pipelineProvider.NextPipelineChan()
	sources := []*sources.LogSource{
		sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: testDir + "/test.log", TailingMode: "beginning"}),
		sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: testDir + "/container.log", TailingMode: "beginning", Identifier: "123456789"}),
		// Same file different container ID
		sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: testDir + "/container.log", TailingMode: "beginning", Identifier: "987654321"}),
	}

	for i, source := range sources {
		var restoreChmod bool
		if chmodFileIfExists {
			// If the file exists, check if it has 000 permissions and temporarily
			// chmod it to 666 and restore the chmod after the create operation.
			//
			// This is needed since when the test is run as part of privileged log access
			// tests, the file has 000 permissions to make it inaccessible to
			// the tailer (and the test code) and only accessible via the
			// privileged logs handler.
			//
			// But when we want the test to truncate the file, we need to make
			// it accessible again.
			if _, err := os.Stat(source.Config.Path); err == nil {
				err = os.Chmod(source.Config.Path, 0666)
				assert.Nil(t, err)
				restoreChmod = true
			}
		}

		// create/truncate file
		file, err := os.Create(source.Config.Path)
		assert.Nil(t, err)

		if chmodFileIfExists && restoreChmod {
			err = os.Chmod(source.Config.Path, 0000)
			assert.Nil(t, err)
		}

		// add content before starting the tailer
		_, err = file.WriteString("Once\n")
		assert.Nil(t, err)
		_, err = file.WriteString("Upon\n")
		assert.Nil(t, err)

		// test scan from the beginning, it shall read previously written strings
		launcher.addSource(source)
		assert.Equal(t, i+1, launcher.tailers.Count())

		// add content after starting the tailer
		_, err = file.WriteString("A\n")
		assert.Nil(t, err)
		_, err = file.WriteString("Time\n")
		assert.Nil(t, err)

		msg := <-outputChan
		assert.Equal(t, "Once", string(msg.GetContent()))
		msg = <-outputChan
		assert.Equal(t, "Upon", string(msg.GetContent()))
		msg = <-outputChan
		assert.Equal(t, "A", string(msg.GetContent()))
		msg = <-outputChan
		assert.Equal(t, "Time", string(msg.GetContent()))
	}
}

func runLauncherSetTailTest(t *testing.T, testDirs []string) {
	testDir := testDirs[0]
	path1 := testDir + "/test.log"
	path2 := testDir + "/test2.log"
	os.Create(path1)
	os.Create(path2)
	openFilesLimit := 2

	launcher := createLauncher(t, launcherTestOptions{
		openFilesLimit: openFilesLimit,
	})
	launcher.pipelineProvider = mock.NewMockProvider()
	launcher.registry = auditorMock.NewMockRegistry()

	// Set tailing mode
	source := sources.NewLogSource("source1", &config.LogsConfig{Type: config.FileType, Path: path1, TailingMode: "end"})
	source2 := sources.NewLogSource("source2", &config.LogsConfig{Type: config.FileType, Path: path2, TailingMode: "beginning"})

	launcher.addSource(source)
	launcher.addSource(source2)
	tailer, _ := launcher.tailers.Get(getScanKey(path1, source))
	tailer2, _ := launcher.tailers.Get(getScanKey(path2, source2))
	assert.Equal(t, "end", tailer.Source().Config.TailingMode)
	assert.Equal(t, "beginning", tailer2.Source().Config.TailingMode)
}

func runLauncherConfigIdentifierTest(t *testing.T, testDirs []string) {
	testDir := testDirs[0]
	path := testDir + "/test.log"
	os.Create(path)
	openFilesLimit := 2

	launcher := createLauncher(t, launcherTestOptions{
		openFilesLimit: openFilesLimit,
	})
	launcher.pipelineProvider = mock.NewMockProvider()
	launcher.registry = auditorMock.NewMockRegistry()

	// Set Identifier
	source := sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: path, Identifier: "NonEmptyString"})

	launcher.addSource(source)
	tailer, _ := launcher.tailers.Get(getScanKey(path, source))
	assert.Equal(t, "beginning", tailer.Source().Config.TailingMode)
}

func runLauncherScanWithTooManyFilesTest(t *testing.T, testDirs []string) {
	cfg := configmock.New(t)
	var path string
	testDir := testDirs[0]
	// creates files
	path = testDir + "/1.log"
	_, err := os.Create(path)
	assert.Nil(t, err)

	path = testDir + "/2.log"
	_, err = os.Create(path)
	assert.Nil(t, err)

	path = testDir + "/3.log"
	_, err = os.Create(path)
	assert.Nil(t, err)

	// create launcher
	path = testDir + "/*.log"
	openFilesLimit := 2

	launcher := createLauncher(t, launcherTestOptions{
		openFilesLimit: openFilesLimit,
	})
	launcher.pipelineProvider = mock.NewMockProvider()
	launcher.registry = auditorMock.NewMockRegistry()
	source := sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: path})
	launcher.activeSources = append(launcher.activeSources, source)
	status.Clear()
	status.InitStatus(cfg, testutils.CreateSources([]*sources.LogSource{source}))
	defer status.Clear()

	// test at scan
	launcher.resolveActiveTailers(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))
	assert.Equal(t, 2, launcher.tailers.Count())
	// Confirm that all of the files have been keepalive'd even if they are not tailed
	assert.Equal(t, 3, len(launcher.registry.(*auditorMock.Registry).KeepAlives))

	path = testDir + "/2.log"
	err = os.Remove(path)
	assert.Nil(t, err)

	launcher.resolveActiveTailers(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))
	assert.Equal(t, 2, launcher.tailers.Count())
}

func runLauncherUpdatesSourceForExistingTailerTest(t *testing.T, testDirs []string) {
	testDir := testDirs[0]
	path := testDir + "/*.log"
	os.Create(path)
	openFilesLimit := 2

	launcher := createLauncher(t, launcherTestOptions{
		openFilesLimit: openFilesLimit,
	})
	launcher.pipelineProvider = mock.NewMockProvider()
	launcher.registry = auditorMock.NewMockRegistry()

	source := sources.NewLogSource("Source 1", &config.LogsConfig{Type: config.FileType, Identifier: "TEST_ID", Path: path})

	launcher.addSource(source)
	tailer, _ := launcher.tailers.Get(getScanKey(path, source))

	// test scan from beginning
	assert.Equal(t, 1, launcher.tailers.Count())
	assert.Equal(t, tailer.Source(), source)

	// Add a new source with the same file
	source2 := sources.NewLogSource("Source 2", &config.LogsConfig{Type: config.FileType, Identifier: "TEST_ID", Path: path})

	launcher.addSource(source2)

	// Source is replaced with the new source on the same tailer
	assert.Equal(t, tailer.Source(), source2)
}

func runLauncherScanRecentFilesWithRemovalTest(t *testing.T, testDirs []string) {
	cfg := configmock.New(t)
	testDir := testDirs[0]
	baseTime := time.Date(2010, time.August, 10, 25, 0, 0, 0, time.UTC)
	openFilesLimit := 2
	fakeTagger := taggerfxmock.SetupFakeTagger(t)

	var err error
	path := func(name string) string {
		return fmt.Sprintf("%s/%s", testDir, name)
	}

	createFile := func(name string, time time.Time) {
		_, err = os.Create(path(name))
		assert.Nil(t, err)
		err = os.Chtimes(path(name), time, time)
		assert.Nil(t, err)
	}
	rmFile := func(name string) {
		err = os.Remove(path(name))
		assert.Nil(t, err)
	}
	createLauncher := func() *Launcher {
		sleepDuration := 20 * time.Millisecond

		// Create default fingerprint config for tests
		defaultFingerprintConfig := types.FingerprintConfig{
			FingerprintStrategy: types.FingerprintStrategyDisabled,
			Count:               1,
			CountToSkip:         0,
			MaxBytes:            10000,
		}

		launcher := &Launcher{
			tailingLimit:           openFilesLimit,
			fileProvider:           fileprovider.NewFileProvider(openFilesLimit, fileprovider.WildcardUseFileModTime),
			tailers:                tailers.NewTailerContainer[*filetailer.Tailer](),
			tailerSleepDuration:    sleepDuration,
			stop:                   make(chan struct{}),
			validatePodContainerID: false,
			scanPeriod:             10 * time.Second,
			flarecontroller:        flareController.NewFlareController(),
			tagger:                 fakeTagger,
			fileOpener:             opener.NewFileOpener(),
			fingerprinter:          filetailer.NewFingerprinter(defaultFingerprintConfig, opener.NewFileOpener()),
		}
		launcher.pipelineProvider = mock.NewMockProvider()
		launcher.registry = auditorMock.NewMockRegistry()
		logDirectory := testDir + "/*.log"
		source := sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: logDirectory})
		launcher.activeSources = append(launcher.activeSources, source)
		status.Clear()
		status.InitStatus(cfg, testutils.CreateSources([]*sources.LogSource{source}))

		return launcher
	}

	// Given 4 files with descending mtimes
	createFile("1.log", baseTime.Add(time.Second*4))
	createFile("2.log", baseTime.Add(time.Second*3))
	createFile("3.log", baseTime.Add(time.Second*2))
	createFile("4.log", baseTime.Add(time.Second*1))
	launcher := createLauncher()
	defer status.Clear()

	launcher.resolveActiveTailers(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))
	assert.Equal(t, 2, launcher.tailers.Count())
	assert.True(t, launcher.tailers.Contains(path("1.log")))
	assert.True(t, launcher.tailers.Contains(path("2.log")))

	// When ... the newest file gets rm'd
	rmFile("2.log")
	launcher.resolveActiveTailers(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))

	// Then the next 2 most recently modified should be tailed
	assert.Equal(t, 2, launcher.tailers.Count())
	assert.True(t, launcher.tailers.Contains(path("1.log")))
	assert.True(t, launcher.tailers.Contains(path("3.log")))
}

func runLauncherScanRecentFilesWithNewFilesTest(t *testing.T, testDirs []string) {
	cfg := configmock.New(t)
	testDir := testDirs[0]
	baseTime := time.Date(2010, time.August, 10, 25, 0, 0, 0, time.UTC)
	openFilesLimit := 2
	var err error
	path := func(name string) string {
		return fmt.Sprintf("%s/%s", testDir, name)
	}

	createFile := func(name string, time time.Time) {
		_, err = os.Create(path(name))
		assert.Nil(t, err)
		err = os.Chtimes(path(name), time, time)
		assert.Nil(t, err)
	}

	createLauncher := func() *Launcher {
		launcher := createLauncher(t, launcherTestOptions{
			openFilesLimit: openFilesLimit,
			wildcardMode:   WildcardModeByModificationTime,
		})
		launcher.pipelineProvider = mock.NewMockProvider()
		launcher.registry = auditorMock.NewMockRegistry()
		logDirectory := testDir + "/*.log"
		source := sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: logDirectory})
		launcher.activeSources = append(launcher.activeSources, source)
		status.Clear()
		status.InitStatus(cfg, testutils.CreateSources([]*sources.LogSource{source}))

		return launcher
	}

	// Given 4 files with descending mtimes
	createFile("1.log", baseTime.Add(time.Second*4))
	createFile("2.log", baseTime.Add(time.Second*3))
	createFile("3.log", baseTime.Add(time.Second*2))
	createFile("4.log", baseTime.Add(time.Second*1))
	launcher := createLauncher()
	defer status.Clear()

	launcher.resolveActiveTailers(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))
	assert.Equal(t, 2, launcher.tailers.Count())
	assert.True(t, launcher.tailers.Contains(path("1.log")))
	assert.True(t, launcher.tailers.Contains(path("2.log")))

	// When ... a newer file appears
	createFile("7.log", baseTime.Add(time.Second*8))
	launcher.resolveActiveTailers(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))

	// Then it should be tailed
	assert.Equal(t, 2, launcher.tailers.Count())
	assert.True(t, launcher.tailers.Contains(path("7.log")))
	assert.True(t, launcher.tailers.Contains(path("1.log")))

	// When ... an even newer file appears
	createFile("a.log", baseTime.Add(time.Second*10))
	launcher.resolveActiveTailers(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))

	// Then it should be tailed
	assert.Equal(t, 2, launcher.tailers.Count())
	assert.True(t, launcher.tailers.Contains(path("7.log")))
	assert.True(t, launcher.tailers.Contains(path("a.log")))
}

func runLauncherFileRotationTest(t *testing.T, testDirs []string) {
	cfg := configmock.New(t)
	testDir := testDirs[0]
	openFilesLimit := 2
	var err error
	path := func(name string) string {
		return fmt.Sprintf("%s/%s", testDir, name)
	}
	createFile := func(name string) {
		_, err = os.Create(path(name))
		assert.Nil(t, err)
	}

	createLauncher := func() *Launcher {
		launcher := createLauncher(t, launcherTestOptions{
			openFilesLimit: openFilesLimit,
		})
		launcher.pipelineProvider = mock.NewMockProvider()
		launcher.registry = auditorMock.NewMockRegistry()
		logDirectory := testDir + "/*.log"
		source := sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: logDirectory})
		launcher.activeSources = append(launcher.activeSources, source)
		status.Clear()
		status.InitStatus(cfg, testutils.CreateSources([]*sources.LogSource{source}))

		return launcher
	}

	createFile("a.log")
	createFile("b.log")
	createFile("c.log")
	createFile("d.log")
	launcher := createLauncher()
	defer status.Clear()

	launcher.resolveActiveTailers(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))
	assert.Equal(t, 2, launcher.tailers.Count())
	assert.Equal(t, 0, len(launcher.rotatedTailers))
	assert.True(t, launcher.tailers.Contains(path("c.log")))
	assert.True(t, launcher.tailers.Contains(path("d.log")))

	cTailer, isPresent := launcher.tailers.Get(path("c.log"))
	assert.True(t, isPresent)

	// Do Rotation
	err = os.Rename(path("c.log"), path("c.log.1"))
	assert.Nil(t, err)
	createFile("c.log")

	didRotate, err := cTailer.DidRotate()
	assert.Nil(t, err)
	assert.True(t, didRotate)

	launcher.resolveActiveTailers(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))
	assert.Equal(t, launcher.tailers.Count(), 2)
	assert.Equal(t, 1, len(launcher.rotatedTailers))
	assert.True(t, launcher.tailers.Contains(path("c.log")))
	assert.True(t, launcher.tailers.Contains(path("d.log")))

	launcher.cleanup() // Stop all the tailers
	assert.Equal(t, launcher.tailers.Count(), 0)
	assert.Equal(t, len(launcher.rotatedTailers), 0)
}

func runLauncherFileDetectionSingleScanTest(t *testing.T, testDirs []string) {
	cfg := configmock.New(t)
	testDir := testDirs[0]
	openFilesLimit := 2
	var err error
	path := func(name string) string {
		return fmt.Sprintf("%s/%s", testDir, name)
	}
	createFile := func(name string) {
		_, err = os.Create(path(name))
		assert.Nil(t, err)
	}

	createLauncher := func() *Launcher {
		launcher := createLauncher(t, launcherTestOptions{
			openFilesLimit: openFilesLimit,
		})
		launcher.pipelineProvider = mock.NewMockProvider()
		launcher.registry = auditorMock.NewMockRegistry()
		logDirectory := testDir + "/*.log"
		source := sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Path: logDirectory})
		launcher.activeSources = append(launcher.activeSources, source)
		status.Clear()
		status.InitStatus(cfg, testutils.CreateSources([]*sources.LogSource{source}))

		return launcher
	}

	createFile("a.log")
	createFile("b.log")
	launcher := createLauncher()
	defer status.Clear()

	launcher.resolveActiveTailers(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))
	assert.Equal(t, 2, launcher.tailers.Count())
	assert.True(t, launcher.tailers.Contains(path("a.log")))
	assert.True(t, launcher.tailers.Contains(path("b.log")))

	createFile("z.log")

	launcher.resolveActiveTailers(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))
	assert.Equal(t, launcher.tailers.Count(), 2)
	assert.True(t, launcher.tailers.Contains(path("z.log")))
	assert.True(t, launcher.tailers.Contains(path("b.log")))
}

func (suite *BaseLauncherTestSuite) TestLauncherDoesNotCreateTailerForTruncatedUndersizedFile() {
	suite.s.cleanup()
	mockConfig := configmock.New(suite.T())

	// Create fingerprint config for this test
	fingerprintConfig := types.FingerprintConfig{
		FingerprintStrategy: types.FingerprintStrategyLineChecksum,
		Count:               1,
		CountToSkip:         0,
		MaxBytes:            10000,
	}

	s := createLauncher(suite.T(), launcherTestOptions{
		openFilesLimit:    suite.openFilesLimit,
		wildcardMode:      WildcardModeByName,
		fakeTagger:        suite.tagger,
		fingerprintConfig: &fingerprintConfig,
	})
	s.pipelineProvider = suite.pipelineProvider
	s.registry = auditorMock.NewMockRegistry()
	s.activeSources = append(s.activeSources, suite.source)
	status.Clear()
	status.InitStatus(mockConfig, testutils.CreateSources([]*sources.LogSource{suite.source}))
	defer status.Clear()

	// Write initial content
	_, err := suite.testFile.WriteString("hello world\n")
	suite.Nil(err)
	suite.Nil(suite.testFile.Sync())

	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))

	// Read message to confirm tailer is working
	msg := <-suite.outputChan
	suite.Equal("hello world", string(msg.GetContent()))

	// Get initial tailer and verify rotation detection works
	tailer, found := s.tailers.Get(getScanKey(suite.testPath, suite.source))
	suite.True(found, "tailer should be found")

	// Simulate rotation: truncate file to empty (fingerprint becomes 0)
	suite.Nil(suite.testFile.Truncate(0))
	_, err = suite.testFile.Seek(0, 0)
	suite.Nil(err)
	suite.Nil(suite.testFile.Sync())

	// Verify rotation is detected
	didRotate, err := tailer.DidRotateViaFingerprint(s.fingerprinter)
	suite.Nil(err)
	suite.True(didRotate, "Should detect rotation when file becomes empty (fingerprint = 0)")

	// Now test the launcher's behavior: it should NOT create a new tailer for the undersized file
	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))

	// Verify the behavior when file is truncated to undersized:
	// - Old tailer should be removed from active tailers
	// - Old tailer should be added to rotatedTailers to finish draining
	// - No new tailer should be created for the undersized file
	suite.Equal(0, s.tailers.Count(), "No active tailers should remain when file truncates to undersized")
	suite.Equal(1, len(s.rotatedTailers), "Rotated tailer should remain tracked while draining")
}

func (suite *BaseLauncherTestSuite) TestLauncherDoesNotCreateTailerForRotatedUndersizedFile() {
	suite.s.cleanup()
	mockConfig := configmock.New(suite.T())

	// Create fingerprint config for this test
	fingerprintConfig := types.FingerprintConfig{
		FingerprintStrategy: types.FingerprintStrategyLineChecksum,
		Count:               1,
		CountToSkip:         0,
		MaxBytes:            10000,
	}

	s := createLauncher(suite.T(), launcherTestOptions{
		openFilesLimit:    suite.openFilesLimit,
		wildcardMode:      WildcardModeByName,
		fakeTagger:        suite.tagger,
		fingerprintConfig: &fingerprintConfig,
	})
	s.pipelineProvider = suite.pipelineProvider
	s.registry = auditorMock.NewMockRegistry()
	s.activeSources = append(s.activeSources, suite.source)
	status.Clear()
	status.InitStatus(mockConfig, testutils.CreateSources([]*sources.LogSource{suite.source}))
	defer status.Clear()

	// Write initial content
	_, err := suite.testFile.WriteString("hello world\n")
	suite.Nil(err)
	suite.Nil(suite.testFile.Sync())

	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))

	// Read message to confirm tailer is working
	msg := <-suite.outputChan
	suite.Equal("hello world", string(msg.GetContent()))

	// Get initial tailer and verify rotation detection works
	tailer, found := s.tailers.Get(getScanKey(suite.testPath, suite.source))
	suite.True(found, "tailer should be found")

	// Simulate file rotation: move current file to .1 and create a new empty file
	rotatedPath := suite.testPath + ".1"
	err = suite.ops.rename(suite.testPath, rotatedPath)
	suite.Nil(err)

	// Create a new file that is undersized (empty, which results in fingerprint = 0)
	newFile, err := suite.ops.create(suite.testPath)
	suite.Nil(err)
	newFile.Close()

	// Verify rotation is detected
	didRotate, err := tailer.DidRotateViaFingerprint(s.fingerprinter)
	suite.Nil(err)
	suite.True(didRotate, "Should detect rotation when original file is moved and new file is created")

	// Now test the launcher's behavior: it should NOT create a new tailer for the undersized file
	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))

	// Verify the behavior when file rotates to undersized:
	// - Old tailer should be removed from active tailers (because new file is undersized and won't be tailed)
	// - Old tailer should be added to rotatedTailers to finish draining
	// - No new tailer should be created for the undersized file
	suite.Equal(0, s.tailers.Count(), "No active tailers should remain when file rotates to undersized")
	suite.Equal(1, len(s.rotatedTailers), "Rotated tailer should remain tracked while draining")

	// Clean up the rotated file
	os.Remove(rotatedPath)
}

func getScanKey(path string, source *sources.LogSource) string {
	return filetailer.NewFile(path, source, false).GetScanKey()
}

// TestRotatedTailersNotStoppedDuringScan tests that rotated tailers are not stopped during scan
func (suite *BaseLauncherTestSuite) TestRotatedTailersNotStoppedDuringScan() {
	suite.s.cleanup()
	mockConfig := configmock.New(suite.T())
	mockConfig.SetInTest("logs_config.close_timeout", 1) // seconds

	// Create fingerprint config for this test
	fingerprintConfig := types.FingerprintConfig{
		FingerprintStrategy: types.FingerprintStrategyByteChecksum,
		Count:               5,
		CountToSkip:         0,
		MaxBytes:            10000,
	}

	s := createLauncher(suite.T(), launcherTestOptions{
		fingerprintConfig: &fingerprintConfig,
	})
	s.pipelineProvider = suite.pipelineProvider
	s.registry = auditorMock.NewMockRegistry()
	s.activeSources = append(s.activeSources, suite.source)
	status.Clear()
	status.InitStatus(mockConfig, testutils.CreateSources([]*sources.LogSource{suite.source}))
	defer status.Clear()

	// Create initial file with content
	_, err := suite.testFile.WriteString("initial content\n")
	suite.Nil(err)
	suite.Nil(suite.testFile.Sync())

	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))

	// Read the message
	msg := <-suite.outputChan
	suite.Equal("initial content", string(msg.GetContent()))

	// Rotate the file
	rotatedPath := suite.testPath + ".1"
	err = suite.ops.rename(suite.testPath, rotatedPath)
	suite.Nil(err)

	newFile, err := suite.ops.create(suite.testPath)
	suite.Nil(err)
	_, err = newFile.WriteString("new content\n")
	suite.Nil(err)
	newFile.Close()

	// Scan detects rotation
	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))

	// After rotation, we should have:
	// - 1 active tailer (for the new file)
	// - 1 rotated tailer (still draining the old file)
	suite.Equal(1, s.tailers.Count(), "Should have 1 active tailer")
	suite.Equal(1, len(s.rotatedTailers), "Should have 1 rotated tailer")

	// Change the source path to simulate the file no longer matching
	// This should normally cause the tailer to be stopped, but rotated tailers should be skipped
	s.activeSources = []*sources.LogSource{}

	// Scan again - the rotated tailer should NOT be stopped
	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))

	// Clean up
	os.Remove(rotatedPath)
}

// TestRestartTailerAfterFileRotationRemovesTailer tests that restartTailerAfterFileRotation removes the old tailer
func (suite *BaseLauncherTestSuite) TestRestartTailerAfterFileRotationRemovesTailer() {
	suite.s.cleanup()
	mockConfig := configmock.New(suite.T())
	mockConfig.SetInTest("logs_config.close_timeout", 1) // seconds

	// Create fingerprint config for this test
	fingerprintConfig := types.FingerprintConfig{
		FingerprintStrategy: types.FingerprintStrategyByteChecksum,
		Count:               5,
		CountToSkip:         0,
		MaxBytes:            10000,
	}

	s := createLauncher(suite.T(), launcherTestOptions{
		fingerprintConfig: &fingerprintConfig,
	})
	s.pipelineProvider = suite.pipelineProvider
	s.registry = auditorMock.NewMockRegistry()
	s.activeSources = append(s.activeSources, suite.source)
	status.Clear()
	status.InitStatus(mockConfig, testutils.CreateSources([]*sources.LogSource{suite.source}))
	defer status.Clear()

	// Create initial file
	_, err := suite.testFile.WriteString("line1\n")
	suite.Nil(err)
	suite.Nil(suite.testFile.Sync())

	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))

	// Read the message
	msg := <-suite.outputChan
	suite.Equal("line1", string(msg.GetContent()))

	// Get initial tailer
	initialTailer, _ := s.tailers.Get(getScanKey(suite.testPath, suite.source))
	suite.NotNil(initialTailer)

	// Simulate rotation
	rotatedPath := suite.testPath + ".1"
	err = suite.ops.rename(suite.testPath, rotatedPath)
	suite.Nil(err)

	// Create new file
	newFile, err := suite.ops.create(suite.testPath)
	suite.Nil(err)
	_, err = newFile.WriteString("line2\n")
	suite.Nil(err)
	newFile.Close()

	// Scan to detect rotation
	s.resolveActiveTailers(suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry))

	// After rotation:
	// - The old tailer should be removed from the active container
	// - The old tailer should be in rotatedTailers list
	// - A new tailer should be in the active container
	suite.Equal(1, s.tailers.Count(), "Should have 1 active tailer")
	suite.Equal(1, len(s.rotatedTailers), "Should have 1 rotated tailer")

	newTailer, found := s.tailers.Get(getScanKey(suite.testPath, suite.source))
	suite.True(found, "New tailer should be in active container")
	suite.True(initialTailer != newTailer, "New tailer should be different from initial tailer")

	// The old tailer should be in rotatedTailers
	suite.True(initialTailer == s.rotatedTailers[0], "Old tailer should be in rotatedTailers list")

	// Read the new message
	msg = <-suite.outputChan
	suite.Equal("line2", string(msg.GetContent()))

	// Clean up
	os.Remove(rotatedPath)
}

// TestTailerReceivesConfigWhenDisabled tests that tailers receive fingerprint config even when disabled
func (suite *LauncherTestSuite) TestTailerReceivesConfigWhenDisabled() {
	// Clean up existing state from SetupTest
	suite.s.cleanup()

	mockConfig := configmock.New(suite.T())
	sleepDuration := 20 * time.Millisecond
	fc := flareController.NewFlareController()

	// Create global fingerprint config
	globalFingerprintConfig := types.FingerprintConfig{
		FingerprintStrategy: types.FingerprintStrategyDisabled,
		Count:               500,
		CountToSkip:         0,
		MaxBytes:            10000,
		Source:              types.FingerprintConfigSourceGlobal,
	}

	// Create fileOpener and fingerprinter
	fileOpener := opener.NewFileOpener()
	fingerprinter := filetailer.NewFingerprinter(globalFingerprintConfig, fileOpener)

	// Create new launcher
	s := NewLauncher(suite.openFilesLimit, sleepDuration, false, 10*time.Second, "by_name", fc, suite.tagger, fileOpener, fingerprinter)
	s.pipelineProvider = suite.pipelineProvider
	s.registry = auditorMock.NewMockRegistry()

	// Create a source with per-source disabled fingerprinting config
	perSourceConfig := &types.FingerprintConfig{
		FingerprintStrategy: types.FingerprintStrategyDisabled,
		Count:               500,
	}
	sourceConfig := &config.LogsConfig{
		Type:              config.FileType,
		Path:              suite.testPath,
		FingerprintConfig: perSourceConfig,
	}
	source := sources.NewLogSource("test_disabled", sourceConfig)
	s.activeSources = append(s.activeSources, source)
	status.Clear()
	status.InitStatus(mockConfig, testutils.CreateSources([]*sources.LogSource{source}))
	defer status.Clear()

	// Create file with content
	f, err := suite.ops.create(suite.testPath)
	suite.Nil(err)
	_, err = f.WriteString("test data\n")
	suite.Nil(err)
	f.Close()

	// Scan for files
	s.resolveActiveTailers(s.fileProvider.FilesToTail(context.Background(), s.validatePodContainerID, s.activeSources, s.registry))

	// Verify tailer was created
	scanKey := getScanKey(suite.testPath, source)
	tailerInstance, exists := s.tailers.Get(scanKey)
	suite.True(exists, "Tailer should be created even with disabled fingerprinting")

	// Verify the tailer has the fingerprint config
	fingerprint := tailerInstance.GetFingerprint()
	suite.NotNil(fingerprint, "Tailer should have fingerprint")
	suite.NotNil(fingerprint.Config, "Fingerprint should have config")
	suite.Equal(types.FingerprintStrategyDisabled, fingerprint.Config.FingerprintStrategy, "Config should show disabled strategy")
	suite.Equal(types.FingerprintConfigSourcePerSource, fingerprint.Config.Source, "Config should show per-source origin")
	suite.Equal(500, fingerprint.Config.Count, "Config values should be preserved")
	suite.Equal(types.InvalidFingerprintValue, int(fingerprint.Value), "Fingerprint value should be invalid when disabled")
}

func (suite *LauncherTestSuite) TestFingerprintFailureKeepsActiveTailerUntilRecovery() {
	scanKey := getScanKey(suite.testPath, suite.source)
	initialTailer, found := suite.s.tailers.Get(scanKey)
	suite.Require().True(found)

	mockFingerprinter := filetailer.NewFingerprinterMock()
	mockFingerprinter.SetInvalidFingerprint(suite.testPath)
	suite.s.fingerprinter = &oneShotErrorFingerprinter{
		Fingerprinter: mockFingerprinter,
		err:           errors.New("direct I/O rejected"),
	}

	files := suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry)
	suite.Require().Len(files, 1)
	suite.s.resolveScan(files)

	activeTailer, found := suite.s.tailers.Get(scanKey)
	suite.Require().True(found)
	suite.Same(initialTailer, activeTailer, "a fingerprint failure must not replace a working tailer")
	reported := suite.source.Messages.GetMessages()
	suite.Require().NotEmpty(reported)
	suite.Contains(strings.Join(reported, "\n"), "The existing tailer is still collecting logs")
	suite.NotContains(strings.Join(reported, "\n"), "Not tailing")
	suite.Contains(strings.Join(reported, "\n"), "direct I/O rejected")

	_, err := suite.testFile.WriteString("still tailing\n")
	suite.Require().NoError(err)
	msg := <-suite.outputChan
	suite.Equal("still tailing", string(msg.GetContent()))

	files = suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry)
	suite.s.resolveScan(files)

	recoveredTailer, found := suite.s.tailers.Get(scanKey)
	suite.Require().True(found)
	suite.Same(initialTailer, recoveredTailer, "successful retry should keep the same tailer when no rotation occurred")
	suite.Empty(suite.s.fingerprintRotationErrors, "the status error must clear after recovery")
	suite.NotContains(strings.Join(suite.source.Messages.GetMessages(), "\n"), "direct I/O rejected")
}

// TestFingerprintRotationErrorClearsWhenFileDisappears covers retraction: a stale entry
// would leave the status page reporting a problem that no longer exists. The source holding
// the entry is deliberately not one the scan walks.
func (suite *LauncherTestSuite) TestFingerprintRotationErrorClearsWhenFileDisappears() {
	disappearedPath := suite.testPath + ".gone"
	disappearedFile, err := suite.ops.create(disappearedPath)
	suite.Require().NoError(err)
	suite.Require().NoError(disappearedFile.Close())

	disappearedSource := sources.NewLogSource("disappeared", &config.LogsConfig{Type: config.FileType, Path: disappearedPath})
	suite.s.recordFingerprintRotationError(filetailer.NewFile(disappearedPath, disappearedSource, false), errors.New("direct I/O rejected"))
	suite.Require().NotEmpty(disappearedSource.Messages.GetMessages())

	suite.Require().NoError(suite.ops.remove(disappearedPath))

	files := suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry)
	suite.s.resolveScan(files)

	suite.Empty(disappearedSource.Messages.GetMessages(), "a file that no longer fails must leave no stale error")
}

func (suite *LauncherTestSuite) TestFingerprintRotationErrorClearsOnSourceReplacementAndStop() {
	activeTailer, found := suite.s.tailers.Get(getScanKey(suite.testPath, suite.source))
	suite.Require().True(found)
	readErr := errors.New("direct I/O rejected")
	suite.s.recordFingerprintRotationError(activeTailer.File(), readErr)
	suite.Require().NotEmpty(suite.source.Messages.GetMessages())

	replacement := sources.NewLogSource("replacement", suite.source.Config)
	suite.s.addSource(replacement)
	suite.Empty(suite.source.Messages.GetMessages(), "source replacement must clear the original warning immediately")
	suite.Empty(suite.s.fingerprintRotationErrors)

	suite.s.recordFingerprintRotationError(activeTailer.File(), readErr)
	suite.Contains(strings.Join(replacement.Messages.GetMessages(), "\n"), readErr.Error())
	suite.s.cleanup()
	suite.Empty(suite.s.fingerprintRotationErrors)
	suite.NotContains(strings.Join(replacement.Messages.GetMessages(), "\n"), readErr.Error(), "shutdown must clear warnings on sources that outlive the launcher")
}

func (suite *LauncherTestSuite) TestMalformedOffsetDoesNotPreventTailerStartup() {
	suite.s.cleanup()
	fingerprint := &types.Fingerprint{
		Value: 12345,
		Config: &types.FingerprintConfig{
			FingerprintStrategy: types.FingerprintStrategyByteChecksum,
			Count:               1,
		},
	}
	fingerprinter := filetailer.NewFingerprinterMock()
	fingerprinter.SetFingerprint(suite.testPath, fingerprint)
	suite.s.fingerprinter = fingerprinter
	registry := auditorMock.NewMockRegistry()
	registry.SetOffset("file:"+suite.testPath, "invalid")
	registry.SetTailingMode(config.TailingMode(config.Beginning).String())
	suite.s.registry = registry
	suite.source.SetTailingMode(config.TailingMode(config.Beginning).String())

	files := suite.s.fileProvider.FilesToTail(context.Background(), suite.s.validatePodContainerID, suite.s.activeSources, suite.s.registry)
	suite.s.resolveScan(files)
	suite.Equal(1, suite.s.tailers.Count(), "an invalid saved offset must use the normal fallback, not block collection")
	suite.Empty(suite.s.fingerprintRotationErrors)
	suite.Empty(suite.s.fingerprintSkips)
}

type sequentialHandoffFixture struct {
	t          *testing.T
	launcher   *Launcher
	logSources []*sources.LogSource
	path       string
	file       *os.File
}

// newSequentialHandoffFixture builds a launcher tailing one file through as many
// sources as identifiers are given. The unreliable-mount profile is what turns the
// sequential handoff on, so leaving it off exercises parallel rotation. Rotated
// tailers drain for at least the 30s quiet period or the 60s close timeout, so they
// stay open until each test stops them.
func newSequentialHandoffFixture(t *testing.T, unreliableMount bool, strategy types.FingerprintStrategy, identifiers ...string) *sequentialHandoffFixture {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("logs_config.unreliable_mount.enabled", unreliableMount)

	launcher := createLauncher(t, launcherTestOptions{
		fingerprintConfig: &types.FingerprintConfig{
			FingerprintStrategy: strategy,
			Count:               1,
			CountToSkip:         0,
			MaxBytes:            256,
		},
	})
	launcher.pipelineProvider = mock.NewMockProvider()
	launcher.registry = auditorMock.NewMockRegistry()

	// The mock pipeline channel is unbuffered, so a tailer that is never read
	// from blocks forever when it is stopped. Nothing here asserts on content.
	outputChan := launcher.pipelineProvider.NextPipelineChan()
	stopDraining := make(chan struct{})
	t.Cleanup(func() { close(stopDraining) })
	go func() {
		for {
			select {
			case <-outputChan:
			case <-stopDraining:
				return
			}
		}
	}()

	path := t.TempDir() + "/launcher.log"
	file, err := os.Create(path)
	require.NoError(t, err)

	logSources := make([]*sources.LogSource, 0, len(identifiers))
	for _, identifier := range identifiers {
		logSources = append(logSources, sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Identifier: identifier, Path: path}))
	}
	launcher.activeSources = append(launcher.activeSources, logSources...)

	status.Clear()
	status.InitStatus(mockConfig, testutils.CreateSources(logSources))
	t.Cleanup(func() {
		launcher.cleanup()
		file.Close()
		status.Clear()
	})

	return &sequentialHandoffFixture{t: t, launcher: launcher, logSources: logSources, path: path, file: file}
}

func (f *sequentialHandoffFixture) scan() {
	l := f.launcher
	l.resolveActiveTailers(l.fileProvider.FilesToTail(context.Background(), l.validatePodContainerID, l.activeSources, l.registry))
}

func (f *sequentialHandoffFixture) write(content string) {
	_, err := f.file.WriteString(content)
	require.NoError(f.t, err)
	require.NoError(f.t, f.file.Sync())
}

// rotate renames the file away and puts different content at the original path,
// which is what the fingerprint comparison sees as a rotation.
func (f *sequentialHandoffFixture) rotate(content string) {
	require.NoError(f.t, os.Rename(f.path, f.path+".1"))

	rotated, err := os.Create(f.path)
	require.NoError(f.t, err)
	f.t.Cleanup(func() { rotated.Close() })

	_, err = rotated.WriteString(content)
	require.NoError(f.t, err)
	require.NoError(f.t, rotated.Sync())
}

func TestSequentialHandoffDefersReplacementUntilRotatedTailerFinishes(t *testing.T) {
	fixture := newSequentialHandoffFixture(t, true, types.FingerprintStrategyLineChecksum, "")
	launcher := fixture.launcher
	scanKey := getScanKey(fixture.path, fixture.logSources[0])

	fixture.write("hello world\n")
	fixture.scan()
	rotatedTailer, found := launcher.tailers.Get(scanKey)
	require.True(t, found, "the initial tailer should be running")

	fixture.rotate("hello again\n")
	fixture.scan()

	assert.Equal(t, 0, launcher.tailers.Count(), "the replacement must wait for the rotated tailer to release its descriptor")
	require.Len(t, launcher.rotatedTailers, 1)
	assert.Same(t, rotatedTailer, launcher.rotatedTailers[0])
	assert.True(t, rotatedTailer.IsHandoffDrain())
	assert.Contains(t, launcher.oldInfoMap, scanKey, "a deferred scan must keep the info the replacement inherits")

	rotatedTailer.Stop()
	fixture.scan()

	replacement, found := launcher.tailers.Get(scanKey)
	require.True(t, found, "the replacement should start once the rotated tailer is finished")
	assert.NotSame(t, rotatedTailer, replacement)
	assert.Same(t, rotatedTailer.GetInfo(), replacement.GetInfo(), "the replacement inherits the rotated tailer's info registry")
}

func TestSequentialHandoffDoesNotDeferWithoutUnreliableMount(t *testing.T) {
	fixture := newSequentialHandoffFixture(t, false, types.FingerprintStrategyLineChecksum, "")
	launcher := fixture.launcher
	scanKey := getScanKey(fixture.path, fixture.logSources[0])

	fixture.write("hello world\n")
	fixture.scan()
	rotatedTailer, found := launcher.tailers.Get(scanKey)
	require.True(t, found, "the initial tailer should be running")

	fixture.rotate("hello again\n")
	fixture.scan()

	replacement, found := launcher.tailers.Get(scanKey)
	require.True(t, found, "without unreliable_mount the replacement starts in the same scan as the rotation")
	assert.NotSame(t, rotatedTailer, replacement)
	require.Len(t, launcher.rotatedTailers, 1)
	assert.False(t, launcher.rotatedTailers[0].IsHandoffDrain(), "without unreliable_mount the rotated tailer drains alongside its replacement")
}

// Sources with fingerprinting disabled rotate through the parallel restart path,
// whose rotated tailers must not hold the path for other sources.
func TestSequentialHandoffIgnoresParallelRotations(t *testing.T) {
	fixture := newSequentialHandoffFixture(t, true, types.FingerprintStrategyDisabled, "")
	launcher := fixture.launcher

	fixture.write("hello world\n")
	fixture.scan()
	fixture.rotate("hello again\n")
	fixture.scan()
	require.Len(t, launcher.rotatedTailers, 1)
	require.False(t, launcher.rotatedTailers[0].IsHandoffDrain())
	require.Equal(t, 1, launcher.tailers.Count(), "the replacement starts alongside the rotated tailer")

	launcher.launchTailers(sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Identifier: "other", Path: fixture.path}))
	assert.Equal(t, 2, launcher.tailers.Count(), "a parallel rotation does not hold the path")
}

func TestSequentialHandoffDefersLaunchTailers(t *testing.T) {
	fixture := newSequentialHandoffFixture(t, true, types.FingerprintStrategyLineChecksum, "")
	launcher := fixture.launcher

	fixture.write("hello world\n")
	fixture.scan()

	fixture.rotate("hello again\n")
	fixture.scan()
	require.Len(t, launcher.rotatedTailers, 1)

	// A source added or reloaded mid-drain reaches the file through launchTailers
	// rather than a scan, so it needs the same barrier.
	launcher.launchTailers(fixture.logSources[0])
	assert.Equal(t, 0, launcher.tailers.Count(), "launchTailers must not reopen a path that is still draining")
	// The barrier is per path, not per scan key: a new source on the path, such as
	// a fresh container, waits too.
	launcher.launchTailers(sources.NewLogSource("", &config.LogsConfig{Type: config.FileType, Identifier: "other", Path: fixture.path}))
	assert.Equal(t, 0, launcher.tailers.Count(), "a new source on the path must also wait for the drain")

	launcher.rotatedTailers[0].Stop()
	launcher.launchTailers(fixture.logSources[0])
	assert.Equal(t, 1, launcher.tailers.Count(), "launchTailers starts the tailer once the drain is over")
}

func TestSequentialHandoffBlocksEveryScanKeyOnPath(t *testing.T) {
	fixture := newSequentialHandoffFixture(t, true, types.FingerprintStrategyLineChecksum, "container-1", "container-2")
	launcher := fixture.launcher

	fixture.write("hello world\n")
	fixture.scan()
	require.Equal(t, 2, launcher.tailers.Count(), "both containers tail the same path")

	fixture.rotate("hello again\n")
	fixture.scan()

	assert.Equal(t, 0, launcher.tailers.Count(), "both scan keys are blocked by a drain on their shared path")
	require.Len(t, launcher.rotatedTailers, 2)

	for _, rotatedTailer := range launcher.rotatedTailers {
		rotatedTailer.Stop()
	}
	fixture.scan()

	assert.Equal(t, 2, launcher.tailers.Count(), "both replacements start once the path is free")
}

// Two configured paths can lead to the same file, through a hardlink, a symlink or a wildcard that
// overlaps an explicit path. Each gets its own tailer, so the file's logs are sent once per tailer:
// the status page must say so on every source involved, and stop saying it once that ends.
func TestStatusReportsFileTailedUnderSeveralPaths(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	linkPath := filepath.Join(dir, "app-link.log")
	otherPath := filepath.Join(dir, "other.log")
	for _, p := range []string{path, otherPath} {
		require.NoError(t, os.WriteFile(p, []byte("line\n"), 0o644))
	}
	require.NoError(t, os.Link(path, linkPath))

	launcher := createLauncher(t, launcherTestOptions{})
	launcher.pipelineProvider = mock.NewMockProvider()
	launcher.registry = auditorMock.NewMockRegistry()
	defer launcher.cleanup()
	drainPipeline(t, launcher.pipelineProvider.NextPipelineChan())

	source := sources.NewLogSource("app", &config.LogsConfig{Type: config.FileType, Path: path})
	linkSource := sources.NewLogSource("app-link", &config.LogsConfig{Type: config.FileType, Path: linkPath})
	otherSource := sources.NewLogSource("other", &config.LogsConfig{Type: config.FileType, Path: otherPath})
	launcher.activeSources = []*sources.LogSource{source, linkSource, otherSource}
	scan := func() {
		launcher.resolveScan(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))
	}

	scan()
	require.Equal(t, 3, launcher.tailers.Count())
	require.Len(t, source.Messages.GetMessages(), 1)
	assert.Contains(t, source.Messages.GetMessages()[0], linkPath)
	require.Len(t, linkSource.Messages.GetMessages(), 1)
	assert.Contains(t, linkSource.Messages.GetMessages()[0], path)
	assert.Empty(t, otherSource.Messages.GetMessages(), "a file tailed once must not be reported")

	// Once only one tailer is left on the file, the warning goes away.
	launcher.removeSource(linkSource)
	scan()
	require.Equal(t, 2, launcher.tailers.Count())
	assert.Empty(t, source.Messages.GetMessages())
	assert.Empty(t, linkSource.Messages.GetMessages())
}

// With rename rotation, the tailer draining the old file and a tailer started by another
// configuration matching the rotated name read the same file.
func TestStatusReportsDrainingTailerSharingRotatedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	rotatedPath := path + ".1"
	require.NoError(t, os.WriteFile(path, []byte("line\n"), 0o644))

	launcher := createLauncher(t, launcherTestOptions{})
	launcher.pipelineProvider = mock.NewMockProvider()
	launcher.registry = auditorMock.NewMockRegistry()
	defer launcher.cleanup()
	drainPipeline(t, launcher.pipelineProvider.NextPipelineChan())

	source := sources.NewLogSource("app", &config.LogsConfig{Type: config.FileType, Path: path})
	rotatedSource := sources.NewLogSource("app-rotated", &config.LogsConfig{Type: config.FileType, Path: rotatedPath})
	launcher.activeSources = []*sources.LogSource{source, rotatedSource}
	scan := func() {
		launcher.resolveScan(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))
	}

	scan()
	require.Equal(t, 1, launcher.tailers.Count())

	require.NoError(t, os.Rename(path, rotatedPath))
	require.NoError(t, os.WriteFile(path, []byte("new\n"), 0o644))
	scan()
	require.Len(t, launcher.rotatedTailers, 1, "the old tailer should still be draining")
	require.Equal(t, 2, launcher.tailers.Count(), "a tailer for the new file and one for the rotated name")

	require.Len(t, rotatedSource.Messages.GetMessages(), 1)
	assert.Contains(t, rotatedSource.Messages.GetMessages()[0], path+drainingTailerSuffix)
	require.Len(t, source.Messages.GetMessages(), 1, "only the draining tailer shares a file, not the one on the new file")
	assert.Contains(t, source.Messages.GetMessages()[0], rotatedPath)
}

// Two rotations before close_timeout leave two tailers draining files rotated away from the same
// path, so they have the same ID. Each one shares a different file with a tailer on a rotated
// name, and each overlap must be reported.
func TestStatusReportsEveryDrainingTailerAfterRepeatedRotations(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	require.NoError(t, os.WriteFile(path, []byte("first\n"), 0o644))

	launcher := createLauncher(t, launcherTestOptions{})
	launcher.pipelineProvider = mock.NewMockProvider()
	launcher.registry = auditorMock.NewMockRegistry()
	defer launcher.cleanup()
	drainPipeline(t, launcher.pipelineProvider.NextPipelineChan())

	source := sources.NewLogSource("app", &config.LogsConfig{Type: config.FileType, Path: path})
	rotatedSource := sources.NewLogSource("app-rotated", &config.LogsConfig{Type: config.FileType, Path: path + ".*"})
	launcher.activeSources = []*sources.LogSource{source, rotatedSource}
	scan := func() {
		launcher.resolveScan(launcher.fileProvider.FilesToTail(context.Background(), launcher.validatePodContainerID, launcher.activeSources, launcher.registry))
	}
	// rotate moves app.log.1 to app.log.2 and app.log to app.log.1, then recreates app.log.
	rotate := func(content string) {
		if _, err := os.Stat(path + ".1"); err == nil {
			require.NoError(t, os.Rename(path+".1", path+".2"))
		}
		require.NoError(t, os.Rename(path, path+".1"))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}

	scan()
	rotate("second\n")
	scan()
	rotate("third\n")
	scan()

	draining := 0
	for _, rotated := range launcher.rotatedTailers {
		if rotated.GetID() == path {
			draining++
		}
	}
	require.Equal(t, 2, draining, "both files rotated away from app.log should still be draining")
	assert.Len(t, source.Messages.GetMessages(), 2, "each draining tailer shares its file with a tailer on a rotated name")
}

// drainPipeline discards messages sent to ch until the test ends, so tailers never block on it.
// It stops after the test's deferred calls, which leaves tailers able to flush while they stop.
func drainPipeline(t *testing.T, ch <-chan *message.Message) {
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-ch:
			case <-done:
				return
			}
		}
	}()
	t.Cleanup(func() {
		close(done)
		<-stopped
	})
}
