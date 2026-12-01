// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package securityprofile

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
)

const defaultCgroupPattern = `^/system\.slice/(?P<service>[^/]+\.service)$`

func TestCgroupWorkloads_matchName(t *testing.T) {
	tests := []struct {
		name     string
		patterns []string
		cgroupID string
		want     string
		matched  bool
	}{
		{
			name:     "default pattern matches a system service",
			patterns: []string{defaultCgroupPattern},
			cgroupID: "/system.slice/nginx.service",
			want:     "nginx.service",
			matched:  true,
		},
		{
			name:     "default pattern ignores a session scope",
			patterns: []string{defaultCgroupPattern},
			cgroupID: "/user.slice/user-1000.slice/session-3.scope",
		},
		{
			name:     "default pattern ignores a nested service",
			patterns: []string{defaultCgroupPattern},
			cgroupID: "/user.slice/user-1000.slice/user@1000.service/app.slice/foo.service",
		},
		{
			name:     "named group sets the name",
			patterns: []string{`^/user\.slice/user-\d+\.slice/(?P<service>session)-\d+\.scope$`},
			cgroupID: "/user.slice/user-1000.slice/session-3.scope",
			want:     "session",
			matched:  true,
		},
		{
			name:     "without named group the name is the last element of the cgroup ID",
			patterns: []string{`^/machine\.slice/`},
			cgroupID: "/machine.slice/libvirt-qemu-12-vm.scope",
			want:     "libvirt-qemu-12-vm.scope",
			matched:  true,
		},
		{
			name:     "an empty named group falls back to the last element of the cgroup ID",
			patterns: []string{`^/system\.slice/(?P<service>x*)[^/]+\.service$`},
			cgroupID: "/system.slice/nginx.service",
			want:     "nginx.service",
			matched:  true,
		},
		{
			name:     "the first matching pattern wins",
			patterns: []string{`^/system\.slice/(?P<service>nginx)`, defaultCgroupPattern},
			cgroupID: "/system.slice/nginx.service",
			want:     "nginx",
			matched:  true,
		},
		{
			name:     "invalid patterns are ignored",
			patterns: []string{`(`, defaultCgroupPattern},
			cgroupID: "/system.slice/nginx.service",
			want:     "nginx.service",
			matched:  true,
		},
		{
			name:     "no pattern matches nothing",
			cgroupID: "/system.slice/nginx.service",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cw := newCgroupWorkloads(tt.patterns, nil)
			name, matched := cw.matchName(containerutils.CGroupID(tt.cgroupID))
			assert.Equal(t, tt.matched, matched)
			assert.Equal(t, tt.want, name)
		})
	}
}

func TestCgroupWorkloads_get(t *testing.T) {
	t.Run("overrides the service tag and caches the result", func(t *testing.T) {
		calls := 0
		cw := newCgroupWorkloads([]string{`^/user\.slice/user-\d+\.slice/(?P<service>session)-\d+\.scope$`}, func(id containerutils.CGroupID) ([]string, error) {
			calls++
			return []string{"service:" + string(id), "version:1.0"}, nil
		})

		const cgroupID = containerutils.CGroupID("/user.slice/user-1000.slice/session-3.scope")
		workload := cw.get(cgroupID)
		require.NotNil(t, workload)
		assert.ElementsMatch(t, []string{"service:session", "version:1.0"}, workload.tags)

		assert.Same(t, workload, cw.get(cgroupID))
		assert.Equal(t, 1, calls, "the tags should be resolved once per cgroup")

		cw.forget(cgroupID)
		assert.NotSame(t, workload, cw.get(cgroupID))
		assert.Equal(t, 2, calls, "a forgotten cgroup should be resolved again")
	})

	t.Run("caches the cgroups that aren't profiled", func(t *testing.T) {
		calls := 0
		cw := newCgroupWorkloads([]string{defaultCgroupPattern}, func(containerutils.CGroupID) ([]string, error) {
			calls++
			return nil, nil
		})

		assert.Nil(t, cw.get("/init.scope"))
		assert.Contains(t, cw.cache, containerutils.CGroupID("/init.scope"))
		assert.Zero(t, calls, "a cgroup that isn't profiled shouldn't be resolved")
	})

	t.Run("resolves the tags again until the version is known", func(t *testing.T) {
		version := "latest"
		calls := 0
		cw := newCgroupWorkloads([]string{defaultCgroupPattern}, func(containerutils.CGroupID) ([]string, error) {
			calls++
			return []string{"service:nginx.service", "version:" + version}, nil
		})

		const cgroupID = containerutils.CGroupID("/system.slice/nginx.service")
		first := cw.get(cgroupID)
		require.NotNil(t, first)
		assert.Same(t, first, cw.get(cgroupID), "an unchanged unknown version should keep the cached workload")
		assert.Equal(t, 2, calls)

		// the host SBOM got computed
		version = "1.2"
		workload := cw.get(cgroupID)
		require.NotNil(t, workload)
		assert.ElementsMatch(t, []string{"service:nginx.service", "version:1.2"}, workload.tags)

		assert.Same(t, workload, cw.get(cgroupID))
		assert.Equal(t, 3, calls, "a known version shouldn't be resolved again")
	})

	t.Run("doesn't cache tag resolution errors", func(t *testing.T) {
		fail := true
		cw := newCgroupWorkloads([]string{defaultCgroupPattern}, func(containerutils.CGroupID) ([]string, error) {
			if fail {
				return nil, errors.New("failed")
			}
			return []string{"service:nginx.service", "version:1.2"}, nil
		})

		const cgroupID = containerutils.CGroupID("/system.slice/nginx.service")
		assert.Nil(t, cw.get(cgroupID))
		fail = false
		workload := cw.get(cgroupID)
		require.NotNil(t, workload)
		assert.ElementsMatch(t, []string{"service:nginx.service", "version:1.2"}, workload.tags)
	})

	t.Run("nil cgroup workloads profile nothing", func(t *testing.T) {
		var cw *cgroupWorkloads
		assert.Nil(t, cw.get("/system.slice/nginx.service"))
		cw.forget("/system.slice/nginx.service")
	})
}
