// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package daemon

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

func TestSetTaskState(t *testing.T) {
	db, err := newTaskDB(filepath.Join(t.TempDir(), "test.db"))
	assert.NoError(t, err)
	defer db.Close()

	task1 := requestState{
		Package:   "test-package1",
		ID:        "test-id1",
		State:     core.TaskState_ERROR,
		Err:       "test-error",
		ErrorCode: 1,
	}
	err = db.SetTaskState(task1)
	assert.NoError(t, err)

	task2 := requestState{
		Package: "test-package2",
		ID:      "test-id2",
		State:   core.TaskState_DONE,
	}
	err = db.SetTaskState(task2)
	assert.NoError(t, err)

	tasks, err := db.GetTasksState()
	assert.NoError(t, err)
	assert.Len(t, tasks, 2)
	assert.Equal(t, task1, tasks["test-package1"])
	assert.Equal(t, task2, tasks["test-package2"])
}

func requireFileMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, want, info.Mode().Perm())
}

func TestTaskDBFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix file modes do not apply on Windows")
	}

	t.Run("new database is owner-only", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "tasks.db")
		db, err := newTaskDB(dbPath)
		require.NoError(t, err)
		defer db.Close()

		requireFileMode(t, dbPath, 0600)
	})

	t.Run("existing database is restricted and keeps its tasks", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "tasks.db")
		db, err := newTaskDB(dbPath)
		require.NoError(t, err)
		task := requestState{Package: "test-package", ID: "test-id", State: core.TaskState_DONE}
		require.NoError(t, db.SetTaskState(task))
		require.NoError(t, db.Close())
		require.NoError(t, os.Chmod(dbPath, 0644))

		db, err = newTaskDB(dbPath)
		require.NoError(t, err)
		defer db.Close()

		requireFileMode(t, dbPath, 0600)
		tasks, err := db.GetTasksState()
		require.NoError(t, err)
		assert.Equal(t, map[string]requestState{"test-package": task}, tasks)
	})

	t.Run("symlink to a file outside the directory is not followed", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "target.db")
		bdb, err := bbolt.Open(target, 0644, nil)
		require.NoError(t, err)
		require.NoError(t, bdb.Close())
		require.NoError(t, os.Chmod(target, 0644))
		dbPath := filepath.Join(t.TempDir(), "tasks.db")
		require.NoError(t, os.Symlink(target, dbPath))

		db, err := newTaskDB(dbPath)
		if err == nil {
			db.Close()
		}
		assert.Error(t, err)
		requireFileMode(t, target, 0644)
	})
}
