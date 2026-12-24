// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package flare

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	demultiplexerimpl "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/impl"
	collectornoopimpl "github.com/DataDog/datadog-agent/comp/collector/collector/noop-impl"
	autodiscovery "github.com/DataDog/datadog-agent/comp/core/autodiscovery/def"
	adcmock "github.com/DataDog/datadog-agent/comp/core/autodiscovery/mock"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/scheduler"
	"github.com/DataDog/datadog-agent/comp/core/config"
	flarebuilder "github.com/DataDog/datadog-agent/comp/core/flare/builder"
	"github.com/DataDog/datadog-agent/comp/core/flare/helpers"
	"github.com/DataDog/datadog-agent/comp/core/flare/types"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameimpl"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	sysprobeconfigmock "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/mock"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggermock "github.com/DataDog/datadog-agent/comp/core/tagger/mock"
	nooptelemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/fx-noop"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	rcclienttypes "github.com/DataDog/datadog-agent/comp/remote-config/rcclient/types"

	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

type rcSettings struct {
	duration         time.Duration
	blockRate        int
	mutexFrac        int
	enableStreamLogs bool
}

func getFlare(t *testing.T, overrides map[string]interface{}, fillers ...fx.Option) *flare {
	return getFlareWithParams(t, Params{}, overrides, fillers...)
}

func getFlareWithParams(t *testing.T, params Params, overrides map[string]interface{}, fillers ...fx.Option) *flare {
	fillerModule := fxutil.Component(fillers...)
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	return newFlare(
		fxutil.Test[dependencies](
			t,
			fx.Provide(func() log.Component { return logmock.New(t) }),
			fx.Provide(func() config.Component { return config.NewMockWithOverrides(t, overrides) }),
			fx.Provide(func() sysprobeconfig.Component { return sysprobeconfigmock.NewMock(t) }),
			nooptelemetry.Module(),
			hostnameimpl.MockModule(),
			fx.Provide(func() secrets.Component { return secretsmock.New(t) }),
			demultiplexerimpl.MockModule(),
			fx.Provide(func() Params { return params }),
			collectornoopimpl.NoneModule(),
			workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			adcmock.MockModule(),
			fx.Supply(adcmock.MockParams{Scheduler: scheduler.NewController()}),
			fx.Provide(func(ac adcmock.Mock) autodiscovery.Component { return ac.(autodiscovery.Component) }),
			fx.Provide(func() taggermock.Mock { return fakeTagger }),
			fx.Provide(func() tagger.Component { return fakeTagger }),
			fillerModule,
			fx.Provide(func() ipc.Component { return ipcmock.New(t) }),
			fx.Provide(func(ipcComp ipc.Component) ipc.HTTPClient { return ipcComp.GetClient() }),
		),
	).Comp.(*flare)
}

// getFlareComponent returns the flare Component (public API) for tests that should only use the interface.
func getFlareComponent(t *testing.T, params Params, overrides map[string]interface{}, fillers ...fx.Option) Component {
	fillerModule := fxutil.Component(fillers...)
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	return newFlare(
		fxutil.Test[dependencies](
			t,
			fx.Provide(func() log.Component { return logmock.New(t) }),
			fx.Provide(func() config.Component { return config.NewMockWithOverrides(t, overrides) }),
			fx.Provide(func() sysprobeconfig.Component { return sysprobeconfigmock.NewMock(t) }),
			nooptelemetry.Module(),
			hostnameimpl.MockModule(),
			fx.Provide(func() secrets.Component { return secretsmock.New(t) }),
			demultiplexerimpl.MockModule(),
			fx.Provide(func() Params { return params }),
			collectornoopimpl.NoneModule(),
			workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			adcmock.MockModule(),
			fx.Supply(adcmock.MockParams{Scheduler: scheduler.NewController()}),
			fx.Provide(func(ac adcmock.Mock) autodiscovery.Component { return ac.(autodiscovery.Component) }),
			fx.Provide(func() taggermock.Mock { return fakeTagger }),
			fx.Provide(func() tagger.Component { return fakeTagger }),
			fillerModule,
			fx.Provide(func() ipc.Component { return ipcmock.New(t) }),
			fx.Provide(func(ipcComp ipc.Component) ipc.HTTPClient { return ipcComp.GetClient() }),
		),
	).Comp
}

