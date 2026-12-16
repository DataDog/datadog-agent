// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy && crio

package trivy

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/util/crio"
	ftypes "github.com/aquasecurity/trivy/pkg/fanal/types"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	imgspecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildCRIOLayerPaths(t *testing.T) {
	// The layer DiffIDs (digest_*) and the lowerDir basenames (diff_*) use
	// distinct value namespaces so a layer paired with the wrong path is
	// detectable rather than silently masked by same-name fixtures.
	imgMeta := &workloadmeta.ContainerImageMetadata{
		Layers: []workloadmeta.ContainerImageLayer{
			{DiffID: "sha256:digest_base"},
			{DiffID: ""}, // empty-history marker; must be skipped
			{DiffID: "sha256:digest_middle"},
			{DiffID: "sha256:digest_top"},
		},
	}
	// GetCRIOImageLayers prepends each path while iterating
	// imgMeta.Layers, so its output is top-to-base.
	lowerDirs := []string{
		"/var/lib/containers/storage/overlay/diff_top/diff",
		"/var/lib/containers/storage/overlay/diff_middle/diff",
		"/var/lib/containers/storage/overlay/diff_base/diff",
	}

	// manifestDigests are the per-layer compressed-blob digests from the image
	// manifest, in image-config (base-to-top) order, so they pair with the
	// non-empty layers. A third namespace (mdigest_*) keeps them distinct from
	// the diff_ids and the lowerDir basenames.
	manifestDigests := []string{"sha256:mdigest_base", "sha256:mdigest_middle", "sha256:mdigest_top"}

	t.Run("happy_path_pairs_in_image_config_order", func(t *testing.T) {
		got, err := buildCRIOLayerPaths(imgMeta, lowerDirs, manifestDigests)
		require.NoError(t, err)
		want := []struct{ diffID, digest, path string }{
			{"sha256:digest_base", "sha256:mdigest_base", "/var/lib/containers/storage/overlay/diff_base/diff"},
			{"sha256:digest_middle", "sha256:mdigest_middle", "/var/lib/containers/storage/overlay/diff_middle/diff"},
			{"sha256:digest_top", "sha256:mdigest_top", "/var/lib/containers/storage/overlay/diff_top/diff"},
		}
		require.Len(t, got, len(want))
		for i, w := range want {
			assert.Equal(t, w.diffID, got[i].DiffID)
			assert.Equal(t, w.digest, got[i].Digest)
			assert.Equal(t, w.path, got[i].Path)
		}
	})

	t.Run("nil_manifest_digests_leave_digest_empty", func(t *testing.T) {
		got, err := buildCRIOLayerPaths(imgMeta, lowerDirs, nil)
		require.NoError(t, err)
		require.Len(t, got, len(lowerDirs))
		for i := range got {
			assert.NotEmpty(t, got[i].DiffID)
			assert.Empty(t, got[i].Digest, "no manifest digests means no LayerDigest")
		}
	})

	t.Run("misaligned_manifest_digests_leave_digest_empty", func(t *testing.T) {
		// Two digests for three layers: the counts disagree, so any positional
		// pairing would be wrong. Drop the digests rather than mispair them.
		got, err := buildCRIOLayerPaths(imgMeta, lowerDirs, manifestDigests[:2])
		require.NoError(t, err)
		require.Len(t, got, len(lowerDirs))
		for i := range got {
			assert.Empty(t, got[i].Digest, "misaligned manifest digests means no LayerDigest")
		}
	})

	t.Run("count_mismatch_extra_lower_dir", func(t *testing.T) {
		extra := append([]string{}, lowerDirs...)
		extra = append(extra, "/var/lib/containers/storage/overlay/diff_spurious/diff")
		_, err := buildCRIOLayerPaths(imgMeta, extra, manifestDigests)
		require.ErrorIs(t, err, errLayerCountMismatch)
	})

	t.Run("count_mismatch_short_lower_dir", func(t *testing.T) {
		_, err := buildCRIOLayerPaths(imgMeta, lowerDirs[:1], manifestDigests)
		require.ErrorIs(t, err, errLayerCountMismatch)
	})
}

func TestFakeCRIOContainerConfigFile(t *testing.T) {
	created := time.Date(2026, time.June, 2, 5, 4, 37, 326772648, time.UTC)
	layerCreated := time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC)

	// One history entry for two diff_ids: what the collector produces from a
	// config with fewer history entries than layers.
	imgMeta := &workloadmeta.ContainerImageMetadata{
		Architecture: "amd64",
		OS:           "linux",
		Created:      created,
		Layers: []workloadmeta.ContainerImageLayer{
			{
				DiffID:  "sha256:1111111111111111111111111111111111111111111111111111111111111111",
				History: &imgspecs.History{CreatedBy: "step one", Created: &layerCreated},
			},
			{
				DiffID: "sha256:2222222222222222222222222222222222222222222222222222222222222222",
			},
		},
	}
	ctr := &fakeCRIOContainer{fakeContainer: newFakeContainer([]ftypes.LayerPath{
		{DiffID: "sha256:1111111111111111111111111111111111111111111111111111111111111111"},
		{DiffID: "sha256:2222222222222222222222222222222222222222222222222222222222222222"},
	}, imgMeta)}

	configFile, err := ctr.ConfigFile()
	require.NoError(t, err)

	assert.Equal(t, created, configFile.Created.Time)
	require.Len(t, configFile.History, 2)
	assert.Equal(t, "step one", configFile.History[0].CreatedBy)
	assert.Equal(t, layerCreated, configFile.History[0].Created.Time)
	assert.Equal(t, v1.History{}, configFile.History[1])
}

// layerDirs is a crio.Client that answers GetCRIOImageLayers alone.
type layerDirs struct {
	crio.Client
	dirs []string
}

