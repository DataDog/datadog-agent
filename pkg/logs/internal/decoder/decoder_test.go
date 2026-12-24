// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package decoder

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	severityprovider "github.com/DataDog/datadog-agent/comp/logs/severityprovider/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/decoder/preprocessor"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/framer"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/parsers"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/parsers/dockerfile"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/parsers/dockerstream"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/parsers/encodedtext"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/parsers/kubernetes"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/parsers/noop"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	status "github.com/DataDog/datadog-agent/pkg/logs/status/utils"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func InitializeDecoderForTest(source *sources.LogSource, parser parsers.Parser) Decoder {
	info := status.NewInfoRegistry()
	return InitializeDecoder(sources.NewReplaceableSource(source), parser, info)
}

func TestDecoderWithDockerHeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {

		source := sources.NewLogSource("config", &config.LogsConfig{})
		d := InitializeDecoderForTest(source, noop.New())
		d.Start()

		input := []byte("hello\n")
		input = append(input, []byte{1, 0, 0, 0, 0, 10, 0, 0}...) // docker header
		input = append(input, []byte("2018-06-14T18:27:03.246999277Z app logs\n")...)
		d.InputChan() <- NewInput(input)

		var output *message.Message
		output = <-d.OutputChan()
		assert.Equal(t, "hello", string(output.GetContent()))
		assert.Equal(t, len("hello")+1, output.RawDataLen)

		output = <-d.OutputChan()
		expected := []byte{1, 0, 0, 0, 0}
		assert.Equal(t, expected, output.GetContent())
		assert.Equal(t, 6, output.RawDataLen)

		output = <-d.OutputChan()
		expected = append([]byte{0, 0}, []byte("2018-06-14T18:27:03.246999277Z app logs")...)
		assert.Equal(t, expected, output.GetContent())
		assert.Equal(t, len(expected)+1, output.RawDataLen)

		d.Stop()
	})
}

func TestDecoderWithDockerHeaderSingleline(t *testing.T) {
	var output *message.Message
	var line []byte
	var lineLen int

	d := InitializeDecoderForTest(sources.NewLogSource("", &config.LogsConfig{}), dockerstream.New("abc123"))
	d.Start()
	defer d.Stop()

	line = append([]byte{2, 0, 0, 0, 0, 0, 0, 0}, []byte("2019-06-06T16:35:55.930852911Z message\n")...)
	lineLen = len(line)
	d.InputChan() <- NewInput(line)

	output = <-d.OutputChan()
	assert.Equal(t, []byte("message"), output.GetContent())
	assert.Equal(t, lineLen, output.RawDataLen)
	assert.Equal(t, message.StatusError, output.Status)
	assert.Equal(t, "2019-06-06T16:35:55.930852911Z", output.ParsingExtra.Timestamp)

	line = []byte("wrong message\n")
	lineLen = len(line)
	d.InputChan() <- NewInput(line)

	output = <-d.OutputChan()
	assert.Equal(t, []byte("message"), output.GetContent())
	assert.Equal(t, lineLen, output.RawDataLen)
	assert.Equal(t, message.StatusInfo, output.Status)
	assert.Equal(t, "wrong", output.ParsingExtra.Timestamp)

}

func TestDecoderWithDockerHeaderMultiline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {

		var output *message.Message
		var line []byte
		var lineLen int

		c := &config.LogsConfig{
			ProcessingRules: []*config.ProcessingRule{
				{
					Type:  config.MultiLine,
					Regex: regexp.MustCompile("1234"),
				},
			},
		}

		d := InitializeDecoderForTest(sources.NewLogSource("", c), dockerstream.New("abc123"))
		d.Start()
		defer d.Stop()

		line = append([]byte{1, 0, 0, 0, 0, 0, 0, 0}, []byte("2019-06-06T16:35:55.930852911Z 1234 hello\n")...)
		lineLen = len(line)
		d.InputChan() <- NewInput(line)

		line = append([]byte{1, 0, 0, 0, 0, 0, 0, 0}, []byte("2019-06-06T16:35:55.930852912Z world\n")...)
		lineLen += len(line)
		d.InputChan() <- NewInput(line)

		line = append([]byte{2, 0, 0, 0, 0, 0, 0, 0}, []byte("2019-06-06T16:35:55.930852913Z 1234 bye\n")...)
		d.InputChan() <- NewInput(line)

		output = <-d.OutputChan()
		assert.Equal(t, []byte("1234 hello\\nworld"), output.GetContent())
		assert.Equal(t, lineLen, output.RawDataLen)
		assert.Equal(t, message.StatusInfo, output.Status)
		assert.Equal(t, "2019-06-06T16:35:55.930852912Z", output.ParsingExtra.Timestamp)

		lineLen = len(line)

		output = <-d.OutputChan()
		assert.Equal(t, []byte("1234 bye"), output.GetContent())
		assert.Equal(t, lineLen, output.RawDataLen)
		assert.Equal(t, message.StatusError, output.Status)
		assert.Equal(t, "2019-06-06T16:35:55.930852913Z", output.ParsingExtra.Timestamp)
	})
}

// A multi-line group is sent with the metadata of its last line, so an empty or
// unparseable last line must keep the ingestion timestamp its read assigned.
func TestDecoderMultilineKeepsIngestionTimestampOfUnparsedLastLine(t *testing.T) {
	dockerLine := func(s string) []byte { return append([]byte{1, 0, 0, 0, 0, 0, 0, 0}, s...) }
	tests := []struct {
		name   string
		parser parsers.Parser
		lines  [][]byte
	}{
		{
			name:   "docker stream empty line",
			parser: dockerstream.New("abc123"),
			lines: [][]byte{
				dockerLine("2019-06-06T16:35:55.930852911Z 1234 hello\n"),
				dockerLine("2019-06-06T16:35:55.930852912Z\n"),
				dockerLine("2019-06-06T16:35:55.930852913Z 1234 bye\n"),
			},
		},
		{
			name:   "kubernetes malformed line",
			parser: kubernetes.New(),
			lines: [][]byte{
				[]byte("2019-06-06T16:35:55.930852911Z stdout F 1234 hello\n"),
				[]byte("malformed\n"),
				[]byte("2019-06-06T16:35:55.930852913Z stdout F 1234 bye\n"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &config.LogsConfig{
				ProcessingRules: []*config.ProcessingRule{
					{
						Type:  config.MultiLine,
						Regex: regexp.MustCompile("1234"),
					},
				},
			}
			d := InitializeDecoderForTest(sources.NewLogSource("", c), tt.parser)
			d.Start()

			for _, line := range tt.lines {
				d.InputChan() <- NewInput(line)
			}

			output := <-d.OutputChan()
			assert.True(t, strings.HasPrefix(string(output.GetContent()), "1234 hello"))
			assert.Positive(t, output.IngestionTimestamp)

			d.Stop()
			for range d.OutputChan() {
			}
		})
	}
}

func TestDecoderWithDockerJSONSingleline(t *testing.T) {
	var output *message.Message
	var line []byte
	var lineLen int

	d := InitializeDecoderForTest(sources.NewLogSource("", &config.LogsConfig{}), dockerfile.New())
	d.Start()
	defer d.Stop()

	line = []byte(`{"log":"message\n","stream":"stdout","time":"2019-06-06T16:35:55.930852911Z"}` + "\n")
	lineLen = len(line)
	d.InputChan() <- NewInput(line)

	output = <-d.OutputChan()
	assert.Equal(t, []byte("message"), output.GetContent())
	assert.Equal(t, lineLen, output.RawDataLen)
	assert.Equal(t, message.StatusInfo, output.Status)
	assert.Equal(t, "2019-06-06T16:35:55.930852911Z", output.ParsingExtra.Timestamp)

	line = []byte("wrong message\n")
	lineLen = len(line)
	d.InputChan() <- NewInput(line)

	output = <-d.OutputChan()
	assert.Equal(t, []byte("wrong message"), output.GetContent())
	assert.Equal(t, lineLen, output.RawDataLen)
	assert.Equal(t, message.StatusInfo, output.Status)
	assert.Equal(t, "", output.ParsingExtra.Timestamp)
}

func TestDecoderWithDockerJSONMultiline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {

		var output *message.Message
		var line []byte
		var lineLen int

		c := &config.LogsConfig{
			ProcessingRules: []*config.ProcessingRule{
				{
					Type:  config.MultiLine,
					Regex: regexp.MustCompile("1234"),
				},
			},
		}

		d := InitializeDecoderForTest(sources.NewLogSource("", c), dockerfile.New())
		d.Start()
		defer d.Stop()

		line = []byte(`{"log":"1234 hello\n","stream":"stdout","time":"2019-06-06T16:35:55.930852911Z"}` + "\n")
		lineLen = len(line)
		d.InputChan() <- NewInput(line)

		line = []byte(`{"log":"world\n","stream":"stdout","time":"2019-06-06T16:35:55.930852912Z"}` + "\n")
		lineLen += len(line)
		d.InputChan() <- NewInput(line)

		line = []byte(`{"log":"1234 bye\n","stream":"stderr","time":"2019-06-06T16:35:55.930852913Z"}` + "\n")
		d.InputChan() <- NewInput(line)

		output = <-d.OutputChan()
		assert.Equal(t, []byte("1234 hello\\nworld"), output.GetContent())
		assert.Equal(t, lineLen, output.RawDataLen)
		assert.Equal(t, message.StatusInfo, output.Status)
		assert.Equal(t, "2019-06-06T16:35:55.930852912Z", output.ParsingExtra.Timestamp)

		lineLen = len(line)

		output = <-d.OutputChan()
		assert.Equal(t, []byte("1234 bye"), output.GetContent())
		assert.Equal(t, lineLen, output.RawDataLen)
		assert.Equal(t, message.StatusError, output.Status)
		assert.Equal(t, "2019-06-06T16:35:55.930852913Z", output.ParsingExtra.Timestamp)
	})
}

func TestDecoderWithDockerJSONSplittedByDocker(t *testing.T) {
	var output *message.Message
	var line []byte

	d := InitializeDecoderForTest(sources.NewLogSource("", &config.LogsConfig{}), dockerfile.New())
	d.Start()
	defer d.Stop()

	line = []byte(`{"log":"part1","stream":"stdout","time":"2019-06-06T16:35:55.930852911Z"}` + "\n")
	rawLen := len(line)
	d.InputChan() <- NewInput(line)

	line = []byte(`{"log":"part2\n","stream":"stdout","time":"2019-06-06T16:35:55.930852912Z"}` + "\n")
	rawLen += len(line)
	d.InputChan() <- NewInput(line)

	// We don't reaggregate partial messages but we expect content of line not finishing with a '\n' character to be reconciliated
	// with the next line.
	output = <-d.OutputChan()
	assert.Equal(t, []byte("part1part2"), output.GetContent())
	assert.Equal(t, rawLen, output.RawDataLen)
	assert.Equal(t, message.StatusInfo, output.Status)
	assert.Equal(t, "2019-06-06T16:35:55.930852912Z", output.ParsingExtra.Timestamp)
}

func TestDecoderWithDecodingParser(t *testing.T) {
	source := sources.NewLogSource("config", &config.LogsConfig{})

	info := status.NewInfoRegistry()
	d := NewDecoderWithFraming(sources.NewReplaceableSource(source), encodedtext.New(encodedtext.UTF16LE), framer.UTF16LENewline, nil, info)
	d.Start()

	input := []byte{'h', 0x0, 'e', 0x0, 'l', 0x0, 'l', 0x0, 'o', 0x0, '\n', 0x0}
	d.InputChan() <- NewInput(input)

	var output *message.Message
	output = <-d.OutputChan()
	assert.Equal(t, "hello", string(output.GetContent()))
	assert.Equal(t, len(input), output.RawDataLen)

	// Test with BOM
	input = []byte{0xFF, 0xFE, 'h', 0x0, 'e', 0x0, 'l', 0x0, 'l', 0x0, 'o', 0x0, '\n', 0x0}
	d.InputChan() <- NewInput(input)

	output = <-d.OutputChan()
	assert.Equal(t, "hello", string(output.GetContent()))
	assert.Equal(t, len(input), output.RawDataLen)

	d.Stop()
}

func TestDecoderWithSinglelineKubernetes(t *testing.T) {
	var output *message.Message
	var line []byte
	var lineLen int

	d := InitializeDecoderForTest(sources.NewLogSource("", &config.LogsConfig{}), kubernetes.New())
	d.Start()
	defer d.Stop()

	line = []byte("2019-06-06T16:35:55.930852911Z stderr F message\n")
	lineLen = len(line)
	d.InputChan() <- NewInput(line)

	output = <-d.OutputChan()
	assert.Equal(t, []byte("message"), output.GetContent())
	assert.Equal(t, lineLen, output.RawDataLen)
	assert.Equal(t, message.StatusError, output.Status)
	assert.Equal(t, "2019-06-06T16:35:55.930852911Z", output.ParsingExtra.Timestamp)

	line = []byte("wrong message\n")
	lineLen = len(line)
	d.InputChan() <- NewInput(line)

	output = <-d.OutputChan()
	assert.Equal(t, []byte("wrong message"), output.GetContent())
	assert.Equal(t, lineLen, output.RawDataLen)
	assert.Equal(t, message.StatusInfo, output.Status)
	assert.Equal(t, "", output.ParsingExtra.Timestamp)
}

func decodeLinesForTest(t *testing.T, parser parsers.Parser, lines []string, outputCount int) []*message.Message {
	t.Helper()

	d := InitializeDecoderForTest(sources.NewLogSource("", &config.LogsConfig{}), parser)
	d.Start()

	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		for _, line := range lines {
			d.InputChan() <- NewInput([]byte(line))
		}
	}()

	outputs := make([]*message.Message, 0, outputCount)
	for range outputCount {
		outputs = append(outputs, <-d.OutputChan())
	}
	<-inputDone

	d.Stop()
	for output := range d.OutputChan() {
		t.Fatalf("unexpected decoder output after stop: %q", output.GetContent())
	}

	return outputs
}

