// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy && containerd

// Package trivy holds the scan components
package trivy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	cdx "github.com/CycloneDX/cyclonedx-go"
	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/aquasecurity/trivy/pkg/fanal/analyzer"
	"github.com/aquasecurity/trivy/pkg/fanal/artifact"
	ftypes "github.com/aquasecurity/trivy/pkg/fanal/types"
	"github.com/aquasecurity/trivy/pkg/sbom/cyclonedx"
	"github.com/aquasecurity/trivy/pkg/types"
	"github.com/containerd/containerd/v2/core/mount"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/ddtrivy"
)

// TestExtractLayersFromOverlayFSMounts checks if the function correctly extracts layer paths from Mount options.
func TestExtractLayersFromOverlayFSMounts(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mounts []mount.Mount
		want   []string
	}{
		{
			name:   "No mounts",
			mounts: []mount.Mount{},
		},
		{
			name:   "Single upperdir",
			mounts: []mount.Mount{{Options: []string{"someoption=somevalue", "upperdir=/path/to/upper"}}},
			want:   []string{"/path/to/upper"},
		},
		{
			name:   "Single lowerdir",
			mounts: []mount.Mount{{Options: []string{"someoption=somevalue", "lowerdir=/path/to/lower"}}},
			want:   []string{"/path/to/lower"},
		},
		{
			name:   "Multiple lowerdir",
			mounts: []mount.Mount{{Options: []string{"someoption=somevalue", "lowerdir=/path/to/lower1:/path/to/lower2"}}},
			want:   []string{"/path/to/lower1", "/path/to/lower2"},
		},
		{
			name:   "Multiple options",
			mounts: []mount.Mount{{Options: []string{"someoption=somevalue", "upperdir=/path/to/upper", "lowerdir=/path/to/lower1:/path/to/lower2"}}},
			want:   []string{"/path/to/upper", "/path/to/lower1", "/path/to/lower2"},
		},
		{
			name: "Multiple mounts",
			mounts: []mount.Mount{
				{Options: []string{"someoption=somevalue", "upperdir=/path/to/upper1"}},
				{Options: []string{"someoption=somevalue", "lowerdir=/path/to/lower1:/path/to/lower2"}},
			},
			want: []string{"/path/to/upper1", "/path/to/lower1", "/path/to/lower2"},
		},
		{
			// A single-layer image is exposed by containerd as a single bind mount
			// (no lowerdir/upperdir); its only layer is the mount source.
			name:   "Single-layer bind mount",
			mounts: []mount.Mount{{Type: "bind", Source: "/path/to/snapshots/132/fs", Options: []string{"ro", "rbind"}}},
			want:   []string{"/path/to/snapshots/132/fs"},
		},
		{
			// Overlay options take precedence; the mount source is not a layer path.
			name:   "Overlay mount source ignored",
			mounts: []mount.Mount{{Type: "overlay", Source: "overlay", Options: []string{"lowerdir=/path/to/lower"}}},
			want:   []string{"/path/to/lower"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, extractLayersFromOverlayFSMounts(tt.mounts))
		})
	}
}

