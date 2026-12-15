// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy && (docker || containerd || crio)

package trivy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	dimage "github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPopulateImageExportsOnce checks that the image is exported once, and
// that a failed export returns its error again rather than exporting anew.
func TestPopulateImageExportsOnce(t *testing.T) {
	errExport := errors.New("export failed")
	tests := []struct {
		name    string
		opener  opener
		wantErr error
	}{
		{
			name:    "export fails",
			opener:  func() (v1.Image, error) { return nil, errExport },
			wantErr: errExport,
		},
		{
			name:   "export succeeds",
			opener: func() (v1.Image, error) { return empty.Image, nil },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			img := &image{opener: func() (v1.Image, error) {
				calls++
				return tt.opener()
			}}
			for range 2 {
				err := img.populateImage()
				if tt.wantErr != nil {
					assert.ErrorIs(t, err, tt.wantErr)
				} else {
					assert.NoError(t, err)
				}
			}
			assert.Equal(t, 1, calls)
		})
	}
}

// mismatchedImage returns an image whose history lists one of its two
// layers, as for an image built without history, and whose export fails. It
// counts the exports in exports.
func mismatchedImage(exports *int) *image {
	return &image{
		opener: func() (v1.Image, error) {
			*exports++
			return nil, errors.New("export failed")
		},
		inspect: dimage.InspectResponse{
			ID:      "sha256:3333333333333333333333333333333333333333333333333333333333333333",
			Created: "2024-11-07T00:26:15.123456789Z",
			RootFS: dimage.RootFS{
				Type: "layers",
				Layers: []string{
					"sha256:1111111111111111111111111111111111111111111111111111111111111111",
					"sha256:2222222222222222222222222222222222222222222222222222222222222222",
				},
			},
		},
		history: []v1.History{{CreatedBy: "COPY . /"}},
	}
}

// TestInspectConfigFile checks that a history disagreeing with the diff IDs
// makes ConfigFile export the image, while inspectConfigFile builds the config
// from the inspect response.
func TestInspectConfigFile(t *testing.T) {
	var exports int
	img := mismatchedImage(&exports)

	configFile, err := img.inspectConfigFile()
	require.NoError(t, err)
	assert.Len(t, configFile.RootFS.DiffIDs, 2)
	assert.Equal(t, time.Date(2024, time.November, 7, 0, 26, 15, 123456789, time.UTC), configFile.Created.Time)
	assert.Equal(t, 0, exports)

	_, err = img.ConfigFile()
	assert.Error(t, err)
	assert.Equal(t, 1, exports)
}

// TestCheckExportSpace checks that an export needs 20% more than the image
// size.
func TestCheckExportSpace(t *testing.T) {
	dir := t.TempDir()
	assert.NoError(t, checkExportSpace(dir, 1))
	assert.ErrorContains(t, checkExportSpace(dir, 1<<60), "not enough disk space")
}

// TestImageOpenerChecksSpace checks that the export of an image too large for
// the disk fails before it saves the image, when the disk usage is checked.
func TestImageOpenerChecksSpace(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "export")
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	errSave := errors.New("image save")
	saves := 0
	save := func(context.Context, []string, ...client.ImageSaveOption) (client.ImageSaveResult, error) {
		saves++
		return nil, errSave
	}
	huge := &workloadmeta.ContainerImageMetadata{SizeBytes: 1 << 60}

	_, err = imageOpener(t.Context(), "docker", "alpine:3.20", f, save, huge, sbom.ScanOptions{CheckDiskUsage: true})()
	assert.ErrorContains(t, err, "not enough disk space")
	assert.Equal(t, 0, saves)

	_, err = imageOpener(t.Context(), "docker", "alpine:3.20", f, save, huge, sbom.ScanOptions{})()
	assert.ErrorIs(t, err, errSave)
	assert.Equal(t, 1, saves)
}

// TestImageOpenerRecordsExportSize checks that an export records its size
// under its source alone.
func TestImageOpenerRecordsExportSize(t *testing.T) {
	tag, err := name.NewTag("alpine:3.20")
	require.NoError(t, err)
	var archive bytes.Buffer
	require.NoError(t, tarball.Write(tag, empty.Image, &archive))
	save := func(context.Context, []string, ...client.ImageSaveOption) (client.ImageSaveResult, error) {
		return io.NopCloser(bytes.NewReader(archive.Bytes())), nil
	}
	f, err := os.CreateTemp(t.TempDir(), "export")
	require.NoError(t, err)

	_, err = imageOpener(t.Context(), "docker", "alpine:3.20", f, save, &workloadmeta.ContainerImageMetadata{}, sbom.ScanOptions{})()
	require.NoError(t, err)

	families, err := telemetryimpl.GetCompatComponent().Gather(telemetry.NoFilter)
	require.NoError(t, err)
	var found bool
	for _, family := range families {
		if family.GetName() != "sbom_export_size" {
			continue
		}
		for _, m := range family.GetMetric() {
			var names []string
			for _, l := range m.GetLabel() {
				names = append(names, l.GetName())
				found = found || l.GetValue() == "docker"
			}
			assert.Equal(t, []string{"source"}, names)
		}
	}
	assert.True(t, found, "no sbom_export_size series for docker")
}
