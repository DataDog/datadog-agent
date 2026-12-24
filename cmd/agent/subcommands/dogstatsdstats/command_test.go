// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package dogstatsdstats

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/cmd/agent/command"
	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/comp/core/config"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

const (
	banner = "Getting the dogstatsd stats from the agent.\n\n"

	// statsPayload mimics the body served by the Agent's /agent/dogstatsd-stats endpoint.
	statsPayload = `{"8317062958452473350":{"name":"custom.metric","count":3,"last_seen":"2026-12-15T10:00:00Z","tags":"env:test"}}`
)

func TestCommand(t *testing.T) {
	fxutil.TestOneShotSubcommand(t,
		Commands(&command.GlobalParams{}),
		[]string{"dogstatsd-stats", "--json"},
		requestDogstatsdStats,
		func(cliParams *cliParams, _ core.BundleParams) {
			require.True(t, cliParams.jsonStatus)
		})
}

// captureStdout runs f and returns what it wrote to os.Stdout.
func captureStdout(t *testing.T, f func()) string {
	t.Helper()

	r, w, err := os.Pipe()
	require.NoError(t, err)

	// Buffered so the reader can always finish, even if nobody receives.
	done := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- b
	}()

	orig := os.Stdout
	os.Stdout = w
	// Restore stdout and release the pipe even if f stops the test early:
	// closing w ends the reader goroutine.
	defer func() {
		os.Stdout = orig
		_ = w.Close()
		_ = r.Close()
	}()

	f()

	os.Stdout = orig
	require.NoError(t, w.Close())
	return string(<-done)
}

// runDogstatsdStats calls the command against a mock Agent IPC server that
// serves statsPayload, and returns the command's stdout.
func runDogstatsdStats(t *testing.T, params *cliParams) string {
	t.Helper()

	cfg := config.NewMock(t)
	// The command only runs when the core Agent serves DogStatsD. Host installs
	// default to the Agent Data Plane, so turn it off explicitly.
	t.Setenv("DD_ADP_ENABLED", "")
	cfg.SetInTest("data_plane.enabled", false)
	ipcComp := ipcmock.New(t)
	ipcComp.NewMockServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/agent/dogstatsd-stats" || r.Method != http.MethodGet {
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(statsPayload))
	}))

	params.GlobalParams = &command.GlobalParams{}
	return captureStdout(t, func() {
		require.NoError(t, requestDogstatsdStats(logmock.New(t), cfg, params, ipcComp.GetClient()))
	})
}

func TestJSONOutputIsValidJSON(t *testing.T) {
	tests := []struct {
		name   string
		params cliParams
		// indented reports whether the output must be pretty-printed.
		indented bool
	}{
		{name: "json", params: cliParams{jsonStatus: true}},
		{name: "pretty-json", params: cliParams{prettyPrintJSON: true}, indented: true},
		{name: "json and pretty-json", params: cliParams{jsonStatus: true, prettyPrintJSON: true}, indented: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout := runDogstatsdStats(t, &tt.params)

			assert.NotContains(t, stdout, "Getting the dogstatsd stats")
			require.Truef(t, json.Valid([]byte(stdout)), "stdout is not valid JSON:\n%s", stdout)
			assert.JSONEq(t, statsPayload, stdout)
			if tt.indented {
				assert.Contains(t, stdout, "{\n  \"8317062958452473350\": {\n    \"name\": \"custom.metric\"")
			} else {
				assert.Equal(t, statsPayload+"\n", stdout)
			}
		})
	}
}

func TestTextOutputKeepsBanner(t *testing.T) {
	stdout := runDogstatsdStats(t, &cliParams{})

	require.True(t, strings.HasPrefix(stdout, banner), "stdout does not start with the banner:\n%s", stdout)
	assert.Contains(t, stdout, "custom.metric")
	assert.Contains(t, stdout, "env:test")
}

func TestJSONOutputToFile(t *testing.T) {
	tests := []struct {
		name   string
		params cliParams
	}{
		{name: "json", params: cliParams{jsonStatus: true}},
		{name: "pretty-json", params: cliParams{prettyPrintJSON: true}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "dogstatsd-stats.json")
			tt.params.dsdStatsFilePath = path

			stdout := runDogstatsdStats(t, &tt.params)

			assert.Equal(t, "Dogstatsd stats written in: "+path+"\n", stdout)
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Truef(t, json.Valid(content), "file is not valid JSON:\n%s", content)
			assert.JSONEq(t, statsPayload, string(content))
		})
	}
}