// TestAppendSBOMImageCreated checks that the build time of an image goes to
// the root component in UTC, and only when the image config records it.
func TestAppendSBOMImageCreated(t *testing.T) {
	tests := []struct {
		name    string
		created time.Time
		want    []string
	}{
		{
			name:    "offset is normalized to UTC",
			created: time.Date(2024, time.November, 7, 5, 26, 15, 123456789, time.FixedZone("UTC+5", 5*60*60)),
			want:    []string{"2024-11-07T00:26:15.123456789Z"},
		},
		{
			name: "config omits created",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bom := &cdx.BOM{Metadata: &cdx.Metadata{Component: &cdx.Component{}}}
			appendSBOMImageCreated(bom, tt.created)

			var got []string
			if props := bom.Metadata.Component.Properties; props != nil {
				for _, p := range *props {
					if p.Name == imageCreatedPropertyKey {
						got = append(got, p.Value)
					}
				}
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestScanFilesystemLicenseFile checks that a Python package whose metadata
// names only a License-File keeps the file reference out of its licenses.
func TestScanFilesystemLicenseFile(t *testing.T) {
	root := t.TempDir()
	distInfo := filepath.Join(root, "usr", "lib", "python3", "dist-packages", "example-1.0.0.dist-info")
	require.NoError(t, os.MkdirAll(distInfo, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(distInfo, "METADATA"), []byte("Metadata-Version: 2.1\nName: example\nVersion: 1.0.0\nLicense-File: LICENSE\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(distInfo, "LICENSE"), []byte("MIT License\n"), 0o644))

	c := NewCollectorForCLI()
	report, err := c.ScanFilesystem(t.Context(), root, sbom.ScanOptions{Analyzers: []string{LanguagesAnalyzers}}, false)
	require.NoError(t, err)

	found := false
	for _, comp := range report.ToCycloneDX().GetComponents() {
		if !strings.HasPrefix(comp.GetPurl(), "pkg:pypi/example@") {
			continue
		}
		found = true
		for _, l := range comp.GetLicenses() {
			for _, s := range []string{l.GetLicense().GetId(), l.GetLicense().GetName(), l.GetExpression()} {
				assert.Falsef(t, strings.HasPrefix(s, "file:"), "license %q names the license file", s)
			}
		}
	}
	assert.True(t, found, "the SBOM lacks the example package")
}

// A syncBuffer collects the output of a logger.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestCheckRoot checks the roots checkRoot accepts and refuses, and which of its
// refusals stop the retries.
func TestCheckRoot(t *testing.T) {
	empty := t.TempDir()
	full := writeAlpineRoot(t)
	missing := filepath.Join(t.TempDir(), "missing")

	assert.NoError(t, checkRoot(empty))
	assert.NoError(t, checkRoot(full))

	err := checkRoot(missing)
	assert.ErrorIs(t, err, ErrRootUnreadable)
	assert.ErrorIs(t, err, sbom.ErrScanNotSupported)
	assert.ErrorIs(t, err, fs.ErrNotExist)
	assert.ErrorContains(t, err, missing)

	// Any other failure, here a root that is a file, stays retryable.
	file := filepath.Join(full, "etc", "os-release")
	err = checkRoot(file)
	assert.ErrorContains(t, err, file)
	assert.NotErrorIs(t, err, sbom.ErrScanNotSupported)

	closeRoot(t, full)
	err = checkRoot(full)
	assert.ErrorIs(t, err, ErrRootUnreadable)
	assert.ErrorIs(t, err, fs.ErrPermission)
}

// TestScanFilesystemRootUnreadable checks that the scan of a root the Agent
// cannot read fails, where the OS scan of an unreadable root gave an empty
// report.
func TestScanFilesystemRootUnreadable(t *testing.T) {
	root := writeAlpineRoot(t)
	closeRoot(t, root)
	c := NewCollectorForCLI()
	for _, analyzers := range [][]string{{OSAnalyzers}, {OSAnalyzers, LanguagesAnalyzers}} {
		_, err := c.ScanFilesystem(t.Context(), root, sbom.ScanOptions{Analyzers: analyzers}, true)
		assert.ErrorIsf(t, err, ErrRootUnreadable, "analyzers %v", analyzers)
	}
}

// TestScanFilesystemRootClosesDuringScan checks that a scan whose root closes
// before it ends fails, as the packages under the root went missing from its
// report, the OS scan that follows a timeout included.
func TestScanFilesystemRootClosesDuringScan(t *testing.T) {
	root := writeAlpineRoot(t)
	open := openScanRoot
	t.Cleanup(func() { openScanRoot = open })
	for name, opts := range map[string]sbom.ScanOptions{
		"os":            {Analyzers: []string{OSAnalyzers}},
		"after timeout": {Analyzers: []string{OSAnalyzers, LanguagesAnalyzers}, AfterTimeout: true},
	} {
		t.Run(name, func(t *testing.T) {
			opened := false
			openScanRoot = func(name string) (*os.File, error) {
				if opened {
					return nil, &fs.PathError{Op: "open", Path: name, Err: syscall.EACCES}
				}
				opened = true
				return open(name)
			}

			_, err := NewCollectorForCLI().ScanFilesystem(t.Context(), root, opts, true)
			assert.ErrorIs(t, err, ErrRootUnreadable)
			assert.ErrorContains(t, err, "closed during the scan")
		})
	}
}

func TestScanFilesystemRootClosed(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory whatever its mode")
	}
	root := writeAlpineRoot(t)
	require.NoError(t, os.Chmod(root, 0))
	t.Cleanup(func() { assert.NoError(t, os.Chmod(root, 0o700)) })

	_, err := NewCollectorForCLI().ScanFilesystem(t.Context(), root, sbom.ScanOptions{Analyzers: []string{OSAnalyzers}}, true)
	assert.ErrorIs(t, err, ErrRootUnreadable)
	assert.ErrorIs(t, err, fs.ErrPermission)
}

// TestScanFilesystemRootUnsearchable checks that the scan of a root the Agent
// can list but not search fails, as the scan could reach nothing inside.
func TestScanFilesystemRootUnsearchable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root searches a directory whatever its mode")
	}
	root := writeAlpineRoot(t)
	require.NoError(t, os.Chmod(root, 0o444))
	t.Cleanup(func() { assert.NoError(t, os.Chmod(root, 0o700)) })

	_, err := NewCollectorForCLI().ScanFilesystem(t.Context(), root, sbom.ScanOptions{Analyzers: []string{OSAnalyzers}}, true)
	assert.ErrorIs(t, err, ErrRootUnreadable)
	assert.ErrorIs(t, err, fs.ErrPermission)
}

// writeAlpineRoot returns a root filesystem with one Alpine package.
func writeAlpineRoot(t *testing.T) string {
	root := t.TempDir()
	for name, data := range map[string]string{
		"etc/os-release":       "ID=alpine\nVERSION_ID=3.20.0\n",
		"lib/apk/db/installed": "P:musl\nV:1.2.5-r0\nA:x86_64\no:musl\n\n",
	} {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
	}
	return root
}

// closeRoot makes the Agent fail to open root, as a container root it cannot
// trace, whatever user the test runs as.
func closeRoot(t *testing.T, root string) {
	open := openScanRoot
	t.Cleanup(func() { openScanRoot = open })
	openScanRoot = func(name string) (*os.File, error) {
		if name == root {
			return nil, &fs.PathError{Op: "open", Path: name, Err: syscall.EACCES}
		}
		return open(name)
	}
}

// TestScanFilesystemUnreadable scans a root with a directory the scan cannot
// list, as dd-agent cannot list an Oracle home, and a dpkg database it cannot
// open in a directory it can list, and checks the log names both.
func TestScanFilesystemUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	root := t.TempDir()
	oracle := filepath.Join(root, "opt", "oracle")
	require.NoError(t, os.MkdirAll(filepath.Join(oracle, "lib"), 0o755))
	require.NoError(t, os.Chmod(oracle, 0))
	t.Cleanup(func() { os.Chmod(oracle, 0o755) })
	status := filepath.Join(root, "var", "lib", "dpkg", "status")
	require.NoError(t, os.MkdirAll(filepath.Dir(status), 0o755))
	require.NoError(t, os.WriteFile(status, []byte("Package: example\n"), 0o644))
	require.NoError(t, os.Chmod(status, 0))

	var out syncBuffer
	logger, err := log.LoggerFromWriterWithMinLevel(&out, log.InfoLvl)
	require.NoError(t, err)
	log.SetupLogger(logger, "info")
	t.Cleanup(func() { log.SetupLogger(log.Disabled(), "off") })

	c := NewCollectorForCLI()
	_, err = c.ScanFilesystem(t.Context(), root, sbom.ScanOptions{Analyzers: []string{OSAnalyzers, LanguagesAnalyzers}}, true)
	require.NoError(t, err)
	log.Flush()
	assert.Contains(t, out.String(), fmt.Sprintf("SBOM scan of %s could not read 2 paths: %q, %q", root, oracle, status))
}

// TestScanFilesystemHiddenStaticPath checks that an OS scan logs the directory
// that hides a static path of the OS analyzers from the Agent.
func TestScanFilesystemHiddenStaticPath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root searches every directory")
	}
	root := t.TempDir()
	for name, data := range map[string]string{
		"etc/os-release":       "ID=alpine\nVERSION_ID=3.20.0\n",
		"lib/apk/db/installed": "P:musl\nV:1.2.5-r0\nA:x86_64\no:musl\n\n",
	} {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
	}
	apk := filepath.Join(root, "lib", "apk")
	require.NoError(t, os.Chmod(apk, 0))
	t.Cleanup(func() { os.Chmod(apk, 0o755) })

	var out syncBuffer
	logger, err := log.LoggerFromWriterWithMinLevel(&out, log.InfoLvl)
	require.NoError(t, err)
	log.SetupLogger(logger, "info")
	t.Cleanup(func() { log.SetupLogger(log.Disabled(), "off") })

	_, err = NewCollectorForCLI().ScanFilesystem(t.Context(), root, sbom.ScanOptions{Analyzers: []string{OSAnalyzers}}, true)
	require.NoError(t, err)
	log.Flush()
	assert.Contains(t, out.String(), fmt.Sprintf("SBOM scan of %s could not read 1 path: %q", root, apk))
}

func TestUnreadablePaths(t *testing.T) {
	errStop := errors.New("stop the walk")
	var handled []string
	var opt artifact.Option
	opt.WalkerOption.ErrorCallback = func(pathname string, _ error) error {
		handled = append(handled, pathname)
		if pathname == "home/oracle" {
			return errStop
		}
		return nil
	}
	var u unreadablePaths
	u.watch(&opt)

	denied := fmt.Errorf("failed to analyze file: %w", &fs.PathError{Op: "open", Path: "b.jar", Err: fs.ErrPermission})
	for _, p := range []string{"opt/oracle/lib/b.jar", "root", "opt/oracle/lib/b.jar"} {
		require.NoError(t, opt.WalkerOption.ErrorCallback(p, denied))
	}
	require.ErrorIs(t, opt.WalkerOption.ErrorCallback("home/oracle", denied), errStop, "the answer of the error callback of the scan stands")
	require.NoError(t, opt.WalkerOption.ErrorCallback("proc/1/fd/3", fs.ErrNotExist))

	assert.Len(t, handled, 5, "the error callback of the scan handles every error")
	assert.Equal(t, `3 paths: "/opt/oracle/lib/b.jar", "/root", "/home/oracle"`, u.summary("/"))
}

func TestUnreadablePathsOrder(t *testing.T) {
	var u unreadablePaths
	for i := range maxUnreadableNamed {
		u.add(fmt.Sprintf("etc/private%02d", i))
	}
	for _, p := range []string{"root", "usr/share/polkit-1/rules.d", "u01/app/oracle", "usr/local/app/lib", "srv/www", "opt/oracle"} {
		u.add(p)
	}
	msg := u.summary("/")
	assert.True(t, strings.HasPrefix(msg, fmt.Sprintf(`%d paths: "/opt/oracle", "/srv/www", "/u01/app/oracle", "/usr/local/app/lib", "/root", "/etc/private00", `, maxUnreadableNamed+6)), msg)
	assert.True(t, strings.HasSuffix(msg, " and 6 more"), msg)
	assert.NotContains(t, msg, "polkit")
}

func TestUnreadablePathsQuoted(t *testing.T) {
	var u unreadablePaths
	u.add("var/crash/x\n2026-12-10 12:00:00 UTC | CORE | ERROR | forged")
	assert.Equal(t, `1 path: "/var/crash/x\n2026-12-10 12:00:00 UTC | CORE | ERROR | forged"`, u.summary("/"))
}

func TestUnreadablePathsBounds(t *testing.T) {
	var u unreadablePaths
	for i := range maxUnreadableKept {
		u.add(fmt.Sprintf("opt/app/lib/%04d.jar", i))
	}
	u.add("opt/app/lib/0000.jar")
	msg := u.summary("/")
	assert.True(t, strings.HasPrefix(msg, fmt.Sprintf(`%d paths: "/opt/app/lib/0000.jar", "/opt/app/lib/0001.jar", `, maxUnreadableKept)), msg)
	assert.True(t, strings.HasSuffix(msg, fmt.Sprintf(" and %d more", maxUnreadableKept-maxUnreadableNamed)), msg)
	assert.Equal(t, maxUnreadableNamed, strings.Count(msg, "/opt/"))

	// A shallow path past the bound comes first all the same.
	u.add("opt/oracle")
	msg = u.summary("/")
	assert.True(t, strings.HasPrefix(msg, fmt.Sprintf(`more than %d paths: "/opt/oracle", "/opt/app/lib/0000.jar", `, maxUnreadableKept)), msg)
	assert.True(t, strings.HasSuffix(msg, " and others"), msg)
	assert.Equal(t, maxUnreadableNamed, strings.Count(msg, "/opt/"))
}

func TestUnreadablePathsWithoutCallback(t *testing.T) {
	var opt artifact.Option
	var u unreadablePaths
	u.watch(&opt)
	assert.Nil(t, opt.WalkerOption.ErrorCallback)
	assert.Empty(t, u.summary("/"))
}

func TestGetDefaultArtifactOption(t *testing.T) {
	tests := []struct {
		name      string
		analyzers []string
		products  bool
		want      artifact.Option
	}{
		{
			name:      "os",
			analyzers: []string{OSAnalyzers},
			want:      ddtrivy.TrivyOptionsOS(1),
		},
		{
			name:      "os and languages",
			analyzers: []string{OSAnalyzers, LanguagesAnalyzers},
			want:      ddtrivy.TrivyOptionsAll(1),
		},
		{
			name:      "os and languages with products",
			analyzers: []string{OSAnalyzers, LanguagesAnalyzers},
			products:  true,
			want:      ddtrivy.WithProductAnalyzers(ddtrivy.TrivyOptionsAll(1)),
		},
		{
			name:      "os with products",
			analyzers: []string{OSAnalyzers},
			products:  true,
			want:      ddtrivy.TrivyOptionsOS(1),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getDefaultArtifactOption(sbom.ScanOptions{Analyzers: tt.analyzers, Products: tt.products})
			assert.ElementsMatch(t, tt.want.DisabledAnalyzers, got.DisabledAnalyzers)
			assert.Equal(t, tt.want.AnalyzerTimeout, got.AnalyzerTimeout)
			assert.Equal(t, tt.want.PostAnalyzerTimeout, got.PostAnalyzerTimeout)
			assert.True(t, got.OfflineJar)
		})
	}
}

