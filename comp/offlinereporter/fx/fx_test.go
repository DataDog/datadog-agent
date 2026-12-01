// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build test

package fx

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	demultiplexer "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/def"
	demultiplexerimpl "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/impl"
	config "github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameimpl"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	offlinereporter "github.com/DataDog/datadog-agent/comp/offlinereporter/def"
	offlinereporterimpl "github.com/DataDog/datadog-agent/comp/offlinereporter/impl"
	logscompressionmock "github.com/DataDog/datadog-agent/comp/serializer/logscompression/fx-mock"
	metricscompressionmock "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/fx-mock"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

const testRunPath = "/run"

type testDeps struct {
	fx.In
	Reporter offlinereporter.Component
	Demux    demultiplexer.FakeSamplerMock
}

// newTestOptions mirrors Module with an in-memory filesystem and a mock clock.
func newTestOptions(t *testing.T) (afero.Fs, *clock.Mock, fx.Option) {
	fs := afero.NewMemMapFs()
	clk := clock.NewMock()
	return fs, clk, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component {
			return config.NewMockWithOverrides(t, map[string]interface{}{
				"telemetry.offlinereporter.enabled":            true,
				"telemetry.offlinereporter.heartbeat_interval": "5s",
				"run_path": testRunPath,
			})
		}),
		fxutil.ProvideComponentConstructor(offlinereporterimpl.NewComponent),
		fx.Supply(offlinereporterimpl.Params{Fs: fs, Clk: clk, FileName: offlinereporterimpl.AgentHeartbeatFile}),
		fx.Provide(newDemuxSender),
		hostnameimpl.MockModule(),
		demultiplexerimpl.FakeSamplerMockModule(),
		logscompressionmock.MockModule(),
		metricscompressionmock.MockModule(),
		// FakeSamplerMock's concrete type embeds *AgentDemultiplexer and
		// therefore implements demultiplexer.Component.
		fx.Provide(func(m demultiplexer.FakeSamplerMock) demultiplexer.Component {
			return m.(demultiplexer.Component)
		}),
	)
}

// TestModuleUsesAgentHeartbeat verifies Module keeps the core agent's file name.
func TestModuleUsesAgentHeartbeat(t *testing.T) {
	assert.Equal(t, "agent_heartbeat", offlinereporterimpl.NewParams().FileName)
}

// TestDogStatsDOfflineDuration verifies the core agent path DogStatsD uses is
// unchanged: SendOfflineDuration sends one gauge sample straight to the
// demultiplexer, tagged with the agent's hostname, with the seconds since
// agent_heartbeat was last written.
func TestDogStatsDOfflineDuration(t *testing.T) {
	fs, clk, opts := newTestOptions(t)
	heartbeat := filepath.Join(testRunPath, "agent_heartbeat")
	require.NoError(t, afero.WriteFile(fs, heartbeat, []byte(strconv.FormatInt(clk.Now().Add(-10*time.Second).Unix(), 10)), 0600))

	deps := fxutil.Test[testDeps](t, opts)
	deps.Reporter.SendOfflineDuration("datadog.agent.dogstatsd.offline_duration_seconds", []string{"env:test"})

	_, timed := deps.Demux.WaitForSamples(time.Second)
	require.Len(t, timed, 1)
	sample := timed[0]
	assert.Equal(t, "datadog.agent.dogstatsd.offline_duration_seconds", sample.Name)
	assert.Equal(t, "my-hostname", sample.Host)
	assert.Equal(t, metrics.GaugeType, sample.Mtype)
	assert.Equal(t, 10.0, sample.Value)
	assert.Equal(t, []string{"env:test"}, sample.Tags)
	assert.Equal(t, 1.0, sample.SampleRate)
	assert.Equal(t, float64(clk.Now().Unix()), sample.Timestamp)
}

// TestDogStatsDFirstRun verifies nothing is sent without a previous heartbeat.
func TestDogStatsDFirstRun(t *testing.T) {
	_, _, opts := newTestOptions(t)
	deps := fxutil.Test[testDeps](t, opts)

	deps.Reporter.SendOfflineDuration("datadog.agent.dogstatsd.offline_duration_seconds", nil)

	_, timed := deps.Demux.WaitForSamples(50 * time.Millisecond)
	assert.Empty(t, timed)
}