func (c layerDirs) GetCRIOImageLayers(*workloadmeta.ContainerImageMetadata) ([]string, error) {
	return c.dirs, nil
}

// TestScanCRIOImageUnreadableLayer checks that the scan of an image whose top
// layer directory is missing fails, where it reported the base layer alone.
func TestScanCRIOImageUnreadableLayer(t *testing.T) {
	base := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(base, "etc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(base, "etc", "os-release"), []byte("ID=alpine\nVERSION_ID=3.20.0\n"), 0o644))
	top := filepath.Join(t.TempDir(), "missing")

	imgMeta := &workloadmeta.ContainerImageMetadata{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainerImageMetadata,
			ID:   "sha256:3333333333333333333333333333333333333333333333333333333333333333",
		},
		Layers: []workloadmeta.ContainerImageLayer{
			{DiffID: "sha256:1111111111111111111111111111111111111111111111111111111111111111"},
			{DiffID: "sha256:2222222222222222222222222222222222222222222222222222222222222222"},
		},
	}
	// GetCRIOImageLayers lists the layers top first.
	client := layerDirs{dirs: []string{top, base}}

	_, err := NewCollectorForCLI().ScanCRIOImageFromOverlayFS(t.Context(), imgMeta, client, sbom.ScanOptions{Analyzers: []string{OSAnalyzers}})
	assert.ErrorIs(t, err, ErrLayerUnreadable)
	assert.ErrorContains(t, err, top)
}

// TestScanCRIOImageOpaqueDir checks that a directory that a layer marks
// opaque in its tar-split metadata hides the packages that the layers below
// hold there, which a scan without the opaque directories lists.
func TestScanCRIOImageOpaqueDir(t *testing.T) {
	storage := t.TempDir()
	sitePackages := filepath.Join("usr", "lib", "python3.12", "site-packages")
	pkgs := map[string]string{"base": "requests", "top": "urllib3"}
	var layers []ftypes.LayerPath
	for i, id := range []string{"base", "top"} {
		path := filepath.Join(storage, "overlay", id, "diff")
		distInfo := filepath.Join(path, sitePackages, pkgs[id]+"-2.0.0.dist-info")
		require.NoError(t, os.MkdirAll(distInfo, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(distInfo, "METADATA"), []byte("Metadata-Version: 2.1\nName: "+pkgs[id]+"\nVersion: 2.0.0\n"), 0o644))
		layers = append(layers, ftypes.LayerPath{DiffID: fmt.Sprintf("sha256:%064d", i+1), Path: path})
	}
	writeTarSplit(t, filepath.Join(storage, "overlay-layers", "base.tar-split.gz"), filepath.ToSlash(filepath.Join(sitePackages, "requests-2.0.0.dist-info", "METADATA")))
	writeTarSplit(t, filepath.Join(storage, "overlay-layers", "top.tar-split.gz"), filepath.ToSlash(filepath.Join(sitePackages, opaqueWhiteout)), filepath.ToSlash(filepath.Join(sitePackages, "urllib3-2.0.0.dist-info", "METADATA")))

	imgMeta := &workloadmeta.ContainerImageMetadata{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: "sha256:3333333333333333333333333333333333333333333333333333333333333333"},
		Layers:   []workloadmeta.ContainerImageLayer{{DiffID: layers[0].DiffID}, {DiffID: layers[1].DiffID}},
	}
	opts := sbom.ScanOptions{Analyzers: []string{LanguagesAnalyzers}}
	names := func(report sbom.Report) []string {
		var names []string
		for _, c := range report.ToCycloneDX().GetComponents() {
			names = append(names, c.GetName())
		}
		return names
	}

	ctr := &fakeCRIOContainer{fakeContainer: newFakeContainer(layers, imgMeta)}
	report, err := NewCollectorForCLI().scanOverlayFS(t.Context(), []string{layers[0].Path, layers[1].Path}, ctr, imgMeta, opts, noOpaqueDirs)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"requests", "urllib3"}, names(report))

	// GetCRIOImageLayers lists the layers top first.
	client := layerDirs{dirs: []string{layers[1].Path, layers[0].Path}}
	crioReport, err := NewCollectorForCLI().ScanCRIOImageFromOverlayFS(t.Context(), imgMeta, client, opts)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"urllib3"}, names(crioReport))
}

// TestCRIOOpaqueDirs checks that the opaque directories of the layers that
// the Agent can read come back with an error for the others.
func TestCRIOOpaqueDirs(t *testing.T) {
	storage := t.TempDir()
	layers := []ftypes.LayerPath{
		{DiffID: "sha256:base", Path: filepath.Join(storage, "overlay", "base", "diff")},
		{DiffID: "sha256:top", Path: filepath.Join(storage, "overlay", "top", "diff")},
		{DiffID: "sha256:missing", Path: filepath.Join(storage, "overlay", "missing", "diff")},
		{DiffID: "sha256:other", Path: filepath.Join(storage, "elsewhere")},
	}
	// An opaque directory of the bottom layer hides nothing.
	writeTarSplit(t, filepath.Join(storage, "overlay-layers", "base.tar-split.gz"), "etc/.wh..wh..opq")
	writeTarSplit(t, filepath.Join(storage, "overlay-layers", "top.tar-split.gz"), "opt/app/.wh..wh..opq")

	dirs, err := crioOpaqueDirs(t.Context(), layers)
	assert.Equal(t, map[string][]string{"sha256:top": {"opt/app"}}, dirs)
	assert.ErrorIs(t, err, fs.ErrNotExist)
	assert.ErrorContains(t, err, "and 1 more error")
	assert.NotContains(t, err.Error(), "more errors")
}