func TestScanWithOSFallback(t *testing.T) {
	osReport := &types.Report{ArtifactName: "os", Metadata: types.Metadata{OS: &ftypes.OS{Family: "debian", Name: "12"}}}
	noOSReport := &types.Report{ArtifactName: "scratch"}
	appReport := &types.Report{ArtifactName: "app"}
	errScan := errors.New("scan failed")
	errOSScan := errors.New("OS scan failed")

	// Each scan step plays one call to scan.
	finish := func(report *types.Report) func(context.Context) (*types.Report, error) {
		return func(context.Context) (*types.Report, error) { return report, nil }
	}
	fail := func(err error) func(context.Context) (*types.Report, error) {
		return func(context.Context) (*types.Report, error) { return nil, err }
	}
	// block runs until the context is done.
	block := func(ctx context.Context) (*types.Report, error) {
		<-ctx.Done()
		return nil, fmt.Errorf("walk dir error: %w", ctx.Err())
	}
	// blockFail runs until the context is done and fails with an error
	// that wraps no context error.
	blockFail := func(ctx context.Context) (*types.Report, error) {
		<-ctx.Done()
		return nil, errScan
	}
	// overrun runs past the wall, ignoring the context.
	overrun := func(context.Context) (*types.Report, error) {
		time.Sleep(13 * time.Minute)
		return nil, errScan
	}

	type call struct {
		left      time.Duration // time to the deadline as the call starts, 0 without one
		analyzers []string      // analyzers the call's options come from
	}
	app := []string{OSAnalyzers, LanguagesAnalyzers}
	osOnly := []string{OSAnalyzers}
	tests := []struct {
		name         string
		analyzers    []string
		afterTimeout bool          // stand in for an application scan that ran out of time
		timeout      time.Duration // 0 for no deadline
		cancel       bool          // cancel the context in the first call
		usageIndex   bool          // the collector builds the usage index
		scans        []func(context.Context) (*types.Report, error)
		want         *types.Report
		wantFallback fallback
		wantErr      error
		wantCalls    []call
	}{
		{
			name:       "os only",
			analyzers:  osOnly,
			timeout:    10 * time.Minute,
			usageIndex: true,
			scans:      []func(context.Context) (*types.Report, error){finish(osReport)},
			want:       osReport,
			wantCalls:  []call{{left: 10 * time.Minute, analyzers: osOnly}},
		},
		{
			name:      "os only without a deadline",
			analyzers: osOnly,
			scans:     []func(context.Context) (*types.Report, error){finish(osReport)},
			want:      osReport,
			wantCalls: []call{{analyzers: osOnly}},
		},
		{
			name:         "after a timeout",
			analyzers:    app,
			afterTimeout: true,
			timeout:      12 * time.Minute,
			usageIndex:   true,
			scans:        []func(context.Context) (*types.Report, error){finish(osReport)},
			want:         osReport,
			wantFallback: timeoutFallback,
			wantCalls:    []call{{left: 12 * time.Minute, analyzers: osOnly}},
		},
		{
			name:         "after a timeout, the OS scan fails",
			analyzers:    app,
			afterTimeout: true,
			timeout:      12 * time.Minute,
			scans:        []func(context.Context) (*types.Report, error){fail(errOSScan)},
			wantErr:      errOSScan,
			wantCalls:    []call{{left: 12 * time.Minute, analyzers: osOnly}},
		},
		{
			name:       "no deadline",
			analyzers:  app,
			usageIndex: true,
			scans:      []func(context.Context) (*types.Report, error){finish(appReport)},
			want:       appReport,
			wantCalls:  []call{{analyzers: app}},
		},
		{
			name:      "application scan finishes",
			analyzers: app,
			timeout:   12 * time.Minute,
			scans:     []func(context.Context) (*types.Report, error){finish(appReport)},
			want:      appReport,
			wantCalls: []call{{left: 10 * time.Minute, analyzers: app}},
		},
		{
			name:         "application scan runs out of time",
			analyzers:    app,
			timeout:      12 * time.Minute,
			usageIndex:   true,
			scans:        []func(context.Context) (*types.Report, error){block, finish(osReport)},
			want:         osReport,
			wantFallback: timeoutFallback,
			wantCalls:    []call{{left: 10 * time.Minute, analyzers: app}, {left: 2 * time.Minute, analyzers: osOnly}},
		},
		{
			name:         "application scan runs out of time with another error",
			analyzers:    app,
			timeout:      12 * time.Minute,
			scans:        []func(context.Context) (*types.Report, error){blockFail, finish(osReport)},
			want:         osReport,
			wantFallback: timeoutFallback,
			wantCalls:    []call{{left: 10 * time.Minute, analyzers: app}, {left: 2 * time.Minute, analyzers: osOnly}},
		},
		{
			name:      "OS rescan fails",
			analyzers: app,
			timeout:   12 * time.Minute,
			scans:     []func(context.Context) (*types.Report, error){block, fail(errScan)},
			wantErr:   errScan,
			wantCalls: []call{{left: 10 * time.Minute, analyzers: app}, {left: 2 * time.Minute, analyzers: osOnly}},
		},
		{
			name:         "application scan fails",
			analyzers:    app,
			timeout:      12 * time.Minute,
			scans:        []func(context.Context) (*types.Report, error){fail(errScan), finish(osReport)},
			want:         osReport,
			wantFallback: errorFallback,
			wantCalls:    []call{{left: 10 * time.Minute, analyzers: app}, {left: 12 * time.Minute, analyzers: osOnly}},
		},
		{
			name:      "application scan fails on a target without an OS",
			analyzers: app,
			timeout:   12 * time.Minute,
			scans:     []func(context.Context) (*types.Report, error){fail(errScan), finish(noOSReport)},
			wantErr:   errScan,
			wantCalls: []call{{left: 10 * time.Minute, analyzers: app}, {left: 12 * time.Minute, analyzers: osOnly}},
		},
		{
			name:         "application scan runs out of time on a target without an OS",
			analyzers:    app,
			timeout:      12 * time.Minute,
			scans:        []func(context.Context) (*types.Report, error){block, finish(noOSReport)},
			want:         noOSReport,
			wantFallback: timeoutFallback,
			wantCalls:    []call{{left: 10 * time.Minute, analyzers: app}, {left: 2 * time.Minute, analyzers: osOnly}},
		},
		{
			name:      "application scan and OS rescan fail",
			analyzers: app,
			timeout:   12 * time.Minute,
			scans:     []func(context.Context) (*types.Report, error){fail(errScan), fail(errOSScan)},
			wantErr:   errOSScan,
			wantCalls: []call{{left: 10 * time.Minute, analyzers: app}, {left: 12 * time.Minute, analyzers: osOnly}},
		},
		{
			name:      "application scan overruns the wall",
			analyzers: app,
			timeout:   12 * time.Minute,
			scans:     []func(context.Context) (*types.Report, error){overrun},
			wantErr:   errScan,
			wantCalls: []call{{left: 10 * time.Minute, analyzers: app}},
		},
		{
			name:      "cancelled",
			analyzers: app,
			timeout:   12 * time.Minute,
			cancel:    true,
			scans:     []func(context.Context) (*types.Report, error){block},
			wantErr:   context.Canceled,
			wantCalls: []call{{left: 10 * time.Minute, analyzers: app}},
		},
		{
			name:         "just over the reserve left",
			analyzers:    app,
			timeout:      2*time.Minute + 10*time.Second,
			scans:        []func(context.Context) (*types.Report, error){block, finish(osReport)},
			want:         osReport,
			wantFallback: timeoutFallback,
			wantCalls:    []call{{left: 10 * time.Second, analyzers: app}, {left: 2 * time.Minute, analyzers: osOnly}},
		},
		{
			name:      "exactly the reserve left",
			analyzers: app,
			timeout:   2 * time.Minute,
			scans:     []func(context.Context) (*types.Report, error){finish(appReport)},
			want:      appReport,
			wantCalls: []call{{left: time.Minute, analyzers: app}},
		},
		{
			name:         "exactly the reserve left, application scan runs out of time",
			analyzers:    app,
			timeout:      2 * time.Minute,
			scans:        []func(context.Context) (*types.Report, error){block, finish(osReport)},
			want:         osReport,
			wantFallback: timeoutFallback,
			wantCalls:    []call{{left: time.Minute, analyzers: app}, {left: time.Minute, analyzers: osOnly}},
		},
		{
			name:      "less time left than the reserve",
			analyzers: app,
			timeout:   time.Minute,
			scans:     []func(context.Context) (*types.Report, error){finish(appReport)},
			want:      appReport,
			wantCalls: []call{{left: 30 * time.Second, analyzers: app}},
		},
		{
			name:         "less time left than the reserve, application scan runs out of time",
			analyzers:    app,
			timeout:      time.Minute,
			scans:        []func(context.Context) (*types.Report, error){block, finish(osReport)},
			want:         osReport,
			wantFallback: timeoutFallback,
			wantCalls:    []call{{left: 30 * time.Second, analyzers: app}, {left: 30 * time.Second, analyzers: osOnly}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.timeout > 0 {
					var cancelTimeout context.CancelFunc
					ctx, cancelTimeout = context.WithTimeout(ctx, tt.timeout)
					defer cancelTimeout()
				}

				c := &Collector{config: collectorConfig{usageIndex: tt.usageIndex}}
				var calls []call
				var options []artifact.Option
				report, fb, err := c.scanWithOSFallback(ctx, "target", sbom.ScanOptions{Analyzers: tt.analyzers, AfterTimeout: tt.afterTimeout}, func(ctx context.Context, option artifact.Option) (*types.Report, error) {
					var left time.Duration
					if deadline, ok := ctx.Deadline(); ok {
						left = time.Until(deadline)
					}
					calls = append(calls, call{left: left})
					options = append(options, option)
					if len(calls) > len(tt.scans) {
						t.Fatalf("scan called %d times, want at most %d", len(calls), len(tt.scans))
					}
					if tt.cancel {
						cancel()
					}
					return tt.scans[len(calls)-1](ctx)
				})

				assert.Equal(t, tt.want, report)
				assert.Equal(t, tt.wantFallback, fb, "OS fallback")
				if tt.wantErr != nil {
					assert.ErrorIs(t, err, tt.wantErr)
				} else {
					assert.NoError(t, err)
				}
				require.Len(t, calls, len(tt.wantCalls))
				for i, want := range tt.wantCalls {
					assert.Equal(t, want.left, calls[i].left, "call %d: time to the deadline", i)
					wantOption := getDefaultArtifactOption(sbom.ScanOptions{Analyzers: want.analyzers})
					assert.ElementsMatch(t, wantOption.DisabledAnalyzers, options[i].DisabledAnalyzers, "call %d: disabled analyzers", i)
					// The deadline alone bounds a scan that has one.
					if tt.timeout > 0 {
						wantOption.AnalyzerTimeout, wantOption.PostAnalyzerTimeout = 0, 0
					}
					assert.Equal(t, wantOption.AnalyzerTimeout, options[i].AnalyzerTimeout, "call %d: analyzer timeout", i)
					assert.Equal(t, wantOption.PostAnalyzerTimeout, options[i].PostAnalyzerTimeout, "call %d: post-analyzer timeout", i)
					assert.Equal(t, tt.usageIndex, options[i].PackageFiles, "call %d: package files", i)
				}
			})
		})
	}
}