func TestDecoderWithInterleavedPartialStreams(t *testing.T) {
	tests := []struct {
		name            string
		parser          parsers.Parser
		lines           []string
		expectedContent []string
		expectedStatus  []string
		expectedTime    []string
	}{
		{
			name:   "CRI stderr partial interrupted by stdout",
			parser: kubernetes.New(),
			lines: []string{
				"2024-01-01T00:00:00.000000000Z stderr P stderr part 1\n",
				"2024-01-01T00:00:00.000000001Z stdout F stdout full\n",
				"2024-01-01T00:00:00.000000002Z stderr F stderr part 2\n",
			},
			expectedContent: []string{"stdout full", "stderr part 1stderr part 2"},
			expectedStatus:  []string{message.StatusInfo, message.StatusError},
			expectedTime:    []string{"2024-01-01T00:00:00.000000001Z", "2024-01-01T00:00:00.000000002Z"},
		},
		{
			name:   "CRI stdout partial interrupted by stderr",
			parser: kubernetes.New(),
			lines: []string{
				"2024-01-01T00:00:00.000000000Z stdout P stdout part 1\n",
				"2024-01-01T00:00:00.000000001Z stderr F stderr full\n",
				"2024-01-01T00:00:00.000000002Z stdout F stdout part 2\n",
			},
			expectedContent: []string{"stderr full", "stdout part 1stdout part 2"},
			expectedStatus:  []string{message.StatusError, message.StatusInfo},
			expectedTime:    []string{"2024-01-01T00:00:00.000000001Z", "2024-01-01T00:00:00.000000002Z"},
		},
		{
			name:   "both CRI streams partial",
			parser: kubernetes.New(),
			lines: []string{
				"2024-01-01T00:00:00.000000000Z stderr P stderr part 1\n",
				"2024-01-01T00:00:00.000000001Z stdout P stdout part 1\n",
				"2024-01-01T00:00:00.000000002Z stderr F stderr part 2\n",
				"2024-01-01T00:00:00.000000003Z stdout F stdout part 2\n",
			},
			expectedContent: []string{"stderr part 1stderr part 2", "stdout part 1stdout part 2"},
			expectedStatus:  []string{message.StatusError, message.StatusInfo},
			expectedTime:    []string{"2024-01-01T00:00:00.000000002Z", "2024-01-01T00:00:00.000000003Z"},
		},
		{
			name:   "Docker JSON stderr partial interrupted by stdout",
			parser: dockerfile.New(),
			lines: []string{
				`{"log":"stderr part 1","stream":"stderr","time":"2024-01-01T00:00:00.000000000Z"}` + "\n",
				`{"log":"stdout full\n","stream":"stdout","time":"2024-01-01T00:00:00.000000001Z"}` + "\n",
				`{"log":"stderr part 2\n","stream":"stderr","time":"2024-01-01T00:00:00.000000002Z"}` + "\n",
			},
			expectedContent: []string{"stdout full", "stderr part 1stderr part 2"},
			expectedStatus:  []string{message.StatusInfo, message.StatusError},
			expectedTime:    []string{"2024-01-01T00:00:00.000000001Z", "2024-01-01T00:00:00.000000002Z"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			outputs := decodeLinesForTest(t, test.parser, test.lines, len(test.expectedContent))
			for i := range outputs {
				require.Equal(t, test.expectedContent[i], string(outputs[i].GetContent()))
				require.Equal(t, test.expectedStatus[i], outputs[i].Status)
				require.Equal(t, test.expectedTime[i], outputs[i].ParsingExtra.Timestamp)
			}

			// The first completed stream is physically preceded by a record that
			// remains buffered, so it must not advance the file checkpoint. Once
			// the other stream completes, the checkpoint can cover every input
			// record. A crash between those outputs therefore causes duplication,
			// never a skipped partial message.
			require.Zero(t, outputs[0].RawDataLenForCheckpoint())
			totalRawDataLen := 0
			for _, line := range test.lines {
				totalRawDataLen += len(line)
			}
			require.Equal(t, totalRawDataLen, outputs[len(outputs)-1].RawDataLenForCheckpoint())
		})
	}
}

func TestSampledDecoderPartialCheckpoints(t *testing.T) {
	const timestamp = "2024-01-01T00:00:00.000000000Z "
	const first = timestamp + "stdout F repeat job\n"
	const partial = timestamp + "stderr P repeat \n"
	const zeroDrop = timestamp + "stdout F repeat job\n"
	const heldKeep = timestamp + "stdout F hold checkpoint\n"
	const catchupDrop = timestamp + "stderr F job\n"
	const last = timestamp + "stdout F last keep\n"
	synctest.Test(t, func(t *testing.T) {
		d := InitializeDecoderForTest(sources.NewLogSource("checkpoint-test", samplingTestConfig(false)), kubernetes.New())
		d.Start()
		d.InputChan() <- NewInput([]byte(first + partial + zeroDrop + heldKeep))
		for _, want := range []struct {
			text string
			raw  int
			cp   int
		}{{"repeat job", len(first), len(first)}, {"hold checkpoint", len(heldKeep), 0}} {
			m := <-d.OutputChan()
			require.False(t, m.IsCheckpointOnly())
			require.Equal(t, want.text, string(m.GetContent()))
			require.Equal(t, want.raw, m.RawDataLen)
			require.Equal(t, want.cp, m.RawDataLenForCheckpoint())
		}
		// The next completion is dropped and must emit without a later keep.
		d.InputChan() <- NewInput([]byte(catchupDrop))
		synctest.Wait()
		select {
		case m := <-d.OutputChan():
			require.True(t, m.IsCheckpointOnly())
			require.Equal(t, len(partial+zeroDrop+heldKeep+catchupDrop), m.RawDataLenForCheckpoint())
		default:
			t.Fatal("positive catch-up delta was not emitted immediately")
		}
		d.InputChan() <- NewInput([]byte(last))
		m := <-d.OutputChan()
		require.Equal(t, "last keep", string(m.GetContent()))
		require.Equal(t, len(last), m.RawDataLenForCheckpoint())
		d.Stop()
		_, open := <-d.OutputChan()
		require.False(t, open)
		require.EqualValues(t, 6, d.GetLineCount())
	})
}

func TestSampledDecoderShutdownCheckpoint(t *testing.T) {
	const group = "2024-01-15 10:30:45 routine request\nrequest details\n"
	for _, mode := range []string{"regex", "combining"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := samplingTestConfig(mode == "combining")
				if mode == "regex" {
					cfg.ProcessingRules = []*config.ProcessingRule{{Type: config.MultiLine, Regex: regexp.MustCompile(`^2024-`)}}
				}
				d := InitializeDecoderForTest(sources.NewLogSource("checkpoint-test", cfg), noop.New())
				d.Start()
				d.InputChan() <- NewInput([]byte(group + group))
				first := <-d.OutputChan()
				require.False(t, first.IsCheckpointOnly())
				require.Equal(t, `2024-01-15 10:30:45 routine request\nrequest details`, string(first.GetContent()))
				require.Equal(t, len(group), first.RawDataLenForCheckpoint())
				synctest.Wait()
				select {
				case m := <-d.OutputChan():
					t.Fatalf("second group was emitted before shutdown: %+v", m)
				default:
				}
				d.Stop()
				marker, open := <-d.OutputChan()
				require.True(t, open)
				require.True(t, marker.IsCheckpointOnly())
				require.Equal(t, len(group), marker.RawDataLenForCheckpoint())
				_, open = <-d.OutputChan()
				require.False(t, open)
				require.EqualValues(t, 4, d.GetLineCount())
			})
		})
	}
}

func samplingTestConfig(autoMultiline bool) *config.LogsConfig {
	enabled, rate, burst, threshold := true, 0.0, 1.0, 1.0
	return &config.LogsConfig{
		AutoMultiLine: &autoMultiline,
		ExperimentalAdaptiveSampling: &config.SourceAdaptiveSamplingOptions{
			Enabled:        &enabled,
			RateLimit:      &rate,
			BurstSize:      &burst,
			MatchThreshold: &threshold,
			Include:        []*config.AdaptiveSamplingRule{{Regex: `^(?:2024-|repeat job$)`}},
		},
	}
}

func TestDecoderWithMultilineKubernetes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {

		var output *message.Message
		var line []byte
		var lineLen int

		c := &config.LogsConfig{
			ProcessingRules: []*config.ProcessingRule{
				{
					Type:  config.MultiLine,
					Regex: regexp.MustCompile("1234"),
				},
			},
		}
		d := InitializeDecoderForTest(sources.NewLogSource("", c), kubernetes.New())
		d.Start()
		defer d.Stop()

		line = []byte("2019-06-06T16:35:55.930852911Z stdout F 1234 hello\n")
		lineLen = len(line)
		d.InputChan() <- NewInput(line)

		line = []byte("2019-06-06T16:35:55.930852912Z stdout F world\n")
		lineLen += len(line)
		d.InputChan() <- NewInput(line)

		line = []byte("2019-06-06T16:35:55.930852913Z stderr F 1234 bye\n")
		d.InputChan() <- NewInput(line)

		output = <-d.OutputChan()
		assert.Equal(t, []byte("1234 hello\\nworld"), output.GetContent())
		assert.Equal(t, lineLen, output.RawDataLen)
		assert.Equal(t, message.StatusInfo, output.Status)
		assert.Equal(t, "2019-06-06T16:35:55.930852912Z", output.ParsingExtra.Timestamp)

		lineLen = len(line)

		output = <-d.OutputChan()
		assert.Equal(t, []byte("1234 bye"), output.GetContent())
		assert.Equal(t, lineLen, output.RawDataLen)
		assert.Equal(t, message.StatusError, output.Status)
		assert.Equal(t, "2019-06-06T16:35:55.930852913Z", output.ParsingExtra.Timestamp)
	})
}

func TestResolveTokenizerAndLabelerMaxInputBytes(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.Set("logs_config.auto_multi_line.tokenizer_max_input_bytes", 60, pkgconfigmodel.SourceAgentRuntime)
	mockConfig.Set("logs_config.experimental_adaptive_sampling.tokenizer_max_input_bytes", 256, pkgconfigmodel.SourceAgentRuntime)

	sourceOverride20 := 20
	sourceOverride500 := 500
	sourceSamplerTokenizerOverride128 := 128
	enabledTrue := true
	enabledFalse := false

	tests := []struct {
		name                  string
		globalSamplerEnabled  bool
		globalNoisyDetection  bool
		sourceAutoMLSettings  *config.SourceAutoMultiLineOptions
		sourceSamplerSettings *config.SourceAdaptiveSamplingOptions
		sourceNoisyDetection  *bool
		wantTokenizerMax      int
		wantLabelerMax        int
	}{
		{
			name:                 "global defaults no sampler",
			globalSamplerEnabled: false,
			sourceAutoMLSettings: nil,
			wantTokenizerMax:     60,
			wantLabelerMax:       60,
		},
		{
			name:                 "source override no sampler",
			globalSamplerEnabled: false,
			sourceAutoMLSettings: &config.SourceAutoMultiLineOptions{
				TokenizerMaxInputBytes: &sourceOverride20,
			},
			wantTokenizerMax: 20,
			wantLabelerMax:   20,
		},
		{
			name:                 "global sampler widens tokenizer from global",
			globalSamplerEnabled: true,
			sourceAutoMLSettings: nil,
			wantTokenizerMax:     256,
			wantLabelerMax:       60,
		},
		{
			name:                 "global sampler widens tokenizer while keeping source labeler limit",
			globalSamplerEnabled: true,
			sourceAutoMLSettings: &config.SourceAutoMultiLineOptions{
				TokenizerMaxInputBytes: &sourceOverride20,
			},
			wantTokenizerMax: 256,
			wantLabelerMax:   20,
		},
		{
			name:                 "source labeler override larger than sampler minimum",
			globalSamplerEnabled: true,
			sourceAutoMLSettings: &config.SourceAutoMultiLineOptions{
				TokenizerMaxInputBytes: &sourceOverride500,
			},
			wantTokenizerMax: 500,
			wantLabelerMax:   500,
		},
		{
			name:                 "source sampler enable overrides global false",
			globalSamplerEnabled: false,
			sourceSamplerSettings: &config.SourceAdaptiveSamplingOptions{
				Enabled: &enabledTrue,
			},
			wantTokenizerMax: 256,
			wantLabelerMax:   60,
		},
		{
			name:                 "source sampler disable overrides global true",
			globalSamplerEnabled: true,
			sourceSamplerSettings: &config.SourceAdaptiveSamplingOptions{
				Enabled: &enabledFalse,
			},
			wantTokenizerMax: 60,
			wantLabelerMax:   60,
		},
		{
			name:                 "source sampler tokenizer override wins over global sampler tokenizer",
			globalSamplerEnabled: true,
			sourceSamplerSettings: &config.SourceAdaptiveSamplingOptions{
				TokenizerMaxInputBytes: &sourceSamplerTokenizerOverride128,
			},
			wantTokenizerMax: 128,
			wantLabelerMax:   60,
		},
		{
			name:                 "global noisy detection widens tokenizer when sampler disabled",
			globalNoisyDetection: true,
			wantTokenizerMax:     256,
			wantLabelerMax:       60,
		},
		{
			name:                 "source noisy detection enable widens tokenizer when sampler disabled",
			sourceNoisyDetection: &enabledTrue,
			wantTokenizerMax:     256,
			wantLabelerMax:       60,
		},
		{
			name:                 "source noisy detection disable does not widen tokenizer",
			sourceNoisyDetection: &enabledFalse,
			wantTokenizerMax:     60,
			wantLabelerMax:       60,
		},
		{
			name:                 "source noisy detection disable overrides global noisy detection",
			globalNoisyDetection: true,
			sourceNoisyDetection: &enabledFalse,
			wantTokenizerMax:     60,
			wantLabelerMax:       60,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockConfig.Set("logs_config.experimental_adaptive_sampling.enabled", tt.globalSamplerEnabled, pkgconfigmodel.SourceAgentRuntime)
			mockConfig.Set("logs_config.experimental_noisy_log_detection", tt.globalNoisyDetection, pkgconfigmodel.SourceAgentRuntime)
			gotTokenizerMax, gotLabelerMax := resolveTokenizerAndLabelerMaxInputBytes(tt.sourceAutoMLSettings, tt.sourceSamplerSettings, tt.sourceNoisyDetection, nil)
			assert.Equal(t, tt.wantTokenizerMax, gotTokenizerMax)
			assert.Equal(t, tt.wantLabelerMax, gotLabelerMax)
		})
	}
}

