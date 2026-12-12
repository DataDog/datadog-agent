// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package start

import (
	"testing"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnameimpl "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameimpl"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	runner "github.com/DataDog/datadog-agent/comp/metadata/runner/def"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	serverlessenv "github.com/DataDog/datadog-agent/pkg/serverless/env"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

func TestStartCommand(t *testing.T) {
	for _, tc := range []struct {
		name      string
		extension string
	}{
		{"host", "0"},
		{"AAS", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(serverlessenv.AzureAppServicesEnvVar, tc.extension)
			// Validate the complete command graph without starting real services.
			// Provider construction is covered with mocks below.
			fxutil.TestOneShot(t, func() {
				cmd := &cobra.Command{Use: "test"}
				cmd.AddCommand(MakeCommand("defaultLogFile"))
				cmd.SetArgs([]string{"start", "--cfgpath", "PATH"})
				require.NoError(t, cmd.Execute())
			})
		})
	}
}

func TestMetadataModulesSelectProviders(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		extension            string
		enabled              bool
		wantPrimaryProviders int
		wantRegularProviders int
	}{
		{"host", "0", false, 1, 2},
		{"host ignores AAS flag", "0", true, 1, 2},
		{"extension disabled", "1", false, 0, 0},
		{"extension enabled", "1", true, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(serverlessenv.AzureAppServicesEnvVar, tc.extension)
			var providers struct {
				fx.In
				Primary []runner.MetadataProvider `group:"metadata_provider_primary,soft"`
				Regular []runner.MetadataProvider `group:"metadata_provider,soft"`
			}
			app := fx.New(
				fx.NopLogger,
				fxutil.FxLifecycleAdapter(),
				fx.Provide(func() config.Component {
					return config.NewMockWithOverrides(t, map[string]any{
						"serverless.aas_extension_metadata_enabled": tc.enabled,
						"enable_metadata_collection":                true,
						"inventories_enabled":                       true,
					})
				}),
				fx.Provide(func() log.Component { return logmock.New(t) }),
				hostnameimpl.MockModule(),
				fx.Provide(func() serializer.MetricSerializer { return nil }),
				fx.Provide(func() ipc.HTTPClient { return nil }),
				metadataModules(),
				// Startup requests only the shared runner. Provider activation must
				// come from the selected module, not this soft inspection group.
				fx.Invoke(func(_ runner.Component) {}),
				fx.Populate(&providers),
			)
			require.NoError(t, app.Err())
			require.Len(t, runner.GetAndFilterProviders(providers.Primary), tc.wantPrimaryProviders)
			require.Len(t, runner.GetAndFilterProviders(providers.Regular), tc.wantRegularProviders)
		})
	}
}
