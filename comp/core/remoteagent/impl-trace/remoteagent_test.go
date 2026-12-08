// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package traceimpl

import (
	"context"
	"testing"
	"time"

	flarebuilder "github.com/DataDog/datadog-agent/comp/core/flare/builder"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"

	"github.com/DataDog/datadog-agent/comp/core/config"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	logdef "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	remoteagentdef "github.com/DataDog/datadog-agent/comp/core/remoteagent/def"
	coretelemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pbcore "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	fxutil "github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func newTestImpl(t *testing.T, providers ...func(context.Context, flarebuilder.FlareBuilder) error) *remoteagentImpl {
	t.Helper()

	fillers := make([]*flaretypes.FlareFiller, 0, len(providers))
	for _, p := range providers {
		fillers = append(fillers, flaretypes.NewFiller(p))
	}

	return &remoteagentImpl{
		log:             logmock.New(t),
		flareProviders:  fillers,
		providerTimeout: time.Second,
	}
}

func TestGetFlareFilesRunsProviders(t *testing.T) {
	resp, err := newTestImpl(t, func(_ context.Context, fb flarebuilder.FlareBuilder) error {
		return fb.AddFile("provider.txt", []byte("provider data"))
	}).GetFlareFiles(context.Background(), &pbcore.GetFlareFilesRequest{})
	if err != nil {
		t.Fatalf("GetFlareFiles returned an error: %v", err)
	}

	data, ok := resp.Files["provider.txt"]
	if !ok {
		t.Fatalf("expected provider.txt in the flare files, got %v", keys(resp.Files))
	}
	if string(data) != "provider data" {
		t.Errorf("expected provider.txt content %q, got %q", "provider data", data)
	}

	// The builder's own log file must come along.
	if _, ok := resp.Files["flare_creation.log"]; !ok {
		t.Errorf("expected a flare_creation.log file, got %v", keys(resp.Files))
	}
}

func keys(files map[string][]byte) []string {
	out := make([]string, 0, len(files))
	for k := range files {
		out = append(out, k)
	}
	return out
}

// TestNewComponentRunsGroupedFlareProviders verifies through the component's
// fx wiring that the flare providers registered in the fx graph are wired to
// the remote agent and served by GetFlareFiles.
func TestNewComponentRunsGroupedFlareProviders(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("remote_agent.registry.enabled", true)
	// Point the registry at a closed port: the component must build and serve
	// flare requests without a core agent to register with; the registration
	// just keeps retrying in the background.
	cfg.SetInTest("cmd_host", "127.0.0.1")
	cfg.SetInTest("cmd_port", 59999)

	grouped := flaretypes.NewFiller(func(_ context.Context, fb flarebuilder.FlareBuilder) error {
		return fb.AddFile("group.txt", []byte("group content"))
	})

	var comp remoteagentdef.Component
	app := fxtest.New(t,
		fx.Provide(func() config.Component { return cfg }),
		fx.Provide(func() ipc.Component { return ipcmock.New(t) }),
		fx.Provide(func() logdef.Component { return logmock.New(t) }),
		fx.Provide(func() coretelemetry.Component { return telemetryimpl.NewMock(t) }),
		fxutil.FxLifecycleAdapter(),
		// The same fx wiring the fx-trace module installs, built here directly
		// because the package's test cannot import the module that provides it.
		fxutil.Component(
			fxutil.ProvideComponentConstructor(NewComponent),
			fxutil.ProvideOptional[remoteagentdef.Component](),
			fx.Invoke(func(_ remoteagentdef.Component) {}),
		),
		fx.Provide(func() flaretypes.Provider {
			return flaretypes.Provider{FlareFiller: grouped}
		}),
		fx.Populate(&comp),
	)
	app.RequireStart()
	defer app.RequireStop()

	impl, ok := comp.(*remoteagentImpl)
	require.True(t, ok, "the fx graph did not build the trace remote agent")

	resp, err := impl.GetFlareFiles(context.Background(), &pbcore.GetFlareFilesRequest{})
	require.NoError(t, err)
	require.Equal(t, "group content", string(resp.Files["group.txt"]), "the grouped flare provider was not collected, got %v", resp.Files)
}