func TestResolveAdaptiveSamplerEnabled(t *testing.T) {
	mockConfig := configmock.New(t)
	enabledTrue := true
	enabledFalse := false

	tests := []struct {
		name          string
		globalEnabled bool
		sourceCfg     *config.SourceAdaptiveSamplingOptions
		want          bool
	}{
		{
			name:          "falls back to global when source unset",
			globalEnabled: true,
			sourceCfg:     nil,
			want:          true,
		},
		{
			name:          "source disable overrides global enable",
			globalEnabled: true,
			sourceCfg: &config.SourceAdaptiveSamplingOptions{
				Enabled: &enabledFalse,
			},
			want: false,
		},
		{
			name:          "source enable overrides global disable",
			globalEnabled: false,
			sourceCfg: &config.SourceAdaptiveSamplingOptions{
				Enabled: &enabledTrue,
			},
			want: true,
		},
		{
			name:          "source block without enabled still falls back to global",
			globalEnabled: false,
			sourceCfg:     &config.SourceAdaptiveSamplingOptions{},
			want:          false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockConfig.Set("logs_config.experimental_adaptive_sampling.enabled", tt.globalEnabled, pkgconfigmodel.SourceAgentRuntime)
			got := resolveAdaptiveSamplerEnabled(tt.sourceCfg)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveNoisyLogDetectionEnabled(t *testing.T) {
	mockConfig := configmock.New(t)
	enabledTrue := true
	enabledFalse := false

	tests := []struct {
		name          string
		globalEnabled bool
		sourceCfg     *bool
		want          bool
	}{
		{
			name:          "falls back to global when source unset",
			globalEnabled: true,
			sourceCfg:     nil,
			want:          true,
		},
		{
			name:          "source disable overrides global enable",
			globalEnabled: true,
			sourceCfg:     &enabledFalse,
			want:          false,
		},
		{
			name:          "source enable overrides global disable",
			globalEnabled: false,
			sourceCfg:     &enabledTrue,
			want:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockConfig.Set("logs_config.experimental_noisy_log_detection", tt.globalEnabled, pkgconfigmodel.SourceAgentRuntime)
			got := resolveNoisyLogDetectionEnabled(tt.sourceCfg)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveSamplerMode(t *testing.T) {
	mockConfig := configmock.New(t)

	t.Run("defaults to shadow observation", func(t *testing.T) {
		assert.Equal(t, samplerShadow, resolveSamplerMode(nil, nil, nil))
	})

	enabledTrue := true
	enabledFalse := false

	tests := []struct {
		name                  string
		globalSamplerEnabled  bool
		globalNoisyDetection  bool
		sourceSamplerSettings *config.SourceAdaptiveSamplingOptions
		sourceNoisyDetection  *bool
		want                  samplerMode
	}{
		{
			name:                 "disabled when both features disabled",
			globalSamplerEnabled: false,
			globalNoisyDetection: false,
			want:                 samplerDisabled,
		},
		{
			name:                 "adaptive sampling wins when both globals enabled",
			globalSamplerEnabled: true,
			globalNoisyDetection: true,
			want:                 samplerAdaptiveSampling,
		},
		{
			name:                 "noisy detection runs when sampler disabled",
			globalSamplerEnabled: false,
			globalNoisyDetection: true,
			want:                 samplerNoisyLogDetection,
		},
		{
			name:                 "source adaptive sampling wins over source noisy detection",
			globalSamplerEnabled: false,
			sourceSamplerSettings: &config.SourceAdaptiveSamplingOptions{
				Enabled: &enabledTrue,
			},
			sourceNoisyDetection: &enabledTrue,
			want:                 samplerAdaptiveSampling,
		},
		{
			name:                 "source adaptive disable allows source noisy detection",
			globalSamplerEnabled: true,
			sourceSamplerSettings: &config.SourceAdaptiveSamplingOptions{
				Enabled: &enabledFalse,
			},
			sourceNoisyDetection: &enabledTrue,
			want:                 samplerNoisyLogDetection,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockConfig.Set("logs_config.experimental_adaptive_sampling.enabled", tt.globalSamplerEnabled, pkgconfigmodel.SourceAgentRuntime)
			mockConfig.Set("logs_config.experimental_noisy_log_detection", tt.globalNoisyDetection, pkgconfigmodel.SourceAgentRuntime)
			got := resolveSamplerMode(tt.sourceSamplerSettings, tt.sourceNoisyDetection, nil)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSmartSeverityProfileDiscrepancies(t *testing.T) {
	profiles := func(low, medium, high preprocessor.SamplerProfile) [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile {
		return [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile{
			severityeventsdef.SeverityLow:    low,
			severityeventsdef.SeverityMedium: medium,
			severityeventsdef.SeverityHigh:   high,
		}
	}

	for _, tc := range []struct {
		name     string
		profiles [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile
		want     string
	}{
		{
			name:     "valid profiles",
			profiles: profiles(preprocessor.SamplerProfile{RateLimit: 1, BurstSize: 1}, preprocessor.SamplerProfile{RateLimit: 2, BurstSize: 2}, preprocessor.SamplerProfile{RateLimit: 3, BurstSize: 3, PassThrough: true}),
		},
		{
			name:     "rate limit regression",
			profiles: profiles(preprocessor.SamplerProfile{RateLimit: 2}, preprocessor.SamplerProfile{RateLimit: 1}, preprocessor.SamplerProfile{RateLimit: 3}),
			want:     "rate limits",
		},
		{
			name:     "burst size regression",
			profiles: profiles(preprocessor.SamplerProfile{BurstSize: 2}, preprocessor.SamplerProfile{BurstSize: 3}, preprocessor.SamplerProfile{BurstSize: 1}),
			want:     "burst sizes",
		},
		{
			name:     "pass through regression",
			profiles: profiles(preprocessor.SamplerProfile{}, preprocessor.SamplerProfile{PassThrough: true}, preprocessor.SamplerProfile{}),
			want:     "pass_through",
		},
		{
			name:     "pass through makes rate and burst unlimited",
			profiles: profiles(preprocessor.SamplerProfile{RateLimit: 10, BurstSize: 10}, preprocessor.SamplerProfile{RateLimit: 1, BurstSize: 1, PassThrough: true}, preprocessor.SamplerProfile{RateLimit: 1, BurstSize: 1, PassThrough: true}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			discrepancies := smartSeverityProfileDiscrepancies(tc.profiles)
			if tc.want == "" {
				assert.Empty(t, discrepancies)
				return
			}
			assert.Contains(t, strings.Join(discrepancies, "\n"), tc.want)
		})
	}
}

func TestSmartSeverityProfileWarningRegistry(t *testing.T) {
	profiles := func(low, medium, high preprocessor.SamplerProfile) [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile {
		return [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile{
			severityeventsdef.SeverityLow:    low,
			severityeventsdef.SeverityMedium: medium,
			severityeventsdef.SeverityHigh:   high,
		}
	}

	registry := newSmartSeverityProfileWarningRegistry()
	global := profiles(
		preprocessor.SamplerProfile{RateLimit: 2, BurstSize: 2},
		preprocessor.SamplerProfile{RateLimit: 1, BurstSize: 3},
		preprocessor.SamplerProfile{RateLimit: 3, BurstSize: 4},
	)
	var warnings []string
	registry.warnGlobal(global, func(discrepancy string) { warnings = append(warnings, discrepancy) })
	registry.warnGlobal(global, func(discrepancy string) { warnings = append(warnings, discrepancy) })
	assert.Len(t, warnings, 1, "global discrepancies should be reported once")

	globalSourceDiscrepancy := sourceSmartSeverityProfileDiscrepancies(global)
	require.Len(t, globalSourceDiscrepancy, 1)
	assert.False(t, registry.markSourceProfile(global), "the global low-to-medium discrepancy should not be repeated for a source")

	burstOnly := profiles(
		preprocessor.SamplerProfile{RateLimit: 1, BurstSize: 4},
		preprocessor.SamplerProfile{RateLimit: 2, BurstSize: 2},
		preprocessor.SamplerProfile{RateLimit: 3, BurstSize: 3},
	)
	burstDiscrepancy := sourceSmartSeverityProfileDiscrepancies(burstOnly)
	require.Len(t, burstDiscrepancy, 1)
	assert.True(t, registry.markSourceProfile(burstOnly), "a distinct source profile should be reported")
	assert.False(t, registry.markSourceProfile(burstOnly), "an identical source profile should be deduplicated")

	passThrough := profiles(
		preprocessor.SamplerProfile{RateLimit: 10, BurstSize: 10},
		preprocessor.SamplerProfile{RateLimit: 1, BurstSize: 1, PassThrough: true},
		preprocessor.SamplerProfile{RateLimit: 1, BurstSize: 1, PassThrough: true},
	)
	assert.Empty(t, sourceSmartSeverityProfileDiscrepancies(passThrough))
}

func TestAdaptiveSamplingSourceDetails(t *testing.T) {
	assert.Equal(t,
		`log source "redis", integration config "/etc/datadog-agent/conf.d/redisdb.d/conf.yaml" (index 2)`,
		adaptiveSamplingSourceDetails(sources.NewLogSource("redis", &config.LogsConfig{
			IntegrationSource:      "/etc/datadog-agent/conf.d/redisdb.d/conf.yaml",
			IntegrationSourceIndex: 2,
		})),
	)
	assert.Equal(t,
		`log source "container", type "docker"`,
		adaptiveSamplingSourceDetails(sources.NewLogSource("container", &config.LogsConfig{Type: "docker"})),
	)
}

func TestResolveAdaptiveSamplerConfig(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.Set("logs_config.experimental_adaptive_sampling.max_patterns", 100, pkgconfigmodel.SourceAgentRuntime)
	mockConfig.Set("logs_config.experimental_adaptive_sampling.rate_limit", 2.5, pkgconfigmodel.SourceAgentRuntime)
	mockConfig.Set("logs_config.experimental_adaptive_sampling.burst_size", 50.0, pkgconfigmodel.SourceAgentRuntime)
	mockConfig.Set("logs_config.experimental_adaptive_sampling.match_threshold", 0.8, pkgconfigmodel.SourceAgentRuntime)
	mockConfig.Set("logs_config.experimental_adaptive_sampling.protect_important_logs", true, pkgconfigmodel.SourceAgentRuntime)
	mockConfig.Set("logs_config.experimental_adaptive_sampling.tag_pattern_hash", false, pkgconfigmodel.SourceAgentRuntime)

	t.Run("falls back to global config", func(t *testing.T) {
		got := resolveAdaptiveSamplerConfig(nil, preprocessor.NewTokenizer(0))
		assert.Equal(t, 100, got.MaxPatterns)
		assert.Equal(t, 2.5, got.RateLimit)
		assert.Equal(t, 50.0, got.BurstSize)
		assert.Equal(t, 0.8, got.MatchThreshold)
		assert.True(t, got.ProtectImportantLogs)
		assert.False(t, got.DetectionOnly)
		assert.False(t, got.TagPatternHash)
	})

	t.Run("source overrides global config", func(t *testing.T) {
		maxPatterns := 200
		rateLimit := 3.5
		burstSize := 75.0
		matchThreshold := 0.65
		protectImportantLogs := false
		tagPatternHash := true

		got := resolveAdaptiveSamplerConfig(&config.SourceAdaptiveSamplingOptions{
			MaxPatterns:          &maxPatterns,
			RateLimit:            &rateLimit,
			BurstSize:            &burstSize,
			MatchThreshold:       &matchThreshold,
			ProtectImportantLogs: &protectImportantLogs,
			TagPatternHash:       &tagPatternHash,
		}, preprocessor.NewTokenizer(0))

		assert.Equal(t, 200, got.MaxPatterns)
		assert.Equal(t, 3.5, got.RateLimit)
		assert.Equal(t, 75.0, got.BurstSize)
		assert.Equal(t, 0.65, got.MatchThreshold)
		assert.False(t, got.ProtectImportantLogs)
		assert.False(t, got.DetectionOnly)
		assert.True(t, got.TagPatternHash)
	})

	t.Run("source partial override preserves global values", func(t *testing.T) {
		rateLimit := 9.5

		got := resolveAdaptiveSamplerConfig(&config.SourceAdaptiveSamplingOptions{
			RateLimit: &rateLimit,
		}, preprocessor.NewTokenizer(0))

		assert.Equal(t, 100, got.MaxPatterns)
		assert.Equal(t, 9.5, got.RateLimit)
		assert.Equal(t, 50.0, got.BurstSize)
		assert.Equal(t, 0.8, got.MatchThreshold)
		assert.True(t, got.ProtectImportantLogs)
		assert.False(t, got.DetectionOnly)
		assert.False(t, got.TagPatternHash)
	})

	t.Run("source filters are resolved", func(t *testing.T) {
		got := resolveAdaptiveSamplerConfig(&config.SourceAdaptiveSamplingOptions{
			Include: []*config.AdaptiveSamplingRule{
				{Regex: "foo.*bar"},
				{Sample: "my 123 fun log sample"},
			},
			Exclude: []*config.AdaptiveSamplingRule{
				{Regex: "baz.*qux"},
				{Sample: "my 456 bad log sample"},
			},
		}, preprocessor.NewTokenizer(0))

		assert.True(t, got.IncludeConfigured)
		require.Len(t, got.Include, 2)
		require.NotNil(t, got.Include[0].Regex)
		assert.Equal(t, "foo.*bar", got.Include[0].Regex.String())
		assert.NotEmpty(t, got.Include[1].SampleTokens)
		require.Len(t, got.Exclude, 2)
		require.NotNil(t, got.Exclude[0].Regex)
		assert.Equal(t, "baz.*qux", got.Exclude[0].Regex.String())
		assert.NotEmpty(t, got.Exclude[1].SampleTokens)
	})

	t.Run("global filters are resolved", func(t *testing.T) {
		mockConfig.Set("logs_config.experimental_adaptive_sampling.include", []map[string]interface{}{
			{"regex": "foo.*bar"},
		}, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.exclude", []map[string]interface{}{
			{"sample": "my 456 bad log sample"},
		}, pkgconfigmodel.SourceAgentRuntime)

		got := resolveAdaptiveSamplerConfig(nil, preprocessor.NewTokenizer(0))

		assert.True(t, got.IncludeConfigured)
		require.Len(t, got.Include, 1)
		require.NotNil(t, got.Include[0].Regex)
		assert.Equal(t, "foo.*bar", got.Include[0].Regex.String())
		require.Len(t, got.Exclude, 1)
		assert.NotEmpty(t, got.Exclude[0].SampleTokens)
	})

	t.Run("source filters override global filters", func(t *testing.T) {
		got := resolveAdaptiveSamplerConfig(&config.SourceAdaptiveSamplingOptions{
			Include: []*config.AdaptiveSamplingRule{
				{Regex: "source.*only"},
			},
			Exclude: []*config.AdaptiveSamplingRule{},
		}, preprocessor.NewTokenizer(0))

		assert.True(t, got.IncludeConfigured)
		require.Len(t, got.Include, 1)
		require.NotNil(t, got.Include[0].Regex)
		assert.Equal(t, "source.*only", got.Include[0].Regex.String())
		assert.Empty(t, got.Exclude)
	})

	t.Run("noisy log detection config forces detection-only mode", func(t *testing.T) {
		got := resolveNoisyLogDetectionConfig(nil, preprocessor.NewTokenizer(0))

		assert.Equal(t, 100, got.MaxPatterns)
		assert.Equal(t, 2.5, got.RateLimit)
		assert.Equal(t, 50.0, got.BurstSize)
		assert.Equal(t, 0.8, got.MatchThreshold)
		assert.True(t, got.DetectionOnly)
	})

	t.Run("smart severity profiles enabled: unconfigured medium/high fall back to the base (low) values", func(t *testing.T) {
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", true, pkgconfigmodel.SourceAgentRuntime)
		defer mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", false, pkgconfigmodel.SourceAgentRuntime)

		got := resolveAdaptiveSamplerConfig(nil, preprocessor.NewTokenizer(0))

		assert.True(t, got.SmartSeverityProfilesEnabled)
		low := preprocessor.SamplerProfile{RateLimit: got.RateLimit, BurstSize: got.BurstSize}
		assert.Equal(t, low, got.Profiles[severityeventsdef.SeverityLow])
		assert.Equal(t, low, got.Profiles[severityeventsdef.SeverityMedium])
		assert.Equal(t, low, got.Profiles[severityeventsdef.SeverityHigh])
	})

	// Must run before any subtest that Sets (and later resets) medium.burst_size:
	// mockConfig has no true "unset", so a prior Set — even one whose deferred
	// cleanup restores the default value — permanently marks the key as
	// configured for every subtest that follows.
	t.Run("smart severity profiles enabled: high cascades a partially-configured medium field-by-field", func(t *testing.T) {
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", true, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.rate_limit", 5.0, pkgconfigmodel.SourceAgentRuntime)
		defer func() {
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", false, pkgconfigmodel.SourceAgentRuntime)
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.rate_limit", 1.0, pkgconfigmodel.SourceAgentRuntime)
		}()

		got := resolveAdaptiveSamplerConfig(nil, preprocessor.NewTokenizer(0))

		want := preprocessor.SamplerProfile{RateLimit: 5.0, BurstSize: got.BurstSize}
		assert.Equal(t, want, got.Profiles[severityeventsdef.SeverityMedium])
		assert.Equal(t, want, got.Profiles[severityeventsdef.SeverityHigh], "high's unconfigured rate_limit must cascade from medium, not revert to low, so high is never less permissive than medium")
	})

	t.Run("smart severity profiles enabled: unset high falls back to configured medium", func(t *testing.T) {
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", true, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.pass_through", true, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.rate_limit", 5.0, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.burst_size", 200.0, pkgconfigmodel.SourceAgentRuntime)
		defer func() {
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", false, pkgconfigmodel.SourceAgentRuntime)
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.pass_through", false, pkgconfigmodel.SourceAgentRuntime)
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.rate_limit", 1.0, pkgconfigmodel.SourceAgentRuntime)
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.burst_size", 1000.0, pkgconfigmodel.SourceAgentRuntime)
		}()

		got := resolveAdaptiveSamplerConfig(nil, preprocessor.NewTokenizer(0))

		assert.Equal(t, preprocessor.SamplerProfile{RateLimit: 5.0, BurstSize: 200.0, PassThrough: true}, got.Profiles[severityeventsdef.SeverityMedium])
		assert.Equal(t, got.Profiles[severityeventsdef.SeverityMedium], got.Profiles[severityeventsdef.SeverityHigh], "high must fall back to medium's full profile, including PassThrough")
	})

	t.Run("smart severity profiles enabled: explicit medium/high overrides win", func(t *testing.T) {
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", true, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.pass_through", true, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.rate_limit", 5.0, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.burst_size", 200.0, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.pass_through", true, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.rate_limit", 20.0, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.burst_size", 500.0, pkgconfigmodel.SourceAgentRuntime)
		defer func() {
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", false, pkgconfigmodel.SourceAgentRuntime)
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.pass_through", false, pkgconfigmodel.SourceAgentRuntime)
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.rate_limit", 1.0, pkgconfigmodel.SourceAgentRuntime)
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.burst_size", 1000.0, pkgconfigmodel.SourceAgentRuntime)
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.pass_through", false, pkgconfigmodel.SourceAgentRuntime)
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.rate_limit", 1.0, pkgconfigmodel.SourceAgentRuntime)
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.burst_size", 1000.0, pkgconfigmodel.SourceAgentRuntime)
		}()

		got := resolveAdaptiveSamplerConfig(nil, preprocessor.NewTokenizer(0))

		assert.Equal(t, preprocessor.SamplerProfile{RateLimit: 2.5, BurstSize: 50.0}, got.Profiles[severityeventsdef.SeverityLow])
		assert.Equal(t, preprocessor.SamplerProfile{RateLimit: 5.0, BurstSize: 200.0, PassThrough: true}, got.Profiles[severityeventsdef.SeverityMedium])
		assert.Equal(t, preprocessor.SamplerProfile{RateLimit: 20.0, BurstSize: 500.0, PassThrough: true}, got.Profiles[severityeventsdef.SeverityHigh])
	})

	t.Run("smart severity profiles enabled: a non-positive configured burst size is clamped to 1", func(t *testing.T) {
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", true, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.burst_size", 0.0, pkgconfigmodel.SourceAgentRuntime)
		defer func() {
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", false, pkgconfigmodel.SourceAgentRuntime)
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.burst_size", 1000.0, pkgconfigmodel.SourceAgentRuntime)
		}()

		got := resolveAdaptiveSamplerConfig(nil, preprocessor.NewTokenizer(0))

		assert.Equal(t, preprocessor.SamplerProfile{RateLimit: 1.0, BurstSize: 1.0}, got.Profiles[severityeventsdef.SeverityHigh])
	})

	t.Run("smart severity profiles enabled: a negative configured burst size is clamped to 1", func(t *testing.T) {
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", true, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.burst_size", -50.0, pkgconfigmodel.SourceAgentRuntime)
		defer func() {
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", false, pkgconfigmodel.SourceAgentRuntime)
			mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.burst_size", 1000.0, pkgconfigmodel.SourceAgentRuntime)
		}()

		got := resolveAdaptiveSamplerConfig(nil, preprocessor.NewTokenizer(0))

		assert.Equal(t, preprocessor.SamplerProfile{RateLimit: 1.0, BurstSize: 1.0}, got.Profiles[severityeventsdef.SeverityHigh])
	})

	t.Run("smart severity profiles: source enabled=false opts out when global is enabled", func(t *testing.T) {
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", true, pkgconfigmodel.SourceAgentRuntime)
		defer mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", false, pkgconfigmodel.SourceAgentRuntime)

		sourceEnabled := false
		got := resolveAdaptiveSamplerConfig(&config.SourceAdaptiveSamplingOptions{
			SmartSeverityProfiles: &config.SourceSmartSeverityProfilesOptions{
				Enabled: &sourceEnabled,
			},
		}, preprocessor.NewTokenizer(0))

		assert.False(t, got.SmartSeverityProfilesEnabled)
		assert.Nil(t, got.SeverityProvider)
	})

	t.Run("smart severity profiles: source enabled=true is ignored when global is disabled", func(t *testing.T) {
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", false, pkgconfigmodel.SourceAgentRuntime)

		sourceEnabled := true
		got := resolveAdaptiveSamplerConfig(&config.SourceAdaptiveSamplingOptions{
			SmartSeverityProfiles: &config.SourceSmartSeverityProfilesOptions{
				Enabled: &sourceEnabled,
			},
		}, preprocessor.NewTokenizer(0))

		assert.False(t, got.SmartSeverityProfilesEnabled)
		assert.Nil(t, got.SeverityProvider)
	})

	t.Run("smart severity profiles: field-level source overrides merge and cascade", func(t *testing.T) {
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", true, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.rate_limit", 5.0, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.burst_size", 200.0, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.UnsetForSource("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.rate_limit", pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.burst_size", 500.0, pkgconfigmodel.SourceAgentRuntime)
		defer func() {
			mockConfig.UnsetForSource("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", pkgconfigmodel.SourceAgentRuntime)
			mockConfig.UnsetForSource("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.rate_limit", pkgconfigmodel.SourceAgentRuntime)
			mockConfig.UnsetForSource("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.burst_size", pkgconfigmodel.SourceAgentRuntime)
			mockConfig.UnsetForSource("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.burst_size", pkgconfigmodel.SourceAgentRuntime)
		}()

		lowRate := 2.0
		medRate := 10.0
		highPassThrough := true
		got := resolveAdaptiveSamplerConfig(&config.SourceAdaptiveSamplingOptions{
			RateLimit: &lowRate,
			SmartSeverityProfiles: &config.SourceSmartSeverityProfilesOptions{
				Medium: &config.SourceSmartSeverityProfileOptions{
					RateLimit: &medRate,
				},
				High: &config.SourceSmartSeverityProfileOptions{
					PassThrough: &highPassThrough,
				},
			},
		}, preprocessor.NewTokenizer(0))

		assert.True(t, got.SmartSeverityProfilesEnabled)
		assert.NotNil(t, got.SeverityProvider)
		assert.Equal(t, preprocessor.SamplerProfile{RateLimit: 2.0, BurstSize: 50.0}, got.Profiles[severityeventsdef.SeverityLow])
		assert.Equal(t, preprocessor.SamplerProfile{RateLimit: 10.0, BurstSize: 200.0}, got.Profiles[severityeventsdef.SeverityMedium])
		assert.Equal(t, preprocessor.SamplerProfile{RateLimit: 10.0, BurstSize: 500.0, PassThrough: true}, got.Profiles[severityeventsdef.SeverityHigh])
	})

	t.Run("smart severity profiles: non-positive source burst sizes are clamped to 1", func(t *testing.T) {
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", true, pkgconfigmodel.SourceAgentRuntime)
		defer mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", false, pkgconfigmodel.SourceAgentRuntime)

		medBurst := 0.0
		highBurst := -10.0
		got := resolveAdaptiveSamplerConfig(&config.SourceAdaptiveSamplingOptions{
			SmartSeverityProfiles: &config.SourceSmartSeverityProfilesOptions{
				Medium: &config.SourceSmartSeverityProfileOptions{BurstSize: &medBurst},
				High:   &config.SourceSmartSeverityProfileOptions{BurstSize: &highBurst},
			},
		}, preprocessor.NewTokenizer(0))

		assert.Equal(t, 1.0, got.Profiles[severityeventsdef.SeverityMedium].BurstSize)
		assert.Equal(t, 1.0, got.Profiles[severityeventsdef.SeverityHigh].BurstSize)
	})
}

func TestSourceSmartSeverityProfileDiscrepancies(t *testing.T) {
	low := preprocessor.SamplerProfile{RateLimit: 1, BurstSize: 10}
	cases := []struct {
		name     string
		profiles [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile
		wantLen  int
	}{
		{
			name: "medium rate_limit > high rate_limit",
			profiles: [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile{
				severityeventsdef.SeverityLow:    low,
				severityeventsdef.SeverityMedium: {RateLimit: 20, BurstSize: 20},
				severityeventsdef.SeverityHigh:   {RateLimit: 10, BurstSize: 30},
			},
			wantLen: 1,
		},
		{
			name: "medium burst_size > high burst_size",
			profiles: [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile{
				severityeventsdef.SeverityLow:    low,
				severityeventsdef.SeverityMedium: {RateLimit: 5, BurstSize: 100},
				severityeventsdef.SeverityHigh:   {RateLimit: 10, BurstSize: 50},
			},
			wantLen: 1,
		},
		{
			name: "medium pass_through without high pass_through",
			profiles: [severityeventsdef.NumSeverityLevels]preprocessor.SamplerProfile{
				severityeventsdef.SeverityLow:    low,
				severityeventsdef.SeverityMedium: {RateLimit: 5, BurstSize: 20, PassThrough: true},
				severityeventsdef.SeverityHigh:   {RateLimit: 10, BurstSize: 30, PassThrough: false},
			},
			wantLen: 3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			discrepancies := sourceFullSmartSeverityProfileDiscrepancies(tc.profiles)
			assert.Len(t, discrepancies, tc.wantLen)
			for _, d := range discrepancies {
				assert.NotContains(t, d, "logs_config.experimental_adaptive_sampling")
			}
		})
	}
}

func TestDecoderWithDockerJSONPartialLineMarksOversizedLogicalLineTruncated(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.Set("logs_config.max_message_size_bytes", 1000, pkgconfigmodel.SourceAgentRuntime)
	mockConfig.Set("logs_config.tag_truncated_logs", true, pkgconfigmodel.SourceAgentRuntime)

	source := sources.NewLogSource("", &config.LogsConfig{})
	d := InitializeDecoderForTest(source, dockerfile.New())
	d.Start()
	defer d.Stop()

	part1 := strings.Repeat("a", 600)
	part2 := strings.Repeat("b", 600)

	line1 := []byte(fmt.Sprintf(`{"log":"%s","stream":"stdout","time":"2019-06-06T16:35:55.930852911Z"}`+"\n", part1))
	line2 := []byte(fmt.Sprintf(`{"log":"%s\n","stream":"stdout","time":"2019-06-06T16:35:55.930852912Z"}`+"\n", part2))

	d.InputChan() <- NewInput(line1)
	d.InputChan() <- NewInput(line2)

	output := <-d.OutputChan()
	assert.Equal(t, part1+part2+string(message.TruncatedFlag), string(output.GetContent()))
	assert.True(t, output.ParsingExtra.IsTruncated)
	assert.Contains(t, output.ParsingExtra.Tags, message.TruncatedReasonTag("single_line"))
	assert.Equal(t, len(line1)+len(line2), output.RawDataLen)
}

// TestDecoderKubernetesGoStackTraceAggregatesBlankLine is a regression test for
// blank lines being silently dropped on the partial-line parser path used by
// container/CRI log sources (Kubernetes, Docker JSON file). The Go stack trace
// aggregator relies on the blank line that separates a panic header from its
// goroutine block; when the MultiLineParser dropped that blank line the parser
// state machine could not transition and abandoned aggregation, emitting the
// crash as many individual lines instead of one combined message.
func TestDecoderKubernetesGoStackTraceAggregatesBlankLine(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.Set("logs_config.auto_multi_line_detection", true, pkgconfigmodel.SourceAgentRuntime)
	mockConfig.Set("logs_config.auto_multi_line.stack_trace_parsers", []string{"go"}, pkgconfigmodel.SourceAgentRuntime)
	mockConfig.Set("logs_config.tag_multi_line_logs", true, pkgconfigmodel.SourceAgentRuntime)

	source := sources.NewLogSource("", &config.LogsConfig{})
	d := InitializeDecoderForTest(source, kubernetes.New())
	d.Start()

	// A Go panic exactly as a container runtime would emit it in CRI format:
	// '<timestamp> <stream> <flag> <content>'. Note the blank line (empty
	// content) between the panic header and the goroutine block.
	criLine := func(content string) string {
		return "2024-01-01T00:00:00.000000000Z stderr F " + content + "\n"
	}
	panicLines := []string{
		"panic: something went wrong",
		"",
		"goroutine 1 [running]:",
		"main.plainPanic(...)",
		"\t/path/main.go:81",
		"main.main()",
		"\t/path/main.go:46 +0x5b4",
	}
	var input []byte
	for _, l := range panicLines {
		input = append(input, []byte(criLine(l))...)
	}
	d.InputChan() <- NewInput(input)

	// Closing the input flushes the stack trace aggregator, emitting the
	// combined crash as a single message.
	d.Stop()

	var outputs []*message.Message
	for output := range d.OutputChan() {
		outputs = append(outputs, output)
	}

	require.Len(t, outputs, 1, "expected the whole Go panic to aggregate into a single message")
	combined := outputs[0]
	assert.True(t, combined.ParsingExtra.IsMultiLine, "expected the combined crash to be tagged multi-line")
	assert.Contains(t, combined.ParsingExtra.Tags, message.MultiLineSourceTag("go_stack"))
	content := string(combined.GetContent())
	assert.Contains(t, content, "panic: something went wrong")
	assert.Contains(t, content, "goroutine 1 [running]:")
	assert.Contains(t, content, "main.main()")
}

// TestDecoderGoStackTraceDisabledWithEmptyParsers confirms that even with auto
// multi-line detection enabled, an empty logs_config.auto_multi_line.stack_trace_parsers
// override disables Go stack trace aggregation: the same panic that combines into
// a single go_stack-tagged message in TestDecoderKubernetesGoStackTraceAggregatesBlankLine
// is instead emitted line-by-line, with no message carrying the go_stack tag.
func TestDecoderGoStackTraceDisabledWithEmptyParsers(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.Set("logs_config.auto_multi_line_detection", true, pkgconfigmodel.SourceAgentRuntime)
	// Empty override: no stack trace parsers -> feature disabled.
	mockConfig.Set("logs_config.auto_multi_line.stack_trace_parsers", []string{}, pkgconfigmodel.SourceAgentRuntime)
	mockConfig.Set("logs_config.tag_multi_line_logs", true, pkgconfigmodel.SourceAgentRuntime)

	source := sources.NewLogSource("", &config.LogsConfig{})
	d := InitializeDecoderForTest(source, kubernetes.New())
	d.Start()

	criLine := func(content string) string {
		return "2024-01-01T00:00:00.000000000Z stderr F " + content + "\n"
	}
	panicLines := []string{
		"panic: something went wrong",
		"",
		"goroutine 1 [running]:",
		"main.plainPanic(...)",
		"\t/path/main.go:81",
		"main.main()",
		"\t/path/main.go:46 +0x5b4",
	}
	var input []byte
	for _, l := range panicLines {
		input = append(input, []byte(criLine(l))...)
	}
	d.InputChan() <- NewInput(input)

	d.Stop()

	var outputs []*message.Message
	for output := range d.OutputChan() {
		outputs = append(outputs, output)
	}

	// With the feature disabled the panic is NOT combined: it comes through as
	// multiple individual messages, and none of them carry the go_stack tag.
	require.Greater(t, len(outputs), 1, "expected the panic to NOT be aggregated into a single message")
	for _, out := range outputs {
		assert.NotContains(t, out.ParsingExtra.Tags, message.MultiLineSourceTag("go_stack"),
			"no message should be tagged go_stack when stack_trace_parsers is empty")
	}
	// The panic header line is still present in the (un-aggregated) output.
	var sawPanicHeader bool
	for _, out := range outputs {
		if string(out.GetContent()) == "panic: something went wrong" {
			sawPanicHeader = true
		}
	}
	assert.True(t, sawPanicHeader, "expected the panic header to be emitted as its own message")
}

// TestGoStackTraceParsersEmptyListFromYAML confirms that the exact YAML string
// "[]" for logs_config.auto_multi_line.stack_trace_parsers overrides the ["go"]
// default with an empty slice (rather than being ignored and falling back to the
// default), which is what disables Go stack trace aggregation.
func TestGoStackTraceParsersEmptyListFromYAML(t *testing.T) {
	// Sanity check: with the key absent, the default is ["go"].
	defaultCfg := configmock.NewFromYAML(t, "logs_config:\n  auto_multi_line_detection: true\n")
	require.Equal(t, []string{"go"},
		defaultCfg.GetStringSlice("logs_config.auto_multi_line.stack_trace_parsers"),
		"expected the built-in default to be [\"go\"] when the key is not set")

	// The exact string "[]" in YAML must parse to an empty slice, overriding the default.
	yaml := "logs_config:\n" +
		"  auto_multi_line_detection: true\n" +
		"  auto_multi_line:\n" +
		"    stack_trace_parsers: []\n"
	cfg := configmock.NewFromYAML(t, yaml)
	got := cfg.GetStringSlice("logs_config.auto_multi_line.stack_trace_parsers")
	assert.Empty(t, got, "expected YAML \"[]\" to produce an empty slice, got %#v", got)

	// End-to-end: an empty slice yields the no-op aggregator (feature disabled).
	agg := preprocessor.NewStackTraceAggregatorFromNames(got, 1000, true)
	assert.True(t, agg.IsEmpty())
	out := agg.Process(message.NewMessage([]byte("panic: boom"), nil, "", 0))
	require.Len(t, out, 1, "no-op aggregator should pass the panic through unchanged")
	assert.NotContains(t, out[0].ParsingExtra.Tags, message.MultiLineSourceTag("go_stack"))
}

// TestGoStackTraceParsersFromEnvVar confirms that
// DD_LOGS_CONFIG_AUTO_MULTI_LINE_STACK_TRACE_PARSERS is the correct environment
// variable binding for logs_config.auto_multi_line.stack_trace_parsers, and that
// list values are provided space-separated.
func TestGoStackTraceParsersFromEnvVar(t *testing.T) {
	const key = "logs_config.auto_multi_line.stack_trace_parsers"

	// Multiple values: space-separated, as the agent parses env string slices.
	t.Setenv("DD_LOGS_CONFIG_AUTO_MULTI_LINE_STACK_TRACE_PARSERS", "go java")
	cfg := configmock.New(t)
	assert.Equal(t, []string{"go", "java"}, cfg.GetStringSlice(key),
		"env var should override the default and parse as a space-separated list")

	// Single value.
	t.Setenv("DD_LOGS_CONFIG_AUTO_MULTI_LINE_STACK_TRACE_PARSERS", "go")
	cfg = configmock.New(t)
	assert.Equal(t, []string{"go"}, cfg.GetStringSlice(key))
}

// TestGoStackTraceParsersDisableViaEnvVar probes which env var VALUE actually
// disables the feature, documenting the empty-string gotcha.
func TestGoStackTraceParsersDisableViaEnvVar(t *testing.T) {
	const key = "logs_config.auto_multi_line.stack_trace_parsers"
	const envName = "DD_LOGS_CONFIG_AUTO_MULTI_LINE_STACK_TRACE_PARSERS"

	// A real (enabled) aggregator buffers a "panic:" start line and emits
	// nothing yet; the no-op (disabled) aggregator passes it straight through.
	disabled := func(cfg pkgconfigmodel.Reader) bool {
		agg := preprocessor.NewStackTraceAggregatorFromNames(
			cfg.GetStringSlice(key), 1000, true)
		out := agg.Process(message.NewMessage([]byte("panic: boom"), nil, "", 0))
		return len(out) == 1 && agg.IsEmpty()
	}

	// Gotcha: an empty-string env var is treated as unset and falls back to the
	// ["go"] default, so it does NOT disable the feature.
	t.Run("empty string falls back to default", func(t *testing.T) {
		t.Setenv(envName, "")
		cfg := configmock.New(t)
		assert.Equal(t, []string{"go"}, cfg.GetStringSlice(key))
		assert.False(t, disabled(cfg), "empty-string env falls back to default, not disabled")
	})

	// To disable via env, provide a non-empty value with no known parser names.
	// Unknown names are skipped, leaving zero parsers -> the no-op aggregator.
	t.Run("sentinel value disables", func(t *testing.T) {
		t.Setenv(envName, "none")
		cfg := configmock.New(t)
		assert.Equal(t, []string{"none"}, cfg.GetStringSlice(key))
		assert.True(t, disabled(cfg), "an unknown parser name resolves to no parsers -> disabled")
	})

	// The literal string "[]" is recognized as JSON-style empty-list syntax and
	// parsed to an empty slice, cleanly disabling the feature (no unknown-parser
	// warning), unlike an empty string which falls back to the default.
	t.Run("literal brackets string", func(t *testing.T) {
		t.Setenv(envName, "[]")
		cfg := configmock.New(t)
		assert.Empty(t, cfg.GetStringSlice(key), "\"[]\" should parse to an empty slice")
		assert.True(t, disabled(cfg), "\"[]\" -> empty slice -> disabled")
	})

	t.Run("known value stays enabled", func(t *testing.T) {
		t.Setenv(envName, "go")
		cfg := configmock.New(t)
		assert.False(t, disabled(cfg), "'go' should keep the feature enabled")
	})
}

// TestDecoderBlankLineNewlineHandling verifies how blank lines emitted on the
// container/CRI partial-line path are represented after the fix: standalone
// blanks vs blanks embedded in an aggregated Go stack trace, and whether a
// trailing blank produces a trailing (escaped) newline.
func TestDecoderBlankLineNewlineHandling(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.Set("logs_config.auto_multi_line_detection", true, pkgconfigmodel.SourceAgentRuntime)
	mockConfig.Set("logs_config.auto_multi_line.stack_trace_parsers", []string{"go"}, pkgconfigmodel.SourceAgentRuntime)
	mockConfig.Set("logs_config.tag_multi_line_logs", true, pkgconfigmodel.SourceAgentRuntime)

	criLine := func(content string) string {
		return "2024-01-01T00:00:00.000000000Z stderr F " + content + "\n"
	}
	run := func(_ *testing.T, lines []string) []*message.Message {
		source := sources.NewLogSource("", &config.LogsConfig{})
		d := InitializeDecoderForTest(source, kubernetes.New())
		d.Start()
		var input []byte
		for _, l := range lines {
			input = append(input, []byte(criLine(l))...)
		}
		d.InputChan() <- NewInput(input)
		d.Stop()
		var outs []*message.Message
		for o := range d.OutputChan() {
			outs = append(outs, o)
		}
		return outs
	}

	// A standalone blank line (not part of any aggregate) becomes its own
	// message with EMPTY content. It is NOT merged into or appended to the
	// neighbouring messages, so no embedded/trailing newline appears in them.
	// Downstream, tailers drop empty messages via HasContent() before the
	// processor, so it never reaches the backend.
	t.Run("standalone blank line yields empty message, not embedded newline", func(t *testing.T) {
		outs := run(t, []string{"hello", "", "world"})
		require.Len(t, outs, 3)
		assert.Equal(t, "hello", string(outs[0].GetContent()))
		assert.Empty(t, outs[1].GetContent(), "blank line is its own empty message")
		assert.False(t, outs[1].GetContent() != nil && len(outs[1].GetContent()) > 0)
		assert.False(t, outs[1].HasContent(), "empty message is dropped by tailers before the processor")
		assert.Equal(t, "world", string(outs[2].GetContent()))
	})

	// A blank line WITHIN an aggregated trace is preserved as an embedded
	// (escaped) newline in the middle of the combined message — never a real
	// newline, and no trailing newline.
	t.Run("blank line inside stack trace is embedded, no trailing newline", func(t *testing.T) {
		outs := run(t, []string{
			"panic: boom",
			"",
			"goroutine 1 [running]:",
			"main.main()",
			"\t/app/main.go:14 +0x2c",
		})
		require.Len(t, outs, 1)
		content := string(outs[0].GetContent())
		assert.Contains(t, content, `\n\n`, "the blank line survives as an embedded escaped newline")
		assert.NotContains(t, content, "\n", "no real newline bytes are embedded")
		assert.False(t, strings.HasSuffix(content, `\n`), "no trailing escaped newline")
	})

	// EDGE CASE: when an aggregated trace ENDS with a blank line, that trailing
	// blank is currently included, producing a trailing escaped "\n" in the
	// combined message. This matches the pre-existing file-source (SingleLineParser)
	// behavior; the fix brings the container path to parity. It is an escaped
	// "\n", never a real newline.
	t.Run("trailing blank line produces a trailing escaped newline", func(t *testing.T) {
		outs := run(t, []string{
			"panic: boom",
			"",
			"goroutine 1 [running]:",
			"main.main()",
			"\t/app/main.go:14 +0x2c",
			"",
		})
		require.Len(t, outs, 1)
		content := string(outs[0].GetContent())
		assert.True(t, strings.HasSuffix(content, `\n`), "trailing blank is kept as an escaped newline")
		assert.NotContains(t, content, "\n", "still no real newline bytes")
	})
}

// TestDecoderAutoMultilineTimestampBlankLine exercises the DEFAULT auto-multiline
// path (timestamp-based combiningAggregator, NOT the stack trace aggregator) to
// observe how blank lines behave there.
func TestDecoderAutoMultilineTimestampBlankLine(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.Set("logs_config.auto_multi_line_detection", true, pkgconfigmodel.SourceAgentRuntime)
	// Isolate the timestamp-based path: no stack trace parsers.
	mockConfig.Set("logs_config.auto_multi_line.stack_trace_parsers", []string{}, pkgconfigmodel.SourceAgentRuntime)
	mockConfig.Set("logs_config.tag_multi_line_logs", true, pkgconfigmodel.SourceAgentRuntime)

	criLine := func(content string) string {
		return "2024-01-01T00:00:00.000000000Z stderr F " + content + "\n"
	}
	run := func(_ *testing.T, lines []string) []*message.Message {
		source := sources.NewLogSource("", &config.LogsConfig{})
		d := InitializeDecoderForTest(source, kubernetes.New())
		d.Start()
		var input []byte
		for _, l := range lines {
			input = append(input, []byte(criLine(l))...)
		}
		d.InputChan() <- NewInput(input)
		d.Stop()
		var outs []*message.Message
		for o := range d.OutputChan() {
			outs = append(outs, o)
		}
		return outs
	}

	// A blank line following a timestamped log has no timestamp, so the timestamp
	// detector leaves it labeled "aggregate": it folds into the preceding group as a
	// trailing escaped newline and flips that log to multi-line. The next timestamped
	// line starts a fresh group. This confirms grouping is driven by timestamp presence,
	// and that the blank line is carried through (not dropped) as an escaped newline.
	t.Run("blank between two timestamped lines folds into the preceding group", func(t *testing.T) {
		outs := run(t, []string{
			"2024-03-28 13:45:30 line one",
			"",
			"2024-03-28 13:45:31 line two",
		})
		require.Len(t, outs, 2)

		first := string(outs[0].GetContent())
		assert.Equal(t, `2024-03-28 13:45:30 line one\n`, first)
		assert.True(t, outs[0].ParsingExtra.IsMultiLine, "the folded-in blank line makes this a multi-line log")
		assert.Contains(t, outs[0].ParsingExtra.Tags, "multiline:auto_multiline")
		assert.NotContains(t, first, "\n", "no real newline bytes, only the escaped sequence")

		second := string(outs[1].GetContent())
		assert.Equal(t, "2024-03-28 13:45:31 line two", second)
		assert.False(t, outs[1].ParsingExtra.IsMultiLine)
	})

	// A blank line in the middle of a timestamp-grouped block becomes an embedded
	// escaped newline (\n\n) rather than splitting the group or being dropped.
	t.Run("blank in middle of a timestamped group is embedded as an escaped newline", func(t *testing.T) {
		outs := run(t, []string{
			"2024-03-28 13:45:30 ERROR boom",
			"    at Foo",
			"",
			"    at Bar",
			"2024-03-28 13:45:31 INFO next",
		})
		require.Len(t, outs, 2)

		grouped := string(outs[0].GetContent())
		assert.Equal(t, `2024-03-28 13:45:30 ERROR boom\n    at Foo\n\n    at Bar`, grouped)
		assert.True(t, outs[0].ParsingExtra.IsMultiLine)
		assert.Contains(t, outs[0].ParsingExtra.Tags, "multiline:auto_multiline")
		assert.NotContains(t, grouped, "\n", "no real newline bytes, only escaped sequences")

		assert.Equal(t, "2024-03-28 13:45:31 INFO next", string(outs[1].GetContent()))
		assert.False(t, outs[1].ParsingExtra.IsMultiLine)
	})
}

func TestBuildSeverityProvider(t *testing.T) {
	t.Cleanup(func() {
		severityprovider.SetSeverityProvider(nil)
		severityprovider.SetScopedSeverityProvider(nil)
	})

	checkout := severityeventsdef.ScopeKeyForService("checkout")
	billing := severityeventsdef.ScopeKeyForService("billing")
	severityprovider.SetScopedSeverityProvider(func(getScope func() severityeventsdef.ScopeKey) (severityeventsdef.SeverityLevel, bool) {
		switch getScope() {
		case checkout:
			return severityeventsdef.SeverityHigh, true
		case billing:
			return severityeventsdef.SeverityMedium, true
		default:
			return severityeventsdef.SeverityLow, true
		}
	})

	nilProvider, _ := buildSmartSeverityCallbacks(nil, nil)
	lvl, ok := nilProvider()
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityLow, lvl)

	emptyLogSource := sources.NewLogSource("empty", &config.LogsConfig{})
	emptyProvider, _ := buildSmartSeverityCallbacks(sources.NewReplaceableSource(emptyLogSource), emptyLogSource)
	lvl, ok = emptyProvider()
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityLow, lvl)

	initial := sources.NewLogSource("app", &config.LogsConfig{Service: "checkout"})
	src := sources.NewReplaceableSource(initial)
	provider, resolver := buildSmartSeverityCallbacks(src, initial)
	lvl, ok = provider()
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityHigh, lvl)

	src.Replace(sources.NewLogSource("app", &config.LogsConfig{Service: "billing"}))
	_, changed := resolver()
	assert.True(t, changed)
	lvl, ok = provider()
	require.True(t, ok)
	assert.Equal(t, severityeventsdef.SeverityMedium, lvl)
}

func TestBuildLineHandlerScopedSeverityIsolation(t *testing.T) {
	t.Cleanup(func() {
		severityprovider.SetSeverityProvider(nil)
		severityprovider.SetScopedSeverityProvider(nil)
	})

	cfg := configmock.New(t)
	cfg.Set("logs_config.experimental_adaptive_sampling.enabled", true, pkgconfigmodel.SourceAgentRuntime)
	cfg.Set("logs_config.experimental_adaptive_sampling.max_patterns", 10, pkgconfigmodel.SourceAgentRuntime)
	cfg.Set("logs_config.experimental_adaptive_sampling.burst_size", 1, pkgconfigmodel.SourceAgentRuntime)
	cfg.Set("logs_config.experimental_adaptive_sampling.rate_limit", 0.001, pkgconfigmodel.SourceAgentRuntime)
	cfg.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", true, pkgconfigmodel.SourceAgentRuntime)
	cfg.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.pass_through", true, pkgconfigmodel.SourceAgentRuntime)

	checkoutKey := severityeventsdef.ScopeKeyForService("checkout")
	elevated := false
	severityprovider.SetScopedSeverityProvider(func(getScope func() severityeventsdef.ScopeKey) (severityeventsdef.SeverityLevel, bool) {
		if elevated && getScope() == checkoutKey {
			return severityeventsdef.SeverityHigh, true
		}
		return severityeventsdef.SeverityLow, true
	})

	checkoutOut := make(chan *message.Message, 20)
	billingOut := make(chan *message.Message, 20)
	checkoutHandler, _ := buildLineHandler(
		sources.NewReplaceableSource(sources.NewLogSource("checkout", &config.LogsConfig{Service: "checkout"})),
		nil, status.NewInfoRegistry(), checkoutOut, &DetectedPattern{}, preprocessor.NewTokenizer(0), 0, 0,
	)
	billingHandler, _ := buildLineHandler(
		sources.NewReplaceableSource(sources.NewLogSource("billing", &config.LogsConfig{Service: "billing"})),
		nil, status.NewInfoRegistry(), billingOut, &DetectedPattern{}, preprocessor.NewTokenizer(0), 0, 0,
	)

	// Burn the initial BurstSize=1 credit for both services under Low severity.
	checkoutHandler.process(NewInput([]byte("checkout request 1")))
	billingHandler.process(NewInput([]byte("billing request 1")))
	require.Len(t, checkoutOut, 1)
	require.Len(t, billingOut, 1)

	// Elevate checkout only: checkout passes through while billing remains rate-limited.
	elevated = true
	checkoutHandler.process(NewInput([]byte("checkout request 2")))
	checkoutHandler.process(NewInput([]byte("checkout request 3")))
	billingHandler.process(NewInput([]byte("billing request 2")))
	billingHandler.process(NewInput([]byte("billing request 3")))

	countMessages := func(ch chan *message.Message) (content, checkpointOnly int) {
		for {
			select {
			case msg := <-ch:
				if msg.HasContent() {
					content++
				} else {
					checkpointOnly++
				}
			default:
				return content, checkpointOnly
			}
		}
	}

	checkoutContent, checkoutCheckpoints := countMessages(checkoutOut)
	billingContent, billingCheckpoints := countMessages(billingOut)
	assert.Equal(t, 3, checkoutContent)
	assert.Equal(t, 0, checkoutCheckpoints)
	assert.Equal(t, 1, billingContent)
	assert.Equal(t, 2, billingCheckpoints)
}

func BenchmarkBuildSeverityProvider(b *testing.B) {
	b.Cleanup(func() {
		severityprovider.SetSeverityProvider(nil)
		severityprovider.SetScopedSeverityProvider(nil)
	})
	severityprovider.SetScopedSeverityProvider(func(_ func() severityeventsdef.ScopeKey) (severityeventsdef.SeverityLevel, bool) {
		return severityeventsdef.SeverityLow, true
	})
	initial := sources.NewLogSource("app", &config.LogsConfig{Service: "checkout"})
	src := sources.NewReplaceableSource(initial)
	provider, _ := buildSmartSeverityCallbacks(src, initial)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _ = provider()
	}
}

func BenchmarkBuildSeverityProviderActive(b *testing.B) {
	b.Cleanup(func() {
		severityprovider.SetSeverityProvider(nil)
		severityprovider.SetScopedSeverityProvider(nil)
	})
	checkout := severityeventsdef.ScopeKeyForService("checkout")
	severityprovider.SetScopedSeverityProvider(func(getScope func() severityeventsdef.ScopeKey) (severityeventsdef.SeverityLevel, bool) {
		if getScope() == checkout {
			return severityeventsdef.SeverityHigh, true
		}
		return severityeventsdef.SeverityLow, true
	})
	initial := sources.NewLogSource("app", &config.LogsConfig{Service: "checkout"})
	src := sources.NewReplaceableSource(initial)
	provider, _ := buildSmartSeverityCallbacks(src, initial)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _ = provider()
	}
}

func TestOptInOnlySmartSeverityProfilesInDecoder(t *testing.T) {
	setup := func(t *testing.T, optInOnly bool) (*[]severityeventsdef.ScopeKey, *[]severityeventsdef.ScopeKey) {
		t.Helper()
		mockConfig := configmock.New(t)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.enabled", true, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", true, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.opt_in_only", optInOnly, pkgconfigmodel.SourceAgentRuntime)
		t.Cleanup(func() {
			mockConfig.UnsetForSource("logs_config.experimental_adaptive_sampling.enabled", pkgconfigmodel.SourceAgentRuntime)
			mockConfig.UnsetForSource("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", pkgconfigmodel.SourceAgentRuntime)
			mockConfig.UnsetForSource("logs_config.experimental_adaptive_sampling.smart_severity_profiles.opt_in_only", pkgconfigmodel.SourceAgentRuntime)
			severityprovider.SetScopeAcquirer(nil)
		})

		var acquired, released []severityeventsdef.ScopeKey
		severityprovider.SetScopeAcquirer(func(key severityeventsdef.ScopeKey) func() {
			acquired = append(acquired, key)
			return func() {
				released = append(released, key)
			}
		})
		return &acquired, &released
	}

	t.Run("opt_in_only leaves unannotated source disabled", func(t *testing.T) {
		acquired, released := setup(t, true)
		got := resolveAdaptiveSamplerConfig(nil, preprocessor.NewTokenizer(0))
		assert.False(t, got.SmartSeverityProfilesEnabled)
		assert.Nil(t, got.SeverityProvider)

		src := sources.NewReplaceableSource(sources.NewLogSource("app", &config.LogsConfig{Service: "checkout"}))
		d := NewDecoderWithFraming(src, kubernetes.New(), framer.UTF8Newline, nil, status.NewInfoRegistry())
		d.Start()
		d.Stop()
		for range d.OutputChan() {
		}
		assert.Empty(t, *acquired)
		assert.Empty(t, *released)
	})

	t.Run("opt_in_only with enabled=true and service acquires and releases on Stop", func(t *testing.T) {
		acquired, released := setup(t, true)
		enabled := true
		src := sources.NewReplaceableSource(sources.NewLogSource("app", &config.LogsConfig{
			Service: "checkout",
			ExperimentalAdaptiveSampling: &config.SourceAdaptiveSamplingOptions{
				SmartSeverityProfiles: &config.SourceSmartSeverityProfilesOptions{Enabled: &enabled},
			},
		}))

		d := NewDecoderWithFraming(src, kubernetes.New(), framer.UTF8Newline, nil, status.NewInfoRegistry())
		wantKey := severityeventsdef.ScopeKeyForService("checkout")
		assert.Empty(t, *acquired)
		assert.Empty(t, *released)

		d.Start()
		assert.Equal(t, []severityeventsdef.ScopeKey{wantKey}, *acquired)
		d.Stop()
		for range d.OutputChan() {
		}
		assert.Equal(t, []severityeventsdef.ScopeKey{wantKey}, *released)
	})

	t.Run("unstarted decoder does not acquire scope", func(t *testing.T) {
		acquired, released := setup(t, true)
		enabled := true
		src := sources.NewReplaceableSource(sources.NewLogSource("app", &config.LogsConfig{
			Service: "checkout",
			ExperimentalAdaptiveSampling: &config.SourceAdaptiveSamplingOptions{
				SmartSeverityProfiles: &config.SourceSmartSeverityProfilesOptions{Enabled: &enabled},
			},
		}))

		_ = NewDecoderWithFraming(src, kubernetes.New(), framer.UTF8Newline, nil, status.NewInfoRegistry())
		assert.Empty(t, *acquired)
		assert.Empty(t, *released)
	})

	t.Run("buildSmartSeverityCallbacks shares snapshot and follows ReplaceSource", func(t *testing.T) {
		initial := sources.NewLogSource("app", &config.LogsConfig{Service: "checkout"})
		src := sources.NewReplaceableSource(initial)
		provider, resolver := buildSmartSeverityCallbacks(src, initial)
		src.Replace(sources.NewLogSource("app", &config.LogsConfig{Service: "billing"}))

		var lookedUp []severityeventsdef.ScopeKey
		severityprovider.SetScopedSeverityProvider(func(getScope func() severityeventsdef.ScopeKey) (severityeventsdef.SeverityLevel, bool) {
			lookedUp = append(lookedUp, getScope())
			return severityeventsdef.SeverityMedium, true
		})
		t.Cleanup(func() { severityprovider.SetScopedSeverityProvider(nil) })

		// Before resolver syncs, provider stays pinned to the initial source snapshot (no TOCTOU).
		level, ok := provider()
		assert.True(t, ok)
		assert.Equal(t, severityeventsdef.SeverityMedium, level)
		assert.Equal(t, []severityeventsdef.ScopeKey{severityeventsdef.ScopeKeyForService("checkout")}, lookedUp)

		// Once resolver syncs, provider switches to the replacement source.
		_, changed := resolver()
		assert.True(t, changed)
		level, ok = provider()
		assert.True(t, ok)
		assert.Equal(t, severityeventsdef.SeverityMedium, level)
		assert.Equal(t, []severityeventsdef.ScopeKey{
			severityeventsdef.ScopeKeyForService("checkout"),
			severityeventsdef.ScopeKeyForService("billing"),
		}, lookedUp)
	})

	t.Run("opt_in_only with enabled=true and empty service skips and does not acquire", func(t *testing.T) {
		acquired, released := setup(t, true)
		enabled := true
		src := sources.NewReplaceableSource(sources.NewLogSource("app", &config.LogsConfig{
			ExperimentalAdaptiveSampling: &config.SourceAdaptiveSamplingOptions{
				SmartSeverityProfiles: &config.SourceSmartSeverityProfilesOptions{Enabled: &enabled},
			},
		}))

		d := NewDecoderWithFraming(src, kubernetes.New(), framer.UTF8Newline, nil, status.NewInfoRegistry())
		d.Start()
		d.Stop()
		for range d.OutputChan() {
		}
		assert.Empty(t, *acquired)
		assert.Empty(t, *released)
	})

	t.Run("opt_in_only with medium/high overrides but no enabled=true stays disabled", func(t *testing.T) {
		setup(t, true)
		medRate := 10.0
		got := resolveAdaptiveSamplerConfig(&config.SourceAdaptiveSamplingOptions{
			SmartSeverityProfiles: &config.SourceSmartSeverityProfilesOptions{
				Medium: &config.SourceSmartSeverityProfileOptions{RateLimit: &medRate},
			},
		}, preprocessor.NewTokenizer(0))
		assert.False(t, got.SmartSeverityProfilesEnabled)
		assert.Nil(t, got.SeverityProvider)
	})

	t.Run("opt_in_only=false keeps all-on and source opt-out without acquiring scope", func(t *testing.T) {
		acquired, _ := setup(t, false)
		gotDefault := resolveAdaptiveSamplerConfig(nil, preprocessor.NewTokenizer(0))
		assert.True(t, gotDefault.SmartSeverityProfilesEnabled)
		assert.NotNil(t, gotDefault.SeverityProvider)

		disabled := false
		gotOptOut := resolveAdaptiveSamplerConfig(&config.SourceAdaptiveSamplingOptions{
			SmartSeverityProfiles: &config.SourceSmartSeverityProfilesOptions{Enabled: &disabled},
		}, preprocessor.NewTokenizer(0))
		assert.False(t, gotOptOut.SmartSeverityProfilesEnabled)
		assert.Nil(t, gotOptOut.SeverityProvider)

		src := sources.NewReplaceableSource(sources.NewLogSource("app", &config.LogsConfig{Service: "checkout"}))
		d := NewDecoderWithFraming(src, kubernetes.New(), framer.UTF8Newline, nil, status.NewInfoRegistry())
		d.Start()
		d.Stop()
		for range d.OutputChan() {
		}
		assert.Empty(t, *acquired)
	})
}

func TestSmartSeverityProfilesServiceListsInDecoder(t *testing.T) {
	setup := func(t *testing.T, enabled bool, optInOnly bool, allowServices []string, blockServices []string) (*[]severityeventsdef.ScopeKey, *[]severityeventsdef.ScopeKey) {
		t.Helper()
		mockConfig := configmock.New(t)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.enabled", true, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", enabled, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.opt_in_only", optInOnly, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.allow_services", allowServices, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.block_services", blockServices, pkgconfigmodel.SourceAgentRuntime)
		t.Cleanup(func() {
			mockConfig.UnsetForSource("logs_config.experimental_adaptive_sampling.enabled", pkgconfigmodel.SourceAgentRuntime)
			mockConfig.UnsetForSource("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", pkgconfigmodel.SourceAgentRuntime)
			mockConfig.UnsetForSource("logs_config.experimental_adaptive_sampling.smart_severity_profiles.opt_in_only", pkgconfigmodel.SourceAgentRuntime)
			mockConfig.UnsetForSource("logs_config.experimental_adaptive_sampling.smart_severity_profiles.allow_services", pkgconfigmodel.SourceAgentRuntime)
			mockConfig.UnsetForSource("logs_config.experimental_adaptive_sampling.smart_severity_profiles.block_services", pkgconfigmodel.SourceAgentRuntime)
			severityprovider.SetScopeAcquirer(nil)
		})

		var acquired, released []severityeventsdef.ScopeKey
		severityprovider.SetScopeAcquirer(func(key severityeventsdef.ScopeKey) func() {
			acquired = append(acquired, key)
			return func() {
				released = append(released, key)
			}
		})
		return &acquired, &released
	}

	t.Run("global enabled=false ignores allow_services and block_services", func(t *testing.T) {
		acquired, released := setup(t, false, true, []string{"checkout"}, []string{"billing"})
		got := resolveAdaptiveSamplerConfigForService(nil, preprocessor.NewTokenizer(0), "checkout")
		assert.False(t, got.SmartSeverityProfilesEnabled)
		assert.Nil(t, got.SeverityProvider)

		src := sources.NewReplaceableSource(sources.NewLogSource("app", &config.LogsConfig{Service: "checkout"}))
		d := NewDecoderWithFraming(src, kubernetes.New(), framer.UTF8Newline, nil, status.NewInfoRegistry())
		d.Start()
		d.Stop()
		for range d.OutputChan() {
		}
		assert.Empty(t, *acquired)
		assert.Empty(t, *released)
	})

	t.Run("opt_in_only=true with allow_services", func(t *testing.T) {
		acquired, released := setup(t, true, true, []string{"checkout"}, []string{"billing"})

		gotCheckout := resolveAdaptiveSamplerConfigForService(nil, preprocessor.NewTokenizer(0), "checkout")
		assert.True(t, gotCheckout.SmartSeverityProfilesEnabled)
		assert.NotNil(t, gotCheckout.SeverityProvider)

		src := sources.NewReplaceableSource(sources.NewLogSource("app", &config.LogsConfig{Service: "checkout"}))
		d := NewDecoderWithFraming(src, kubernetes.New(), framer.UTF8Newline, nil, status.NewInfoRegistry())
		wantKey := severityeventsdef.ScopeKeyForService("checkout")
		assert.Empty(t, *acquired)
		assert.Empty(t, *released)
		d.Start()
		assert.Equal(t, []severityeventsdef.ScopeKey{wantKey}, *acquired)
		d.Stop()
		for range d.OutputChan() {
		}
		assert.Equal(t, []severityeventsdef.ScopeKey{wantKey}, *released)

		*acquired = nil
		*released = nil
		disabled := false
		gotOptOut := resolveAdaptiveSamplerConfigForService(&config.SourceAdaptiveSamplingOptions{
			SmartSeverityProfiles: &config.SourceSmartSeverityProfilesOptions{Enabled: &disabled},
		}, preprocessor.NewTokenizer(0), "checkout")
		assert.False(t, gotOptOut.SmartSeverityProfilesEnabled)
		assert.Nil(t, gotOptOut.SeverityProvider)

		srcOptOut := sources.NewReplaceableSource(sources.NewLogSource("app", &config.LogsConfig{
			Service: "checkout",
			ExperimentalAdaptiveSampling: &config.SourceAdaptiveSamplingOptions{
				SmartSeverityProfiles: &config.SourceSmartSeverityProfilesOptions{Enabled: &disabled},
			},
		}))
		dOptOut := NewDecoderWithFraming(srcOptOut, kubernetes.New(), framer.UTF8Newline, nil, status.NewInfoRegistry())
		dOptOut.Start()
		dOptOut.Stop()
		for range dOptOut.OutputChan() {
		}
		assert.Empty(t, *acquired)
		assert.Empty(t, *released)

		gotBilling := resolveAdaptiveSamplerConfigForService(nil, preprocessor.NewTokenizer(0), "billing")
		assert.False(t, gotBilling.SmartSeverityProfilesEnabled)
		assert.Nil(t, gotBilling.SeverityProvider)

		medRate := 10.0
		highRate := 25.0
		gotOverrides := resolveAdaptiveSamplerConfigForService(&config.SourceAdaptiveSamplingOptions{
			SmartSeverityProfiles: &config.SourceSmartSeverityProfilesOptions{
				Medium: &config.SourceSmartSeverityProfileOptions{RateLimit: &medRate},
				High:   &config.SourceSmartSeverityProfileOptions{RateLimit: &highRate},
			},
		}, preprocessor.NewTokenizer(0), "checkout")
		assert.True(t, gotOverrides.SmartSeverityProfilesEnabled)
		assert.Equal(t, 10.0, gotOverrides.Profiles[severityeventsdef.SeverityMedium].RateLimit)
		assert.Equal(t, 25.0, gotOverrides.Profiles[severityeventsdef.SeverityHigh].RateLimit)
	})

	t.Run("opt_in_only=false with block_services", func(t *testing.T) {
		acquired, released := setup(t, true, false, []string{"checkout"}, []string{"billing"})

		gotBilling := resolveAdaptiveSamplerConfigForService(nil, preprocessor.NewTokenizer(0), "billing")
		assert.False(t, gotBilling.SmartSeverityProfilesEnabled)
		assert.Nil(t, gotBilling.SeverityProvider)

		enabled := true
		gotOptIn := resolveAdaptiveSamplerConfigForService(&config.SourceAdaptiveSamplingOptions{
			SmartSeverityProfiles: &config.SourceSmartSeverityProfilesOptions{Enabled: &enabled},
		}, preprocessor.NewTokenizer(0), "billing")
		assert.True(t, gotOptIn.SmartSeverityProfilesEnabled)
		assert.NotNil(t, gotOptIn.SeverityProvider)

		gotCheckout := resolveAdaptiveSamplerConfigForService(nil, preprocessor.NewTokenizer(0), "checkout")
		assert.True(t, gotCheckout.SmartSeverityProfilesEnabled)
		assert.NotNil(t, gotCheckout.SeverityProvider)

		src := sources.NewReplaceableSource(sources.NewLogSource("app", &config.LogsConfig{Service: "billing"}))
		d := NewDecoderWithFraming(src, kubernetes.New(), framer.UTF8Newline, nil, status.NewInfoRegistry())
		d.Start()
		d.Stop()
		for range d.OutputChan() {
		}
		assert.Empty(t, *acquired)
		assert.Empty(t, *released)
	})

	t.Run("legacy auto multiline skips scope acquisition", func(t *testing.T) {
		acquired, released := setup(t, true, true, []string{"checkout"}, nil)
		legacyEnabled := true
		src := sources.NewReplaceableSource(sources.NewLogSource("app", &config.LogsConfig{
			Service:                 "checkout",
			AutoMultiLine:           &legacyEnabled,
			AutoMultiLineSampleSize: 500,
		}))
		d := NewDecoderWithFraming(src, kubernetes.New(), framer.UTF8Newline, nil, status.NewInfoRegistry())
		d.Start()
		d.Stop()
		for range d.OutputChan() {
		}
		assert.Empty(t, *acquired)
		assert.Empty(t, *released)
	})

	t.Run("empty service never matches allow_services or block_services", func(t *testing.T) {
		setup(t, true, true, []string{""}, []string{""})
		gotOptIn := resolveAdaptiveSamplerConfigForService(nil, preprocessor.NewTokenizer(0), "")
		assert.False(t, gotOptIn.SmartSeverityProfilesEnabled)
		assert.Nil(t, gotOptIn.SeverityProvider)

		setup(t, true, false, []string{""}, []string{""})
		gotOptOut := resolveAdaptiveSamplerConfigForService(nil, preprocessor.NewTokenizer(0), "")
		assert.True(t, gotOptOut.SmartSeverityProfilesEnabled)
		assert.NotNil(t, gotOptOut.SeverityProvider)
	})
}

func TestDecoderSmartSeverityReplaceSourceTransitions(t *testing.T) {
	setupEnv := func(t *testing.T, optInOnly bool, allowServices, blockServices []string) (*[]severityeventsdef.ScopeKey, *[]severityeventsdef.ScopeKey, func(severityeventsdef.ScopeKey, severityeventsdef.SeverityLevel), *sync.Mutex) {
		t.Helper()
		mockConfig := configmock.New(t)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.enabled", true, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.auto_multi_line_detection", false, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.rate_limit", 0.0001, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.burst_size", 2.0, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.protect_important_logs", true, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled", true, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.opt_in_only", optInOnly, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.allow_services", allowServices, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.block_services", blockServices, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.rate_limit", 0.0001, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.burst_size", 4.0, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.rate_limit", 0.0001, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.burst_size", 6.0, pkgconfigmodel.SourceAgentRuntime)
		mockConfig.Set("logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.pass_through", false, pkgconfigmodel.SourceAgentRuntime)

		var mu sync.Mutex
		var acquired, released []severityeventsdef.ScopeKey
		severities := make(map[severityeventsdef.ScopeKey]severityeventsdef.SeverityLevel)

		severityprovider.SetScopeAcquirer(func(key severityeventsdef.ScopeKey) func() {
			mu.Lock()
			acquired = append(acquired, key)
			mu.Unlock()
			return func() {
				mu.Lock()
				released = append(released, key)
				mu.Unlock()
			}
		})
		severityprovider.SetScopedSeverityProvider(func(getScope func() severityeventsdef.ScopeKey) (severityeventsdef.SeverityLevel, bool) {
			key := severityeventsdef.ScopeKey(0)
			if getScope != nil {
				key = getScope()
			}
			mu.Lock()
			defer mu.Unlock()
			hostLevel := severities[0]
			svcLevel := severities[key]
			return max(hostLevel, svcLevel), true
		})

		t.Cleanup(func() {
			for _, k := range []string{
				"logs_config.experimental_adaptive_sampling.enabled",
				"logs_config.auto_multi_line_detection",
				"logs_config.experimental_adaptive_sampling.rate_limit",
				"logs_config.experimental_adaptive_sampling.burst_size",
				"logs_config.experimental_adaptive_sampling.protect_important_logs",
				"logs_config.experimental_adaptive_sampling.smart_severity_profiles.enabled",
				"logs_config.experimental_adaptive_sampling.smart_severity_profiles.opt_in_only",
				"logs_config.experimental_adaptive_sampling.smart_severity_profiles.allow_services",
				"logs_config.experimental_adaptive_sampling.smart_severity_profiles.block_services",
				"logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.rate_limit",
				"logs_config.experimental_adaptive_sampling.smart_severity_profiles.medium.burst_size",
				"logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.rate_limit",
				"logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.burst_size",
				"logs_config.experimental_adaptive_sampling.smart_severity_profiles.high.pass_through",
			} {
				mockConfig.UnsetForSource(k, pkgconfigmodel.SourceAgentRuntime)
			}
			severityprovider.SetScopeAcquirer(nil)
			severityprovider.SetScopedSeverityProvider(nil)
		})

		setSeverity := func(key severityeventsdef.ScopeKey, level severityeventsdef.SeverityLevel) {
			mu.Lock()
			severities[key] = level
			mu.Unlock()
		}
		return &acquired, &released, setSeverity, &mu
	}

	makeSource := func(svc string, ssp *config.SourceSmartSeverityProfilesOptions) *sources.LogSource {
		return sources.NewLogSource("app", &config.LogsConfig{
			Service: svc,
			ExperimentalAdaptiveSampling: &config.SourceAdaptiveSamplingOptions{
				SmartSeverityProfiles: ssp,
			},
		})
	}

	// sendBatch sends count lines sharing patternPrefix followed by a protected ERROR sync line,
	// returning how many patternPrefix lines were emitted before the sync line.
	sendBatch := func(t *testing.T, d Decoder, patternPrefix string, count int, syncID string) int {
		t.Helper()
		syncLine := "ERROR sync-" + syncID
		doneSending := make(chan struct{})
		go func() {
			defer close(doneSending)
			for i := range count {
				d.InputChan() <- NewInput([]byte(fmt.Sprintf("%s item=%d\n", patternPrefix, i)))
			}
			d.InputChan() <- NewInput([]byte(syncLine + "\n"))
		}()
		kept := 0
		for msg := range d.OutputChan() {
			content := string(msg.GetContent())
			if content == syncLine {
				<-doneSending
				return kept
			}
			if strings.HasPrefix(content, patternPrefix) {
				kept++
			}
		}
		<-doneSending
		t.Fatalf("output channel closed before sync marker %q", syncID)
		return kept
	}

	stopAndDrain := func(d Decoder) {
		d.Stop()
		for range d.OutputChan() {
		}
	}

	t.Run("opt_in_only disabled to enabled to disabled and empty service", func(t *testing.T) {
		acquired, released, setSeverity, mu := setupEnv(t, true, []string{"allowed-svc"}, nil)
		enabled := true
		disabled := false
		passThroughTrue := true
		passThroughFalse := false
		checkoutKey := severityeventsdef.ScopeKeyForService("checkout")
		allowedKey := severityeventsdef.ScopeKeyForService("allowed-svc")
		billingKey := severityeventsdef.ScopeKeyForService("billing")

		setSeverity(checkoutKey, severityeventsdef.SeverityHigh)
		setSeverity(allowedKey, severityeventsdef.SeverityHigh)
		setSeverity(billingKey, severityeventsdef.SeverityHigh)

		src := sources.NewReplaceableSource(makeSource("billing", nil))
		d := NewDecoderWithFraming(src, noop.New(), framer.UTF8Newline, nil, status.NewInfoRegistry())
		d.Start()
		defer stopAndDrain(d)

		// Starts disabled: High severity for billing is ignored and Low burst=2 applies.
		assert.Equal(t, 2, sendBatch(t, d, "patA", 5, "1"))
		mu.Lock()
		assert.Empty(t, *acquired)
		mu.Unlock()

		// Replace disabled -> enabled (annotation): acquires checkout scope and escalates to High burst=6.
		src.Replace(makeSource("checkout", &config.SourceSmartSeverityProfilesOptions{Enabled: &enabled}))
		mu.Lock()
		assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey}, *acquired)
		mu.Unlock()
		assert.Equal(t, 6, sendBatch(t, d, "patA", 8, "2"))

		// Replace enabled -> enabled (allow_services with High pass_through=true): swaps scope and passes all.
		src.Replace(makeSource("allowed-svc", &config.SourceSmartSeverityProfilesOptions{
			High: &config.SourceSmartSeverityProfileOptions{PassThrough: &passThroughTrue},
		}))
		mu.Lock()
		assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey, allowedKey}, *acquired)
		assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey}, *released)
		mu.Unlock()
		assert.Equal(t, 10, sendBatch(t, d, "patA", 10, "3"))

		// Replace enabled -> enabled with changed High profile (pass_through=false, burst=4) on same service: no scope churn.
		burstFour := 4.0
		src.Replace(makeSource("allowed-svc", &config.SourceSmartSeverityProfilesOptions{
			High: &config.SourceSmartSeverityProfileOptions{PassThrough: &passThroughFalse, BurstSize: &burstFour},
		}))
		mu.Lock()
		assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey, allowedKey}, *acquired)
		assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey}, *released)
		mu.Unlock()
		assert.Equal(t, 4, sendBatch(t, d, "patA", 7, "4"))

		// Replace enabled -> disabled (explicit false): releases scope and restores Low burst=2 despite High severity.
		src.Replace(makeSource("checkout", &config.SourceSmartSeverityProfilesOptions{Enabled: &disabled}))
		mu.Lock()
		assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey, allowedKey}, *released)
		mu.Unlock()
		assert.Equal(t, 2, sendBatch(t, d, "disabled phase / distinct-struct: alpha beta", 5, "5"))

		// Replace disabled -> enabled (allow_services), then -> empty service with host severity=High:
		// scope releases and sampler disables rather than falling back to host severity.
		src.Replace(makeSource("allowed-svc", nil))
		assert.Equal(t, 6, sendBatch(t, d, "allowed phase [gamma] delta epsilon zeta", 8, "6"))

		setSeverity(0, severityeventsdef.SeverityHigh)
		src.Replace(makeSource("", &config.SourceSmartSeverityProfilesOptions{Enabled: &enabled}))
		mu.Lock()
		assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey, allowedKey, allowedKey}, *released)
		mu.Unlock()
		assert.Equal(t, 2, sendBatch(t, d, "empty service (theta) iota kappa lambda mu nu", 5, "7"))
	})

	t.Run("opt_in_only ReplaceSource before Start and after Stop plus host anomaly gating", func(t *testing.T) {
		acquired, released, setSeverity, mu := setupEnv(t, true, nil, nil)
		enabled := true
		checkoutKey := severityeventsdef.ScopeKeyForService("checkout")
		// Host-only anomaly elevates key=0.
		setSeverity(0, severityeventsdef.SeverityHigh)

		// Replace disabled -> enabled between NewDecoder and Start.
		src := sources.NewReplaceableSource(makeSource("billing", nil))
		d := NewDecoderWithFraming(src, noop.New(), framer.UTF8Newline, nil, status.NewInfoRegistry())
		src.Replace(makeSource("checkout", &config.SourceSmartSeverityProfilesOptions{Enabled: &enabled}))
		mu.Lock()
		assert.Empty(t, *acquired)
		mu.Unlock()

		d.Start()
		mu.Lock()
		assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey}, *acquired)
		mu.Unlock()
		// Opted-in source escalates from host anomaly (High burst=6).
		assert.Equal(t, 6, sendBatch(t, d, "patOptIn", 8, "1"))

		// Stop releases scope and unsubscribes OnReplace.
		stopAndDrain(d)
		mu.Lock()
		assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey}, *released)
		mu.Unlock()
		src.Replace(makeSource("other", &config.SourceSmartSeverityProfilesOptions{Enabled: &enabled}))
		mu.Lock()
		assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey}, *acquired)
		mu.Unlock()

		// Disabled source ignores host anomaly.
		srcDisabled := sources.NewReplaceableSource(makeSource("billing", nil))
		dDisabled := NewDecoderWithFraming(srcDisabled, noop.New(), framer.UTF8Newline, nil, status.NewInfoRegistry())
		dDisabled.Start()
		defer stopAndDrain(dDisabled)
		assert.Equal(t, 2, sendBatch(t, dDisabled, "patDisabled", 5, "2"))
	})

	t.Run("opt_in_only=false enabled/disabled transitions and profile overrides", func(t *testing.T) {
		acquired, _, setSeverity, mu := setupEnv(t, false, nil, []string{"blocked-svc"})
		enabled := true
		disabled := false
		passThroughTrue := true
		passThroughFalse := false
		checkoutKey := severityeventsdef.ScopeKeyForService("checkout")
		blockedKey := severityeventsdef.ScopeKeyForService("blocked-svc")

		setSeverity(checkoutKey, severityeventsdef.SeverityHigh)
		setSeverity(blockedKey, severityeventsdef.SeverityHigh)

		// Start disabled via block_services, then swap to enabled -> escalates immediately.
		src := sources.NewReplaceableSource(makeSource("blocked-svc", nil))
		d := NewDecoderWithFraming(src, noop.New(), framer.UTF8Newline, nil, status.NewInfoRegistry())
		d.Start()
		defer stopAndDrain(d)

		assert.Equal(t, 2, sendBatch(t, d, "pat1", 5, "1"))

		src.Replace(makeSource("checkout", nil))
		assert.Equal(t, 6, sendBatch(t, d, "pat1", 8, "2"))

		// Override High pass_through=true -> passes all, then enabled=false -> reseeds to Low burst=2.
		src.Replace(makeSource("checkout", &config.SourceSmartSeverityProfilesOptions{
			High: &config.SourceSmartSeverityProfileOptions{PassThrough: &passThroughTrue},
		}))
		assert.Equal(t, 9, sendBatch(t, d, "pat1", 9, "3"))

		src.Replace(makeSource("checkout", &config.SourceSmartSeverityProfilesOptions{Enabled: &disabled}))
		assert.Equal(t, 2, sendBatch(t, d, "pat1", 5, "4"))

		// Re-enable on blocked-svc via explicit enabled=true with custom High burst=4, then disable via block_services.
		burstFour := 4.0
		src.Replace(makeSource("blocked-svc", &config.SourceSmartSeverityProfilesOptions{
			Enabled: &enabled,
			High:    &config.SourceSmartSeverityProfileOptions{PassThrough: &passThroughFalse, BurstSize: &burstFour},
		}))
		assert.Equal(t, 4, sendBatch(t, d, "reenabled phase / blocked override: one two", 6, "5"))

		src.Replace(makeSource("blocked-svc", nil))
		assert.Equal(t, 2, sendBatch(t, d, "blocked again [three] four five six seven eight", 5, "6"))

		mu.Lock()
		assert.Empty(t, *acquired)
		mu.Unlock()
	})

	t.Run("noisy log detection mode reloads smart severity on ReplaceSource", func(t *testing.T) {
		acquired, released, setSeverity, mu := setupEnv(t, true, nil, nil)
		enabled := true
		checkoutKey := severityeventsdef.ScopeKeyForService("checkout")
		setSeverity(checkoutKey, severityeventsdef.SeverityHigh)

		makeNoisySource := func(svc string, ssp *config.SourceSmartSeverityProfilesOptions) *sources.LogSource {
			noisy := true
			disabledSampling := false
			return sources.NewLogSource("app", &config.LogsConfig{
				Service:                       svc,
				ExperimentalNoisyLogDetection: &noisy,
				ExperimentalAdaptiveSampling: &config.SourceAdaptiveSamplingOptions{
					Enabled:               &disabledSampling,
					SmartSeverityProfiles: ssp,
				},
			})
		}

		src := sources.NewReplaceableSource(makeNoisySource("billing", nil))
		d := NewDecoderWithFraming(src, noop.New(), framer.UTF8Newline, nil, status.NewInfoRegistry())
		d.Start()
		defer stopAndDrain(d)

		countNoisyTags := func(patternPrefix string, count int, syncID string) int {
			syncLine := "ERROR sync-" + syncID
			doneSending := make(chan struct{})
			go func() {
				defer close(doneSending)
				for i := range count {
					d.InputChan() <- NewInput([]byte(fmt.Sprintf("%s item=%d\n", patternPrefix, i)))
				}
				d.InputChan() <- NewInput([]byte(syncLine + "\n"))
			}()
			noisyCount := 0
			for msg := range d.OutputChan() {
				content := string(msg.GetContent())
				if content == syncLine {
					<-doneSending
					return noisyCount
				}
				for _, tag := range msg.ParsingExtra.Tags {
					if tag == "noisy_log:true" {
						noisyCount++
					}
				}
			}
			<-doneSending
			return noisyCount
		}

		// Initially disabled: Low burst=2, so 5 lines produce 3 noisy_log tags.
		assert.Equal(t, 3, countNoisyTags("noisyA", 5, "1"))

		// Swap to opted-in checkout: High burst=6, so 5 lines produce 0 noisy_log tags.
		src.Replace(makeNoisySource("checkout", &config.SourceSmartSeverityProfilesOptions{Enabled: &enabled}))
		mu.Lock()
		assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey}, *acquired)
		mu.Unlock()
		assert.Equal(t, 0, countNoisyTags("noisyA", 5, "2"))

		// Swap back to disabled: scope releases and Low burst=2 resumes.
		src.Replace(makeNoisySource("billing", nil))
		mu.Lock()
		assert.Equal(t, []severityeventsdef.ScopeKey{checkoutKey}, *released)
		mu.Unlock()
		assert.Equal(t, 3, countNoisyTags("noisyB / distinct noisy struct: alpha beta", 5, "3"))
	})

	t.Run("concurrent ReplaceSource, message processing, and Stop", func(t *testing.T) {
		_, _, setSeverity, _ := setupEnv(t, true, []string{"allowed-svc"}, nil)
		enabled := true
		disabled := false
		checkoutKey := severityeventsdef.ScopeKeyForService("checkout")
		allowedKey := severityeventsdef.ScopeKeyForService("allowed-svc")
		setSeverity(checkoutKey, severityeventsdef.SeverityHigh)
		setSeverity(allowedKey, severityeventsdef.SeverityMedium)

		src := sources.NewReplaceableSource(makeSource("billing", nil))
		d := NewDecoderWithFraming(src, noop.New(), framer.UTF8Newline, nil, status.NewInfoRegistry())
		d.Start()

		var draining sync.WaitGroup
		draining.Add(1)
		go func() {
			defer draining.Done()
			for range d.OutputChan() {
			}
		}()

		var stopInput atomic.Bool
		var producers sync.WaitGroup
		producers.Add(2)
		go func() {
			defer producers.Done()
			candidates := []*sources.LogSource{
				makeSource("checkout", &config.SourceSmartSeverityProfilesOptions{Enabled: &enabled}),
				makeSource("billing", &config.SourceSmartSeverityProfilesOptions{Enabled: &disabled}),
				makeSource("allowed-svc", nil),
				makeSource("", &config.SourceSmartSeverityProfilesOptions{Enabled: &enabled}),
			}
			for i := range 200 {
				src.Replace(candidates[i%len(candidates)])
			}
		}()
		go func() {
			defer producers.Done()
			for i := range 200 {
				if stopInput.Load() {
					return
				}
				d.InputChan() <- NewInput([]byte(fmt.Sprintf("concurrent line %d\n", i)))
			}
		}()

		producers.Wait()
		stopInput.Store(true)
		d.Stop()
		draining.Wait()

		// Replace after Stop must remain safe and idempotent.
		src.Replace(makeSource("checkout", &config.SourceSmartSeverityProfilesOptions{Enabled: &enabled}))
	})
}

