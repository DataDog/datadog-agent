// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy && docker

package trivy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	ftypes "github.com/aquasecurity/trivy/pkg/fanal/types"
	dimage "github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dockerInspect builds a synthetic docker InspectResponse modelling an
// overlay2-backed image. lower is a colon-joined chain of paths
// (top-down except the topmost, per docker daemon convention), upper
// is the topmost path. diffIDs is in image-config (bottom-up) order.
func dockerInspect(lower, upper string, diffIDs []string) dimage.InspectResponse {
	return dimage.InspectResponse{
		GraphDriver: &storage.DriverData{
			Name: "overlay2",
			Data: map[string]string{
				"LowerDir": lower,
				"UpperDir": upper,
			},
		},
		RootFS: dimage.RootFS{Layers: diffIDs},
	}
}

func TestBuildDockerLayerPaths(t *testing.T) {
	diffIDs := []string{
		"sha256:base",
		"sha256:mid1",
		"sha256:mid2",
		"sha256:top",
	}

	t.Run("happy_path_pairs_diffid_with_path", func(t *testing.T) {
		// LowerDir is top-down without the topmost: mid2 -> mid1 -> base.
		// UpperDir is the topmost (top).
		// After reversal in buildDockerLayerPaths the slice is:
		//   [base, mid1, mid2, top]
		inspect := dockerInspect("/dock/mid2:/dock/mid1:/dock/base", "/dock/top", diffIDs)
		got, err := buildDockerLayerPaths(inspect)
		require.NoError(t, err)

		wantPaths := []string{"/dock/base", "/dock/mid1", "/dock/mid2", "/dock/top"}
		require.Len(t, diffIDs, len(got))
		for i := range got {
			assert.Equal(t, diffIDs[i], got[i].DiffID)
			assert.Equal(t, wantPaths[i], got[i].Path)
			// Docker daemon does not expose per-layer manifest digests
			// reliably; the builder leaves Digest empty rather than
			// risk pairing a wrong one.
			assert.Empty(t, got[i].Digest)
		}
	})

	t.Run("count_mismatch_too_few_paths", func(t *testing.T) {
		inspect := dockerInspect("/dock/mid1:/dock/base", "/dock/top", diffIDs) // 3 paths, 4 diff_ids
		_, err := buildDockerLayerPaths(inspect)
		require.ErrorIs(t, err, errLayerCountMismatch)
	})

	t.Run("count_mismatch_too_many_paths", func(t *testing.T) {
		inspect := dockerInspect("/dock/spurious:/dock/mid2:/dock/mid1:/dock/base", "/dock/top", diffIDs) // 5 paths
		_, err := buildDockerLayerPaths(inspect)
		require.ErrorIs(t, err, errLayerCountMismatch)
	})

	t.Run("only_upperdir_single_layer", func(t *testing.T) {
		inspect := dockerInspect("", "/dock/only", []string{"sha256:only"})
		got, err := buildDockerLayerPaths(inspect)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "/dock/only", got[0].Path)
		assert.Equal(t, "sha256:only", got[0].DiffID)
	})
}

