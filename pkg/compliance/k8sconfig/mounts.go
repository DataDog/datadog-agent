// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package k8sconfig

import (
	"path"
	"strings"

	"github.com/moby/sys/mountinfo"
)

// hostPath returns the path at which the agent, with agentMounts, reads the
// file that a process with mounts reads at name. It finds the mount through
// which the process reaches name, then that mount among agentMounts or else a
// mount of the same filesystem below hostroot through which the agent reaches
// the file, a directory above the file before the file itself, then the longest
// root. It reports true when it finds both, with the root of the first known:
// mountinfo marks a deleted root, and NFS shows / as every root. It walks name
// as written: following a symbolic link of the filesystem of the process would
// take ptrace access to the process.
func hostPath(name string, mounts, agentMounts []*mountinfo.Info, hostroot string) (string, bool) {
	if len(mounts) == 0 || !path.IsAbs(name) {
		return "", false
	}
	name = path.Clean(name)
	m := visibleMount(mounts, name)
	if m == nil || deleted(m) || m.FSType == "nfs" || m.FSType == "nfs4" {
		return "", false
	}
	for _, a := range agentMounts {
		// A mount ID names one live mount, so a is m as the agent sees it, at
		// a mount point relative to the root of the agent. The device and the
		// root guard against an ID given anew since the agent read its mounts.
		if a.ID == m.ID && a.Major == m.Major && a.Minor == m.Minor && a.Root == m.Root {
			if p := path.Join(a.Mountpoint, strings.TrimPrefix(name, m.Mountpoint)); visibleMount(agentMounts, p) == a {
				return p, true
			}
			break
		}
	}
	hostroot = path.Join("/", hostroot)
	src := path.Join(m.Root, strings.TrimPrefix(name, m.Mountpoint))
	found, rank := "", -1
	for _, a := range agentMounts {
		if a.Major != m.Major || a.Minor != m.Minor || deleted(a) || !under(a.Mountpoint, hostroot) || !under(src, a.Root) {
			continue
		}
		// A mount of the file itself, which the kubelet makes for a subPath,
		// sits in a directory of its own.
		r := 0
		if a.Root != src {
			r = len(a.Root) + 1
		}
		if r <= rank {
			continue
		}
		p := path.Join(a.Mountpoint, strings.TrimPrefix(src, a.Root))
		if visibleMount(agentMounts, p) == a {
			found, rank = p, r
		}
	}
	return found, rank >= 0
}

// visibleMount returns the mount through which a process with the given mounts
// reaches name. It walks name as path lookup does: from the root mount, below
// any mount stacked on it, and at each directory into the mount on top of the
// ones mounted there.
func visibleMount(mounts []*mountinfo.Info, name string) *mountinfo.Info {
	ids := make(map[int]bool, len(mounts))
	for _, m := range mounts {
		ids[m.ID] = true
	}
	var cur *mountinfo.Info
	for _, m := range mounts {
		if m.Mountpoint == "/" && (!ids[m.Parent] || m.Parent == m.ID) {
			cur = m
			break
		}
	}
	if cur == nil {
		return nil
	}
	var dir strings.Builder
	for elem := range strings.SplitSeq(strings.TrimPrefix(name, "/"), "/") {
		if elem == "" {
			continue
		}
		dir.WriteString("/" + elem)
		for _, m := range mounts {
			if m.Parent == cur.ID && m.ID != cur.ID && m.Mountpoint == dir.String() {
				cur = topMount(mounts, m, dir.String())
				break
			}
		}
	}
	return cur
}

// topMount climbs the mounts stacked on m at dir and returns the top one, m
// for a stack of one. A mount stacked on another has it as parent and shares
// its mount point.
func topMount(mounts []*mountinfo.Info, m *mountinfo.Info, dir string) *mountinfo.Info {
	for range mounts {
		var next *mountinfo.Info
		for _, s := range mounts {
			if s.Parent == m.ID && s.ID != m.ID && s.Mountpoint == dir {
				next = s
			}
		}
		if next == nil {
			break
		}
		m = next
	}
	return m
}

// deleted reports whether the root of m was unlinked, which mountinfo marks by
// appending //deleted to it.
func deleted(m *mountinfo.Info) bool {
	return strings.HasSuffix(m.Root, "//deleted")
}

// under reports whether name is dir or lies below it.
func under(name, dir string) bool {
	return dir == "/" || name == dir || strings.HasPrefix(name, dir+"/")
}
