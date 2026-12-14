// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Imported from https://github.com/aquasecurity/trivy/blob/main/pkg/fanal/image/daemon/image.go

//go:build trivy && (docker || containerd || crio)

package trivy

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	dimage "github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
	"github.com/samber/lo"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/telemetry"
	"github.com/DataDog/datadog-agent/pkg/util/filesystem"
)

var mu sync.Mutex

type opener func() (v1.Image, error)

type imageSave func(context.Context, []string, ...client.ImageSaveOption) (client.ImageSaveResult, error)

// imageOpener returns an opener that saves the image of imgMeta, named ref, to
// f and reads it from there. With scanOptions.CheckDiskUsage, it first checks
// that the disk of f holds the image.
func imageOpener(ctx context.Context, collector, ref string, f *os.File, imageSave imageSave, imgMeta *workloadmeta.ContainerImageMetadata, scanOptions sbom.ScanOptions) opener {
	return func() (v1.Image, error) {
		if scanOptions.CheckDiskUsage {
			if err := checkExportSpace(filepath.Dir(f.Name()), imgMeta.SizeBytes); err != nil {
				return nil, err
			}
		}
		// Store the tarball in local filesystem and return a new reader into the bytes each time we need to access something.
		rc, err := imageSave(ctx, []string{ref})
		if err != nil {
			return nil, fmt.Errorf("unable to export the image: %w", err)
		}
		defer rc.Close()

		written, err := io.Copy(f, rc)
		if err != nil {
			return nil, fmt.Errorf("failed to copy the image: %w", err)
		}
		defer f.Close()

		telemetry.SBOMExportSize.Observe(float64(written), collector, ref)

		img, err := tarball.ImageFromPath(f.Name(), nil)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize the struct from the temporary file: %w", err)
		}

		return img, nil
	}
}

// checkExportSpace returns an error when the filesystem of dir holds less than
// 20% more than size bytes, the size of an image to export there.
func checkExportSpace(dir string, size int64) error {
	usage, err := filesystem.NewDisk().GetUsage(dir)
	if err != nil {
		return fmt.Errorf("unable to read the disk usage of %s: %w", dir, err)
	}
	required := uint64(float64(size) * 1.2)
	if usage.Available < required {
		return fmt.Errorf("not enough disk space to export the image, %d available, %d required", usage.Available, required)
	}
	return nil
}

// image wraps github.com/google/go-containerregistry/pkg/v1/daemon.Image,
// which loads the whole image into memory up front. The wrapper answers the
// image ID and, in most cases, the config file from ImageInspect, and exports
// the image the first time Trivy reads a layer or the raw config. Each Trivy
// scan starts with an empty cache and reads every layer. The image is exported
// once, so the OS rescan after an application scan fails or runs out of time
// reads the layers from the same export, or gets the error of a failed one:
// the export went to the temporary file, which a second export would append to
// or find closed.
type image struct {
	v1.Image
	name    string
	opener  opener
	openErr error // the error of a failed export
	inspect dimage.InspectResponse
	history []v1.History
}

// populateImage initializes an "image" struct.
// This method is called by some goroutines at the same time.
// To prevent multiple heavy initializations, the lock is necessary.
func (img *image) populateImage() (err error) {
	mu.Lock()
	defer mu.Unlock()

	// img.Image is already initialized, so we don't have to do it again.
	if img.Image != nil {
		return nil
	}
	if img.openErr != nil {
		return img.openErr
	}

	img.Image, err = img.opener()
	if err != nil {
		img.openErr = fmt.Errorf("unable to open: %w", err)
		return img.openErr
	}

	return nil
}

func (img *image) ConfigName() (v1.Hash, error) {
	return v1.NewHash(img.inspect.ID)
}

func (img *image) ConfigFile() (*v1.ConfigFile, error) {
	if len(img.inspect.RootFS.Layers) == 0 {
		// Podman doesn't return RootFS...
		return img.configFile()
	}

	nonEmptyLayerCount := lo.CountBy(img.history, func(history v1.History) bool {
		return !history.EmptyLayer
	})

	if len(img.inspect.RootFS.Layers) != nonEmptyLayerCount {
		// In cases where empty layers are not correctly determined from the history API.
		// There are some edge cases where we cannot guess empty layers well.
		return img.configFile()
	}

	return img.inspectConfigFile()
}

// inspectConfigFile returns the config file that the inspect response and the
// history describe, whose history may disagree with its diff IDs.
func (img *image) inspectConfigFile() (*v1.ConfigFile, error) {
	diffIDs, err := img.diffIDs()
	if err != nil {
		return nil, fmt.Errorf("unable to get diff IDs: %w", err)
	}

	var created time.Time
	if img.inspect.Created != "" {
		var err error
		created, err = time.Parse(time.RFC3339Nano, img.inspect.Created)
		if err != nil {
			return nil, fmt.Errorf("failed parsing created %s: %w", img.inspect.Created, err)
		}
	}

	return &v1.ConfigFile{
		Architecture: img.inspect.Architecture,
		Author:       img.inspect.Author,
		Created:      v1.Time{Time: created},
		Config:       img.imageConfig(img.inspect.Config),
		History:      img.history,
		OS:           img.inspect.Os,
		RootFS: v1.RootFS{
			Type:    img.inspect.RootFS.Type,
			DiffIDs: diffIDs,
		},
	}, nil
}