// TestScanFilesystemAnalyzers scans a root holding an apk package and an npm
// package. A scan with the application analyzers lists both, with or without
// a deadline, and a scan with the OS analyzers lists the apk package.
// OSFallback is false for every report.
func TestScanFilesystemAnalyzers(t *testing.T) {
	root := t.TempDir()
	for name, data := range map[string]string{
		"etc/os-release":                         "ID=alpine\nVERSION_ID=3.20.0\n",
		"lib/apk/db/installed":                   "P:musl\nV:1.2.5-r0\nA:x86_64\no:musl\n\n",
		"app/node_modules/left-pad/package.json": `{"name": "left-pad", "version": "1.3.0"}`,
	} {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
	}

	app := []string{OSAnalyzers, LanguagesAnalyzers}
	tests := []struct {
		name      string
		analyzers []string
		timeout   time.Duration // 0 for no deadline
		want      []string      // purl types
	}{
		{
			name:      "application analyzers without a deadline",
			analyzers: app,
			want:      []string{"apk", "npm"},
		},
		{
			name:      "application analyzers with time to spare",
			analyzers: app,
			timeout:   10 * time.Minute,
			want:      []string{"apk", "npm"},
		},
		{
			name:      "os analyzers",
			analyzers: []string{OSAnalyzers},
			timeout:   10 * time.Minute,
			want:      []string{"apk"},
		},
	}
	c := NewCollectorForCLI()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			if tt.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tt.timeout)
				defer cancel()
			}

			report, err := c.ScanFilesystem(ctx, root, sbom.ScanOptions{Analyzers: tt.analyzers}, true)
			require.NoError(t, err)
			assert.False(t, report.OSFallback(), "OS fallback")

			var got []string
			for _, component := range report.ToCycloneDX().GetComponents() {
				if purlType, _, ok := strings.Cut(strings.TrimPrefix(component.GetPurl(), "pkg:"), "/"); ok {
					got = append(got, purlType)
				}
			}
			slices.Sort(got)
			assert.Equal(t, tt.want, slices.Compact(got))
		})
	}
}

