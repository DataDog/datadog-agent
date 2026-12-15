// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy && docker

package trivy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	containersimage "github.com/DataDog/datadog-agent/pkg/util/containers/image"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	ftypes "github.com/aquasecurity/trivy/pkg/fanal/types"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/opencontainers/go-digest"

	dimage "github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
)

// buildDockerLayerPaths pairs DiffID and Path from the same overlay2
// inspect response. Digest is left empty: the daemon exposes no
// reliable per-layer manifest digest, and Trivy does not need one.
func buildDockerLayerPaths(inspect dimage.InspectResponse) ([]ftypes.LayerPath, error) {
	var paths []string
	if dirs, ok := inspect.GraphDriver.Data["LowerDir"]; ok && dirs != "" {
		parts := strings.Split(dirs, ":")
		for i := len(parts) - 1; i >= 0; i-- {
			paths = append(paths, parts[i])
		}
	}
	if dirs, ok := inspect.GraphDriver.Data["UpperDir"]; ok && dirs != "" {
		paths = append(paths, strings.Split(dirs, ":")...)
	}

	if env.IsContainerized() {
		for i, p := range paths {
			paths[i] = containersimage.SanitizeHostPath(p)
		}
	}

	diffIDs := inspect.RootFS.Layers
	if len(paths) != len(diffIDs) {
		return nil, fmt.Errorf("%w: %d paths vs %d diff_ids", errLayerCountMismatch, len(paths), len(diffIDs))
	}

	out := make([]ftypes.LayerPath, len(diffIDs))
	for i := range diffIDs {
		out[i] = ftypes.LayerPath{DiffID: diffIDs[i], Path: paths[i]}
	}
	return out, nil
}

// dockerOpaqueDirs returns the directories that each overlay2 layer marks
// opaque, from the tar-split metadata in the daemon's layer store, with an
// error for the layers it could not read. A layer directory is
// <root>/overlay2/<cache-id>/diff, and its metadata is in
// <root>/image/overlay2/layerdb/sha256/<chain-id>, whose cache-id file names
// the layer directory.
func dockerOpaqueDirs(ctx context.Context, layers []ftypes.LayerPath) (map[string][]string, error) {
	diffIDs := make([]digest.Digest, len(layers))
	for i, l := range layers {
		diffIDs[i] = digest.Digest(l.DiffID)
	}
	chainIDs := computeChainIDs(diffIDs)
	var errs readErrors
	dirs := make(map[string][]string)
	for _, i := range opaqueLayers(layers) {
		l := layers[i]
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		layerDir := filepath.Dir(l.Path)
		if filepath.Base(l.Path) != "diff" || filepath.Base(filepath.Dir(layerDir)) != "overlay2" {
			errs.add(fmt.Errorf("layer %s: %s is outside an overlay2 store", l.DiffID, l.Path))
			continue
		}
		meta := filepath.Join(filepath.Dir(filepath.Dir(layerDir)), "image", "overlay2", "layerdb", chainIDs[i].Algorithm().String(), chainIDs[i].Encoded())
		cacheID, err := os.ReadFile(filepath.Join(meta, "cache-id"))
		if err != nil {
			errs.add(err)
			continue
		}
		if strings.TrimSpace(string(cacheID)) != filepath.Base(layerDir) {
			errs.add(fmt.Errorf("layer %s: %s names layer directory %q, want %q", l.DiffID, meta, cacheID, filepath.Base(layerDir)))
			continue
		}
		d, err := readTarSplitOpaqueDirs(filepath.Join(meta, "tar-split.json.gz"))
		if err != nil {
			errs.add(err)
			continue
		}
		if len(d) > 0 {
			dirs[l.DiffID] = d
		}
	}
	return dirs, errs.err()
}

// DockerCollector defines the docker collector name
const DockerCollector = "docker"

