// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package clusteragent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	diagnose "github.com/DataDog/datadog-agent/comp/core/diagnose/def"
	flarehelpers "github.com/DataDog/datadog-agent/comp/core/flare/helpers"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	"github.com/DataDog/datadog-agent/comp/core/status"
	rcclienttypes "github.com/DataDog/datadog-agent/comp/remote-config/rcclient/types"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
)

// buildAgentTaskConfigJSON constructs an AgentTaskConfig from a raw JSON task payload.
// Use this helper when args values may contain characters that would break the simple
// string-concatenation approach in buildAgentTaskConfig (e.g. JSON arrays in "tags").
func buildAgentTaskConfigJSON(t *testing.T, rawJSON string) rcclienttypes.AgentTaskConfig {
	t.Helper()
	task, err := rcclienttypes.ParseConfigAgentTask([]byte(rawJSON), state.Metadata{})
	require.NoError(t, err)
	return task
}

func buildAgentTaskConfig(t *testing.T, taskType, uuid string, args map[string]string) rcclienttypes.AgentTaskConfig {
	t.Helper()
	data := []byte(`{"task_type":"` + taskType + `","uuid":"` + uuid + `","args":{`)
	first := true
	for k, v := range args {
		if !first {
			data = append(data, ',')
		}
		data = append(data, []byte(`"`+k+`":"`+v+`"`)...)
		first = false
	}
	data = append(data, []byte(`}}`)...)
	task, err := rcclienttypes.ParseConfigAgentTask(data, state.Metadata{})
	require.NoError(t, err)
	return task
}

func TestHandleRCFlareTask_MissingCaseID(t *testing.T) {
	cfg := configmock.New(t)
	task := buildAgentTaskConfig(t, "flare", "uuid-1", map[string]string{
		"user_handle": "test@example.com",
	})

	err := HandleRCFlareTask(task, cfg, nil, nil, nil)
	assert.ErrorContains(t, err, "case_id")
}

func TestHandleRCFlareTask_MissingUserHandle(t *testing.T) {
	cfg := configmock.New(t)
	task := buildAgentTaskConfig(t, "flare", "uuid-2", map[string]string{
		"case_id": "12345",
	})

	err := HandleRCFlareTask(task, cfg, nil, nil, nil)
	assert.ErrorContains(t, err, "user_handle")
}

func TestHandleRCFlareTask_CreateArchiveError(t *testing.T) {
	origCreate := createDCAArchiveFunc
	t.Cleanup(func() { createDCAArchiveFunc = origCreate })

	createDCAArchiveFunc = func(_ pkgconfigmodel.Reader, _ bool, _, _ string, _ ProfileData, _ flaretypes.FlareArgs, _ status.Component, _ diagnose.Component, _ ipc.Component) (string, error) {
		return "", errors.New("archive creation failed")
	}

	cfg := configmock.New(t)
	task := buildAgentTaskConfig(t, "flare", "uuid-3", map[string]string{
		"case_id":     "12345",
		"user_handle": "test@example.com",
	})

	err := HandleRCFlareTask(task, cfg, nil, nil, nil)
	assert.ErrorContains(t, err, "failed to create cluster-agent flare")
	assert.ErrorContains(t, err, "archive creation failed")
}

func TestHandleRCFlareTask_SendError(t *testing.T) {
	origCreate := createDCAArchiveFunc
	origSend := sendFlareFunc
	t.Cleanup(func() {
		createDCAArchiveFunc = origCreate
		sendFlareFunc = origSend
	})

	archivePath := filepath.Join(t.TempDir(), "fake-flare.zip")
	createDCAArchiveFunc = func(_ pkgconfigmodel.Reader, _ bool, _, _ string, _ ProfileData, _ flaretypes.FlareArgs, _ status.Component, _ diagnose.Component, _ ipc.Component) (string, error) {
		return archivePath, nil
	}
	sendFlareFunc = func(_ pkgconfigmodel.Reader, _, _, _, _, _, _ string, _ flarehelpers.FlareSource) (string, error) {
		return "", errors.New("send failed")
	}

	cfg := configmock.New(t)
	task := buildAgentTaskConfig(t, "flare", "uuid-4", map[string]string{
		"case_id":     "12345",
		"user_handle": "test@example.com",
	})

	err := HandleRCFlareTask(task, cfg, nil, nil, nil)
	assert.ErrorContains(t, err, "send failed")
}