// TestScanFilesystemProducts scans a root holding a Splunk forwarder and a
// WebLogic home. A host scan with the application analyzers lists both, with
// their supplier and install root, and a container scan or an OS scan lists
// neither.
func TestScanFilesystemProducts(t *testing.T) {
	root := t.TempDir()
	for name, data := range map[string]string{
		"etc/os-release":                         "ID=ubuntu\nVERSION_ID=\"22.04\"\n",
		"opt/splunkforwarder/etc/splunk.version": "VERSION=9.4.14\nBUILD=ef36026efe9c\nPRODUCT=splunk\nPLATFORM=Linux-x86_64\n",
		"opt/splunkforwarder/splunkforwarder-9.4.14-ef36026efe9c-linux-amd64-manifest": "",
		"opt/oracle/products/inventory/registry.xml": `<registry xmlns="http://xmlns.oracle.com/cie/gdr/rgy"><distributions>
<distribution status="installed" name="Infrastructure" version="14.1.2.0.0"><features>
<feature status="installed" name="wls_coreServerComp" version="14.1.2.0.0"><components>
<component status="installed" name="oracle.wls.core.app.server" version="14.1.2.0.0"><patches>
<patch install-date="2026-07-02T10:00:00.000Z" patch-id="38312345" status="installed"/>
</patches></component></components></feature></features></distribution></distributions></registry>`,
		"opt/oracle/products/inventory/patches/38312345.xml": `<patch-def patch-id="38312345" description="WLS PATCH SET UPDATE 14.1.2.0.260622" xmlns="http://xmlns.oracle.com/cie/gdr/pch">
<components><component name="oracle.wls.core.app.server" version="14.1.2.0.0"/></components></patch-def>`,
	} {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
	}

	app := []string{OSAnalyzers, LanguagesAnalyzers}
	products := []string{
		"pkg:generic/oracle/weblogic-server@14.1.2.0.260622 Oracle Corporation opt/oracle/products",
		"pkg:generic/splunk/universal-forwarder@9.4.14 Splunk Inc. opt/splunkforwarder",
	}
	tests := []struct {
		name string
		opts sbom.ScanOptions
		want []string
	}{
		{"host application scan", sbom.ScanOptions{Analyzers: app, Products: true}, products},
		{"container application scan", sbom.ScanOptions{Analyzers: app}, nil},
		{"host os scan", sbom.ScanOptions{Analyzers: []string{OSAnalyzers}, Products: true}, nil},
	}
	c := NewCollectorForCLI()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report, err := c.ScanFilesystem(t.Context(), root, tt.opts, true)
			require.NoError(t, err)

			var got []string
			for _, component := range report.ToCycloneDX().GetComponents() {
				purl := component.GetPurl()
				if !strings.HasPrefix(purl, "pkg:generic/splunk/") && !strings.HasPrefix(purl, "pkg:generic/oracle/") {
					continue
				}
				var filePath string
				for _, p := range component.GetProperties() {
					if p.GetName() == "aquasecurity:trivy:FilePath" {
						filePath = p.GetValue()
					}
				}
				got = append(got, purl+" "+component.GetSupplier().GetName()+" "+filePath)
			}
			slices.Sort(got)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestScanPackageFiles checks that a third-party deb and a wheel list their
// files only when the collector builds the usage index, which then credits them
// for a run of their files.
func TestScanPackageFiles(t *testing.T) {
	root := t.TempDir()
	for name, data := range map[string]string{
		"etc/debian_version": "12.4\n",
		"var/lib/dpkg/status": "Package: base-files\nStatus: install ok installed\nMaintainer: Santiago Vila <sanvila@debian.org>\nArchitecture: amd64\nVersion: 12.4+deb12u5\n\n" +
			"Package: datadog-agent\nStatus: install ok installed\nMaintainer: Datadog Packages <package@datadoghq.com>\nArchitecture: amd64\nVersion: 1:7.86.0-1\n\n",
		"var/lib/dpkg/info/base-files.md5sums":                             "d41d8cd98f00b204e9800998ecf8427e  etc/debian_version\n",
		"var/lib/dpkg/info/datadog-agent.md5sums":                          "d41d8cd98f00b204e9800998ecf8427e  opt/datadog-agent/bin/agent/agent\n",
		"usr/lib/python3/dist-packages/requests-2.31.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: requests\nVersion: 2.31.0\n",
		"usr/lib/python3/dist-packages/requests-2.31.0.dist-info/RECORD":   "requests/__init__.py,sha256=47DEQpj8HBSa-_TImW-5JCeuQeRkm5NMpJWZG3hSuFU,0\n",
	} {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
	}
	opts := sbom.ScanOptions{Analyzers: []string{OSAnalyzers, LanguagesAnalyzers}}

	t.Run("filesystem", func(t *testing.T) {
		installedFiles := func(c *Collector) map[string][]string {
			report, _, err := c.scanFSTrivyReport(t.Context(), root, opts, true)
			require.NoError(t, err)
			files := make(map[string][]string)
			for _, result := range report.Results {
				for _, pkg := range result.Packages {
					files[pkg.Name] = pkg.InstalledFiles
				}
			}
			return files
		}
		c := NewCollectorForCLI()
		assert.Equal(t, map[string][]string{
			"base-files":    {"/etc/debian_version"},
			"datadog-agent": nil,
			"requests":      nil,
		}, installedFiles(c))
		c.EnableUsageIndex()
		assert.Equal(t, map[string][]string{
			"base-files":    {"/etc/debian_version"},
			"datadog-agent": {"/opt/datadog-agent/bin/agent/agent"},
			"requests":      {"/usr/lib/python3/dist-packages/requests/__init__.py"},
		}, installedFiles(c))
	})

	t.Run("overlay", func(t *testing.T) {
		imgMeta := &workloadmeta.ContainerImageMetadata{
			EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: "sha256:4444444444444444444444444444444444444444444444444444444444444444"},
		}
		layers := []ftypes.LayerPath{{DiffID: "sha256:5555555555555555555555555555555555555555555555555555555555555555", Path: root}}
		c := NewCollectorForCLI()
		c.EnableUsageIndex()
		c.config.simplifyBomRefs = true
		report, err := c.scanOverlayFS(t.Context(), []string{root}, layersContainer{newFakeContainer(layers, imgMeta)}, imgMeta, opts, noOpaqueDirs)
		require.NoError(t, err)
		index := report.UsageIndex()
		require.NotNil(t, index)
		names := make(map[string]string)
		for _, comp := range report.ToCycloneDX().GetComponents() {
			names[comp.GetBomRef()] = comp.GetName()
		}
		var indexed []string
		for i := range index.Len() {
			name, ok := names[index.Component(i).BOMRef]
			require.True(t, ok, "bom-ref %q of the index outside the SBOM", index.Component(i).BOMRef)
			indexed = append(indexed, name)
		}
		slices.Sort(indexed)
		assert.Equal(t, []string{"base-files", "datadog-agent", "requests"}, indexed)

		ran := &usage.Report{KeyKind: usage.KeyImage, ImageID: imgMeta.ID}
		for _, p := range []string{"/opt/datadog-agent/bin/agent/agent", "/usr/lib/python3/dist-packages/requests/__init__.py"} {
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
		assert.Equal(t, []string{"datadog-agent", "requests"}, used)
	})
}

// TestScanFIFO checks that filesystem and overlay scans pass over the FIFOs,
// whose open blocks until a writer comes, at paths that the scans read.
func TestScanFIFO(t *testing.T) {
	root := t.TempDir()
	metadata := filepath.Join(root, "usr/lib/python3/dist-packages/requests-2.31.0.dist-info/METADATA")
	require.NoError(t, os.MkdirAll(filepath.Dir(metadata), 0o755))
	require.NoError(t, os.WriteFile(metadata, []byte("Metadata-Version: 2.1\nName: requests\nVersion: 2.31.0\n"), 0o644))
	fifos := []string{
		filepath.Join(filepath.Dir(metadata), "RECORD"),
		filepath.Join(root, "var/lib/dpkg/available"),
		filepath.Join(root, "etc/os-release"),
		filepath.Join(root, "etc/hostname"),
	}
	for _, p := range fifos {
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, syscall.Mkfifo(p, 0o644))
	}
	opts := sbom.ScanOptions{Analyzers: []string{OSAnalyzers, LanguagesAnalyzers}}
	c := NewCollectorForCLI()
	c.EnableUsageIndex()

	for name, scan := range map[string]func() (*Report, error){
		"filesystem": func() (*Report, error) { return c.ScanFilesystem(t.Context(), root, opts, true) },
		"overlay":    func() (*Report, error) { return scanLayer(t.Context(), c, root, opts) },
	} {
		t.Run(name, func(t *testing.T) {
			var report *Report
			var err error
			require.False(t, opensFIFO(fifos, func() { report, err = scan() }), "the scan opened a FIFO")
			require.NoError(t, err)
			assert.Contains(t, componentNames(report), "requests")
		})
	}
}

