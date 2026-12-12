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
	"strings"
	"testing"

	dimage "github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
)

// errSave is the error of imageClient's ImageSave.
var errSave = errors.New("image save")

// imageClient is a client.ImageAPIClient that answers the calls of a scan:
// ImageInspect returns inspect, ImageHistory an empty history, and ImageSave
// fails.
type imageClient struct {
	client.ImageAPIClient
	inspect dimage.InspectResponse
}

func (c imageClient) ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	return client.ImageInspectResult{InspectResponse: c.inspect}, nil
}

func (c imageClient) ImageHistory(context.Context, string, ...client.ImageHistoryOption) (client.ImageHistoryResult, error) {
	return client.ImageHistoryResult{}, nil
}

func (c imageClient) ImageSave(context.Context, []string, ...client.ImageSaveOption) (client.ImageSaveResult, error) {
	return nil, errSave
}

// refClient is a client.ImageAPIClient that answers for images by reference,
// as a daemon does for names and IDs, and records the reference of each call.
// ImageSave fails.
type refClient struct {
	client.ImageAPIClient
	images map[string]dimage.InspectResponse
	calls  []string
}

func (c *refClient) ImageInspect(_ context.Context, ref string, _ ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	c.calls = append(c.calls, "inspect "+ref)
	inspect, ok := c.images[ref]
	if !ok {
		return client.ImageInspectResult{}, errors.New("no such image: " + ref)
	}
	return client.ImageInspectResult{InspectResponse: inspect}, nil
}

func (c *refClient) ImageHistory(_ context.Context, ref string, _ ...client.ImageHistoryOption) (client.ImageHistoryResult, error) {
	c.calls = append(c.calls, "history "+ref)
	return client.ImageHistoryResult{}, nil
}

func (c *refClient) ImageSave(_ context.Context, refs []string, _ ...client.ImageSaveOption) (client.ImageSaveResult, error) {
	c.calls = append(c.calls, "save "+strings.Join(refs, " "))
	return nil, errSave
}

// alpineLayer returns a layer directory that holds an alpine release and its
// musl package.
func alpineLayer(t *testing.T, release, musl string) string {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"etc/os-release":       "ID=alpine\nVERSION_ID=" + release + "\n",
		"lib/apk/db/installed": "P:musl\nV:" + musl + "\nA:x86_64\n\n",
	} {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	return dir
}

// TestScanDockerImageByID checks that both scans of an image read it by its
// ID. The name of the image is the bare repository name of an image whose only
// reference is a repository digest, and Docker resolves it to the image tagged
// latest.
func TestScanDockerImageByID(t *testing.T) {
	const (
		oldID    = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
		latestID = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
	)
	old := dockerInspect("", alpineLayer(t, "3.19.9", "1.2.4_git20230717-r5"), []string{
		"sha256:1111111111111111111111111111111111111111111111111111111111111111",
	})
	old.ID = oldID
	latest := dockerInspect("", alpineLayer(t, "3.20.10", "1.2.5-r3"), []string{
		"sha256:2222222222222222222222222222222222222222222222222222222222222222",
	})
	latest.ID = latestID
	imgMeta := &workloadmeta.ContainerImageMetadata{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: oldID},
		EntityMeta: workloadmeta.EntityMeta{Name: "alpine"},
	}
	newClient := func() *refClient {
		return &refClient{images: map[string]dimage.InspectResponse{
			"alpine": latest,
			latestID: latest,
			oldID:    old,
		}}
	}

	t.Run("export", func(t *testing.T) {
		cl := newClient()
		_, _, err := NewCollectorForCLI().ScanDockerImage(t.Context(), imgMeta, cl, sbom.ScanOptions{Analyzers: []string{OSAnalyzers}}, unusedStore(t))
		assert.ErrorIs(t, err, errSave)
		assert.Equal(t, []string{"inspect " + oldID, "history " + oldID, "save " + oldID}, cl.calls)
	})

	t.Run("in place", func(t *testing.T) {
		report, _, err := NewCollectorForCLI().ScanDockerImage(t.Context(), imgMeta, newClient(), sbom.ScanOptions{OverlayFsScan: true, Analyzers: []string{OSAnalyzers}}, unusedStore(t))
		require.NoError(t, err)
		versions := make(map[string]string)
		for _, c := range report.ToCycloneDX().GetComponents() {
			versions[c.GetName()] = c.GetVersion()
		}
		assert.Equal(t, "1.2.4_git20230717-r5", versions["musl"])
	})
}