func TestHandleRCFlareTask_HappyPath(t *testing.T) {
	origCreate := createDCAArchiveFunc
	origSend := sendFlareFunc
	origIdentity := getClusterAgentIdentityFunc
	t.Cleanup(func() {
		createDCAArchiveFunc = origCreate
		sendFlareFunc = origSend
		getClusterAgentIdentityFunc = origIdentity
	})

	// Use a real temp file to verify it gets removed after successful upload.
	tmpPath := filepath.Join(t.TempDir(), "datadog-agent-2026-09-14T19-55-00Z-info.zip")
	require.NoError(t, os.WriteFile(tmpPath, nil, 0600))

	var capturedArchivePath, capturedCaseID, capturedUserHandle string
	var capturedSource flarehelpers.FlareSource

	createDCAArchiveFunc = func(_ pkgconfigmodel.Reader, _ bool, _, _ string, _ ProfileData, _ flaretypes.FlareArgs, _ status.Component, _ diagnose.Component, _ ipc.Component) (string, error) {
		return tmpPath, nil
	}
	getClusterAgentIdentityFunc = func() (string, string, string, error) {
		return "squirtle-b", "datadog-agent", "datadog-agent-cluster-agent-abc123", nil
	}
	sendFlareFunc = func(_ pkgconfigmodel.Reader, archivePath, caseID, userHandle, _, _, _ string, source flarehelpers.FlareSource) (string, error) {
		capturedArchivePath = archivePath
		capturedCaseID = caseID
		capturedUserHandle = userHandle
		capturedSource = source
		return "flare sent", nil
	}

	cfg := configmock.New(t)
	task := buildAgentTaskConfig(t, "flare", "uuid-5", map[string]string{
		"case_id":     "99999",
		"user_handle": "support@example.com",
	})

	err := HandleRCFlareTask(task, cfg, nil, nil, nil)
	require.NoError(t, err)
	expectedArchivePath := filepath.Join(filepath.Dir(tmpPath), "datadog-agent-squirtle-b__datadog-agent__datadog-agent-cluster-agent-abc123__2026-09-14T19-55-00Z-info.zip")
	assert.Equal(t, expectedArchivePath, capturedArchivePath)
	assert.Equal(t, "99999", capturedCaseID)
	assert.Equal(t, "support@example.com", capturedUserHandle)
	assert.Equal(t, flarehelpers.NewRemoteConfigFlareSource("uuid-5"), capturedSource)
	_, statErr := os.Stat(expectedArchivePath)
	assert.True(t, os.IsNotExist(statErr), "flare archive should be removed after successful upload")
}

func TestRenameClusterAgentFlareArchive_RenameFailureKeepsOriginal(t *testing.T) {
	originalPath := filepath.Join(t.TempDir(), "datadog-agent-flare.zip")
	require.NoError(t, os.WriteFile(originalPath, nil, 0600))

	archivePath := renameClusterAgentFlareArchive(originalPath, "cluster", "namespace", strings.Repeat("a", 300))
	assert.Equal(t, originalPath, archivePath)
	assert.FileExists(t, originalPath)
}