// opensFIFO runs f and reports whether f opened one of fifos for reading. A
// writer waits for that in its open of each FIFO, so it reports a blocking open
// of f, and a nonblocking one only if the writer wakes before f returns.
func opensFIFO(fifos []string, f func()) bool {
	var opened, released atomic.Bool
	var wg sync.WaitGroup
	for _, p := range fifos {
		wg.Go(func() {
			w, err := os.OpenFile(p, os.O_WRONLY, 0)
			if err != nil {
				return
			}
			// A reader that f opened reads the end of the FIFO, and lets f
			// go on, after this close alone.
			if !released.Load() {
				opened.Store(true)
			}
			w.Close()
		})
	}
	f()
	released.Store(true)
	// These opens let the writers still waiting go.
	var readers []*os.File
	for _, p := range fifos {
		if r, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil {
			readers = append(readers, r)
		}
	}
	wg.Wait()
	for _, r := range readers {
		r.Close()
	}
	return opened.Load()
}

// TestScanOverlayLongPath checks that an overlay scan passes over a file and a
// directory whose paths fit in PATH_MAX inside the image and exceed it below
// the directory of their layer.
func TestScanOverlayLongPath(t *testing.T) {
	dir := writeAlpineRoot(t)
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	deep := strings.Repeat(strings.Repeat("d", 200)+"/", 19)
	for _, name := range []string{
		deep + strings.Repeat("e", 250) + "/file",
		deep + strings.Repeat("f", 250),
	} {
		require.Less(t, len("/"+name), 4096) // PATH_MAX
		require.NoError(t, root.MkdirAll(filepath.Dir(name), 0o755))
		require.NoError(t, root.WriteFile(name, nil, 0o644))
	}

	opts := sbom.ScanOptions{Analyzers: []string{OSAnalyzers, LanguagesAnalyzers}}
	report, err := scanLayer(t.Context(), NewCollectorForCLI(), dir, opts)
	require.NoError(t, err)
	assert.Contains(t, componentNames(report), "musl")
}

// scanLayer returns the report of an overlay scan by c of an image whose one
// layer is dir.
func scanLayer(ctx context.Context, c *Collector, dir string, opts sbom.ScanOptions) (*Report, error) {
	imgMeta := &workloadmeta.ContainerImageMetadata{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: "sha256:4444444444444444444444444444444444444444444444444444444444444444"},
	}
	layers := []ftypes.LayerPath{{DiffID: "sha256:5555555555555555555555555555555555555555555555555555555555555555", Path: dir}}
	return c.scanOverlayFS(ctx, []string{dir}, layersContainer{newFakeContainer(layers, imgMeta)}, imgMeta, opts, noOpaqueDirs)
}

// componentNames returns the names of the components of r.
func componentNames(r *Report) []string {
	var names []string
	for _, comp := range r.ToCycloneDX().GetComponents() {
		names = append(names, comp.GetName())
	}
	return names
}

// TestScanPlantedRecord checks that a RECORD planted in a virtualenv claims
// files of its own installation alone: a run of a file of another wheel still
// credits that wheel, and a run of /usr/bin/sudo credits no wheel.
func TestScanPlantedRecord(t *testing.T) {
	site := "usr/lib/python3/dist-packages"
	venv := "home/user/venv/lib/python3.12/site-packages"
	for _, tt := range []struct {
		name   string
		record string // the planted RECORD
		ran    string
		want   []string
	}{
		{"another wheel", "/usr/lib/python3/dist-packages/requests/__init__.py,,\n", "/usr/lib/python3/dist-packages/requests/__init__.py", []string{"requests"}},
		{"absolute path", "/usr/bin/sudo,,\n", "/usr/bin/sudo", nil},
		{"path above the prefix", "../../../../../../usr/bin/sudo,,\n", "/usr/bin/sudo", nil},
		{"absolute path through the prefix", "/home/user/venv/share/../../../../usr/bin/sudo,,\n", "/usr/bin/sudo", nil},
		{"script of the virtualenv", "../../../bin/evil,,\n", "/home/user/venv/bin/evil", []string{"evil"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			for name, data := range map[string]string{
				site + "/requests-2.31.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: requests\nVersion: 2.31.0\n",
				site + "/requests-2.31.0.dist-info/RECORD":   "requests/__init__.py,,\n",
				venv + "/evil-1.0.dist-info/METADATA":        "Metadata-Version: 2.1\nName: evil\nVersion: 1.0\n",
				venv + "/evil-1.0.dist-info/RECORD":          "evil/__init__.py,,\n" + tt.record,
			} {
				path := filepath.Join(root, name)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
			}
			c := NewCollectorForCLI()
			c.EnableUsageIndex()
			report, err := c.ScanFilesystem(t.Context(), root, sbom.ScanOptions{Analyzers: []string{OSAnalyzers, LanguagesAnalyzers}}, true)
			require.NoError(t, err)
			index := report.UsageIndex()
			require.NotNil(t, index)
			names := make(map[string]string)
			for _, comp := range report.ToCycloneDX().GetComponents() {
				names[comp.GetBomRef()] = comp.GetName()
			}

			ran := &usage.Report{KeyKind: usage.KeyHost}
			ran.Keys = usage.AppendKeys(nil, tt.ran)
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
			assert.Equal(t, tt.want, used)
		})
	}
}