func BenchmarkBuildSmartSeverityResolverUnchanged(b *testing.B) {
	initial := sources.NewLogSource("app", &config.LogsConfig{Service: "checkout"})
	src := sources.NewReplaceableSource(initial)
	_, resolver := buildSmartSeverityCallbacks(src, initial)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _ = resolver()
	}
}

func TestShadowModeOverrides(t *testing.T) {
	yes, no := true, false
	tests := []struct {
		name            string
		settings        map[string]interface{}
		tagging, shadow *bool
		want            samplerMode
	}{
		{name: "default shadow", want: samplerShadow},
		{name: "global shadow opt out", settings: map[string]interface{}{"logs_config.experimental_noisy_log_detection_shadow_enabled": false}, want: samplerDisabled},
		{name: "source shadow opt out", shadow: &no, want: samplerDisabled},
		{name: "source shadow opt in overrides global opt out", settings: map[string]interface{}{"logs_config.experimental_noisy_log_detection_shadow_enabled": false}, shadow: &yes, want: samplerShadow},
		{name: "legacy global opt out", settings: map[string]interface{}{"logs_config.experimental_noisy_log_detection": false}, want: samplerDisabled},
		{name: "legacy source opt out", tagging: &no, want: samplerDisabled},
		{name: "tagging wins", tagging: &yes, want: samplerNoisyLogDetection},
		{name: "shadow opt out keeps tagging", tagging: &yes, shadow: &no, want: samplerNoisyLogDetection},
		{name: "sampling wins", settings: map[string]interface{}{"logs_config.experimental_adaptive_sampling.enabled": true}, tagging: &yes, want: samplerAdaptiveSampling},
		{name: "COAT disabled", settings: map[string]interface{}{"agent_telemetry.enabled": false}, want: samplerDisabled},
		{name: "COAT disabled keeps explicit tagging", settings: map[string]interface{}{"agent_telemetry.enabled": false}, tagging: &yes, want: samplerNoisyLogDetection},
		{name: "FIPS", settings: map[string]interface{}{"fips.enabled": true}, want: samplerDisabled},
		{name: "GovCloud", settings: map[string]interface{}{"site": "ddog-gov.com"}, want: samplerDisabled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := configmock.New(t)
			for key, value := range tt.settings {
				cfg.SetInTest(key, value)
			}
			assert.Equal(t, tt.want, resolveSamplerMode(nil, tt.tagging, tt.shadow))
		})
	}
}

