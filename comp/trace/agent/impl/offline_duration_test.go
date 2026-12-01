// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package agentimpl

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	config "github.com/DataDog/datadog-agent/comp/core/config"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	offlinereporterimpl "github.com/DataDog/datadog-agent/comp/offlinereporter/impl"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/trace/api"
	tracecfg "github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/trace/sampler"
	"github.com/DataDog/datadog-agent/pkg/trace/telemetry"
	"github.com/DataDog/datadog-agent/pkg/trace/teststatsd"
	"github.com/DataDog/datadog-agent/pkg/trace/timing"
)

type noopStatsProcessor struct{}

func (noopStatsProcessor) ProcessStats(_ context.Context, _ *pb.ClientStatsPayload, _, _, _, _ string) error {
	return nil
}

type hookCollector struct{ hooks []compdef.Hook }

func (l *hookCollector) Append(h compdef.Hook) { l.hooks = append(l.hooks, h) }

// TestOfflineDurationSentOnceReceiverServes starts a real HTTPReceiver with
// the trace agent's offline reporter and checks that the gauge reaches the
// trace agent's statsd client once the TCP listener serves, not before, with
// the seconds since the previous run's trace_agent_heartbeat.
func TestOfflineDurationSentOnceReceiverServes(t *testing.T) {
	unsetenv(t, "DD_APM_NET_RECEIVER_FD", "DD_APM_UNIX_RECEIVER_FD")

	const runPath = "/run"
	fs := afero.NewMemMapFs()
	clk := clock.NewMock()
	require.NoError(t, afero.WriteFile(fs, filepath.Join(runPath, offlinereporterimpl.TraceAgentHeartbeatFile),
		[]byte(strconv.FormatInt(clk.Now().Add(-25*time.Second).Unix(), 10)), 0600))

	params := offlinereporterimpl.NewTraceAgentParams()
	params.Fs, params.Clk = fs, clk
	lc := &hookCollector{}
	provides, err := offlinereporterimpl.NewComponent(offlinereporterimpl.Requires{
		Lifecycle: lc,
		Config: config.NewMockWithOverrides(t, map[string]interface{}{
			"telemetry.offlinereporter.enabled": true,
			"run_path":                          runPath,
		}),
		Log:    logmock.New(t),
		Params: params,
	})
	require.NoError(t, err)
	for _, h := range lc.hooks {
		require.NoError(t, h.OnStart(context.Background()))
		t.Cleanup(func() { _ = h.OnStop(context.Background()) })
	}

	conf := tracecfg.New()
	conf.Endpoints[0].APIKey = "test"
	conf.ReceiverSocket = ""
	conf.WindowsPipeName = ""
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	conf.ReceiverHost = "127.0.0.1"
	conf.ReceiverPort = ln.Addr().(*net.TCPAddr).Port

	statsdClient := &teststatsd.Client{}
	receiver := api.NewHTTPReceiver(conf, sampler.NewDynamicConfig(), make(chan *api.Payload, 1), make(chan *api.PayloadV1, 1),
		noopStatsProcessor{}, telemetry.NewNoopCollector(), statsdClient, &timing.NoopReporter{})
	receiver.SetTCPListener(ln)

	reportOfflineDuration(receiver, provides.Comp, statsdClient)
	assert.NotContains(t, statsdClient.GetGaugeSummaries(), offlineDurationMetric, "nothing sent before the receiver serves")

	receiver.Start()
	t.Cleanup(func() { _ = receiver.Stop() })

	gauge, ok := statsdClient.GetGaugeSummaries()[offlineDurationMetric]
	require.True(t, ok, "gauge sent once the receiver serves")
	require.Len(t, gauge.Calls, 1)
	assert.Equal(t, 25.0, gauge.Calls[0].Value)
	assert.Equal(t, []string{"socket_activation:false"}, gauge.Calls[0].Tags)

	conn, err := net.DialTimeout("tcp", receiver.Addr().String(), time.Second)
	require.NoError(t, err, "the receiver accepts connections")
	conn.Close()

	// The value is re-sent unchanged while DogStatsD may still be starting.
	clk.Add(offlinereporterimpl.ResendInterval)
	require.Eventually(t, func() bool {
		return len(statsdClient.GetGaugeSummaries()[offlineDurationMetric].Calls) == 2
	}, time.Second, time.Millisecond)
	assert.Equal(t, 25.0, statsdClient.GetGaugeSummaries()[offlineDurationMetric].Calls[1].Value)
}

func TestSocketActivated(t *testing.T) {
	unsetenv(t, "DD_APM_NET_RECEIVER_FD", "DD_APM_UNIX_RECEIVER_FD")
	assert.False(t, socketActivated())
	t.Setenv("DD_APM_UNIX_RECEIVER_FD", "3")
	assert.True(t, socketActivated())
}

// unsetenv unsets the variables for the duration of the test.
func unsetenv(t *testing.T, names ...string) {
	for _, name := range names {
		t.Setenv(name, "") // registers the restore of the original value
		require.NoError(t, os.Unsetenv(name))
	}
}
