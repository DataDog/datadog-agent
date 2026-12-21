// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !windows

package authoredscripts

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	rcmock "github.com/DataDog/datadog-agent/pkg/config/remote/client/mock"
	fleetcatalog "github.com/DataDog/datadog-agent/pkg/fleet/catalog"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testPackageDigest = "ea7829a6ebdaa464eb4fbfff4c72e6e63176df58a430a4b0b8dfb66f0e57149c"

type testPackageMaterializer struct {
	mu                sync.Mutex
	materializationID string
	materializeErr    error
	materializes      int
}

func (m *testPackageMaterializer) MaterializationID() string {
	return m.materializationID
}

func (m *testPackageMaterializer) Materialize(_ context.Context, descriptor Descriptor, destination string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.materializes++
	if m.materializeErr != nil {
		return m.materializeErr
	}

	manifest := fmt.Sprintf(`{
  "schema-version": "v1",
  "version": %q,
  "fqn": %q,
  "command": {"entrypoint": "run.sh"}
}
`, descriptor.Version, descriptor.FQN)
	artifact := LocalArtifact{Directory: destination}
	if err := os.MkdirAll(artifact.ScriptDirectory(), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(artifact.ScriptDirectory(), manifestFile), []byte(manifest), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(artifact.ScriptDirectory(), "run.sh"), []byte("#!/bin/sh\n"), 0o700)
}

func (m *testPackageMaterializer) materializationCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.materializes
}

func TestNewArtifactResolver(t *testing.T) {
	t.Run("requires materializer", func(t *testing.T) {
		resolver, err := NewArtifactResolver(t.TempDir(), nil, 0)
		require.ErrorContains(t, err, "materializer is required")
		assert.Nil(t, resolver)
	})

	t.Run("requires materialization ID", func(t *testing.T) {
		resolver, err := NewArtifactResolver(t.TempDir(), &testPackageMaterializer{}, 0)
		require.ErrorContains(t, err, "materialization ID is required")
		assert.Nil(t, resolver)
	})
}

func TestArtifactResolverResolveReusesValidArtifact(t *testing.T) {
	if runtime.GOOS == "aix" {
		t.Skip("gofrs/flock's fcntl backend on AIX allows only one lock per process per file, so multiple shared locks cannot be taken on the same artifact")
	}

	materializer := &testPackageMaterializer{materializationID: "test-linux-amd64"}
	cacheRoot := filepath.Join(t.TempDir(), "cache")
	resolver, err := NewArtifactResolver(cacheRoot, materializer, 0)
	require.NoError(t, err)
	descriptor := testArtifactDescriptor()

	first, err := resolver.Resolve(t.Context(), descriptor)
	require.NoError(t, err)
	defer func() { require.NoError(t, first.Release()) }()
	second, err := resolver.Resolve(t.Context(), descriptor)
	require.NoError(t, err)
	defer func() { require.NoError(t, second.Release()) }()

	assert.Equal(t, first.Directory, second.Directory)
	assert.Equal(t, filepath.Join(cacheRoot, "artifacts", descriptor.Package, artifactDigestIDPrefix+descriptor.SHA256, materializer.materializationID), first.Directory)
	assert.Equal(t, 1, materializer.materializationCount())
}

func TestArtifactResolverResolveRepairsInvalidArtifact(t *testing.T) {
	materializer := &testPackageMaterializer{materializationID: "test-linux-amd64"}
	resolver, err := NewArtifactResolver(filepath.Join(t.TempDir(), "cache"), materializer, 0)
	require.NoError(t, err)
	descriptor := testArtifactDescriptor()

	artifact, err := resolver.Resolve(t.Context(), descriptor)
	require.NoError(t, err)
	// A leased artifact is never repaired, so release it before corrupting it.
	require.NoError(t, artifact.Release())
	require.NoError(t, os.Remove(filepath.Join(artifact.ScriptDirectory(), "run.sh")))

	repaired, err := resolver.Resolve(t.Context(), descriptor)
	require.NoError(t, err)
	defer func() { require.NoError(t, repaired.Release()) }()
	assert.Equal(t, artifact.Directory, repaired.Directory)
	assert.Equal(t, 2, materializer.materializationCount())
}

