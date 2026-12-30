// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package file

import (
	"encoding/binary"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	secretsnoop "github.com/DataDog/datadog-agent/comp/core/secrets/noop-impl"
	"github.com/DataDog/datadog-agent/comp/logs-library/client"
	"github.com/DataDog/datadog-agent/comp/logs-library/diagnostic"
	kubehealthmock "github.com/DataDog/datadog-agent/comp/logs-library/kubehealth/mock"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs-library/pipeline"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	auditorimpl "github.com/DataDog/datadog-agent/comp/logs/auditor/impl"
	auditor "github.com/DataDog/datadog-agent/comp/logs/auditor/mock"
	compressionfx "github.com/DataDog/datadog-agent/comp/serializer/logscompression/fx-mock"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/decoder"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	status "github.com/DataDog/datadog-agent/pkg/logs/status/utils"
	"github.com/DataDog/datadog-agent/pkg/logs/util/opener"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
	fakeintakeserver "github.com/DataDog/datadog-agent/test/fakeintake/server"
)

// TailerIntegrationTestSuite contains integration tests for the file tailer
// that test more complex scenarios involving real disk operations and
// fully functioning dependencies.
type TailerIntegrationTestSuite struct {
	suite.Suite
	testDir    string
	testPath   string
	testFile   *os.File
	outputChan chan *message.Message
	source     *sources.ReplaceableSource
}

func TestIntegrationSuite(t *testing.T) {
	suite.Run(t, new(TailerIntegrationTestSuite))
}

func (suite *TailerIntegrationTestSuite) SetupTest() {
	suite.testDir = suite.T().TempDir()
	suite.testPath = filepath.Join(suite.testDir, "tailer-integration.log")
	suite.outputChan = make(chan *message.Message, 10)
}

func (suite *TailerIntegrationTestSuite) TearDownTest() {
	if suite.testFile != nil {
		suite.testFile.Close()
	}
}

// createTailerWithEncoding creates a tailer configured for a specific encoding
func (suite *TailerIntegrationTestSuite) createTailerWithEncoding(encoding string) *Tailer {
	suite.source = sources.NewReplaceableSource(sources.NewLogSource("", &config.LogsConfig{
		Type:     config.FileType,
		Path:     suite.testPath,
		Encoding: encoding,
	}))

	sleepDuration := 10 * time.Millisecond
	info := status.NewInfoRegistry()

	options := &TailerOptions{
		OutputChan:      suite.outputChan,
		File:            NewFile(suite.testPath, suite.source.UnderlyingSource(), false),
		SleepDuration:   sleepDuration,
		Decoder:         decoder.NewDecoderFromSource(suite.source, info),
		Info:            info,
		CapacityMonitor: metrics.NewNoopPipelineMonitor("").GetCapacityMonitor("", ""),
		Registry:        auditor.NewMockRegistry(),
		FileOpener:      opener.NewFileOpener(),
	}

	tailer := NewTailer(options)
	tailer.closeTimeout = 1 * time.Second
	return tailer
}

type encodingWriter func(f *os.File, text string) error

func (suite *TailerIntegrationTestSuite) writeUTF16LE(f *os.File, text string) error {
	utf16Codes := utf16.Encode([]rune(text))

	if err := binary.Write(f, binary.LittleEndian, utf16Codes); err != nil {
		return err
	}
	return nil
}

func (suite *TailerIntegrationTestSuite) writeUTF16BE(f *os.File, text string) error {
	utf16Codes := utf16.Encode([]rune(text))

	if err := binary.Write(f, binary.BigEndian, utf16Codes); err != nil {
		return err
	}
	return nil
}

func (suite *TailerIntegrationTestSuite) writeUTF8(f *os.File, text string) error {
	_, err := f.WriteString(text)
	return err
}

// TestTailerUTF16LE tests that the tailer correctly decodes UTF-16 Little Endian encoded log files
func (suite *TailerIntegrationTestSuite) TestTailerEncodings() {
	suite.encodingTestRunner(config.UTF16LE, suite.writeUTF16LE)
	suite.encodingTestRunner(config.UTF16BE, suite.writeUTF16BE)
	suite.encodingTestRunner("random value/default", suite.writeUTF8)
}