func TestShadowDecoderForwardsUnchanged(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("logs_config.experimental_adaptive_sampling.burst_size", 1)
	cfg.SetInTest("logs_config.experimental_adaptive_sampling.rate_limit", 0)
	cfg.SetInTest("logs_config.experimental_adaptive_sampling.tag_pattern_hash", true)
	require.Equal(t, samplerShadow, resolveSamplerMode(nil, nil, nil))
	tokenizerMax, labelerMax := resolveTokenizerAndLabelerMaxInputBytes(nil, nil, nil, nil)
	assert.GreaterOrEqual(t, tokenizerMax, cfg.GetInt("logs_config.experimental_adaptive_sampling.tokenizer_max_input_bytes"))
	assert.Equal(t, cfg.GetInt("logs_config.auto_multi_line.tokenizer_max_input_bytes"), labelerMax)
	synctest.Test(t, func(t *testing.T) {
		source := sources.NewLogSource("shadow", &config.LogsConfig{Tags: []string{"original:source"}})
		d := InitializeDecoderForTest(source, noop.New())
		d.Start()
		for range 5 {
			d.InputChan() <- NewInput([]byte("repeated log 123\n"))
			got := <-d.OutputChan()
			assert.Equal(t, "repeated log 123", string(got.GetContent()))
			assert.Empty(t, got.ParsingExtra.Tags)
			assert.Equal(t, len("repeated log 123\n"), got.RawDataLenForCheckpoint())
		}
		d.Stop()
	})
}