func (img *image) configFile() (*v1.ConfigFile, error) {
	// Need to fall back into expensive operations like "docker save"
	// because the config file cannot be generated properly from container engine API for some reason.
	if err := img.populateImage(); err != nil {
		return nil, fmt.Errorf("unable to populate: %w", err)
	}
	return img.Image.ConfigFile()
}

func (img *image) LayerByDiffID(h v1.Hash) (v1.Layer, error) {
	if err := img.populateImage(); err != nil {
		return nil, fmt.Errorf("unable to populate: %w", err)
	}
	return img.Image.LayerByDiffID(h)
}

func (img *image) RawConfigFile() ([]byte, error) {
	if err := img.populateImage(); err != nil {
		return nil, fmt.Errorf("unable to populate: %w", err)
	}
	return img.Image.RawConfigFile()
}

func (img *image) RepoTags() []string {
	return img.inspect.RepoTags
}

func (img *image) RepoDigests() []string {
	return img.inspect.RepoDigests
}

func (img *image) diffIDs() ([]v1.Hash, error) {
	var diffIDs []v1.Hash
	for _, l := range img.inspect.RootFS.Layers {
		h, err := v1.NewHash(l)
		if err != nil {
			return nil, fmt.Errorf("invalid hash %s: %w", l, err)
		}
		diffIDs = append(diffIDs, h)
	}
	return diffIDs, nil
}

func (img *image) imageConfig(config *dockerspec.DockerOCIImageConfig) v1.Config {
	if config == nil {
		return v1.Config{}
	}

	c := v1.Config{
		Cmd:        config.Cmd,
		Entrypoint: config.Entrypoint,
		Env:        config.Env,
		Labels:     config.Labels,
		OnBuild:    config.OnBuild,
		User:       config.User,
		Volumes:    config.Volumes,
		WorkingDir: config.WorkingDir,
		StopSignal: config.StopSignal,
		Shell:      config.Shell,
	}

	if config.Healthcheck != nil {
		c.Healthcheck = &v1.HealthConfig{
			Test:        config.Healthcheck.Test,
			Interval:    config.Healthcheck.Interval,
			Timeout:     config.Healthcheck.Timeout,
			StartPeriod: config.Healthcheck.StartPeriod,
			Retries:     config.Healthcheck.Retries,
		}
	}

	if len(config.ExposedPorts) > 0 {
		c.ExposedPorts = map[string]struct{}{}
		for port := range c.ExposedPorts {
			c.ExposedPorts[port] = struct{}{}
		}
	}

	return c
}

func configHistory(dhistory []dimage.HistoryResponseItem) []v1.History {
	// Fill only required metadata
	var history []v1.History

	for i := len(dhistory) - 1; i >= 0; i-- {
		h := dhistory[i]
		history = append(history, v1.History{
			Created: v1.Time{
				Time: time.Unix(h.Created, 0).UTC(),
			},
			CreatedBy:  h.CreatedBy,
			Comment:    h.Comment,
			EmptyLayer: emptyLayer(h),
		})
	}
	return history
}

func emptyLayer(history dimage.HistoryResponseItem) bool {
	if history.Size != 0 {
		return false
	}
	createdBy := strings.TrimSpace(strings.TrimPrefix(history.CreatedBy, "/bin/sh -c #(nop)"))
	// This logic is taken from https://github.com/moby/buildkit/blob/2942d13ff489a2a49082c99e6104517e357e53ad/frontend/dockerfile/dockerfile2llb/convert.go
	if strings.HasPrefix(createdBy, "ENV") ||
		strings.HasPrefix(createdBy, "MAINTAINER") ||
		strings.HasPrefix(createdBy, "LABEL") ||
		strings.HasPrefix(createdBy, "CMD") ||
		strings.HasPrefix(createdBy, "ENTRYPOINT") ||
		strings.HasPrefix(createdBy, "HEALTHCHECK") ||
		strings.HasPrefix(createdBy, "EXPOSE") ||
		strings.HasPrefix(createdBy, "USER") ||
		strings.HasPrefix(createdBy, "VOLUME") ||
		strings.HasPrefix(createdBy, "STOPSIGNAL") ||
		strings.HasPrefix(createdBy, "SHELL") ||
		strings.HasPrefix(createdBy, "ARG") {
		return true
	}
	// buildkit layers with "WORKDIR /" command are empty,
	if strings.HasPrefix(history.Comment, "buildkit.dockerfile") {
		if createdBy == "WORKDIR /" {
			return true
		}
	} else if strings.HasPrefix(createdBy, "WORKDIR") { // layers build with docker and podman, WORKDIR command is always empty layer.
		return true
	}
	// The following instructions could reach here:
	//     - "ADD"
	//     - "COPY"
	//     - "RUN"
	//         - "RUN" may not include even 'RUN' prefix
	//            e.g. '/bin/sh -c mkdir test '
	//     - "WORKDIR", which doesn't meet the above conditions
	return false
}

func (img *image) Name() string {
	return img.name
}

func (img *image) ID() (string, error) {
	// github.com/aquasecurity/trivy/pkg/fanal/image.ID(img)
	h, err := img.ConfigName()
	if err != nil {
		return "", fmt.Errorf("unable to get the image ID: %w", err)
	}
	return h.String(), nil
}

func (img *image) Layers() ([]v1.Layer, error) {
	return nil, nil
}