func TestHandleRCFlareTask_RemovesArchiveOnSendError(t *testing.T) {
	origCreate := createDCAArchiveFunc
	origSend := sendFlareFunc
	origIdentity := getClusterAgentIdentityFunc
	t.Cleanup(func() {
		createDCAArchiveFunc = origCreate
		sendFlareFunc = origSend
		getClusterAgentIdentityFunc = origIdentity
	})

	tmpDir := t.TempDir()
	createDCAArchiveFunc = func(_ pkgconfigmodel.Reader, _ bool, _, _ string, _ ProfileData, _ flaretypes.FlareArgs, _ status.Component, _ diagnose.Component, _ ipc.Component) (string, error) {
		f, err := os.CreateTemp(tmpDir, "datadog-agent-*-info.zip")
		if err != nil {
			return "", err
		}
		return f.Name(), f.Close()
	}
	// Stub the identity so the test covers removal of the renamed archive.
	getClusterAgentIdentityFunc = func() (string, string, string, error) {
		return "cluster", "namespace", "pod", nil
	}
	var sentPaths []string
	sendFlareFunc = func(_ pkgconfigmodel.Reader, archivePath, _, _, _, _, _ string, _ flarehelpers.FlareSource) (string, error) {
		require.FileExists(t, archivePath)
		sentPaths = append(sentPaths, archivePath)
		return "", errors.New("send failed")
	}

	cfg := configmock.New(t)
	for _, uuid := range []string{"uuid-6", "uuid-7", "uuid-8"} {
		task := buildAgentTaskConfig(t, "flare", uuid, map[string]string{
			"case_id":     "12345",
			"user_handle": "test@example.com",
		})
		err := HandleRCFlareTask(task, cfg, nil, nil, nil)
		assert.ErrorContains(t, err, "send failed")
	}

	require.Len(t, sentPaths, 3)
	for _, p := range sentPaths {
		assert.Contains(t, filepath.Base(p), "cluster__namespace__pod__")
	}
	entries, err := os.ReadDir(tmpDir)
	require.NoError(t, err)
	assert.Empty(t, entries, "flare archives should be removed when the upload fails")
}

func TestHandleRCFlareTask_SourceAndTagsForwarded(t *testing.T) {
	origCreate := createDCAArchiveFunc
	origSend := sendFlareFunc
	t.Cleanup(func() {
		createDCAArchiveFunc = origCreate
		sendFlareFunc = origSend
	})

	tmpFile, err := os.CreateTemp("", "flare-*.zip")
	require.NoError(t, err)
	tmpFile.Close()
	tmpPath := tmpFile.Name()
	t.Cleanup(func() { os.Remove(tmpPath) })

	createDCAArchiveFunc = func(_ pkgconfigmodel.Reader, _ bool, _, _ string, _ ProfileData, _ flaretypes.FlareArgs, _ status.Component, _ diagnose.Component, _ ipc.Component) (string, error) {
		return tmpPath, nil
	}

	var capturedSource flarehelpers.FlareSource
	sendFlareFunc = func(_ pkgconfigmodel.Reader, _, _, _, _, _, _ string, src flarehelpers.FlareSource) (string, error) {
		capturedSource = src
		return "ok", nil
	}

	cfg := configmock.New(t)
	task := buildAgentTaskConfigJSON(t,
		`{"task_type":"flare","uuid":"uuid-7","args":{"case_id":"1","user_handle":"u@d.com","source":"automation","tags":"[\"env:prod\",\"team:platform\"]"}}`,
	)

	err = HandleRCFlareTask(task, cfg, nil, nil, nil)
	require.NoError(t, err)

	expSource := flarehelpers.NewRemoteConfigFlareSource("uuid-7").WithFlareSourceTags("automation", []string{"env:prod", "team:platform"})
	assert.Equal(t, expSource, capturedSource)
}

func TestHandleRCFlareTask_MalformedTagsIgnored(t *testing.T) {
	origCreate := createDCAArchiveFunc
	origSend := sendFlareFunc
	t.Cleanup(func() {
		createDCAArchiveFunc = origCreate
		sendFlareFunc = origSend
	})

	tmpFile, err := os.CreateTemp("", "flare-*.zip")
	require.NoError(t, err)
	tmpFile.Close()
	tmpPath := tmpFile.Name()
	t.Cleanup(func() { os.Remove(tmpPath) })

	createDCAArchiveFunc = func(_ pkgconfigmodel.Reader, _ bool, _, _ string, _ ProfileData, _ flaretypes.FlareArgs, _ status.Component, _ diagnose.Component, _ ipc.Component) (string, error) {
		return tmpPath, nil
	}

	var capturedSource flarehelpers.FlareSource
	sendFlareFunc = func(_ pkgconfigmodel.Reader, _, _, _, _, _, _ string, src flarehelpers.FlareSource) (string, error) {
		capturedSource = src
		return "ok", nil
	}

	cfg := configmock.New(t)
	task := buildAgentTaskConfigJSON(t,
		`{"task_type":"flare","uuid":"uuid-8","args":{"case_id":"1","user_handle":"u@d.com","tags":"not-json"}}`,
	)

	err = HandleRCFlareTask(task, cfg, nil, nil, nil)
	require.NoError(t, err, "malformed tags should not cause the flare to fail")

	// tags should be nil (ignored), source empty
	expSource := flarehelpers.NewRemoteConfigFlareSource("uuid-8").WithFlareSourceTags("", nil)
	assert.Equal(t, expSource, capturedSource)
}

