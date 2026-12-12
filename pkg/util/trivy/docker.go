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
	"strings"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	containersimage "github.com/DataDog/datadog-agent/pkg/util/containers/image"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	ftypes "github.com/aquasecurity/trivy/pkg/fanal/types"
	v1 "github.com/google/go-containerregistry/pkg/v1"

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
		return nil, cleanup, errors.New("failed to create a temporary file")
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
// selects the direct scan and the Agent can read them: from their overlay2
// directories, or through readStore, when set, for an image without overlay2
// layers, as an image of the daemon's containerd image store. It scans an
// export of the image otherwise.
func (c *Collector) ScanDockerImage(ctx context.Context, imgMeta *workloadmeta.ContainerImageMetadata, client client.ImageAPIClient, scanOptions sbom.ScanOptions, readStore func(context.Context) (sbom.Report, error)) (sbom.Report, string, error) {
	fanalImage, cleanup, err := convertDockerImage(ctx, client, imgMeta, scanOptions)
	if cleanup != nil {
		defer cleanup()
	}

	if err != nil {
		return nil, "", fmt.Errorf("unable to convert docker image, err: %w", err)
	}

	if scanOptions.OverlayFsScan {
		report, done, err := c.scanDockerImageInPlace(ctx, fanalImage, imgMeta, scanOptions, readStore)
		if done {
			return report, "overlayfs", err
		}
	}

	report, err := c.scanImage(ctx, fanalImage, scanOptions)
	if err != nil {
		return nil, "tarball", err
	}

	return report, "tarball", nil
}

// scanDockerImageInPlace reads the layers of fanalImage in place, from their
// overlay2 directories, or through readStore for an image without overlay2
// layers. It reports done when its result is final, and false when the
// caller should export the image instead.
func (c *Collector) scanDockerImageInPlace(ctx context.Context, fanalImage *image, imgMeta *workloadmeta.ContainerImageMetadata, scanOptions sbom.ScanOptions, readStore func(context.Context) (sbom.Report, error)) (sbom.Report, bool, error) {
	// From API 1.52, the daemon omits GraphDriver for the images of its
	// containerd image store.
	driver := fanalImage.inspect.GraphDriver
	if driver == nil || driver.Name != "overlay2" {
		if readStore == nil {
			return nil, false, nil
		}
		report, err := readStore(ctx)
		if err != nil && ctx.Err() == nil {
			return nil, false, nil
		}
		return report, true, err
	}

	layers, err := buildDockerLayerPaths(fanalImage.inspect)
	if err != nil {
		return nil, true, fmt.Errorf("unable to pair layer paths for image %s: %w", imgMeta.ID, err)
	}
	fakeContainer := &fakeDockerContainer{
		image:         fanalImage,
		fakeContainer: newFakeContainer(layers, imgMeta),
	}

	paths := make([]string, len(layers))
	for i, l := range layers {
		paths[i] = l.Path
	}
	report, err := c.scanOverlayFS(ctx, paths, fakeContainer, imgMeta, scanOptions)
	if errors.Is(err, ErrLayerUnreadable) {
		c.warnDockerExport.Do(func() {
			log.Warnf("Exporting Docker images for SBOM scans, since the Agent cannot read their layers in place: %v", err)
		})
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	return report, true, nil
}