func TestArtifactResolverFollowsRemoteCatalogSelection(t *testing.T) {
	client := rcmock.New()
	catalog, err := NewRemoteCatalog(client, testCatalogProduct)
	require.NoError(t, err)
	materializer := &testPackageMaterializer{materializationID: "test-layout"}
	resolver, err := NewArtifactResolver(t.TempDir(), materializer, 0)
	require.NoError(t, err)

	older := remotePackageVersion("0.0.1", testCatalogDigest)
	olderLatest := older
	olderLatest.Latest = true
	newer := remotePackageVersion("0.0.2", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	newerLatest := newer
	newerLatest.Latest = true

	steps := []struct {
		name         string
		packages     []fleetcatalog.Package
		want         fleetcatalog.Package
		materializes int
	}{
		{"initial version", []fleetcatalog.Package{olderLatest}, older, 1},
		{"upgrade", []fleetcatalog.Package{older, newerLatest}, newer, 2},
		{"cached upgrade", []fleetcatalog.Package{newerLatest, older}, newer, 2},
		{"rollback", []fleetcatalog.Package{newer, olderLatest}, older, 2},
	}
	directories := make(map[string]string)
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			status := applyRemoteCatalog(t, client, fleetcatalog.Catalog{Packages: step.packages})
			require.Equal(t, state.ApplyStateAcknowledged, status.State, status.Error)
			descriptor, err := catalog.Lookup(testExecutionFQN)
			require.NoError(t, err)
			require.Equal(t, step.want.Version, descriptor.Version)
			require.Equal(t, step.want.URL, descriptor.URL)
			require.Equal(t, step.want.SHA256, descriptor.SHA256)

			artifact, err := resolver.Resolve(t.Context(), descriptor)
			require.NoError(t, err)
			require.NoError(t, artifact.Release())
			require.Equal(t, step.materializes, materializer.materializationCount())
			for digest, directory := range directories {
				if digest == descriptor.SHA256 {
					require.Equal(t, directory, artifact.Directory)
				} else {
					require.NotEqual(t, directory, artifact.Directory)
				}
			}
			directories[descriptor.SHA256] = artifact.Directory
		})
	}
}

func TestArtifactResolverResolveTreatsFQNCaseInsensitively(t *testing.T) {
	if runtime.GOOS == "aix" {
		t.Skip("gofrs/flock's fcntl backend on AIX allows only one lock per process per file, so multiple shared locks cannot be taken on the same artifact")
	}

	materializer := &testPackageMaterializer{materializationID: "test-linux-amd64"}
	resolver, err := NewArtifactResolver(filepath.Join(t.TempDir(), "cache"), materializer, 0)
	require.NoError(t, err)
	descriptor := testArtifactDescriptor()

	artifact, err := resolver.Resolve(t.Context(), descriptor)
	require.NoError(t, err)
	defer func() { require.NoError(t, artifact.Release()) }()

	lowercaseDescriptor := descriptor
	lowercaseDescriptor.FQN = strings.ToLower(descriptor.FQN)
	resolved, err := resolver.Resolve(t.Context(), lowercaseDescriptor)
	require.NoError(t, err)
	defer func() { require.NoError(t, resolved.Release()) }()
	assert.Equal(t, artifact.Directory, resolved.Directory)
	assert.Equal(t, 1, materializer.materializationCount())
}

func TestArtifactResolverResolveDoesNotPublishFailedMaterialization(t *testing.T) {
	materializeErr := errors.New("download failed")
	materializer := &testPackageMaterializer{materializationID: "test-linux-amd64", materializeErr: materializeErr}
	resolver, err := NewArtifactResolver(filepath.Join(t.TempDir(), "cache"), materializer, 0)
	require.NoError(t, err)

	artifact, err := resolver.Resolve(t.Context(), testArtifactDescriptor())
	require.ErrorIs(t, err, materializeErr)
	assert.Nil(t, artifact)
}

func TestArtifactResolverResolveValidatesDescriptor(t *testing.T) {
	materializer := &testPackageMaterializer{materializationID: "test-linux-amd64"}
	resolver, err := NewArtifactResolver(filepath.Join(t.TempDir(), "cache"), materializer, 0)
	require.NoError(t, err)

	_, err = resolver.Resolve(t.Context(), Descriptor{FQN: "com.datadoghq.authoredscripts.testAction"})
	require.ErrorContains(t, err, "package is required")
	assert.Equal(t, 0, materializer.materializationCount())
}