// CreateFlareBuilderMockFactory generates a FlareBuilderFactory that will output mocked builders when called.
func setupMockBuilder(t *testing.T) func() {
	fbFactory = func(_ string, localFlare bool, flareArgs types.FlareArgs) (types.FlareBuilder, error) {
		return helpers.NewFlareBuilderMockWithArgs(t, localFlare, flareArgs), nil
	}

	return func() {
		fbFactory = helpers.NewFlareBuilder
	}
}
func TestFlareCreation(t *testing.T) {
	realProvider := types.NewFiller(func(_ context.Context, _ types.FlareBuilder) error { return nil })

	flare := getFlare(
		t,
		map[string]interface{}{},
		// provider a nil FlareFiller
		fx.Provide(fx.Annotate(
			func() *types.FlareFiller { return nil },
			fx.ResultTags(`group:"flare"`),
		)),
		// provider a real FlareFiller
		fx.Provide(fx.Annotate(
			func() *types.FlareFiller { return realProvider },
			fx.ResultTags(`group:"flare"`),
		)),
	)

	assert.GreaterOrEqual(t, len(flare.providers), 1)
	assert.NotContains(t, flare.providers, nil)
}

func TestRunProviders(t *testing.T) {
	firstStarted := make(chan struct{}, 1)
	var secondDone atomic.Bool

	flare := getFlare(t, nil)
	// We override the providers list as the default implementation adds ExtraFlareProviders and more. Those
	// extra providers would continue after the timeout and could access config after test cleanup.
	// Note: the callback goroutine may still run past the timeout (e.g. time.Sleep); subprocesses
	// started with exec.CommandContext(providerCtx, ...) are cancelled when the provider context times out.
	flare.providers = []*types.FlareFiller{
		types.NewFiller(func(_ context.Context, _ types.FlareBuilder) error {
			firstStarted <- struct{}{}
			return nil
		}),
		types.NewFiller(func(_ context.Context, _ types.FlareBuilder) error {
			time.Sleep(10 * time.Second)
			secondDone.Store(true)
			return nil
		}),
	}

	cliProviderTimeout := time.Nanosecond

	fb, err := helpers.NewFlareBuilder("test-hostname", false, flarebuilder.FlareArgs{})
	require.NoError(t, err)

	start := time.Now()
	flare.runProviders(fb, cliProviderTimeout)
	// ensure that providers are actually started
	<-firstStarted
	elapsed := time.Since(start)

	// ensure that we're not blocking for the slow provider
	assert.Less(t, elapsed, 5*time.Second)
	assert.False(t, secondDone.Load())
}

func TestRunProviders_CancelsSubprocessOnTimeout(t *testing.T) {
	errCh := make(chan error, 1)
	flare := getFlare(t, nil)
	flare.providers = []*types.FlareFiller{
		types.NewFiller(func(ctx context.Context, _ types.FlareBuilder) error {
			var cmd *exec.Cmd
			if runtime.GOOS == "windows" {
				cmd = exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", "Start-Sleep -Seconds 120")
			} else {
				cmd = exec.CommandContext(ctx, "sleep", "120")
			}
			errCh <- cmd.Run()
			return nil
		}),
	}

	fb, err := helpers.NewFlareBuilder("test-hostname", false, flarebuilder.FlareArgs{})
	require.NoError(t, err)

	flare.runProviders(fb, time.Nanosecond)

	select {
	case err := <-errCh:
		require.Error(t, err)
		ok := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
		if !ok {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() != 0 {
				ok = true
			}
		}
		assert.True(t, ok, "subprocess should stop when provider ctx is canceled, got: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for subprocess to exit after provider context canceled")
	}
}

