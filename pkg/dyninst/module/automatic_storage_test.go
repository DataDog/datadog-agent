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

	"github.com/DataDog/datadog-agent/pkg/dyninst/loader"
)

func TestAutomaticStorage(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("automatic DI storage must be root-owned")
	}
	root := t.TempDir()
	private := filepath.Join(root, "private", "state")
	require.NoError(t, prepareAutomaticDirectory(private))
	entries, err := os.ReadDir(private)
	require.NoError(t, err)
	require.Empty(t, entries, "write checks must not leave files behind")

	public := filepath.Join(root, "public")
	require.NoError(t, os.Mkdir(public, 0o700))
	require.NoError(t, os.Chmod(public, 0o777))
	require.Error(t, prepareAutomaticDirectory(public))
	require.Error(t, prepareAutomaticDirectory(filepath.Join(public, "child")))

	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(private, link))
	require.Error(t, prepareAutomaticDirectory(link))
	require.Error(t, prepareAutomaticDirectory("relative"))
	file := filepath.Join(root, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	require.Error(t, prepareAutomaticDirectory(filepath.Join(file, "state")))
}

func TestAutomaticStorageFailurePrecedesBPF(t *testing.T) {
	cfg := &Config{Opportunistic: true, ProbeTombstoneFilePath: "relative/tombstone"}
	cfg.TestingKnobs.NewLoader = func(...loader.Option) (*loader.Loader, error) {
		t.Fatal("BPF resources must not be allocated without usable state storage")
		return nil, nil
	}
	m, err := NewModule(cfg, nil)
	require.ErrorContains(t, err, "secure writable storage")
	require.Nil(t, m)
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
			// An existing file cannot be used as a directory, even as root.
			file := filepath.Join(t.TempDir(), "not-a-directory")
			require.NoError(t, os.WriteFile(file, nil, 0o600))
			cfg.DiskCacheConfig.DirPath = filepath.Join(file, "cache")
			cfg.TestingKnobs.NewLoader = func(...loader.Option) (*loader.Loader, error) {
				if tc.mapFailure {
					return nil, syscall.EPERM
				}
				return &loader.Loader{}, nil
			}
			m, err := NewModule(cfg, nil)
			require.Error(t, err)
			require.Nil(t, m)
			if tc.mapFailure {
				require.ErrorIs(t, err, syscall.EPERM)
			} else {
				require.ErrorContains(t, err, "disk cache")
				require.ErrorIs(t, err, syscall.ENOTDIR)
			}
		})
	}
}