func TestHandleRCFlareTask_LogFile(t *testing.T) {
	origCreate := createDCAArchiveFunc
	origSend := sendFlareFunc
	t.Cleanup(func() {
		createDCAArchiveFunc = origCreate
		sendFlareFunc = origSend
	})

	var capturedLogFile string
	archivePath := filepath.Join(t.TempDir(), "fake-flare.zip")
	createDCAArchiveFunc = func(_ pkgconfigmodel.Reader, _ bool, _, logFile string, _ ProfileData, _ flaretypes.FlareArgs, _ status.Component, _ diagnose.Component, _ ipc.Component) (string, error) {
		capturedLogFile = logFile
		return archivePath, nil
	}
	sendFlareFunc = func(_ pkgconfigmodel.Reader, _, _, _, _, _, _ string, _ flarehelpers.FlareSource) (string, error) {
		return "ok", nil
	}

	task := buildAgentTaskConfig(t, "flare", "uuid-logfile", map[string]string{
		"case_id":     "12345",
		"user_handle": "test@example.com",
	})

	t.Run("unconfigured log_file falls back to the cluster-agent's default log file", func(t *testing.T) {
		// Cluster-agent doesn't register its own default for "log_file", so an
		// unconfigured value resolves to the generic agent default
		// (defaultpaths.GetDefaultLogFile()), not "".
		cfg := configmock.New(t)
		err := HandleRCFlareTask(task, cfg, nil, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, defaultpaths.GetDefaultDCALogFile(), capturedLogFile)
	})

	t.Run("explicitly configured log_file is preserved", func(t *testing.T) {
		cfg := configmock.New(t)
		cfg.Set("log_file", "/custom/cluster-agent.log", pkgconfigmodel.SourceAgentRuntime)
		err := HandleRCFlareTask(task, cfg, nil, nil, nil)
		require.NoError(t, err)
		assert.Equal(t, "/custom/cluster-agent.log", capturedLogFile)
	})
}

func TestHandleRCFlareTask_ProfilingArgs(t *testing.T) {
	origCreate := createDCAArchiveFunc
	origSend := sendFlareFunc
	t.Cleanup(func() {
		createDCAArchiveFunc = origCreate
		sendFlareFunc = origSend
	})

	var capturedArgs flaretypes.FlareArgs

	archivePath := filepath.Join(t.TempDir(), "fake-flare.zip")
	createDCAArchiveFunc = func(_ pkgconfigmodel.Reader, _ bool, _, _ string, _ ProfileData, args flaretypes.FlareArgs, _ status.Component, _ diagnose.Component, _ ipc.Component) (string, error) {
		capturedArgs = args
		return archivePath, nil
	}
	sendFlareFunc = func(_ pkgconfigmodel.Reader, _, _, _, _, _, _ string, _ flarehelpers.FlareSource) (string, error) {
		return "ok", nil
	}

	tests := []struct {
		name            string
		enableProfiling string
		wantDuration    time.Duration
	}{
		{
			name:            "enable_profiling=true uses config defaults",
			enableProfiling: "true",
			wantDuration:    30 * time.Second,
		},
		{
			name:            "enable_profiling=false disables profiling",
			enableProfiling: "false",
			wantDuration:    0,
		},
		{
			name:            "enable_profiling absent disables profiling",
			enableProfiling: "",
			wantDuration:    0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			capturedArgs = flaretypes.FlareArgs{}
			cfg := configmock.New(t)

			args := map[string]string{
				"case_id":     "12345",
				"user_handle": "test@example.com",
			}
			if tc.enableProfiling != "" {
				args["enable_profiling"] = tc.enableProfiling
			}

			task := buildAgentTaskConfig(t, "flare", "uuid-prof", args)
			err := HandleRCFlareTask(task, cfg, nil, nil, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.wantDuration, capturedArgs.ProfileDuration)
		})
	}
}