func TestAgentTaskFlareProfilingArgs(t *testing.T) {
	defer setupMockBuilder(t)()

	enabledDefaults := rcSettings{
		duration:  40 * time.Second,
		blockRate: 123,
		mutexFrac: 456,
	}

	disabledDefaults := rcSettings{}

	testCfg := map[string]interface{}{
		"site":                                "localhost", // Provide extra guarantees we don't try to send the flare off the box
		"flare.rc_profiling.profile_duration": enabledDefaults.duration,
		"flare.rc_profiling.blocking_rate":    enabledDefaults.blockRate,
		"flare.rc_profiling.mutex_fraction":   enabledDefaults.mutexFrac,
	}

	scenarios := []struct {
		name        string
		task        string
		expSettings rcSettings
	}{
		{
			name:        "Test profiling enabled",
			task:        "{\"args\":{\"case_id\":\"22420\",\"enable_profiling\":\"true\",\"user_handle\":\"no-reply@datadoghq.com\"},\"task_type\":\"flare\",\"uuid\":\"a_uuid\"}",
			expSettings: enabledDefaults,
		},
		{
			name:        "Test profiling disabled",
			task:        "{\"args\":{\"case_id\":\"22420\",\"enable_profiling\":\"false\",\"user_handle\":\"no-reply@datadoghq.com\"},\"task_type\":\"flare\",\"uuid\":\"a_uuid\"}",
			expSettings: disabledDefaults,
		},
		{
			name:        "Test profiling invalid",
			task:        "{\"args\":{\"case_id\":\"22420\",\"enable_profiling\":\"1\",\"user_handle\":\"no-reply@datadoghq.com\"},\"task_type\":\"flare\",\"uuid\":\"a_uuid\"}",
			expSettings: disabledDefaults,
		},
		{
			name:        "Test profiling not present",
			task:        "{\"args\":{\"case_id\":\"22420\",\"user_handle\":\"no-reply@datadoghq.com\"},\"task_type\":\"flare\",\"uuid\":\"a_uuid\"}",
			expSettings: disabledDefaults,
		},
	}

	runFlareTestScenarios(t, testCfg, scenarios, func(fb types.FlareBuilder, expSettings rcSettings) {
		assert.Equal(t, expSettings.duration, fb.GetFlareArgs().ProfileDuration)
		assert.Equal(t, expSettings.blockRate, fb.GetFlareArgs().ProfileBlockingRate)
		assert.Equal(t, expSettings.mutexFrac, fb.GetFlareArgs().ProfileMutexFraction)
	})
}

func TestAgentTaskFlareStreamLogsArgs(t *testing.T) {
	defer setupMockBuilder(t)()

	enabledDefaults := rcSettings{
		enableStreamLogs: true,
		duration:         60 * time.Second,
	}

	disabledDefaults := rcSettings{
		enableStreamLogs: false,
	}

	testCfg := map[string]interface{}{
		"site":                         "localhost", // Provide extra guarantees we don't try to send the flare off the box
		"flare.rc_streamlogs.duration": enabledDefaults.duration,
	}

	scenarios := []struct {
		name        string
		task        string
		expSettings rcSettings
	}{
		{
			name:        "Test stream logs enabled",
			task:        "{\"args\":{\"case_id\":\"22420\",\"enable_streamlogs\":\"true\",\"user_handle\":\"no-reply@datadoghq.com\"},\"task_type\":\"flare\",\"uuid\":\"a_uuid\"}",
			expSettings: enabledDefaults,
		},
		{
			name:        "Test stream logs disabled",
			task:        "{\"args\":{\"case_id\":\"22420\",\"enable_streamlogs\":\"false\",\"user_handle\":\"no-reply@datadoghq.com\"},\"task_type\":\"flare\",\"uuid\":\"a_uuid\"}",
			expSettings: disabledDefaults,
		},
		{
			name:        "Test stream logs invalid",
			task:        "{\"args\":{\"case_id\":\"22420\",\"enable_streamlogs\":\"1\",\"user_handle\":\"no-reply@datadoghq.com\"},\"task_type\":\"flare\",\"uuid\":\"a_uuid\"}",
			expSettings: disabledDefaults,
		},
		{
			name:        "Test stream logs not present",
			task:        "{\"args\":{\"case_id\":\"22420\",\"user_handle\":\"no-reply@datadoghq.com\"},\"task_type\":\"flare\",\"uuid\":\"a_uuid\"}",
			expSettings: disabledDefaults,
		},
	}

	runFlareTestScenarios(t, testCfg, scenarios, func(fb types.FlareBuilder, expSettings rcSettings) {
		assert.Equal(t, expSettings.duration, fb.GetFlareArgs().StreamLogsDuration)
	})
}

