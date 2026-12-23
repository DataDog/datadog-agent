// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy

package trivy

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	ftypes "github.com/aquasecurity/trivy/pkg/fanal/types"
	"github.com/aquasecurity/trivy/pkg/sbom/cyclonedx"
	"github.com/aquasecurity/trivy/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/sbomutil"
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
)

func TestUsageAnchors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result types.Result
		pkg    ftypes.Package
		want   []string
	}{
		{
			name:   "OS package",
			result: types.Result{Class: types.ClassOSPkg, Type: ftypes.Debian},
			pkg:    ftypes.Package{InstalledFiles: []string{"/bin/bash", "/usr/share/doc/bash/copyright"}},
			want:   []string{"/bin/bash", "/usr/share/doc/bash/copyright"},
		},
		{
			name:   "wheel",
			result: types.Result{Class: types.ClassLangPkg, Type: ftypes.PythonPkg},
			pkg: ftypes.Package{InstalledFiles: []string{
				"/usr/lib/python3/dist-packages/yaml/__init__.py",
				"/usr/lib/python3/dist-packages/yaml/__pycache__/__init__.cpython-312.pyc",
				"/usr/lib/python3/dist-packages/_yaml.cpython-312-x86_64-linux-gnu.so",
				"/usr/lib/python3/dist-packages/PyYAML-6.0.1.dist-info/METADATA",
				"/usr/lib/python3/dist-packages/PyYAML-6.0.1.dist-info/RECORD",
				"/usr/lib/python3/dist-packages/yaml/py.typed",
				"/usr/local/bin/yamllint",
			}},
			want: []string{
				"/usr/lib/python3/dist-packages/yaml/__init__.py",
				"/usr/lib/python3/dist-packages/_yaml.cpython-312-x86_64-linux-gnu.so",
				"/usr/local/bin/yamllint",
			},
		},
		{
			name:   "Node.js package",
			result: types.Result{Class: types.ClassLangPkg, Type: ftypes.NodePkg},
			pkg:    ftypes.Package{FilePath: "app/node_modules/express/package.json"},
			want:   []string{"app/node_modules/express/package.json"},
		},
		{
			name:   "gem",
			result: types.Result{Class: types.ClassLangPkg, Type: ftypes.GemSpec},
			pkg:    ftypes.Package{FilePath: "usr/local/bundle/specifications/rake-13.0.6.gemspec"},
			want:   []string{"usr/local/bundle/specifications/rake-13.0.6.gemspec"},
		},
		{
			name:   "jar in a war",
			result: types.Result{Class: types.ClassLangPkg, Type: ftypes.Jar},
			pkg:    ftypes.Package{FilePath: "opt/app/app.war/WEB-INF/lib/guava.jar"},
			want:   []string{"opt/app/app.war", "opt/app/app.war/WEB-INF/lib/guava.jar"},
		},
		{
			name:   "jar",
			result: types.Result{Class: types.ClassLangPkg, Type: ftypes.Jar},
			pkg:    ftypes.Package{FilePath: "opt/app/app.jar"},
			want:   []string{"opt/app/app.jar"},
		},
		{
			name:   "Go module",
			result: types.Result{Class: types.ClassLangPkg, Type: ftypes.GoBinary, Target: "usr/local/bin/app"},
			pkg:    ftypes.Package{Name: "github.com/spf13/cobra"},
			want:   []string{"usr/local/bin/app"},
		},
		{
			name:   "Java runtime",
			result: types.Result{Class: types.ClassLangPkg, Type: ftypes.JavaExecutable},
			pkg:    ftypes.Package{FilePath: "opt/java/openjdk/bin/java"},
			want:   []string{"opt/java/openjdk/bin/java"},
		},
		{
			name:   "lock file",
			result: types.Result{Class: types.ClassLangPkg, Type: ftypes.Npm, Target: "app/package-lock.json"},
			pkg:    ftypes.Package{Name: "express"},
		},
		{
			name:   "node package without a path",
			result: types.Result{Class: types.ClassLangPkg, Type: ftypes.NodePkg},
			pkg:    ftypes.Package{Name: "express"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, usageAnchors(&tc.result, &tc.pkg))
		})
	}
}

