// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sbom

import (
	"archive/tar"
	"bytes"
	"io"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/DataDog/agent-payload/v5/sbom"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fakeintake "github.com/DataDog/datadog-agent/test/fakeintake/client"
)

// The opaque image holds two layers. The base layer installs opaqueHidden in a
// site-packages directory, and the top layer replaces that directory with an
// opaque whiteout and installs opaqueKept in it, so the image holds
// opaqueKept alone.
const (
	opaqueImageName = "opaque-e2e"
	opaqueHidden    = "requests"
	opaqueKept      = "urllib3"
)

// writeOpaqueImage writes to file a Docker archive of the opaque image for the
// architecture arch, tagged tag. BuildKit writes a replaced directory as one
// whiteout per entry, so the test writes the opaque whiteout itself.
func writeOpaqueImage(file, tag, arch string) error {
	const dir = "opt/app/site-packages/"
	base, err := tarLayer(map[string]string{
		dir + opaqueHidden + "-2.31.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: " + opaqueHidden + "\nVersion: 2.31.0\n",
	})
	if err != nil {
		return err
	}
	top, err := tarLayer(map[string]string{
		dir + ".wh..wh..opq":                           "",
		dir + opaqueKept + "-2.0.7.dist-info/METADATA": "Metadata-Version: 2.1\nName: " + opaqueKept + "\nVersion: 2.0.7\n",
	})
	if err != nil {
		return err
	}
	img, err := mutate.AppendLayers(empty.Image, base, top)
	if err != nil {
		return err
	}
	cf, err := img.ConfigFile()
	if err != nil {
		return err
	}
	cf = cf.DeepCopy()
	cf.OS, cf.Architecture = "linux", arch
	if img, err = mutate.ConfigFile(img, cf); err != nil {
		return err
	}
	ref, err := name.NewTag(tag)
	if err != nil {
		return err
	}
	return tarball.WriteToFile(file, ref, img)
}

// tarLayer returns a layer that holds files, by name, and their parent
// directories.
func tarLayer(files map[string]string) (v1.Layer, error) {
	dirs := map[string]bool{}
	for name := range files {
		for d := path.Dir(name); d != "."; d = path.Dir(d) {
			dirs[d+"/"] = true
		}
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, d := range slices.Sorted(maps.Keys(dirs)) {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d, Mode: 0o755}); err != nil {
			return nil, err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(files[name]))}); err != nil {
			return nil, err
		}
		if _, err := io.WriteString(tw, files[name]); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	return tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(b)), nil
	})
}

// imageSBOMs returns the components of each successful container image SBOM
// in fakeintake whose ID names the repository repo.
func imageSBOMs(c *assert.CollectT, fi *fakeintake.Client, repo string) [][]*cyclonedx_v1_4.Component {
	ids, err := fi.GetSBOMIDs()
	require.NoError(c, err)
	var boms [][]*cyclonedx_v1_4.Component
	for _, id := range ids {
		if !strings.Contains(id, repo+"@") {
			continue
		}
		payloads, err := fi.FilterSBOMs(id)
		require.NoError(c, err)
		for _, p := range payloads {
			if p.GetType() == sbom.SBOMSourceType_CONTAINER_IMAGE_LAYERS && p.Status == sbom.SBOMStatus_SUCCESS && p.GetCyclonedx() != nil && slices.Contains(p.GetDdTags(), "scan_method:overlayfs") {
				boms = append(boms, p.GetCyclonedx().GetComponents())
			}
		}
	}
	require.NotEmptyf(c, boms, "no successful SBOM of %s yet among %d SBOM IDs", repo, len(ids))
	return boms
}