func TestAgentTaskFlareSourceAndTags(t *testing.T) {
	// Do NOT use setupMockBuilder here: the mock builder's Save() returns an error, which would
	// cause CreateWithArgs to fail before ever reaching Send. We use the real fbFactory so that
	// a real (empty) flare archive is created, and intercept sendToFunc to capture the source.
	testCfg := map[string]interface{}{
		"site": "localhost", // Prevent accidental external sends
	}

	scenarios := []struct {
		name           string
		task           string
		expFlareSource string
		expTags        []string
	}{
		{
			name:           "source and tags provided",
			task:           `{"args":{"case_id":"1","user_handle":"u@d.com","source":"automation","tags":"[\"env:prod\",\"team:platform\"]"},"task_type":"flare","uuid":"a_uuid"}`,
			expFlareSource: "automation",
			expTags:        []string{"env:prod", "team:platform"},
		},
		{
			name:           "only source provided",
			task:           `{"args":{"case_id":"1","user_handle":"u@d.com","source":"support-bot"},"task_type":"flare","uuid":"a_uuid"}`,
			expFlareSource: "support-bot",
			expTags:        nil,
		},
		{
			name:           "only tags provided",
			task:           `{"args":{"case_id":"1","user_handle":"u@d.com","tags":"[\"k:v\"]"},"task_type":"flare","uuid":"a_uuid"}`,
			expFlareSource: "",
			expTags:        []string{"k:v"},
		},
		{
			name:           "neither source nor tags provided",
			task:           `{"args":{"case_id":"1","user_handle":"u@d.com"},"task_type":"flare","uuid":"a_uuid"}`,
			expFlareSource: "",
			expTags:        nil,
		},
		{
			name:           "malformed tags JSON - should be ignored without error",
			task:           `{"args":{"case_id":"1","user_handle":"u@d.com","tags":"not-json"},"task_type":"flare","uuid":"a_uuid"}`,
			expFlareSource: "",
			expTags:        nil,
		},
	}

	origSendTo := sendToFunc
	t.Cleanup(func() { sendToFunc = origSendTo })

	for _, s := range scenarios {
		t.Run(s.name, func(t *testing.T) {
			flareComp := getFlare(t, testCfg)
			// Nil out providers so no side-effectful work runs inside the flare archive.
			flareComp.providers = nil

			var capturedSource helpers.FlareSource
			sendToFunc = func(_ model.Reader, _, _, _, _, _, _ string, src helpers.FlareSource) (string, error) {
				capturedSource = src
				return "ok", nil
			}

			atc, err := rcclienttypes.ParseConfigAgentTask([]byte(s.task), state.Metadata{})
			require.NoError(t, err)

			_, taskErr := flareComp.onAgentTaskEvent(rcclienttypes.TaskFlare, atc)
			require.NoError(t, taskErr)

			expSource := helpers.NewRemoteConfigFlareSource("a_uuid").WithFlareSourceTags(s.expFlareSource, s.expTags)
			assert.Equal(t, expSource, capturedSource)
		})
	}
}