// TestScanDockerImageWithoutGraphDriver checks that the direct scan of an
// image of Docker's containerd image store, whose inspect response carries no
// GraphDriver, reads it through readStore, and exports it when readStore is
// unset or fails.
func TestScanDockerImageWithoutGraphDriver(t *testing.T) {
	const id = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	imgMeta := &workloadmeta.ContainerImageMetadata{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: id},
		EntityMeta: workloadmeta.EntityMeta{Name: "alpine:3.20"},
	}
	cl := imageClient{inspect: dimage.InspectResponse{
		ID: id,
		RootFS: dimage.RootFS{
			Type:   "layers",
			Layers: []string{"sha256:1111111111111111111111111111111111111111111111111111111111111111"},
		},
	}}

	opts := sbom.ScanOptions{OverlayFsScan: true, Analyzers: []string{OSAnalyzers}}
	c := NewCollectorForCLI()

	_, method, err := c.ScanDockerImage(t.Context(), imgMeta, cl, opts, nil)
	assert.Equal(t, "tarball", method)
	assert.ErrorIs(t, err, errSave)

	failing := func(context.Context) (sbom.Report, error) { return nil, errors.New("no containerd image store") }
	_, method, err = c.ScanDockerImage(t.Context(), imgMeta, cl, opts, failing)
	assert.Equal(t, "tarball", method)
	assert.ErrorIs(t, err, errSave)

	want := &Report{}
	report, method, err := c.ScanDockerImage(t.Context(), imgMeta, cl, opts, func(context.Context) (sbom.Report, error) { return want, nil })
	require.NoError(t, err)
	assert.Equal(t, "overlayfs", method)
	assert.Same(t, want, report)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, method, err = c.ScanDockerImage(ctx, imgMeta, cl, opts, func(ctx context.Context) (sbom.Report, error) { return nil, ctx.Err() })
	assert.Equal(t, "overlayfs", method)
	assert.ErrorIs(t, err, context.Canceled)
}

// TestDirectScanMismatchedHistory checks that the direct scan of an image
// whose history disagrees with its diff IDs reads the layers in place, where
// it exported the image.
func TestDirectScanMismatchedHistory(t *testing.T) {
	base := t.TempDir()
	for name, content := range map[string]string{
		"etc/os-release":       "ID=alpine\nVERSION_ID=3.20.0\n",
		"lib/apk/db/installed": "P:musl\nV:1.2.5-r0\nA:x86_64\n\n",
	} {
		path := filepath.Join(base, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	top := t.TempDir()

	var exports int
	img := mismatchedImage(&exports)
	imgMeta := &workloadmeta.ContainerImageMetadata{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: img.inspect.ID},
	}
	layers := []ftypes.LayerPath{
		{DiffID: img.inspect.RootFS.Layers[0], Path: base},
		{DiffID: img.inspect.RootFS.Layers[1], Path: top},
	}
	ctr := &fakeDockerContainer{image: img, fakeContainer: newFakeContainer(layers, imgMeta)}

	report, err := NewCollectorForCLI().scanOverlayFS(t.Context(), []string{base, top}, ctr, imgMeta, sbom.ScanOptions{Analyzers: []string{OSAnalyzers}})
	require.NoError(t, err)
	assert.Equal(t, 0, exports)
	var names []string
	for _, c := range report.ToCycloneDX().GetComponents() {
		names = append(names, c.GetName())
	}
	assert.Contains(t, names, "musl")
}

// TestScanDockerImageUnreadableLayer checks that the direct scan exports an
// image whose overlay2 layers the Agent cannot read, once the disk holds the
// export.
func TestScanDockerImageUnreadableLayer(t *testing.T) {
	const id = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	inspect := dockerInspect("", filepath.Join(t.TempDir(), "missing"), []string{
		"sha256:1111111111111111111111111111111111111111111111111111111111111111",
	})
	inspect.ID = id
	cl := imageClient{inspect: inspect}
	imgMeta := &workloadmeta.ContainerImageMetadata{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: id},
		EntityMeta: workloadmeta.EntityMeta{Name: "alpine:3.20"},
	}
	opts := sbom.ScanOptions{OverlayFsScan: true, CheckDiskUsage: true, Analyzers: []string{OSAnalyzers}}
	c := NewCollectorForCLI()

	_, method, err := c.ScanDockerImage(t.Context(), imgMeta, cl, opts, nil)
	assert.Equal(t, "tarball", method)
	assert.ErrorIs(t, err, errSave)

	imgMeta.SizeBytes = 1 << 60
	_, method, err = c.ScanDockerImage(t.Context(), imgMeta, cl, opts, nil)
	assert.Equal(t, "tarball", method)
	assert.ErrorContains(t, err, "not enough disk space")
	assert.NotErrorIs(t, err, errSave)
}
