// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package securityprofile

import (
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

// cgroupServiceGroup is the name of the capture group of an allowed pattern that names the workload of a cgroup
const cgroupServiceGroup = "service"

// cgroupVersionRefreshInterval bounds how often tags are re-resolved for a cgroup whose version is still unknown.
const cgroupVersionRefreshInterval = 30 * time.Second

// cgroupPattern is a compiled allowed pattern for non-container cgroups
type cgroupPattern struct {
	re *regexp.Regexp
	// serviceIndex is the index of the "service" capture group, or -1
	serviceIndex int
}

// cgroupWorkload is a non-container cgroup profiled by v2
type cgroupWorkload struct {
	// name is the name of the workload, extracted from the cgroup ID by the allowed patterns
	name string
	// tags are the tags of the cgroup, where the service tag holds the name of the workload
	tags []string
}

// hasVersion returns whether the version of the workload is known. It isn't until the package owning the unit file
// of the service is found, which can happen after the first events of the cgroup, once the host SBOM is computed.
func (w *cgroupWorkload) hasVersion() bool {
	version := utils.GetTagValue("version", w.tags)
	return version != "" && version != "latest"
}

type cgroupCacheEntry struct {
	// workload is nil for a cgroup that doesn't match any allowed pattern
	workload    *cgroupWorkload
	lastResolve time.Time
}

// cgroupInFlight tracks lookups currently running outside cw.lock for a cgroup ID.
// forget marks the active tracker deleted so overlapping lookups cannot repopulate the cache.
type cgroupInFlight struct {
	count   int
	deleted bool
}

// cgroupWorkloads decides which non-container cgroups are profiled, and names their workload.
// Its results are cached per cgroup ID until the cgroup is deleted.
type cgroupWorkloads struct {
	patterns        []cgroupPattern
	resolveTags     func(containerutils.CGroupID) ([]string, error)
	isLive          func(containerutils.CGroupID) bool
	now             func() time.Time
	refreshInterval time.Duration

	lock     sync.Mutex
	cache    map[containerutils.CGroupID]*cgroupCacheEntry
	inFlight map[containerutils.CGroupID]*cgroupInFlight
}

// newCgroupWorkloads returns the cgroup workloads matching the given patterns. Invalid patterns are logged and ignored.
func newCgroupWorkloads(
	patterns []string,
	resolveTags func(containerutils.CGroupID) ([]string, error),
	isLive func(containerutils.CGroupID) bool,
) *cgroupWorkloads {
	return &cgroupWorkloads{
		patterns:        compileCgroupPatterns(patterns),
		resolveTags:     resolveTags,
		isLive:          isLive,
		now:             time.Now,
		refreshInterval: cgroupVersionRefreshInterval,
		cache:           make(map[containerutils.CGroupID]*cgroupCacheEntry),
		inFlight:        make(map[containerutils.CGroupID]*cgroupInFlight),
	}
}

func compileCgroupPatterns(patterns []string) []cgroupPattern {
	compiled := make([]cgroupPattern, 0, len(patterns))
	for _, pattern := range patterns {
		re, err := regexp.Compile(pattern)
		if err != nil {
			seclog.Errorf("ignoring invalid cgroup pattern %q of the security profiles: %v", pattern, err)
			continue
		}
		compiled = append(compiled, cgroupPattern{re: re, serviceIndex: re.SubexpIndex(cgroupServiceGroup)})
	}
	return compiled
}

// matchName returns the name of the workload of the cgroup, and whether the cgroup matches an allowed pattern.
// The name is the value of the "service" capture group of the first matching pattern, or the last element of the
// cgroup ID when the pattern doesn't capture it.
func (cw *cgroupWorkloads) matchName(cgroupID containerutils.CGroupID) (string, bool) {
	for _, pattern := range cw.patterns {
		match := pattern.re.FindStringSubmatch(string(cgroupID))
		if match == nil {
			continue
		}
		if pattern.serviceIndex >= 0 && match[pattern.serviceIndex] != "" {
			return match[pattern.serviceIndex], true
		}
		return filepath.Base(string(cgroupID)), true
	}
	return "", false
}

func (cw *cgroupWorkloads) beginInFlightLocked(cgroupID containerutils.CGroupID) *cgroupInFlight {
	req := cw.inFlight[cgroupID]
	if req == nil {
		req = &cgroupInFlight{}
		cw.inFlight[cgroupID] = req
	}
	req.count++
	return req
}

func (cw *cgroupWorkloads) endInFlightLocked(cgroupID containerutils.CGroupID, req *cgroupInFlight) {
	req.count--
	if req.count == 0 && cw.inFlight[cgroupID] == req {
		delete(cw.inFlight, cgroupID)
	}
}

// get returns the workload of the cgroup, or nil when the cgroup isn't profiled
func (cw *cgroupWorkloads) get(cgroupID containerutils.CGroupID) *cgroupWorkload {
	if cw == nil || cgroupID == "" {
		return nil
	}

	cw.lock.Lock()
	entry, found := cw.cache[cgroupID]
	if found {
		if entry.workload == nil || entry.workload.hasVersion() {
			cw.lock.Unlock()
			return entry.workload
		}
		if cw.refreshInterval > 0 && cw.now().Sub(entry.lastResolve) < cw.refreshInterval {
			cw.lock.Unlock()
			return entry.workload
		}
	}
	req := cw.beginInFlightLocked(cgroupID)
	var cached *cgroupWorkload
	if entry != nil {
		cached = entry.workload
	}
	cw.lock.Unlock()

	var name string
	if cached != nil {
		name = cached.name
	} else {
		var ok bool
		if name, ok = cw.matchName(cgroupID); !ok {
			live := cw.isLive == nil || cw.isLive(cgroupID)
			cw.lock.Lock()
			cw.endInFlightLocked(cgroupID, req)
			if !req.deleted && live {
				cw.cache[cgroupID] = &cgroupCacheEntry{}
			}
			cw.lock.Unlock()
			return nil
		}
	}

	// resolve the tags again while the version of the workload is unknown
	var tags []string
	var err error
	if cw.resolveTags != nil {
		tags, err = cw.resolveTags(cgroupID)
	}
	resolvedAt := cw.now()
	live := cw.isLive == nil || cw.isLive(cgroupID)

	cw.lock.Lock()
	cw.endInFlightLocked(cgroupID, req)
	if err != nil {
		seclog.Debugf("couldn't resolve the tags of cgroup %s: %v", cgroupID, err)
		if !req.deleted && live && cached != nil {
			cw.cache[cgroupID] = &cgroupCacheEntry{workload: cached, lastResolve: resolvedAt}
		}
		cw.lock.Unlock()
		return cached
	}

	workload := &cgroupWorkload{name: name, tags: withServiceTag(tags, name)}
	if cached != nil && !workload.hasVersion() {
		// nothing new, keep the cached workload
		workload = cached
	}
	if !req.deleted && live {
		if cur := cw.cache[cgroupID]; cur != nil && cur.workload != nil && cur.workload.hasVersion() && !workload.hasVersion() {
			workload = cur.workload
		} else {
			cw.cache[cgroupID] = &cgroupCacheEntry{workload: workload, lastResolve: resolvedAt}
		}
	}
	cw.lock.Unlock()
	return workload
}

// forget drops the cached workload of a deleted cgroup and invalidates any in-flight lookup for it
func (cw *cgroupWorkloads) forget(cgroupID containerutils.CGroupID) {
	if cw == nil {
		return
	}
	cw.lock.Lock()
	delete(cw.cache, cgroupID)
	if req := cw.inFlight[cgroupID]; req != nil {
		req.deleted = true
		delete(cw.inFlight, cgroupID)
	}
	cw.lock.Unlock()
}

// withServiceTag returns a copy of the tags where the service tag is set to the given name
func withServiceTag(tags []string, name string) []string {
	result := make([]string, 0, len(tags)+1)
	result = append(result, cgroupServiceGroup+":"+name)
	for _, tag := range tags {
		if !strings.HasPrefix(tag, cgroupServiceGroup+":") {
			result = append(result, tag)
		}
	}
	return result
}