func TestSendRemovesArchiveAfterSuccess(t *testing.T) {
	tmpDir := t.TempDir()
	archivePath := filepath.Join(tmpDir, "flare.zip")
	require.NoError(t, os.WriteFile(archivePath, []byte("fake flare"), 0600))

	origSendTo := sendToFunc
	defer func() { sendToFunc = origSendTo }()
	sendToFunc = func(_ model.Reader, _ string, _ string, _ string, _ string, _ string, _ string, _ helpers.FlareSource) (string, error) {
		return "success", nil
	}

	comp := getFlareComponent(t, Params{}, nil)
	_, err := comp.Send(archivePath, "case1", "test@example.com", helpers.NewLocalFlareSource())
	require.NoError(t, err)

	_, statErr := os.Stat(archivePath)
	assert.True(t, os.IsNotExist(statErr), "flare archive should be removed after successful send")
}

func TestSendKeepsArchiveWhenKeepArchiveAfterSend(t *testing.T) {
	tmpDir := t.TempDir()
	archivePath := filepath.Join(tmpDir, "flare.zip")
	require.NoError(t, os.WriteFile(archivePath, []byte("fake flare"), 0600))

	origSendTo := sendToFunc
	defer func() { sendToFunc = origSendTo }()
	sendToFunc = func(_ model.Reader, _ string, _ string, _ string, _ string, _ string, _ string, _ helpers.FlareSource) (string, error) {
		return "success", nil
	}

	comp := getFlareComponent(t, Params{KeepArchiveAfterSend: true}, nil)
	_, err := comp.Send(archivePath, "case1", "test@example.com", helpers.NewLocalFlareSource())
	require.NoError(t, err)

	_, statErr := os.Stat(archivePath)
	assert.NoError(t, statErr, "flare archive should be kept when KeepArchiveAfterSend is true")
}

func TestSendKeepsArchiveWhenSendFails(t *testing.T) {
	tmpDir := t.TempDir()
	archivePath := filepath.Join(tmpDir, "flare.zip")
	require.NoError(t, os.WriteFile(archivePath, []byte("fake flare"), 0600))

	origSendTo := sendToFunc
	defer func() { sendToFunc = origSendTo }()
	sendToFunc = func(_ model.Reader, _ string, _ string, _ string, _ string, _ string, _ string, _ helpers.FlareSource) (string, error) {
		return "", errors.New("upload failed")
	}

	comp := getFlareComponent(t, Params{}, nil)
	_, err := comp.Send(archivePath, "case1", "test@example.com", helpers.NewLocalFlareSource())
	require.Error(t, err)

	assert.FileExists(t, archivePath, "a locally requested flare archive should be kept when the upload fails")
}

func TestAgentTaskFlareArchiveRemovedAfterUpload(t *testing.T) {
	// Use the real builder so that each task writes an actual archive to the temporary directory.
	testCfg := map[string]interface{}{
		"site": "localhost",
	}

	scenarios := []struct {
		name    string
		sendErr error
	}{
		{name: "upload succeeds"},
		{name: "upload fails", sendErr: errors.New("upload failed")},
	}

	origSendTo := sendToFunc
	t.Cleanup(func() { sendToFunc = origSendTo })

	for _, s := range scenarios {
		t.Run(s.name, func(t *testing.T) {
			flareComp := getFlare(t, testCfg)
			flareComp.providers = nil

			var archivePaths []string
			sendToFunc = func(_ model.Reader, archivePath, _, _, _, _, _ string, _ helpers.FlareSource) (string, error) {
				require.FileExists(t, archivePath)
				t.Cleanup(func() { os.Remove(archivePath) })
				archivePaths = append(archivePaths, archivePath)
				return "", s.sendErr
			}

			for _, uuid := range []string{"uuid-1", "uuid-2", "uuid-3"} {
				atc, err := rcclienttypes.ParseConfigAgentTask([]byte(`{"args":{"case_id":"1","user_handle":"u@d.com"},"task_type":"flare","uuid":"`+uuid+`"}`), state.Metadata{})
				require.NoError(t, err)

				processed, taskErr := flareComp.onAgentTaskEvent(rcclienttypes.TaskFlare, atc)
				assert.True(t, processed)
				if s.sendErr != nil {
					assert.ErrorIs(t, taskErr, s.sendErr)
				} else {
					assert.NoError(t, taskErr)
				}
			}

			require.Len(t, archivePaths, 3)
			for _, archivePath := range archivePaths {
				assert.NoFileExists(t, archivePath)
			}
		})
	}
}

