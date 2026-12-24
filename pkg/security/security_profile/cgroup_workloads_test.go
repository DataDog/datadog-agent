// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package securityprofile

import (
	"errors"
	"testing"
	"time"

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
			cw := newCgroupWorkloads(tt.patterns, nil, nil)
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
		}, nil)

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
		}, nil)

		assert.Nil(t, cw.get("/init.scope"))
		assert.Contains(t, cw.cache, containerutils.CGroupID("/init.scope"))
		assert.Zero(t, calls, "a cgroup that isn't profiled shouldn't be resolved")
	})

	t.Run("bounds re-resolution while version is unknown and stops once known", func(t *testing.T) {
		version := "latest"
		calls := 0
		now := time.Unix(1000, 0)
		cw := newCgroupWorkloads([]string{defaultCgroupPattern}, func(containerutils.CGroupID) ([]string, error) {
			calls++
			return []string{"service:nginx.service", "version:" + version}, nil
		}, nil)
		cw.now = func() time.Time { return now }

		const cgroupID = containerutils.CGroupID("/system.slice/nginx.service")
		first := cw.get(cgroupID)
		require.NotNil(t, first)
		assert.Equal(t, 1, calls)

		// Within the refresh cooldown, repeated lookups must not re-resolve tags.
		now = now.Add(cw.refreshInterval - time.Second)
		assert.Same(t, first, cw.get(cgroupID))
		assert.Equal(t, 1, calls, "unknown version should not re-resolve before cooldown expires")

		// Once the cooldown expires, re-resolution runs; an unchanged unknown version keeps the cached workload and resets the cooldown.
		now = now.Add(time.Second)
		assert.Same(t, first, cw.get(cgroupID), "an unchanged unknown version should keep the cached workload")
		assert.Equal(t, 2, calls)

		now = now.Add(time.Second)
		assert.Same(t, first, cw.get(cgroupID))
		assert.Equal(t, 2, calls, "cooldown should apply again after an unchanged refresh")

		// Once the host SBOM produces a real version and the cooldown expires, the workload updates.
		version = "1.2"
		now = now.Add(cw.refreshInterval)
		workload := cw.get(cgroupID)
		require.NotNil(t, workload)
		assert.ElementsMatch(t, []string{"service:nginx.service", "version:1.2"}, workload.tags)
		assert.Equal(t, 3, calls)

		// A known version is never re-resolved even after a long elapsed time.
		now = now.Add(24 * time.Hour)
		assert.Same(t, workload, cw.get(cgroupID))
		assert.Equal(t, 3, calls, "a known version shouldn't be resolved again")
	})

	t.Run("backs off refresh errors when a cached workload exists", func(t *testing.T) {
		fail := false
		calls := 0
		now := time.Unix(2000, 0)
		cw := newCgroupWorkloads([]string{defaultCgroupPattern}, func(containerutils.CGroupID) ([]string, error) {
			calls++
			if fail {
				return nil, errors.New("temporary error")
			}
			return []string{"service:nginx.service", "version:latest"}, nil
		}, nil)
		cw.now = func() time.Time { return now }

		const cgroupID = containerutils.CGroupID("/system.slice/nginx.service")
		first := cw.get(cgroupID)
		require.NotNil(t, first)
		assert.Equal(t, 1, calls)

		fail = true
		now = now.Add(cw.refreshInterval)
		assert.Same(t, first, cw.get(cgroupID))
		assert.Equal(t, 2, calls)

		// Subsequent lookup within the refresh interval must not immediately retry after a failed refresh.
		now = now.Add(time.Second)
		assert.Same(t, first, cw.get(cgroupID))
		assert.Equal(t, 2, calls)
	})

	t.Run("doesn't cache initial tag resolution errors", func(t *testing.T) {
		fail := true
		cw := newCgroupWorkloads([]string{defaultCgroupPattern}, func(containerutils.CGroupID) ([]string, error) {
			if fail {
				return nil, errors.New("failed")
			}
			return []string{"service:nginx.service", "version:1.2"}, nil
		}, nil)

		const cgroupID = containerutils.CGroupID("/system.slice/nginx.service")
		assert.Nil(t, cw.get(cgroupID))
		fail = false
		workload := cw.get(cgroupID)
		require.NotNil(t, workload)
		assert.ElementsMatch(t, []string{"service:nginx.service", "version:1.2"}, workload.tags)
	})

	t.Run("overlapping forget during in-flight lookup does not repopulate cache", func(t *testing.T) {
		const cgroupID = containerutils.CGroupID("/system.slice/transient.service")
		resolveStarted := make(chan struct{})
		allowFinish := make(chan struct{})

		cw := newCgroupWorkloads([]string{defaultCgroupPattern}, func(containerutils.CGroupID) ([]string, error) {
			close(resolveStarted)
			<-allowFinish
			return []string{"service:transient.service", "version:1.0"}, nil
		}, nil)

		done := make(chan *cgroupWorkload, 1)
		go func() {
			done <- cw.get(cgroupID)
		}()

		<-resolveStarted
		cw.forget(cgroupID)
		close(allowFinish)

		workload := <-done
		require.NotNil(t, workload)

		cw.lock.Lock()
		_, cached := cw.cache[cgroupID]
		_, inFlight := cw.inFlight[cgroupID]
		cw.lock.Unlock()
		assert.False(t, cached, "an in-flight lookup invalidated by forget must not repopulate the cache")
		assert.False(t, inFlight, "in-flight tracker must be cleaned up")
	})

	t.Run("dead cgroups are not cached", func(t *testing.T) {
		live := false
		cw := newCgroupWorkloads(
			[]string{defaultCgroupPattern},
			func(containerutils.CGroupID) ([]string, error) {
				return []string{"service:ephemeral.service", "version:1.0"}, nil
			},
			func(containerutils.CGroupID) bool {
				return live
			},
		)

		const matching = containerutils.CGroupID("/system.slice/ephemeral.service")
		const nonMatching = containerutils.CGroupID("/init.scope")

		workload := cw.get(matching)
		require.NotNil(t, workload, "late event for a dead matching cgroup still gets resolved tags")
		assert.Nil(t, cw.get(nonMatching))

		cw.lock.Lock()
		assert.NotContains(t, cw.cache, matching, "dead matching cgroup must not be cached")
		assert.NotContains(t, cw.cache, nonMatching, "dead non-matching cgroup must not be cached")
		cw.lock.Unlock()
	})

	t.Run("nil cgroup workloads profile nothing", func(t *testing.T) {
		var cw *cgroupWorkloads
		assert.Nil(t, cw.get("/system.slice/nginx.service"))
		cw.forget("/system.slice/nginx.service")
	})
}