// A prefix ending midway through a digit run yields D2 by itself and D5
// when the full line is tokenized. Shadow must match the no-sampler behavior.
func TestDecoderSamplerModesPreserveMultilineBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name            string
		shadow, tagging bool
		want            []string
	}{
		{name: "disabled", want: []string{"abc 12", "abc 12345"}},
		{name: "shadow", shadow: true, want: []string{"abc 12", "abc 12345"}},
		{name: "explicit tagging", shadow: true, tagging: true, want: []string{"abc 12" + string(message.EscapedLineFeed) + "abc 12345"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := configmock.New(t)
			cfg.SetInTest("logs_config.experimental_noisy_log_detection_shadow_enabled", tc.shadow)
			if tc.tagging {
				cfg.SetInTest("logs_config.experimental_noisy_log_detection", true)
			}
			cfg.SetInTest("logs_config.auto_multi_line.tokenizer_max_input_bytes", 6)
			threshold := 1.0
			synctest.Test(t, func(t *testing.T) {
				enabled := true
				source := sources.NewLogSource("multiline", &config.LogsConfig{
					AutoMultiLine:        &enabled,
					AutoMultiLineSamples: []*config.AutoMultilineSample{{Sample: "abc 12", MatchThreshold: &threshold}},
				})
				d := InitializeDecoderForTest(source, noop.New())
				d.Start()
				d.InputChan() <- NewInput([]byte("abc 12\n"))
				d.InputChan() <- NewInput([]byte("abc 12345\n"))
				d.Stop()
				var messages []string
				for out := range d.OutputChan() {
					messages = append(messages, string(out.GetContent()))
				}
				assert.Equal(t, tc.want, messages)
			})
		})
	}
}