func TestArtifactResolverEvictsLeastRecentlyUsedAfterDownload(t *testing.T) {
	materializer := &testPackageMaterializer{materializationID: "test-linux-amd64"}
	resolver, err := NewArtifactResolver(filepath.Join(t.TempDir(), "cache"), materializer, 4<<30)
	require.NoError(t, err)

	first, err := resolver.Resolve(t.Context(), testArtifactDescriptor())
	require.NoError(t, err)
	require.NoError(t, first.Release())
	// Budget the cache for exactly one package.
	result, err := resolver.store.Prune(t.Context(), resolver.maxCacheBytes)
	require.NoError(t, err)
	resolver.maxCacheBytes = result.RemainingBytes

	// Downloading a second package goes over budget and evicts the idle first one.
	second, err := resolver.Resolve(t.Context(), secondArtifactDescriptor())
	require.NoError(t, err)
	defer func() { require.NoError(t, second.Release()) }()
	_, err = os.Stat(first.Directory)
	assert.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(second.Directory)
	require.NoError(t, err)
	assert.Equal(t, 2, materializer.materializationCount())
}

func TestDefaultArtifactStoreRootOnClusterAgent(t *testing.T) {
	flavor.SetTestFlavor(t, flavor.ClusterAgent)

	t.Run("falls back to temp dir when HOME and XDG_CACHE_HOME are unset", func(t *testing.T) {
		t.Setenv("XDG_CACHE_HOME", "")
		t.Setenv("HOME", "")

		root, err := defaultArtifactStoreRoot()
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(os.TempDir(), datadogAgentCacheDirectory, authoredScriptCacheDirectory), root)
	})

	t.Run("honors explicit XDG_CACHE_HOME override", func(t *testing.T) {
		cacheDir := t.TempDir()
		t.Setenv("XDG_CACHE_HOME", cacheDir)
		t.Setenv("HOME", "")

		root, err := defaultArtifactStoreRoot()
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(cacheDir, datadogAgentCacheDirectory, authoredScriptCacheDirectory), root)
	})
}

func TestArtifactResolverMaxCacheBytes(t *testing.T) {
	materializer := &testPackageMaterializer{materializationID: "test-linux-amd64"}

	t.Run("zero disables eviction", func(t *testing.T) {
		resolver, err := NewArtifactResolver(filepath.Join(t.TempDir(), "cache"), materializer, 0)
		require.NoError(t, err)
		assert.Equal(t, int64(0), resolver.maxCacheBytes)

		first, err := resolver.Resolve(t.Context(), testArtifactDescriptor())
		require.NoError(t, err)
		require.NoError(t, first.Release())

		second, err := resolver.Resolve(t.Context(), secondArtifactDescriptor())
		require.NoError(t, err)
		defer func() { require.NoError(t, second.Release()) }()

		_, err = os.Stat(first.Directory)
		assert.NoError(t, err)
		_, err = os.Stat(second.Directory)
		assert.NoError(t, err)
	})

	t.Run("tiny positive budget evicts idle artifact", func(t *testing.T) {
		resolver, err := NewArtifactResolver(filepath.Join(t.TempDir(), "cache"), materializer, 1)
		require.NoError(t, err)
		assert.Equal(t, int64(1), resolver.maxCacheBytes)

		first, err := resolver.Resolve(t.Context(), testArtifactDescriptor())
		require.NoError(t, err)
		require.NoError(t, first.Release())

		second, err := resolver.Resolve(t.Context(), secondArtifactDescriptor())
		require.NoError(t, err)
		defer func() { require.NoError(t, second.Release()) }()

		_, err = os.Stat(first.Directory)
		assert.ErrorIs(t, err, os.ErrNotExist)
		_, err = os.Stat(second.Directory)
		assert.NoError(t, err)
	})
}

func secondArtifactDescriptor() Descriptor {
	const digest = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	return Descriptor{
		FQN:     "com.datadoghq.authoredscripts.secondAction",
		Package: "com.datadoghq.authoredscripts.secondaction",
		Version: "1.0.0",
		URL:     "oci://registry.example.test/authored-script@sha256:" + digest,
		SHA256:  digest,
	}
}

func testArtifactDescriptor() Descriptor {
	return Descriptor{
		FQN:     "com.datadoghq.authoredscripts.testAction",
		Package: "com.datadoghq.authoredscripts.testaction",
		Version: "1.2.3",
		URL:     "oci://registry.example.test/authored-script@sha256:" + testPackageDigest,
		SHA256:  testPackageDigest,
	}
}