func TestOuterArchive(t *testing.T) {
	for in, want := range map[string]string{
		"opt/app/app.jar":                         "opt/app/app.jar",
		"opt/app/app.jar/BOOT-INF/lib/guava.jar":  "opt/app/app.jar",
		"opt/app/app.war/WEB-INF/lib/guava.jar":   "opt/app/app.war",
		"opt/app/app.ear/lib/a.war/WEB-INF/b.jar": "opt/app/app.ear",
		"opt/app/lib.jar.d/x.jar":                 "opt/app/lib.jar.d/x.jar",
	} {
		assert.Equal(t, want, outerArchive(in), "outerArchive(%q)", in)
	}
}

// TestBuildUsageIndex checks that an OS package that lists no files gets the
// class of an application package, that a file several wheels install credits
// none of them, that a package of a lock file gets no usage, and that each
// component of a package listed twice counts once.
func TestBuildUsageIndex(t *testing.T) {
	report := &types.Report{Results: types.Results{
		{
			Class: types.ClassOSPkg,
			Type:  ftypes.Debian,
			Packages: []ftypes.Package{
				{ID: "bash@5.2.15-2", Identifier: ftypes.PkgIdentifier{UID: "bash"}, InstalledFiles: []string{"/bin/bash"}},
				{ID: "libc6@2.36-9", Identifier: ftypes.PkgIdentifier{UID: "libc6"}},
				{ID: "libc6@2.36-9", Identifier: ftypes.PkgIdentifier{UID: "libc6"}},
			},
		},
		{
			Class: types.ClassLangPkg,
			Type:  ftypes.PythonPkg,
			Packages: []ftypes.Package{
				{ID: "acme-a@1.0", Identifier: ftypes.PkgIdentifier{UID: "acme-a"}, InstalledFiles: []string{
					"/usr/lib/python3/site-packages/acme/__init__.py",
					"/usr/lib/python3/site-packages/acme/a/__init__.py",
				}},
				{ID: "acme-b@1.0", Identifier: ftypes.PkgIdentifier{UID: "acme-b"}, InstalledFiles: []string{
					"/usr/lib/python3/site-packages/acme/__init__.py",
					"/usr/lib/python3/site-packages/acme/b/__init__.py",
				}},
			},
		},
		{
			Class:    types.ClassLangPkg,
			Type:     ftypes.Npm,
			Packages: []ftypes.Package{{ID: "locked@1.0", Identifier: ftypes.PkgIdentifier{UID: "locked"}}},
		},
	}}
	refs := map[string][]string{"bash": {"bash"}, "libc6": {"libc6", "libc6-2"}, "acme-a": {"acme-a"}, "acme-b": {"acme-b"}, "locked": {"locked"}}
	x, tracked := buildUsageIndex(report, refs, func(ref string) string { return ref }, "urn:uuid:1", time.Unix(1, 0), time.Unix(2, 0), false)

	classes := make(map[string]usage.Class)
	for i := range x.Len() {
		classes[x.Component(i).BOMRef] = x.Component(i).Class
	}
	assert.Equal(t, map[string]usage.Class{
		"bash":    usage.ClassOS,
		"libc6":   usage.ClassLanguage,
		"libc6-2": usage.ClassLanguage,
		"acme-a":  usage.ClassLanguage,
		"acme-b":  usage.ClassLanguage,
		"locked":  usage.ClassLanguage,
	}, classes)
	assert.Equal(t, 5, tracked)

	for path, want := range map[string][]string{
		"/usr/lib/python3/site-packages/acme/__init__.py":   nil,
		"/usr/lib/python3/site-packages/acme/a/__init__.py": {"acme-a"},
		"/usr/lib/python3/site-packages/acme/b/__init__.py": {"acme-b"},
	} {
		ran := &usage.Report{KeyKind: usage.KeyHost, Keys: usage.AppendKeys(nil, path)}
		slices.Sort(ran.Keys)
		for range ran.Keys {
			ran.LastSeen = append(ran.LastSeen, 1)
			ran.Flags = append(ran.Flags, 0)
		}
		require.NoError(t, ran.Validate())
		var got []string
		for i, u := range usage.Join(x, ran) {
			if u.LastSeen != 0 {
				got = append(got, x.Component(i).BOMRef)
			}
		}
		assert.Equal(t, want, got, "the run of %s credits", path)
	}
}

