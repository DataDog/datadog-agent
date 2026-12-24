// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package dogstatsdstats

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/cmd/agent/command"
	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/comp/core/config"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	serverdebugimpl "github.com/DataDog/datadog-agent/comp/dogstatsd/serverDebug/impl"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

// statsPayload mimics the body served by the Agent's /agent/dogstatsd-stats endpoint.
const statsPayload = `{"8317062958452473350":{"name":"custom.metric","count":3,"last_seen":"2026-12-15T10:00:00Z","tags":"env:test"}}`

func TestCommand(t *testing.T) {
	fxutil.TestOneShotSubcommand(t,
		Commands(&command.GlobalParams{}),
		[]string{"dogstatsd-stats", "--json"},
		requestDogstatsdStats,
		func(cliParams *cliParams, _ core.BundleParams) {
			require.True(t, cliParams.jsonStatus)
		})
}

// withStdin makes os.Stdin read input for the rest of the test, so that the
// overwrite confirmation prompt gets an answer.
func withStdin(t *testing.T, input string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "stdin")
	require.NoError(t, os.WriteFile(path, []byte(input), 0600))
	f, err := os.Open(path)
	require.NoError(t, err)

	orig := os.Stdin
	os.Stdin = f
	t.Cleanup(func() {
		os.Stdin = orig
		_ = f.Close()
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
// serves statsPayload, and returns the command's stdout and error.
func runDogstatsdStats(t *testing.T, params *cliParams) (string, error) {
	t.Helper()

	// These tests cover the core Agent serving DogStatsD. ADP is on by default
	// on supported hosts, and the command refuses to run when ADP owns
	// DogStatsD, so turn it off explicitly.
	t.Setenv("DD_ADP_ENABLED", "")
	cfg := config.NewMock(t)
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
	var err error
	stdout := captureStdout(t, func() {
		err = requestDogstatsdStats(logmock.New(t), cfg, params, ipcComp.GetClient())
	})
	return stdout, err
}

func TestWriteFileFailureReturnsError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing-dir", "dogstatsd-stats.txt")

	stdout, err := runDogstatsdStats(t, &cliParams{dsdStatsFilePath: path})

	require.Error(t, err, "a failed write must make the command exit nonzero")
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.Contains(t, err.Error(), "could not write the dogstatsd stats file (is the location writable by the dd-agent user?)")
	assert.Contains(t, err.Error(), path)
	assert.NotContains(t, stdout, "Dogstatsd stats written in")
	assert.NoFileExists(t, path)
}

func TestWriteFileSuccess(t *testing.T) {
	want, err := serverdebugimpl.FormatDebugStats([]byte(statsPayload))
	require.NoError(t, err)

	tests := []struct {
		name    string
		params  cliParams
		content string
	}{
		{name: "text", params: cliParams{}, content: want},
		{name: "json", params: cliParams{jsonStatus: true}, content: statsPayload},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "dogstatsd-stats.txt")
			tt.params.dsdStatsFilePath = path

			stdout, err := runDogstatsdStats(t, &tt.params)

			require.NoError(t, err)
			assert.Contains(t, stdout, "Dogstatsd stats written in: "+path+"\n")
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tt.content, string(content))
		})
	}
}

func TestWriteFileOverwriteConfirmation(t *testing.T) {
	const previous = "previous capture"

	tests := []struct {
		name    string
		answer  string
		content string
		stdout  string
	}{
		{name: "accepted", answer: "y\n", content: statsPayload, stdout: "Dogstatsd stats written in: "},
		{name: "declined", answer: "n\n", content: previous, stdout: "Canceling.\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "dogstatsd-stats.json")
			require.NoError(t, os.WriteFile(path, []byte(previous), 0644))
			withStdin(t, tt.answer)

			stdout, err := runDogstatsdStats(t, &cliParams{jsonStatus: true, dsdStatsFilePath: path})

			require.NoError(t, err)
			assert.Contains(t, stdout, "'"+path+"' already exists, do you want to overwrite it? [y/N]")
			assert.Contains(t, stdout, tt.stdout)
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tt.content, string(content))
		})
	}
}
