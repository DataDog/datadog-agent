// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build trivy && containerd && test

package containerd

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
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
	cutil "github.com/DataDog/datadog-agent/pkg/util/containerd"
	"github.com/DataDog/datadog-agent/pkg/util/containerd/fake"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/trivy"
)

// oneImage is an image store that holds one image.
type oneImage struct {
	images.Store
	image images.Image
}

func (s oneImage) Get(context.Context, string) (images.Image, error) { return s.image, nil }

// blobs is a content store that holds blobs by digest.
type blobs struct {
	content.Store
	data map[digest.Digest][]byte
}

func (b blobs) Info(_ context.Context, d digest.Digest) (content.Info, error) {
	if _, ok := b.data[d]; !ok {
		return content.Info{}, os.ErrNotExist
	}
	return content.Info{Digest: d}, nil
}

func (b blobs) ReaderAt(_ context.Context, desc ocispec.Descriptor) (content.ReaderAt, error) {
	return blob{bytes.NewReader(b.data[desc.Digest])}, nil
}

type blob struct{ *bytes.Reader }

func (blob) Close() error { return nil }

// unpacked is a snapshotter that holds each layer.
type unpacked struct{ snapshots.Snapshotter }

func (unpacked) Stat(_ context.Context, key string) (snapshots.Info, error) {
	return snapshots.Info{Name: key}, nil
}

// TestScan checks that the scan of an image, in place or exported, follows the
// options that it is given.
func TestScan(t *testing.T) {
	const id = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	dir := t.TempDir()
	var layer bytes.Buffer
	w := tar.NewWriter(&layer)
	for name, data := range map[string]string{
		"etc/os-release":       "ID=alpine\nVERSION_ID=3.20.0\n",
		"lib/apk/db/installed": "P:musl\nV:1.2.5-r0\nA:x86_64\no:musl\n\n",
		"usr/lib/python3/dist-packages/six-1.16.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: six\nVersion: 1.16.0\n",
	} {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
		require.NoError(t, w.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))}))
		_, err := w.Write([]byte(data))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())

	store := blobs{data: map[digest.Digest][]byte{}}
	add := func(mediaType string, data []byte) ocispec.Descriptor {
		desc := ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(data), Size: int64(len(data))}
		store.data[desc.Digest] = data
		return desc
	}
	addJSON := func(mediaType string, v any) ocispec.Descriptor {
		data, err := json.Marshal(v)
		require.NoError(t, err)
		return add(mediaType, data)
	}
	layerDesc := add(ocispec.MediaTypeImageLayer, layer.Bytes())
	config := addJSON(ocispec.MediaTypeImageConfig, ocispec.Image{
		Platform: ocispec.Platform{Architecture: runtime.GOARCH, OS: "linux"},
		RootFS:   ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{layerDesc.Digest}},
		History:  []ocispec.History{{CreatedBy: "COPY"}},
	})
	image := images.Image{
		Name: "docker.io/library/test:1",
		Target: addJSON(ocispec.MediaTypeImageManifest, ocispec.Manifest{
			MediaType: ocispec.MediaTypeImageManifest, Config: config, Layers: []ocispec.Descriptor{layerDesc},
		}),
	}
	client, err := containerd.New("", containerd.WithServices(
		containerd.WithContentStore(store),
		containerd.WithImageStore(oneImage{image: image}),
		containerd.WithSnapshotters(map[string]snapshots.Snapshotter{"overlayfs": unpacked{}}),
	))
	require.NoError(t, err)

	wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() logdef.Component { return logmock.New(t) }),
		fx.Provide(func() compconfig.Component { return compconfig.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	wmeta.Set(&workloadmeta.ContainerImageMetadata{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: id},
		EntityMeta: workloadmeta.EntityMeta{Name: image.Name, Namespace: "default"},
	})

	for _, tt := range []struct {
		name    string
		inPlace bool
		mounts  error
		method  string
	}{
		{name: "in place", inPlace: true, method: "overlayfs"},
		{name: "in place, not unpacked", inPlace: true, mounts: cutil.ErrNotUnpacked, method: "tarball"},
		{name: "exported", method: "tarball"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &Collector{
				trivyCollector: trivy.NewCollectorForCLI(),
				containerdClient: &fake.MockedContainerdClient{
					MockRawClient: func() *containerd.Client { return client },
					MockImage:     func(string, string) (containerd.Image, error) { return containerd.NewImage(client, image), nil },
					MockMountsWithSnapshotter: func(context.Context, time.Duration, string, containerd.Image) ([]mount.Mount, string, func(context.Context) error, error) {
						return []mount.Mount{{Type: "bind", Source: dir}}, "overlayfs", func(context.Context) error { return nil }, tt.mounts
					},
				},
				wmeta: option.New[workloadmeta.Component](wmeta),
			}
			for afterTimeout, want := range map[bool][]string{false: {"alpine", "musl", "six"}, true: {"alpine", "musl"}} {
				result := c.Scan(t.Context(), NewScanRequest(id), sbom.ScanOptions{
					Analyzers: []string{trivy.OSAnalyzers, trivy.LanguagesAnalyzers}, OverlayFsScan: tt.inPlace, AfterTimeout: afterTimeout,
				})
				require.NoError(t, result.Error)
				assert.Equal(t, tt.method, result.GenerationMethod)
				assert.Equal(t, afterTimeout, sbom.IsOSFallbackAfterTimeout(result.Report))
				var names []string
				for _, component := range result.Report.ToCycloneDX().GetComponents() {
					names = append(names, component.GetName())
				}
				assert.ElementsMatch(t, want, names)
			}
		})
	}
}