// TestReportUsageIndex checks that the index of a report names each package of
// its SBOM once, with bom-refs simplified or not, and that the run of a file
// credits the package that ships it.
func TestReportUsageIndex(t *testing.T) {
	express := ftypes.Package{
		ID: "express@4.18.2", Name: "express", Version: "4.18.2",
		Identifier: ftypes.PkgIdentifier{UID: "3"},
		FilePath:   "app/node_modules/express/package.json",
	}
	other := express
	other.Identifier.UID = "4"
	other.FilePath = "web/node_modules/express/package.json"
	report := &types.Report{
		ArtifactName: "root",
		ArtifactType: ftypes.TypeFilesystem,
		Metadata:     types.Metadata{OS: &ftypes.OS{Family: ftypes.Debian, Name: "12.7"}},
		Results: types.Results{
			{
				Target: "root (debian 12.7)",
				Class:  types.ClassOSPkg,
				Type:   ftypes.Debian,
				Packages: []ftypes.Package{
					{
						ID: "bash@5.2.15-2", Name: "bash", Version: "5.2.15-2",
						Identifier:     ftypes.PkgIdentifier{UID: "1"},
						InstalledFiles: []string{"/bin/bash"},
					},
					{
						ID: "coreutils@9.1-1", Name: "coreutils", Version: "9.1-1",
						Identifier:     ftypes.PkgIdentifier{UID: "2"},
						InstalledFiles: []string{"/usr/bin/ls"},
					},
				},
			},
			{
				Target:   "Node.js",
				Class:    types.ClassLangPkg,
				Type:     ftypes.NodePkg,
				Packages: []ftypes.Package{express, express, other},
			},
		},
	}

	start := time.Unix(1700000000, 0)
	for _, simplify := range []bool{false, true} {
		r, err := newReport("id", report, cyclonedx.NewMarshaler(""), reportOptions{usageIndex: true, simplifyBomRefs: simplify, scanStart: start})
		require.NoError(t, err)
		bom := r.ToCycloneDX()
		index := r.UsageIndex()
		require.NotNil(t, index)
		assert.Equal(t, bom.GetSerialNumber(), index.Serial())
		assert.True(t, index.ScanStart().Equal(start))

		names := make(map[string]string)
		for _, c := range bom.GetComponents() {
			names[c.GetBomRef()] = c.GetName()
		}
		var indexed []string
		seen := make(map[string]bool)
		for i := range index.Len() {
			ref := index.Component(i).BOMRef
			name, ok := names[ref]
			require.True(t, ok, "bom-ref %q of the index outside the SBOM (simplified %v)", ref, simplify)
			require.False(t, seen[ref], "bom-ref %q twice in the index (simplified %v)", ref, simplify)
			seen[ref] = true
			indexed = append(indexed, name)
		}
		slices.Sort(indexed)
		assert.Equal(t, []string{"bash", "coreutils", "express", "express", "express"}, indexed)

		ran := &usage.Report{KeyKind: usage.KeyHost}
		for _, p := range []string{"/usr/bin/bash", "/app/node_modules/express/lib/router/index.js"} {
			ran.Keys = append(ran.Keys, usage.AppendKeys(nil, p)...)
		}
		slices.Sort(ran.Keys)
		for range ran.Keys {
			ran.LastSeen = append(ran.LastSeen, 1)
			ran.Flags = append(ran.Flags, 0)
		}
		require.NoError(t, ran.Validate())
		var used []string
		for i, u := range usage.Join(index, ran) {
			if u.LastSeen != 0 {
				used = append(used, names[index.Component(i).BOMRef])
			}
		}
		slices.Sort(used)
		assert.Equal(t, []string{"bash", "express", "express"}, used, "simplified %v", simplify)
	}

	r, err := newReport("id", report, cyclonedx.NewMarshaler(""), reportOptions{})
	require.NoError(t, err)
	assert.Nil(t, r.UsageIndex())
	assert.Nil(t, (*Report)(nil).UsageIndex())
}