// TestTailerUTF16BE tests that the tailer correctly decodes UTF-16 Big Endian encoded log files
func (suite *TailerIntegrationTestSuite) encodingTestRunner(encoding string, encoder encodingWriter) {
	var err error

	suite.testFile, err = os.Create(suite.testPath)
	suite.Require().NoError(err)
	suite.Require().NotNil(suite.testFile)
	defer suite.testFile.Close()

	tailer := suite.createTailerWithEncoding(encoding)
	defer tailer.Stop()

	testLine1 := "sample log: 🎉 <- this is an emoji"
	err = encoder(suite.testFile, testLine1+"\n")
	suite.Require().NoError(err)
	suite.testFile.Sync()

	err = tailer.StartFromBeginning()
	suite.Require().NoError(err)

	testLine2 := "second line: 日本語 <- this is a Japanese character"
	err = encoder(suite.testFile, testLine2+"\n")
	suite.Require().NoError(err)
	suite.testFile.Sync()

	select {
	case msg := <-suite.outputChan:
		suite.Equal(testLine1, string(msg.GetContent()), "expectected identical lines for encoding: "+encoding)
	case <-time.After(1 * time.Second):
		suite.Fail("timeout waiting for first message, there was likely an error decoding the newline", "encoding: "+encoding)
	}

	select {
	case msg := <-suite.outputChan:
		suite.Equal(testLine2, string(msg.GetContent()), "expectected identical lines for encoding: "+encoding)
	case <-time.After(1 * time.Second):
		suite.Fail("timeout waiting for second message, there was likely an error decoding the newline", "encoding: "+encoding)
	}
}