func TestShadowSourceReassignment(t *testing.T) {
	configmock.New(t)
	initial := sources.NewLogSource("original", &config.LogsConfig{})
	source := sources.NewReplaceableSource(initial)
	isDisabled := buildIsShadowDisabled(source, initial)
	assert.False(t, isDisabled())

	disabled := false
	replacement := sources.NewLogSource("replacement", &config.LogsConfig{
		ExperimentalNoisyLogDetectionShadowEnabled: &disabled,
	})
	source.Replace(replacement)
	assert.True(t, isDisabled())
	assert.True(t, isDisabled())

	source.Replace(initial)
	assert.False(t, isDisabled())
}

func TestShadowPreservesUnlimitedLabelerWindow(t *testing.T) {
	for _, shadow := range []bool{false, true} {
		t.Run(strconv.FormatBool(shadow), func(t *testing.T) {
			cfg := configmock.New(t)
			cfg.SetInTest("logs_config.experimental_noisy_log_detection_shadow_enabled", shadow)
			cfg.SetInTest("logs_config.auto_multi_line.tokenizer_max_input_bytes", 0)
			tokenizerMax, labelerMax := resolveTokenizerAndLabelerMaxInputBytes(nil, nil, nil, nil)
			assert.Zero(t, tokenizerMax, "shadow must not restrict an unlimited token window")
			assert.Zero(t, labelerMax)
		})
	}
}