// TestMergesSbin checks which roots link usr/sbin to bin.
func TestMergesSbin(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target string // the target of the link usr/sbin, a directory when empty
		want   bool
	}{
		{"relative link", "bin", true},
		{"absolute link", "/usr/bin", true},
		{"other link", "../sbin", false},
		{"directory", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, "usr", "bin"), 0o755))
			sbin := filepath.Join(root, "usr", "sbin")
			if tc.target == "" {
				require.NoError(t, os.Mkdir(sbin, 0o755))
			} else {
				require.NoError(t, os.Symlink(tc.target, sbin))
			}
			assert.Equal(t, tc.want, mergesSbin(root))
		})
	}
	assert.False(t, mergesSbin(t.TempDir()), "a root without usr/sbin")
}

// TestLayersMergeSbin checks that the top layer that holds usr/sbin tells
// whether the image of layers, the bottom one first, links it to bin.
func TestLayersMergeSbin(t *testing.T) {
	layer := func(sbin string) string {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "usr"), 0o755))
		switch sbin {
		case "dir":
			require.NoError(t, os.Mkdir(filepath.Join(dir, "usr", "sbin"), 0o755))
		case "":
		default:
			require.NoError(t, os.Symlink(sbin, filepath.Join(dir, "usr", "sbin")))
		}
		return dir
	}
	link, other, dir, none := layer("bin"), layer("../local/sbin"), layer("dir"), layer("")
	for _, tc := range []struct {
		name   string
		layers []string
		want   bool
	}{
		{"link", []string{link}, true},
		{"link below a layer without usr/sbin", []string{link, none}, true},
		{"link over a directory", []string{dir, link}, true},
		{"directory over the link", []string{link, dir}, false},
		{"other link over the link", []string{link, other}, false},
		{"no usr/sbin", []string{none}, false},
	} {
		if got := layersMergeSbin(tc.layers); got != tc.want {
			t.Errorf("%s: layersMergeSbin = %t, want %t", tc.name, got, tc.want)
		}
	}
}

// TestReportSize checks that the size of a report counts the runtime usage that
// its components can get, in an Agent that collects it.
func TestReportSize(t *testing.T) {
	var packages []ftypes.Package
	ran := &usage.Report{KeyKind: usage.KeyHost}
	for _, name := range []string{"a", "b"} {
		file := name + ".jar"
		packages = append(packages, ftypes.Package{Name: name, Version: "1", FilePath: file, Identifier: ftypes.PkgIdentifier{UID: name}})
		ran.Keys = append(ran.Keys, usage.Key("/"+file))
		ran.LastSeen = append(ran.LastSeen, 1800000000)
		ran.Flags = append(ran.Flags, 0)
	}
	scanned := &types.Report{
		ArtifactType: ftypes.TypeFilesystem,
		Results: types.Results{
			{Class: types.ClassLangPkg, Type: ftypes.Jar, Packages: packages},
			{Class: types.ClassLangPkg, Type: ftypes.Npm, Packages: []ftypes.Package{{Name: "c", Version: "1", Identifier: ftypes.PkgIdentifier{UID: "c"}}}},
		},
	}
	for _, collected := range []bool{false, true} {
		report, err := newReport("id", scanned, cyclonedx.NewMarshaler(""), reportOptions{simplifyBomRefs: true, usageIndex: collected})
		require.NoError(t, err)
		bom := sbomutil.Stamp(report.bom, report.usageIndex, ran, nil)
		assert.Equal(t, collected, bom != report.bom)
		// Each component takes under 128 bytes before its usage, which adds the
		// most here, since the length of the component then takes a second byte.
		assert.Equal(t, proto.Size(bom), report.size())
	}
}
