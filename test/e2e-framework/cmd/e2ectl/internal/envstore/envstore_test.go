// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package envstore

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testConfig(t *testing.T, base string) *config.File {
	t.Helper()
	f, err := config.Parse([]byte("schema: 1\nenvironment:\n  base: " + base + "\n"))
	require.NoError(t, err)
	return f
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := At(t.TempDir())
	require.NoError(t, err)
	return store
}

func TestCreateGetList(t *testing.T) {
	store := newTestStore(t)

	entry, err := store.Create("dev", testConfig(t, "kind"), Meta{})
	require.NoError(t, err)
	assert.Equal(t, "dev", entry.Meta.Name)
	assert.Equal(t, "kind", entry.Meta.Base)
	assert.Equal(t, StatusProvisioning, entry.Meta.Status, "a new environment starts provisioning")
	assert.NotZero(t, entry.Meta.CreatedAt)

	// The stored config copy round-trips.
	cfg, err := entry.LoadConfig()
	require.NoError(t, err)
	assert.Equal(t, "kind", cfg.Environment.Base)

	got, err := store.Get("dev")
	require.NoError(t, err)
	assert.Equal(t, entry.Meta, got.Meta)

	list, err := store.List()
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "dev", list[0].Name)
}

func TestCreateRefusesReuse(t *testing.T) {
	store := newTestStore(t)
	_, err := store.Create("dev", testConfig(t, "kind"), Meta{})
	require.NoError(t, err)
	_, err = store.Create("dev", testConfig(t, "kind"), Meta{})
	require.ErrorContains(t, err, `environment "dev" already exists`)
}

func TestCreateRequiresNameAndSource(t *testing.T) {
	store := newTestStore(t)
	_, err := store.Create("", testConfig(t, "kind"), Meta{})
	require.ErrorContains(t, err, "environment name is required")

	// A File that was never parsed carries no source to store.
	_, err = store.Create("dev", &config.File{}, Meta{})
	require.ErrorContains(t, err, "parsed source")
}

// A name travels into a directory RemoveAll, a kind cluster name, a docker
// container name, an ssh alias and a kubeconfig context: reject the ones
// that would escape the store or break any of those.
func TestCreateRejectsUnsafeNames(t *testing.T) {
	store := newTestStore(t)
	for _, name := range []string{"../..", "..", "a/b", "/abs", "sp ace", "", ".hidden", "-dash", "tab\tname"} {
		_, err := store.Create(name, testConfig(t, "kind"), Meta{})
		require.Error(t, err, "name %q", name)
	}
	_, err := store.Get("../..")
	require.Error(t, err, "Get must reject the same names (it is the gate for stop)")
	_, err = store.Get("sp ace")
	require.Error(t, err, "Get must reject the same names (it is the gate for stop)")

	// Safe names still work, including the ones the derived names build on.
	for _, name := range []string{"dev", "Dev-1", "a.b_c-d"} {
		_, err := store.Create(name, testConfig(t, "kind"), Meta{})
		require.NoError(t, err, "name %q", name)
	}
}

func TestGetMissing(t *testing.T) {
	store := newTestStore(t)
	_, err := store.Get("nope")
	require.ErrorContains(t, err, `no environment named "nope"`)
}

func TestListEmpty(t *testing.T) {
	store := newTestStore(t)
	list, err := store.List()
	require.NoError(t, err)
	assert.Empty(t, list)
}

func TestUpdateMetaAndDelete(t *testing.T) {
	store := newTestStore(t)
	entry, err := store.Create("dev", testConfig(t, "kind"), Meta{})
	require.NoError(t, err)

	entry.Meta.Status = StatusReady
	require.NoError(t, store.UpdateMeta(entry))
	got, err := store.Get("dev")
	require.NoError(t, err)
	assert.Equal(t, StatusReady, got.Meta.Status)

	require.NoError(t, store.Delete("dev"))
	list, err := store.List()
	require.NoError(t, err)
	assert.Empty(t, list)
}

func TestListSkipsHalfCreatedEntries(t *testing.T) {
	store := newTestStore(t)
	_, err := store.Create("dev", testConfig(t, "kind"), Meta{})
	require.NoError(t, err)
	// A directory without meta.json (e.g. a crashed create) is skipped, not fatal.
	require.NoError(t, os.MkdirAll(filepath.Join(store.EnvsDir(), "broken"), 0o755))

	list, err := store.List()
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "dev", list[0].Name)
}