// layersContainer is the image of the layers of a fakeContainer, whose config
// lists their diff IDs.
type layersContainer struct{ *fakeContainer }

func (c layersContainer) Name() string          { return c.imgMeta.ID }
func (c layersContainer) ID() (string, error)   { return c.imgMeta.ID, nil }
func (c layersContainer) RepoTags() []string    { return nil }
func (c layersContainer) RepoDigests() []string { return nil }

func (c layersContainer) ConfigFile() (*v1.ConfigFile, error) {
	configFile := &v1.ConfigFile{}
	for _, d := range c.diffIDs() {
		h, err := v1.NewHash(d)
		if err != nil {
			return nil, err
		}
		configFile.RootFS.DiffIDs = append(configFile.RootFS.DiffIDs, h)
	}
	return configFile, nil
}

// TestOSScanUsesStaticPaths fails when the Trivy fork registers an analyzer
// that an OS-only scan leaves enabled without static paths: every OS-only
// scan would then walk the whole root.
func TestOSScanUsesStaticPaths(t *testing.T) {
	disabled := getDefaultArtifactOption(sbom.ScanOptions{Analyzers: []string{OSAnalyzers}}).DisabledAnalyzers
	ag, err := analyzer.NewAnalyzerGroup(analyzer.AnalyzerOptions{DisabledAnalyzers: disabled})
	require.NoError(t, err)
	_, ok := ag.StaticPaths(disabled)
	assert.True(t, ok, "an analyzer that OS-only scans enable has no static paths")
}

// TestReportHash checks that the ID of a filesystem report follows its
// packages, their grouping into results and their fields, and the fallback
// marker, for the sbom check to send a changed host SBOM in full rather than
// as a heartbeat.
func TestReportHash(t *testing.T) {
	musl := ftypes.Package{Name: "musl", Version: "1.2.5-r0"}
	zlib := ftypes.Package{Name: "zlib", Version: "1.3.1-r0"}
	results := func(root, app []ftypes.Package) types.Results {
		return types.Results{
			{Target: "root", Class: types.ClassOSPkg, Packages: root},
			{Target: "app", Class: types.ClassLangPkg, Packages: app},
		}
	}
	base := results([]ftypes.Package{musl, zlib}, nil)

	full, err := reportHash(base, false)
	require.NoError(t, err)
	again, err := reportHash(base, false)
	require.NoError(t, err)
	assert.Equal(t, full, again)

	upgraded := musl
	upgraded.Version = "1.2.5-r1"
	relocated := zlib
	relocated.FilePath = "app/lib/libz.so.1"
	renamed := results([]ftypes.Package{musl, zlib}, nil)
	renamed[1].Target = "srv"
	listed := musl
	listed.InstalledFiles = []string{"lib/ld-musl-x86_64.so.1"}
	id, err := reportHash(results([]ftypes.Package{listed, zlib}, nil), false)
	require.NoError(t, err)
	assert.Equal(t, full, id, "the installed files stay out of the SBOM and of the ID")
	for name, tt := range map[string]struct {
		results  types.Results
		fallback bool
	}{
		"fallback": {base, true},
		"upgraded": {results([]ftypes.Package{upgraded, zlib}, nil), false},
		"moved":    {results([]ftypes.Package{musl}, []ftypes.Package{zlib}), false},
		"path":     {results([]ftypes.Package{musl, relocated}, nil), false},
		"target":   {renamed, false},
	} {
		id, err := reportHash(tt.results, tt.fallback)
		require.NoError(t, err)
		assert.NotEqual(t, full, id, name)
	}
}

// TestScanFilesystemIDStable checks that two scans of an unchanged root give
// the same ID, which lets the sbom check send a heartbeat.
func TestScanFilesystemIDStable(t *testing.T) {
	root := writeAlpineRoot(t)
	distInfo := filepath.Join(root, "usr", "lib", "python3", "dist-packages", "example-1.0.0.dist-info")
	require.NoError(t, os.MkdirAll(distInfo, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(distInfo, "METADATA"), []byte("Metadata-Version: 2.1\nName: example\nVersion: 1.0.0\n"), 0o644))

	c := NewCollectorForCLI()
	opts := sbom.ScanOptions{Analyzers: []string{OSAnalyzers, LanguagesAnalyzers}}
	first, err := c.ScanFilesystem(t.Context(), root, opts, true)
	require.NoError(t, err)
	second, err := c.ScanFilesystem(t.Context(), root, opts, true)
	require.NoError(t, err)

	found := false
	for _, c := range first.ToCycloneDX().GetComponents() {
		found = found || strings.HasPrefix(c.GetPurl(), "pkg:pypi/example@")
	}
	assert.True(t, found, "the scan reads a language package")
	assert.Equal(t, first.ID(), second.ID())
}

// recordingWriter keeps each write it gets.
type recordingWriter struct{ writes []string }

func (w *recordingWriter) Write(p []byte) (int, error) {
	w.writes = append(w.writes, string(p))
	return len(p), nil
}

// TestEncodeResults checks that encodeResults writes each result without its
// packages, then each package, one value per write, so the heap holds the JSON
// of one package at a time, and leaves the results as they were.
func TestEncodeResults(t *testing.T) {
	results := types.Results{
		{Target: "root", Packages: []ftypes.Package{{Name: "musl", InstalledFiles: []string{"lib/libc.musl-x86_64.so.1"}}, {Name: "zlib"}}},
		{Target: "app"},
	}
	var w recordingWriter
	require.NoError(t, encodeResults(&w, results))

	want := []string{`"Target":"root"`, `"Name":"musl"`, `"Name":"zlib"`, `"Target":"app"`}
	require.Len(t, w.writes, len(want))
	for i, s := range want {
		assert.Contains(t, w.writes[i], s)
		assert.NotContains(t, w.writes[i], `"Packages"`)
		assert.NotContains(t, w.writes[i], `"InstalledFiles"`)
	}
	assert.Len(t, results[0].Packages, 2)
	assert.Len(t, results[0].Packages[0].InstalledFiles, 1)
}

// TestReportOSFallback checks that a report built from a fallback tells so,
// and why, and carries the metadata property for the readers of the SBOM.
func TestReportOSFallback(t *testing.T) {
	var failed *Report // of a failed scan
	assert.False(t, failed.OSFallback() || failed.OSFallbackAfterTimeout() || failed.OSFallbackForSize())
	for _, fb := range []fallback{noFallback, errorFallback, timeoutFallback, sizeFallback} {
		report, err := newReport("id", &types.Report{ArtifactName: "root", ArtifactType: ftypes.TypeFilesystem}, cyclonedx.NewMarshaler(""), reportOptions{fallback: fb})
		require.NoError(t, err)
		assert.Equal(t, fb == errorFallback || fb == timeoutFallback, report.OSFallback(), "fallback %d", fb)
		assert.Equal(t, fb == timeoutFallback, report.OSFallbackAfterTimeout(), "fallback %d", fb)
		assert.Equal(t, fb == sizeFallback, report.OSFallbackForSize(), "fallback %d", fb)

		var values []string
		for _, property := range report.ToCycloneDX().GetMetadata().GetProperties() {
			if property.GetName() == sbom.OSFallbackProperty {
				values = append(values, property.GetValue())
			}
		}
		if fb != noFallback {
			assert.Equal(t, []string{"true"}, values)
		} else {
			assert.Empty(t, values)
		}
	}
}

