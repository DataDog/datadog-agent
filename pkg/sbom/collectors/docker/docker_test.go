// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build trivy && docker && test

package docker

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	dimage "github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/storage"
	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	compconfig "github.com/DataDog/datadog-agent/comp/core/config"
	logdef "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/trivy"
)

// imageClient is a Docker client that inspects each image as inspect.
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

// TestScan checks that the scan of an image follows the options it is given.
func TestScan(t *testing.T) {
	const id = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	layer := t.TempDir()
	for name, data := range map[string]string{
		"etc/os-release":       "ID=alpine\nVERSION_ID=3.20.0\n",
		"lib/apk/db/installed": "P:musl\nV:1.2.5-r0\nA:x86_64\no:musl\n\n",
		"usr/lib/python3/dist-packages/six-1.16.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: six\nVersion: 1.16.0\n",
	} {
		path := filepath.Join(layer, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
	}
	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() logdef.Component { return logmock.New(t) }),
		fx.Provide(func() compconfig.Component { return compconfig.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	store.Set(&workloadmeta.ContainerImageMetadata{EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: id}})
	inspect := dimage.InspectResponse{
		ID:          id,
		GraphDriver: &storage.DriverData{Name: "overlay2", Data: map[string]string{"UpperDir": layer}},
		RootFS:      dimage.RootFS{Type: "layers", Layers: []string{"sha256:1111111111111111111111111111111111111111111111111111111111111111"}},
	}
	c := &Collector{
		trivyCollector: trivy.NewCollectorForCLI(),
		cl:             imageClient{inspect: inspect},
		wmeta:          option.New[workloadmeta.Component](store),
	}
	for afterTimeout, want := range map[bool][]string{false: {"alpine", "musl", "six"}, true: {"alpine", "musl"}} {
		result := c.Scan(t.Context(), NewScanRequest(id), sbom.ScanOptions{
			Analyzers: []string{trivy.OSAnalyzers, trivy.LanguagesAnalyzers}, OverlayFsScan: true, AfterTimeout: afterTimeout,
		})
		require.NoError(t, result.Error)
		assert.Equal(t, afterTimeout, sbom.IsOSFallbackAfterTimeout(result.Report))
		var names []string
		for _, component := range result.Report.ToCycloneDX().GetComponents() {
			names = append(names, component.GetName())
		}
		assert.ElementsMatch(t, want, names)
	}
}