// Custom code based on https://github.com/aquasecurity/trivy/blob/2206e008ea6e5f4e5c1aa7bc8fc77dae7041de6a/pkg/fanal/image/daemon/docker.go `DockerImage`
func convertDockerImage(ctx context.Context, client client.ImageAPIClient, imgMeta *workloadmeta.ContainerImageMetadata, scanOptions sbom.ScanOptions) (*image, func(), error) {
	cleanup := func() {}

	// <image_name>:<tag> pattern like "alpine:3.15"
	// or
	// <image_name>@<digest> pattern like "alpine@sha256:21a3deaa0d32a8057914f36584b5288d2e5ecc984380bc0118285c70fa8c9300"
	imageID := imgMeta.Name
	inspectResult, err := client.ImageInspect(ctx, imageID)
	if err != nil {
		imageID = imgMeta.ID // <image_id> pattern like `5ac716b05a9c`
		inspectResult, err = client.ImageInspect(ctx, imageID)
		if err != nil {
			return nil, cleanup, fmt.Errorf("unable to inspect the image (%s): %w", imageID, err)
		}
	}

	historyResult, err := client.ImageHistory(ctx, imageID)
	if err != nil {
		return nil, cleanup, fmt.Errorf("unable to get history (%s): %w", imageID, err)
	}

	f, err := os.CreateTemp("", "fanal-docker-*")
	if err != nil {
		return nil, cleanup, fmt.Errorf("failed to create a temporary file: %w", err)
	}

	cleanup = func() {
		_ = f.Close()
		_ = os.Remove(f.Name())
	}

	img := &image{
		name:    imgMeta.Name,
		opener:  imageOpener(ctx, DockerCollector, imageID, f, client.ImageSave, imgMeta, scanOptions),
		inspect: inspectResult.InspectResponse,
		history: configHistory(historyResult.Items),
	}

	return img, cleanup, nil
}

type fakeDockerContainer struct {
	*image
	*fakeContainer
}

// ConfigFile returns the config file built from the inspect response. The
// direct scan tolerates a history that disagrees with the diff IDs, for which
// image.ConfigFile exports the whole image.
func (c *fakeDockerContainer) ConfigFile() (*v1.ConfigFile, error) {
	return c.image.inspectConfigFile()
}

func (c *fakeDockerContainer) LayerByDiffID(hash string) (ftypes.LayerPath, error) {
	return c.fakeContainer.LayerByDiffID(hash)
}

func (c *fakeDockerContainer) LayerByDigest(hash string) (ftypes.LayerPath, error) {
	return c.fakeContainer.LayerByDigest(hash)
}

func (c *fakeDockerContainer) Layers() (layers []ftypes.LayerPath) {
	return c.fakeContainer.Layers()
}

// ScanDockerImage scans a docker image, and returns the report with the
// method that produced it. It reads the layers in place when scanOptions
// selects the direct scan and the image has overlay2 layers the Agent can
// read, and otherwise scans an export of the image.
func (c *Collector) ScanDockerImage(ctx context.Context, imgMeta *workloadmeta.ContainerImageMetadata, client client.ImageAPIClient, scanOptions sbom.ScanOptions) (*Report, string, error) {
	fanalImage, cleanup, err := convertDockerImage(ctx, client, imgMeta, scanOptions)
	if cleanup != nil {
		defer cleanup()
	}

	if err != nil {
		return nil, "", fmt.Errorf("unable to convert docker image, err: %w", err)
	}

	// From API 1.52, the daemon omits GraphDriver for the images of its
	// containerd image store.
	driver := fanalImage.inspect.GraphDriver
	if scanOptions.OverlayFsScan && driver != nil && driver.Name == "overlay2" {
		layers, err := buildDockerLayerPaths(fanalImage.inspect)
		if err != nil {
			return nil, "overlayfs", fmt.Errorf("unable to pair layer paths for image %s: %w", imgMeta.ID, err)
		}
		fakeContainer := &fakeDockerContainer{
			image:         fanalImage,
			fakeContainer: newFakeContainer(layers, imgMeta),
		}

		paths := make([]string, len(layers))
		for i, l := range layers {
			paths[i] = l.Path
		}
		report, err := c.scanOverlayFS(ctx, paths, fakeContainer, imgMeta, scanOptions, dockerOpaqueDirs)
		switch {
		case err == nil:
			return report, "overlayfs", nil
		case !errors.Is(err, ErrLayerUnreadable):
			return nil, "overlayfs", err
		}
		c.warnDockerExport.Do(func() {
			log.Warnf("Exporting Docker images for SBOM scans, since the Agent cannot read their layers in place: %v", err)
		})
	}

	report, err := c.scanImage(ctx, fanalImage, scanOptions)
	if err != nil {
		return nil, "tarball", err
	}

	return report, "tarball", nil
}