// TestBuildReportSize checks that a report whose SBOM passes the size limit
// lists the OS packages alone and tells so, and that one without OS packages, or
// whose OS packages pass the limit, comes with an error that stops the retries.
func TestBuildReportSize(t *testing.T) {
	packages := func(prefix string, n int) []ftypes.Package {
		pkgs := make([]ftypes.Package, n)
		for i := range pkgs {
			pkgs[i] = ftypes.Package{Name: fmt.Sprintf("%s-%d", prefix, i), Version: "1.2.3"}
		}
		return pkgs
	}
	const limit = 6000 // bytes, between the SBOM of 10 packages and that of 100
	tests := []struct {
		name     string
		os, app  int // packages
		fallback fallback
		maxSize  int
		want     int // packages, or 0 for an error
	}{
		{name: "both fit", os: 5, app: 5, maxSize: limit, want: 10},
		{name: "application packages over the limit", os: 5, app: 100, maxSize: limit, want: 5},
		{name: "application packages over the limit, no OS package", app: 100, maxSize: limit},
		{name: "OS packages over the limit", os: 100, app: 5, maxSize: limit},
		{name: "OS packages over the limit after a timeout", os: 100, fallback: timeoutFallback, maxSize: limit},
		{name: "no limit", os: 5, app: 100, want: 105},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			results := types.Results{
				{Target: "alpine", Class: types.ClassOSPkg, Packages: packages("os", tt.os)},
				{Target: "package-lock.json", Class: types.ClassLangPkg, Type: ftypes.Npm, Packages: packages("app", tt.app)},
			}
			c := &Collector{config: collectorConfig{maxSize: tt.maxSize}, marshaler: cyclonedx.NewMarshaler("")}
			// A container chooses the name of its scan.
			name := "web\n" + strings.Repeat("a", 1000)
			report, err := c.buildReport(&types.Report{ArtifactName: name, ArtifactType: ftypes.TypeContainerImage, Results: results}, "id", tt.fallback, time.Now(), false)
			if tt.want == 0 {
				assert.ErrorIs(t, err, sbom.ErrScanNotSupported)
				assert.NotContains(t, err.Error(), "\n")
				assert.Less(t, len(err.Error()), 500)
				assert.Equal(t, tt.fallback == timeoutFallback, sbom.IsOSFallbackAfterTimeout(report), "the scanner reads a timeout in the report")
				return
			}
			require.NoError(t, err)

			var n int
			for _, component := range report.ToCycloneDX().GetComponents() {
				if component.GetType() == cyclonedx_v1_4.Classification_CLASSIFICATION_LIBRARY {
					n++
				}
			}
			assert.Equal(t, tt.want, n)
			assert.Equal(t, tt.want == tt.os, report.OSFallbackForSize())
			assert.Equal(t, "id", report.ID())
		})
	}
}

// TestCollectorMaxSize checks that an SBOM of the Agent fits a payload, that one
// cut to its OS packages keeps its dependencies, its short bom-refs and its usage
// index, and that the log tells of it. sbomgen, which prints its SBOMs, takes any
// size.
func TestCollectorMaxSize(t *testing.T) {
	assert.Zero(t, NewCollectorForCLI().config.maxSize)

	cfg := configmock.New(t)
	cfg.Set("sbom.compute_dependencies", true, model.SourceAgentRuntime)
	cfg.Set("sbom.simplify_bom_refs", true, model.SourceAgentRuntime)
	cfg.Set("sbom.enrichment.usage.enabled", true, model.SourceAgentRuntime)
	c, err := NewCollector(cfg)
	require.NoError(t, err)
	assert.Equal(t, 10<<20-64<<10, c.config.maxSize, "the intake takes 10 MiB, with the tags of the target")
	const limit = 8000 // bytes, which an SBOM of 41 packages passes only with their usage
	c.config.maxSize = limit

	build := func(osCount, appCount int) (*Report, error) {
		packages := func(kind string, n int) []ftypes.Package {
			pkgs := make([]ftypes.Package, n)
			for i := range pkgs {
				name := fmt.Sprintf("%s-%d", kind, i)
				pkgs[i] = ftypes.Package{ID: name, Name: name, Version: "1.2.3", Identifier: ftypes.PkgIdentifier{UID: name}, FilePath: "lib/" + name, InstalledFiles: []string{"lib/" + name}}
			}
			return pkgs
		}
		results := types.Results{
			{Target: "alpine", Class: types.ClassOSPkg, Type: ftypes.Alpine, Packages: packages("os", osCount)},
			{Target: "Node.js", Class: types.ClassLangPkg, Type: ftypes.NodePkg, Packages: packages("app", appCount)},
		}
		report := &types.Report{ArtifactName: "web\n1", ArtifactType: ftypes.TypeContainerImage, Results: results}
		report.Metadata.OS = &ftypes.OS{Family: ftypes.Alpine, Name: "3.20.0"}
		return c.buildReport(report, "id", noFallback, time.Now(), false)
	}

	for _, tt := range []struct {
		name     string
		os, apps int // packages
		want     int // packages, or 0 for an error
	}{
		{name: "under the limit", os: 1, apps: 1, want: 2},
		{name: "over the limit", os: 1, apps: 40, want: 1},
		{name: "over the limit without OS packages", apps: 41},
		{name: "over the limit with OS packages alone", os: 40, apps: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			logger, err := log.LoggerFromWriterWithMinLevel(&logs, log.WarnLvl)
			require.NoError(t, err)
			log.SetupLogger(logger, "warn")
			t.Cleanup(func() { log.SetupLogger(log.Disabled(), "off") })

			over := fmt.Sprint("over the limit of ", limit)
			report, err := build(tt.os, tt.apps)
			if tt.want == 0 {
				assert.ErrorIs(t, err, sbom.ErrScanNotSupported)
				assert.ErrorContains(t, err, over)
				return
			}
			require.NoError(t, err)
			cut := tt.want == tt.os
			// The scanner finds the method of report by its name.
			assert.Equal(t, cut, sbom.IsOSFallbackForSize(report))
			assert.Equal(t, cut, strings.Contains(logs.String(), over))
			assert.NotContains(t, logs.String(), "web\n1", "a container writes this name")

			bom, index := report.ToCycloneDX(), report.UsageIndex()
			var refs, indexed []string // of the packages
			for _, component := range bom.GetComponents() {
				if component.GetType() == cyclonedx_v1_4.Classification_CLASSIFICATION_LIBRARY {
					refs = append(refs, component.GetBomRef())
				}
				if component.GetType() == cyclonedx_v1_4.Classification_CLASSIFICATION_OPERATING_SYSTEM {
					assert.Equal(t, "3.20.0", component.GetVersion(), "the version of the OS")
				}
			}
			assert.Len(t, refs, tt.want)
			assert.NotEmpty(t, bom.GetDependencies())
			assert.Less(t, len(fmt.Sprint(refs)), 20, "long bom-refs")
			require.NotNil(t, index)
			assert.Equal(t, bom.GetSerialNumber(), index.Serial())
			for i := range index.Len() {
				indexed = append(indexed, index.Component(i).BOMRef)
			}
			assert.ElementsMatch(t, refs, indexed)
		})
	}
}

// TestAdditionalDirectoriesIgnored checks that the deprecated
// additional_directories settings leave OnlyDirs empty.
func TestAdditionalDirectoriesIgnored(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
sbom:
  host:
    analyzers: [os, languages]
    additional_directories: [/opt/app]
  container_image:
    analyzers: [os]
    additional_directories: [/opt/app]
`)
	for name, opts := range map[string]sbom.ScanOptions{
		"host":            sbom.ScanOptionsFromConfigForHosts(cfg),
		"container image": sbom.ScanOptionsFromConfigForContainers(cfg),
	} {
		assert.Empty(t, getDefaultArtifactOption(opts).WalkerOption.OnlyDirs, name)
	}
}