func TestAgentTaskFlareArchiveRemovedWhenCaseIDIsNotAValidURLPath(t *testing.T) {
	// Point the temporary directory at an empty one so any archive left behind is visible.
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	t.Setenv("TMP", tmpDir)
	t.Setenv("TEMP", tmpDir)
	if filepath.Clean(os.TempDir()) != filepath.Clean(tmpDir) {
		// GetTempPath2 ignores TMP and TEMP for processes running as SYSTEM.
		t.Skipf("os.TempDir() is %q, not the overridden %q", os.TempDir(), tmpDir)
	}

	origSendTo := sendToFunc
	t.Cleanup(func() { sendToFunc = origSendTo })
	sendToFunc = nil

	flareComp := getFlare(t, map[string]interface{}{"site": "localhost"})
	flareComp.providers = nil

	atc, err := rcclienttypes.ParseConfigAgentTask([]byte(`{"args":{"case_id":"12%","user_handle":"u@d.com"},"task_type":"flare","uuid":"uuid-1"}`), state.Metadata{})
	require.NoError(t, err)

	processed, taskErr := flareComp.onAgentTaskEvent(rcclienttypes.TaskFlare, atc)
	assert.True(t, processed)
	require.ErrorContains(t, taskErr, "invalid URL escape")

	entries, err := os.ReadDir(tmpDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "the flare archive should be removed when the upload cannot start")
}

func runFlareTestScenarios(t *testing.T, testCfg map[string]interface{}, scenarios []struct {
	name        string
	task        string
	expSettings rcSettings
}, assertFunc func(fb types.FlareBuilder, expSettings rcSettings)) {
	for _, s := range scenarios {
		t.Run(s.name, func(t *testing.T) {
			flare := getFlare(t, testCfg)

			flare.providers = []*types.FlareFiller{
				types.NewFiller(func(_ context.Context, fb types.FlareBuilder) error {
					assertFunc(fb, s.expSettings)
					return nil
				}),
			}
			atc, err := rcclienttypes.ParseConfigAgentTask([]byte(s.task), state.Metadata{})
			assert.NoError(t, err)

			flare.onAgentTaskEvent(rcclienttypes.TaskFlare, atc)
		})
	}
}

func TestLocalFlareFileContent(t *testing.T) {
	var mockBuilder *helpers.FlareBuilderMock
	fbFactory = func(_ string, localFlare bool, flareArgs types.FlareArgs) (types.FlareBuilder, error) {
		mockBuilder = helpers.NewFlareBuilderMockWithArgs(t, localFlare, flareArgs)
		return mockBuilder, nil
	}
	defer func() { fbFactory = helpers.NewFlareBuilder }()

	errIpc := errors.New("connection refused")
	flareComp := getFlareWithParams(t, NewLocalParams("", "", "", "", "", ""), nil)
	// Override providers to prevent them from running past the timeout and writing into
	// t.TempDir()-backed flare directories during test cleanup.
	// This also avoids side-effects caused by default providers.
	// The "local" file under test is written before providers run, so this is safe to nil out.
	flareComp.providers = nil
	// Save() is a no-op in the mock and returns an error; the local file is still written.
	_, _ = flareComp.Create(types.ProfileData{}, 0, errIpc, []byte{})

	require.NotNil(t, mockBuilder)
	mockBuilder.AssertFileContentMatch(`unable to contact the agent to retrieve flare: connection refused`, "local")
	mockBuilder.AssertFileContentMatch(`Flare creation time: \d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}`, "local")
	mockBuilder.AssertFileContentMatch(`Go version: go\d+\.\d+`, "local")
}
