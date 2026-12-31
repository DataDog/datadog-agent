// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package resolvers

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/DataDog/datadog-go/v5/statsd"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/inuse"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

// withProcFS points the procfs root at a new directory, which holds the root
// and the user namespace of init when initRoot is set.
func withProcFS(t *testing.T, initRoot bool) {
	t.Helper()
	proc := t.TempDir()
	if initRoot {
		if err := os.MkdirAll(filepath.Join(proc, "1", "ns"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proc, "1", "ns", "user"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(t.TempDir(), filepath.Join(proc, "1", "root")); err != nil {
			t.Fatal(err)
		}
	}
	kernel.WithFakeProcFS(t, proc)
}

// TestNewSBOMResolver checks that newSBOMResolver builds the SBOM resolver
// where it is on, and that one that fails to build, as it does where the root
// of init is out of reach, is left out with its settings turned off.
func TestNewSBOMResolver(t *testing.T) {
	for _, tc := range []struct {
		name      string
		enabled   bool
		initRoot  bool
		wantBuilt bool
	}{
		{name: "off", initRoot: true},
		{name: "built", enabled: true, initRoot: true, wantBuilt: true},
		{name: "failed build", enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withProcFS(t, tc.initRoot)

			// The settings of the usage recorder stay as they are.
			cfg := &config.RuntimeSecurityConfig{
				SBOMResolverEnabled:            tc.enabled,
				SBOMResolverHostEnabled:        true,
				SBOMResolverWorkloadsCacheSize: 1,
				SBOMResolverUsageEnabled:       true,
				SBOMUsageHostEnabled:           true,
			}
			r := newSBOMResolver(cfg, &statsd.NoOpClient{}, nil)
			if (r != nil) != tc.wantBuilt {
				t.Errorf("newSBOMResolver() = %p, want a resolver: %t", r, tc.wantBuilt)
			}
			if cfg.SBOMResolverEnabled != tc.wantBuilt {
				t.Errorf("SBOM resolver setting = %t, want %t", cfg.SBOMResolverEnabled, tc.wantBuilt)
			}
			if wantHost := tc.wantBuilt || !tc.enabled; cfg.SBOMResolverHostEnabled != wantHost {
				t.Errorf("host SBOM setting = %t, want %t", cfg.SBOMResolverHostEnabled, wantHost)
			}
			if !cfg.SBOMResolverUsageEnabled || !cfg.SBOMUsageHostEnabled {
				t.Errorf("usage settings = %t, host %t, want them left on", cfg.SBOMResolverUsageEnabled, cfg.SBOMUsageHostEnabled)
			}
		})
	}
}

// TestNewUsageRecorder checks that newUsageRecorder builds the usage recorder,
// with the mount resolver it is given, where the runtime usage enrichment of
// SBOMs is on. The recorder records the host where its usage is on, and drops
// the containers whose cgroups go away. newUsageRecorder leaves out a recorder
// that fails to build, as one does where the root of init is out of reach,
// and turns the enrichment off.
func TestNewUsageRecorder(t *testing.T) {
	for _, tc := range []struct {
		name      string
		enabled   bool
		host      bool
		initRoot  bool
		wantBuilt bool
	}{
		{name: "off", initRoot: true},
		{name: "built", enabled: true, host: true, initRoot: true, wantBuilt: true},
		{name: "built without the host", enabled: true, initRoot: true, wantBuilt: true},
		{name: "failed build", enabled: true, host: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cgroups, err := cgroup.NewResolver(&statsd.NoOpClient{}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			withProcFS(t, tc.initRoot)

			var images []string
			image := func(id string) (string, bool) {
				images = append(images, id)
				return "", false
			}
			// The settings of the SBOM resolver stay as they are.
			cfg := &config.RuntimeSecurityConfig{
				SBOMResolverUsageEnabled: tc.enabled,
				SBOMUsageHostEnabled:     tc.host,
				SBOMResolverEnabled:      true,
				SBOMResolverHostEnabled:  true,
			}
			mounts := &noMounts{}
			r, err := newUsageRecorder(cfg, &statsd.NoOpClient{}, image, mounts, cgroups)
			if err != nil {
				t.Fatalf("newUsageRecorder() error = %v", err)
			}
			if (r != nil) != tc.wantBuilt {
				t.Errorf("newUsageRecorder() = %p, want a recorder: %t", r, tc.wantBuilt)
			}
			wantHost := tc.wantBuilt && tc.host
			if cfg.SBOMResolverUsageEnabled != tc.wantBuilt || cfg.SBOMUsageHostEnabled != wantHost {
				t.Errorf("usage settings = %t, host %t, want %t, host %t", cfg.SBOMResolverUsageEnabled, cfg.SBOMUsageHostEnabled, tc.wantBuilt, wantHost)
			}
			if !cfg.SBOMResolverEnabled || !cfg.SBOMResolverHostEnabled {
				t.Errorf("SBOM resolver settings = %t, host %t, want them left on", cfg.SBOMResolverEnabled, cfg.SBOMResolverHostEnabled)
			}
			hostWorkloads := 0
			if wantHost {
				hostWorkloads = 1
			}
			if r != nil {
				if got := r.Mounts(); got != inuse.MountResolver(mounts) {
					t.Errorf("recorder mount resolver = %T, want %T", got, mounts)
				}
				// init runs on the root and in the user namespace of the host, and the
				// run in c1 waits for the image and the root mount of c1.
				file := &model.FileEvent{}
				file.SetPathnameStr("/usr/bin/su")
				host := &model.ProcessContext{}
				host.Pid = 1
				r.RecordRun(host, file)
				ctr := &model.ProcessContext{}
				ctr.ContainerContext.ContainerID = "c1"
				r.RecordRun(ctr, file)
				if s := r.Stats(); s.Workloads != hostWorkloads || s.PendingRecords != 1 {
					t.Errorf("recorder stats = %+v, want %d host workloads and the record of c1 waiting", s, hostWorkloads)
				}
				if !slices.Contains(images, "c1") {
					t.Errorf("images looked up = %q, want c1", images)
				}
			}
			// A listener left for a recorder that failed to build panics here.
			cgroups.NotifyListeners(cgroup.CGroupDeleted, cgroupModel.NewCacheEntry(model.ContainerContext{ContainerID: "c1"}, model.CGroupContext{}, 1))
			if r != nil {
				if s := r.Stats(); s.Workloads != hostWorkloads || s.PendingRecords != 0 {
					t.Errorf("recorder stats after c1 went = %+v, want %d host workloads alone", s, hostWorkloads)
				}
			}
		})
	}
}

// noMounts is a mount resolver whose every lookup ends in an error.
type noMounts struct{}

func (*noMounts) ResolveMount(uint32, uint32) (*model.Mount, model.MountSource, model.MountOrigin, error) {
	return nil, model.MountSourceUnknown, model.MountOriginUnknown, errors.New("unknown mount")
}
