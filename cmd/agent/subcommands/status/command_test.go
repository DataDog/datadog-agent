// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package status

import (
	"encoding/json"
	"io"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/cmd/agent/command"
	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func TestStatusCommand(t *testing.T) {
	defer os.Unsetenv("DD_AUTOCONFIG_FROM_ENVIRONMENT") // undo os.Setenv by RunE
	fxutil.TestOneShotSubcommand(t,
		Commands(&command.GlobalParams{}),
		[]string{"status", "-j"},
		statusCmd,
		func(cliParams *cliParams, _ core.BundleParams) {
			require.Empty(t, cliParams.args)
			require.Equal(t, true, cliParams.jsonStatus)
		})
}

func TestComponentStatusCommand(t *testing.T) {
	defer os.Unsetenv("DD_AUTOCONFIG_FROM_ENVIRONMENT") // undo os.Setenv by RunE
	fxutil.TestOneShotSubcommand(t,
		Commands(&command.GlobalParams{}),
		[]string{"status", "component", "abc"},
		statusCmd,
		func(cliParams *cliParams, _ core.BundleParams) {
			require.Equal(t, []string{"component", "abc"}, cliParams.args)
			require.Equal(t, false, cliParams.jsonStatus)
		})
}

func TestStatusJSONSuppressesConsoleLogging(t *testing.T) {
	tests := []struct {
		name              string
		args              []string
		wantJSON          bool
		wantPrettyJSON    bool
		wantLogLevel      string
		wantLogToConsole  bool
	}{
		{
			name:             "json flag disables console logging and env override",
			args:             []string{"status", "--json"},
			wantJSON:         true,
			wantLogLevel:     "off",
			wantLogToConsole: false,
		},
		{
			name:             "pretty-json flag disables console logging and env override",
			args:             []string{"status", "--pretty-json"},
			wantPrettyJSON:   true,
			wantLogLevel:     "off",
			wantLogToConsole: false,
		},
		{
			name:             "text status preserves env override and console logging",
			args:             []string{"status"},
			wantLogLevel:     "info",
			wantLogToConsole: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DD_LOG_LEVEL", "info")
			t.Cleanup(func() { os.Unsetenv("DD_AUTOCONFIG_FROM_ENVIRONMENT") })

			fxutil.TestOneShotSubcommand(t,
				Commands(&command.GlobalParams{}),
				tc.args,
				statusCmd,
				func(cliParams *cliParams, bundleParams core.BundleParams) {
					require.Equal(t, tc.wantJSON, cliParams.jsonStatus)
					require.Equal(t, tc.wantPrettyJSON, cliParams.prettyPrintJSON)
					require.Equal(t, tc.wantLogLevel, bundleParams.LogParams.LogLevelFn(nil))
					require.Equal(t, tc.wantLogToConsole, bundleParams.LogParams.LogToConsoleFn(nil))
				})
		})
	}
}

func TestRenderResponseJSONOutput(t *testing.T) {
	payload := []byte(`{"version":"7.0.0","pid":123}`)

	for _, tc := range []struct {
		name   string
		params *cliParams
	}{
		{name: "json", params: &cliParams{jsonStatus: true}},
		{name: "pretty-json", params: &cliParams{prettyPrintJSON: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origStdout := os.Stdout
			r, w, err := os.Pipe()
			require.NoError(t, err)
			os.Stdout = w
			t.Cleanup(func() { os.Stdout = origStdout })

			err = renderResponse(payload, tc.params)
			require.NoError(t, w.Close())
			require.NoError(t, err)

			out, err := io.ReadAll(r)
			require.NoError(t, err)

			var parsed map[string]any
			require.NoError(t, json.Unmarshal(out, &parsed))
			require.Equal(t, "7.0.0", parsed["version"])
		})
	}
}
