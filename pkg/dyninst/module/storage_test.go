// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package module

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/dyninst/loader"
	"github.com/DataDog/datadog-agent/pkg/dyninst/object"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

func TestStorageDirectory(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("DI storage must be root-owned")
	}
	root := t.TempDir()
	private := filepath.Join(root, "private", "state")
	require.NoError(t, prepareStorageDirectory(private))
	entries, err := os.ReadDir(private)
	require.NoError(t, err)
	require.Empty(t, entries, "write checks must not leave files behind")

	public := filepath.Join(root, "public")
	require.NoError(t, os.Mkdir(public, 0o700))
	require.NoError(t, os.Chmod(public, 0o777))
	require.Error(t, prepareStorageDirectory(public))
	require.Error(t, prepareStorageDirectory(filepath.Join(public, "child")))

	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(private, link))
	require.Error(t, prepareStorageDirectory(link))
	require.Error(t, prepareStorageDirectory("relative"))
	file := filepath.Join(root, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	require.Error(t, prepareStorageDirectory(filepath.Join(file, "state")))
}

func TestStorageRejectsUntrustedAncestors(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root to construct directories with different owners")
	}
	for _, tc := range []struct {
		name string
		uid  int
		mode os.FileMode
	}{
		{name: "non-root owner", uid: 1, mode: 0o755},
		{name: "group writable", mode: 0o775},
		{name: "world writable", mode: 0o777},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			parent := filepath.Join(root, "untrusted")
			child := filepath.Join(parent, "root-owned-storage")
			require.NoError(t, os.MkdirAll(child, 0o700))
			require.NoError(t, os.Chown(parent, tc.uid, 0))
			require.NoError(t, os.Chmod(parent, tc.mode))
			require.ErrorContains(t, prepareStorageDirectory(child), parent)

			// A trusted symlink must not hide an untrusted target ancestor.
			link := filepath.Join(root, "trusted-link")
			require.NoError(t, os.Symlink(child, link))
			require.ErrorContains(t, prepareStorageDirectory(filepath.Join(link, "cache")), parent)
		})
	}
}

func TestStorageChecksOnlyEnabledPersistence(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{name: "no persistence"},
		{name: "disabled caches", cfg: Config{SymDBCacheDir: "relative", DiskCacheConfig: object.DiskCacheConfig{DirPath: "relative"}}},
		{name: "empty SymDB cache disables persistence", cfg: Config{SymDBUploadEnabled: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, prepareStorage(&tc.cfg))
		})
	}
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{name: "tombstone", cfg: Config{ProbeTombstoneFilePath: "relative/tombstone"}},
		{name: "SymDB cache", cfg: Config{SymDBUploadEnabled: true, SymDBCacheDir: "relative"}},
		{name: "debug cache", cfg: Config{DiskCacheEnabled: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorContains(t, prepareStorage(&tc.cfg), "absolute directory")
		})
	}
}

func TestStorageFailurePrecedesBPFForBothEnablementModes(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		name := "explicit"
		if automatic {
			name = "automatic"
		}
		t.Run(name, func(t *testing.T) {
			mock.New(t)
			mock.NewSystemProbe(t)
			cfg, err := NewConfig(&sysconfigtypes.Config{DynamicInstrumentationAutoEnabled: automatic})
			require.NoError(t, err)
			cfg.ProbeTombstoneFilePath = "relative/tombstone"
			loaderCalled := false
			cfg.TestingKnobs.LoaderPreflight = func(...loader.Option) error {
				loaderCalled = true
				return syscall.EPERM
			}
			m, err := NewModule(cfg, nil)
			require.ErrorContains(t, err, "secure writable storage")
			require.Nil(t, m)
			require.False(t, loaderCalled, "BPF resources must not be allocated without usable state storage")
		})
	}
}

func TestDIInitializationFailureCleanup(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	for _, tc := range []struct {
		name       string
		mapFailure bool
	}{
		{name: "map creation denied", mapFailure: true},
		{name: "cache initialization denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{DiskCacheEnabled: true}
			cfg.ActuatorConfig.CircuitBreakerConfig.Interval = time.Second
			cfg.DiskCacheConfig.MaxTotalBytes = 1 << 20
			// Exercise dependency cleanup directly: storage validation in
			// NewModule would reject this path before allocating anything.
			file := filepath.Join(t.TempDir(), "not-a-directory")
			require.NoError(t, os.WriteFile(file, nil, 0o600))
			cfg.DiskCacheConfig.DirPath = filepath.Join(file, "cache")
			cfg.TestingKnobs.LoaderPreflight = func(...loader.Option) error {
				if tc.mapFailure {
					return syscall.EPERM
				}
				return nil
			}
			cfg.TestingKnobs.NewLoader = func(...loader.Option) (*loader.Loader, error) {
				t.Fatal("full loader must not be constructed before a probe load")
				return nil, nil
			}
			_, err := makeRealDependencies(cfg, nil, nil)
			require.Error(t, err)
			if tc.mapFailure {
				require.ErrorIs(t, err, syscall.EPERM)
			} else {
				require.ErrorContains(t, err, "disk cache")
				require.ErrorIs(t, err, syscall.ENOTDIR)
			}
		})
	}
}