func TestAdaptiveSamplerFileCheckpointFakeintake(t *testing.T) {
	const (
		service  = "checkpoint-fakeintake"
		prefix   = "already acknowledged\n"
		first    = "repeat job\n"
		dropped  = "repeat job extra\nrepeat job extra words\n"
		second   = "different log kept\n"
		trailing = "repeat job last suffix\n"
	)

	ready := make(chan bool, 1)
	fi := fakeintakeserver.NewServer(
		fakeintakeserver.WithAddress("127.0.0.1:0"),
		fakeintakeserver.WithReadyChannel(ready),
	)
	fi.Start()
	require.True(t, <-ready, "fakeintake server did not become ready")
	t.Cleanup(func() { _ = fi.Stop() })

	parsedURL, err := url.Parse(fi.URL())
	require.NoError(t, err)
	host, portStr, err := net.SplitHostPort(parsedURL.Host)
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	fiClient := fakeintakeclient.NewClient(fi.URL())

	dir := t.TempDir()
	path := filepath.Join(dir, "sampled.log")
	require.NoError(t, os.WriteFile(path, []byte(prefix+first+dropped+second+trailing), 0600))

	enabled, disabled, rate, burst, threshold := true, false, 0.0, 1.0, 1.0
	newSource := func() *sources.LogSource {
		return sources.NewLogSource("checkpoint-fakeintake", &config.LogsConfig{
			Type:          config.FileType,
			Path:          path,
			Service:       service,
			AutoMultiLine: &disabled,
			ExperimentalAdaptiveSampling: &config.SourceAdaptiveSamplingOptions{
				Enabled:        &enabled,
				RateLimit:      &rate,
				BurstSize:      &burst,
				MatchThreshold: &threshold,
				Include:        []*config.AdaptiveSamplingRule{{Regex: "^repeat job"}},
			},
		})
	}

	endpoint := config.NewEndpoint("test-api-key", "", host, port, "", false)
	endpoint.Version = config.EPIntakeVersion2
	endpoint.TrackType = "logs"
	endpoint.Protocol = config.AgentJSONIntakeProtocol
	endpoint.Origin = config.DefaultIntakeOrigin
	// A single concurrent send keeps payloads, and therefore their acknowledgments,
	// in the order the pipeline produced them.
	endpoints := config.NewEndpointsWithBatchSettings(
		endpoint, nil, false, true, 20*time.Millisecond, 1, 10, 1024*1024, 16,
	)

	// runSession tails path from startOffset until EOF, waits until fakeintake has
	// received wantDelivered logs in total, then stops everything and returns the
	// offset saved in the registry.
	runSession := func(startOffset int64, wantDelivered int) string {
		conf := coreconfig.NewMock(t)
		conf.SetInTest("logs_config.run_path", dir)
		conf.SetInTest("logs_config.auditor_ttl", 8760)
		registry := auditorimpl.NewComponent(auditorimpl.Dependencies{
			Config: conf, Log: logmock.New(t), KubeHealth: kubehealthmock.NewMockRegistrar(),
		}).Comp
		registry.Start()
		var stopRegistry sync.Once
		defer stopRegistry.Do(registry.Stop)

		destinationsCtx := client.NewDestinationsContext()
		destinationsCtx.Start()
		var stopDest sync.Once
		defer stopDest.Do(destinationsCtx.Stop)

		hostComp, _ := hostnameinterface.NewMock("checkpoint-host")
		provider := pipeline.NewProvider(
			1,
			registry,
			&diagnostic.BufferedMessageReceiver{},
			nil,
			nil,
			endpoints,
			destinationsCtx,
			nil,
			hostComp,
			conf,
			compressionfx.NewMockCompressor(),
			false,
			false,
			secretsnoop.NewComponent().Comp,
		)
		provider.Start()
		var stopProvider sync.Once
		defer stopProvider.Do(provider.Stop)

		source := newSource()
		eofOpener := newEOFSignalingOpener()
		info := status.NewInfoRegistry()
		outputChan, capacityMonitor := provider.NextPipelineChanWithMonitor()
		tailer := NewTailer(&TailerOptions{
			OutputChan:      outputChan,
			File:            NewFile(path, source, false),
			Decoder:         decoder.NewDecoderFromSource(sources.NewReplaceableSource(source), info),
			Info:            info,
			CapacityMonitor: capacityMonitor,
			Registry:        registry,
			SleepDuration:   10 * time.Millisecond,
			FileOpener:      eofOpener,
		})
		require.NoError(t, tailer.Start(startOffset, io.SeekStart))
		var stopTailer sync.Once
		defer stopTailer.Do(tailer.Stop)

		select {
		case <-eofOpener.eof:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for tailer to reach EOF")
		}
		stopTailer.Do(tailer.Stop)

		// Wait for the pipeline to deliver the logs on its own (the batch strategy
		// sends every 20ms) rather than calling provider.Flush. Processor.Flush
		// handles queued messages on this goroutine while the processor loop may
		// still hold a message it already dequeued, so logs and their acks can be
		// reordered. All lines come from one read and share an ingestion
		// timestamp, so the registry keeps the offset of the last ack it applies.
		require.Eventually(t, func() bool {
			logs, err := fiClient.FilterLogs(service)
			return err == nil && len(logs) >= wantDelivered
		}, 10*time.Second, 10*time.Millisecond, "fakeintake did not receive %d logs", wantDelivered)

		// Stopping the provider waits for in-flight sends, so every ack reaches
		// the registry, and stopping the registry applies them before the offset
		// is read.
		stopProvider.Do(provider.Stop)
		stopDest.Do(destinationsCtx.Stop)
		stopRegistry.Do(registry.Stop)
		return registry.GetOffset(tailer.Identifier())
	}

	// First run: prefix, first, and second are delivered and acknowledged;
	// dropped and trailing are sampled out. The saved checkpoint must advance
	// across dropped bytes up to the end of second.
	wantOffset := len(prefix + first + dropped + second)
	savedOffset := runSession(0, 3)
	require.Equal(t, strconv.Itoa(wantOffset), savedOffset)

	logs, err := fiClient.FilterLogs(service)
	require.NoError(t, err)
	got := make([]string, 0, len(logs))
	for _, l := range logs {
		got = append(got, l.Message)
	}
	require.Equal(t, []string{
		strings.TrimSuffix(prefix, "\n"),
		strings.TrimSuffix(first, "\n"),
		strings.TrimSuffix(second, "\n"),
	}, got)

	// Restart from the persisted registry.json offset. Only the unacknowledged
	// trailing line is read and delivered; nothing in the acknowledged range replays.
	restartConf := coreconfig.NewMock(t)
	restartConf.SetInTest("logs_config.run_path", dir)
	restartConf.SetInTest("logs_config.auditor_ttl", 8760)
	recovered := auditorimpl.NewComponent(auditorimpl.Dependencies{
		Config: restartConf, Log: logmock.New(t), KubeHealth: kubehealthmock.NewMockRegistrar(),
	}).Comp
	recovered.Start()
	identifier := NewFile(path, newSource(), false).Identifier()
	persistedStr := recovered.GetOffset(identifier)
	recovered.Stop()
	require.Equal(t, strconv.Itoa(wantOffset), persistedStr)

	resumeOffset, err := strconv.ParseInt(persistedStr, 10, 64)
	require.NoError(t, err)
	finalOffset := runSession(resumeOffset, 4)
	require.Equal(t, strconv.Itoa(wantOffset+len(trailing)), finalOffset)

	logs, err = fiClient.FilterLogs(service)
	require.NoError(t, err)
	got = make([]string, 0, len(logs))
	for _, l := range logs {
		got = append(got, l.Message)
	}
	require.Equal(t, []string{
		strings.TrimSuffix(prefix, "\n"),
		strings.TrimSuffix(first, "\n"),
		strings.TrimSuffix(second, "\n"),
		strings.TrimSuffix(trailing, "\n"),
	}, got)
}
