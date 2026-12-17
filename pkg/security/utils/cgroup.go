// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package utils holds utils related files
package utils

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/sys/mountinfo"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
	"github.com/DataDog/datadog-agent/pkg/security/utils/cgroup"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

// ContainerIDLen is the length of a container ID is the length of the hex representation of a sha256 hash
const ContainerIDLen = sha256.Size * 2

func parseProcControlGroupsData(data []byte, validateCgroupEntry func(string, string, string) (bool, error)) error {
	data = bytes.TrimSpace(data)

	var (
		id      string
		ctrl    string
		path    string
		isValid bool
		err     error
	)
	for len(data) != 0 {
		eol := bytes.IndexByte(data, '\n')
		if eol < 0 {
			eol = len(data)
		}
		line := data[:eol]

		id, ctrl, path, err = cgroup.ParseCgroupLine(string(line))
		if err != nil {
			return err
		}

		if isValid, err = validateCgroupEntry(id, ctrl, path); isValid && err == nil {
			return nil
		}

		nextStart := eol + 1
		if nextStart >= len(data) {
			break
		}
		data = data[nextStart:]
	}

	// return the latest error
	return err
}

func parseProcControlGroups(tgid, pid uint32, validateCgroupEntry func(string, string, string) (bool, error)) error {
	data, err := os.ReadFile(CgroupTaskPath(tgid, pid))
	if err != nil {
		return err
	}
	return parseProcControlGroupsData(data, validateCgroupEntry)
}

// GetProcControlGroups returns the cgroup membership of the specified task.
func GetProcControlGroups(tgid, pid uint32) ([]cgroup.ControlGroup, error) {
	data, err := os.ReadFile(CgroupTaskPath(tgid, pid))
	if err != nil {
		return nil, err
	}
	return cgroup.ParseProcCgroupDataStrict(data)
}

// CGroupContext holds the cgroup context of a process
type CGroupContext struct {
	CGroupID          containerutils.CGroupID
	CGroupFileMountID uint32
	CGroupFileInode   uint64
	CreatedAt         time.Time
}

var defaultCGroupMountpoints = []string{
	"/sys/fs/cgroup/systemd", // must stay first for cgroupv1
	"/sys/fs/cgroup",
}

// ErrNoCGroupMountpoint is returned when no cgroup mount point is found
var ErrNoCGroupMountpoint = errors.New("no cgroup mount point found")

// CGroupFS is a helper type used to find the cgroup context of a process
type CGroupFS struct {
	cGroupMountPoints []string
	rootCGroupPath    string
	inCGroupNamespace bool // set once by detectCGroupNamespace
	procfsMembership  bool // set once by detectCGroupNamespace: checkPidExists may be used
	hostRootMount     bool // set once by detectCGroupNamespace: rootCGroupPath is set and its mount is a hierarchy root
}

func isRelativeCGroupPath(path string) bool {
	return strings.HasPrefix(path, "/..") || path == "/"
}

func (cfs *CGroupFS) sysFSCGroupPath(mountpoint, ctrl, path string) string {
	if isRelativeCGroupPath(path) {
		return filepath.Join(cfs.rootCGroupPath, path)
	}
	return filepath.Join(mountpoint, strings.TrimPrefix(ctrl, "name="), path)
}

// mapsToHost reports whether sysFSCGroupPath turns path into the task's host directory.
func (cfs *CGroupFS) mapsToHost(path string) bool {
	if isRelativeCGroupPath(path) {
		// When rootCGroupPath's mount shows the host's root cgroup, a path with a
		// leading /.. is joined to rootCGroupPath, the host directory of the namespace root.
		return cfs.hostRootMount
	}
	return !cfs.inCGroupNamespace
}

var defaultCGroupFS *CGroupFS
var once sync.Once

// DefaultCGroupFS returns a singleton instance of CGroupFS
func DefaultCGroupFS() *CGroupFS {
	once.Do(func() {
		defaultCGroupFS = newCGroupFS()
	})
	return defaultCGroupFS
}

// newCGroupFS creates a new CGroupFS instance
func newCGroupFS() *CGroupFS {
	cfs := &CGroupFS{}

	for _, mountpoint := range defaultCGroupMountpoints {
		hostMountpoint := filepath.Join(kernel.SysFSRoot(), strings.TrimPrefix(mountpoint, "/sys/"))
		if mounted, _ := mountinfo.Mounted(hostMountpoint); mounted {
			cfs.cGroupMountPoints = append(cfs.cGroupMountPoints, hostMountpoint)
		}
	}

	cfs.detectCGroupNamespace(Getpid(), uint32(os.Getpid()))

	return cfs
}

func (cfs *CGroupFS) removeMountPointFromCGroupPath(cpath string) string {
	for _, mount := range cfs.cGroupMountPoints {
		if strings.HasPrefix(cpath, mount) {
			return cpath[len(mount):]
		}
	}
	return cpath
}

// FindCGroupContext returns the container ID, cgroup context and sysfs cgroup path the process belongs to.
// Returns "" as container ID if the process does not belong to a container.
func (cfs *CGroupFS) FindCGroupContext(tgid, pid uint32) (containerutils.ContainerID, CGroupContext, string, error) {
	if len(cfs.cGroupMountPoints) == 0 {
		return "", CGroupContext{}, "", ErrNoCGroupMountpoint
	}

	var (
		containerID   containerutils.ContainerID
		cgroupContext CGroupContext
		cgroupPath    string
	)

	err := parseProcControlGroups(tgid, pid, func(_, ctrl, path string) (bool, error) {
		if path == "/" && cfs.rootCGroupPath == "" {
			return false, nil
		} else if ctrl != "" && !strings.HasPrefix(ctrl, "name=") {
			// On cgroup v1 we choose to take the "name" ctrl entry (ID 1), as the ID 0 could be empty
			// On cgroup v2, it's only a single line with ID 0 and no ctrl
			// (Cf unit tests for examples)
			return false, nil
		}

		var (
			exists bool
			err    error
		)

		for _, mountpoint := range cfs.cGroupMountPoints {
			cgroupPath = cfs.sysFSCGroupPath(mountpoint, ctrl, path)
			switch {
			case isRelativeCGroupPath(path) && mountpoint == cgroupPath:
				// A relative path that resolves to the mount point is our own cgroup.
				// procfs names the mount root for it, so read the agent's list.
				cgroupPath = cfs.rootCGroupPath
				exists, err = pidInCGroupProcs(cgroupPath, pid)
			case !cfs.procfsMembership || !cfs.mapsToHost(path):
				exists, err = pidInCGroupProcs(cgroupPath, pid)
			default:
				exists, err = cfs.checkPidExists(cgroupPath, pid)
			}

			if err == nil && exists {
				cgroupID := containerutils.CGroupID(cfs.removeMountPointFromCGroupPath(cgroupPath))
				if cgroupID == "" {
					seclog.Warnf("Error finding cgroupID for pid %d in %s, resolved as empty ID", pid, cgroupPath)
					continue
				}
				ctrID := containerutils.FindContainerID(cgroupID)
				cgroupContext.CGroupID = cgroupID
				containerID = ctrID

				var (
					fileStatx unix.Statx_t
					fileStats unix.Stat_t
				)

				if err = unix.Statx(unix.AT_FDCWD, cgroupPath, 0, unix.STATX_INO|unix.STATX_MNT_ID, &fileStatx); err == nil {
					cgroupContext.CGroupFileMountID = uint32(fileStatx.Mnt_id)
					cgroupContext.CGroupFileInode = fileStatx.Ino
					cgroupContext.CreatedAt = time.Unix(fileStatx.Mtime.Sec, int64(fileStatx.Mtime.Nsec))
				} else if err = unix.Stat(cgroupPath, &fileStats); err == nil {
					cgroupContext.CGroupFileInode = fileStats.Ino
					cgroupContext.CreatedAt = time.Unix(int64(fileStats.Mtim.Sec), int64(fileStats.Mtim.Nsec))
				}
				if err == nil {
					return true, nil
				}
				seclog.Warnf("Unable to stat cgroup path %s", cgroupPath)
			}
		}
		// not found
		if err == nil {
			err = os.ErrNotExist
		}
		return false, err
	})
	if err != nil {
		return "", CGroupContext{}, "", err
	}

	return containerID, cgroupContext, cgroupPath, nil
}

// checkPidExists uses the task's procfs files for non-root cgroup v2 directories,
// avoiding a kernel walk of every task when reading cgroup.procs. It reads the
// list of a directory with no cgroup.type file: cgroup v1, the cgroup v2 root, or
// no cgroup. The kernel's css_task_iter_advance lists thread group leaders (Tgid
// is the pid) in cgroup.procs, including the leaders in a domain threaded cgroup's
// subtree, and the tasks of a threaded cgroup in cgroup.threads. A task that has
// exited (State Z or X) is in neither, except a leader in cgroup.procs while a
// thread of its group lives, which Threads above 1 approximates. A task can be
// missing from the kernel list for a short time after it starts to exit and
// before procfs shows it as a zombie. Linux 7.0 makes this time longer. During
// exit, the answer can differ from the kernel's list in either direction,
// depending on the kernel version.
func (cfs *CGroupFS) checkPidExists(cgroupPath string, pid uint32) (bool, error) {
	data, err := os.ReadFile(filepath.Join(cgroupPath, "cgroup.type"))
	if errors.Is(err, fs.ErrNotExist) {
		return pidInCGroupProcs(cgroupPath, pid)
	}
	if err != nil {
		return false, err
	}
	cgroupType := string(bytes.TrimSpace(data))
	statusPath := StatusPath(pid)
	data, err = os.ReadFile(statusPath)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ESRCH) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var state, tgid, threads []byte
	for line := range bytes.Lines(data) {
		if value, ok := bytes.CutPrefix(line, []byte("State:")); ok {
			state = bytes.TrimSpace(value)
		} else if value, ok := bytes.CutPrefix(line, []byte("Tgid:")); ok {
			tgid = bytes.TrimSpace(value)
		} else if value, ok := bytes.CutPrefix(line, []byte("Threads:")); ok {
			threads = bytes.TrimSpace(value)
		}
		if state != nil && tgid != nil && threads != nil {
			break
		}
	}
	if len(state) == 0 || len(tgid) == 0 || len(threads) == 0 {
		return false, fmt.Errorf("no State, Tgid or Threads line in %s", statusPath)
	}
	exited := state[0] == 'Z' || state[0] == 'X'
	if cgroupType == "threaded" {
		if exited {
			return false, nil
		}
	} else if string(tgid) != strconv.FormatUint(uint64(pid), 10) || (exited && string(threads) == "1") {
		return false, nil
	}

	var member bool
	err = parseProcControlGroups(pid, pid, func(id, ctrl, path string) (bool, error) {
		if id != "0" || ctrl != "" {
			return false, nil
		}
		// The task may have moved since FindCGroupContext read its line.
		if !cfs.mapsToHost(path) {
			return false, nil
		}
		for _, mountpoint := range cfs.cGroupMountPoints {
			taskPath := cfs.sysFSCGroupPath(mountpoint, ctrl, path)
			if taskPath == cgroupPath || (cgroupType == "domain threaded" && strings.HasPrefix(taskPath, cgroupPath+"/")) {
				member = true
				return true, nil
			}
		}
		return false, nil
	})
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ESRCH) {
		return false, nil
	}
	return member, err
}

func pidInCGroupProcs(sysFScGroupPath string, expectedPid uint32) (bool, error) {
	data, err := os.ReadFile(filepath.Join(sysFScGroupPath, "cgroup.procs"))
	if err != nil {
		// the cgroup is in threaded mode, and in that case, reading cgroup.procs returns ENOTSUP.
		// see https://github.com/opencontainers/runc/issues/3821
		if errors.Is(err, unix.ENOTSUP) {
			if data, err = os.ReadFile(filepath.Join(sysFScGroupPath, "cgroup.threads")); err != nil {
				return false, err
			}
		} else {
			return false, err
		}
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		if pid, err := strconv.ParseUint(strings.TrimSpace(scanner.Text()), 10, 32); err == nil && uint32(pid) == expectedPid {
			return true, nil
		}
	}
	return false, nil
}

// GetCGroupPids returns the list of PIDs attached to the given cgroup name
func (cfs *CGroupFS) GetCGroupPids(cgroupName string) ([]uint32, error) {
	var data []byte
	var err error
	for _, cgroupMountPoint := range cfs.cGroupMountPoints {
		data, err = os.ReadFile(filepath.Join(cgroupMountPoint, cgroupName, "cgroup.procs"))
		if err != nil {
			// the cgroup is in threaded mode, and in that case, reading cgroup.procs returns ENOTSUP.
			// see https://github.com/opencontainers/runc/issues/3821
			if errors.Is(err, unix.ENOTSUP) {
				if data, err = os.ReadFile(filepath.Join(cgroupMountPoint, cgroupName, "cgroup.threads")); err != nil {
					continue
				}
			} else {
				continue
			}
		}
		scanner := bufio.NewScanner(bytes.NewReader(data))
		res := []uint32{}
		for scanner.Scan() {
			if pid, err := strconv.ParseUint(strings.TrimSpace(scanner.Text()), 10, 32); err == nil {
				res = append(res, uint32(pid))
			}
		}
		return res, nil
	}
	return []uint32{}, err
}

// GetHostCgroup2MountPoint checks if cgroup v2 is available and returns its mount point as it
// appears in the host mount namespace, i.e. not rewritten to the agent's view of sysfs. Use
// GetCgroup2MountPoint to get a path the agent can open directly. Returns an empty string if
// cgroup v2 is not mounted.
func GetHostCgroup2MountPoint() (string, error) {
	file, err := os.Open(kernel.HostProc("/1/mountinfo"))
	if err != nil {
		return "", fmt.Errorf("couldn't resolve cgroup2 mount point: failed to open /proc/1/mountinfo: %w", err)
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		fields := strings.Fields(line)

		// The cgroup2 mount entry will have "cgroup2" as the filesystem type
		if len(fields) >= 10 && fields[len(fields)-3] == "cgroup2" {
			// The 5th field is the mount point
			return fields[4], nil
		}
	}

	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("couldn't resolve cgroup2 mount point: error reading mountinfo: %w", err)
	}

	return "", nil
}

// GetCgroup2MountPoint checks if cgroup v2 is available and returns its mount point
func GetCgroup2MountPoint() (string, error) {
	mountPoint, err := GetHostCgroup2MountPoint()
	if err != nil || mountPoint == "" {
		return "", err
	}
	return filepath.Join(kernel.SysFSRoot(), strings.TrimPrefix(mountPoint, "/sys")), nil
}

func isInCGroupNamespace(pid uint32) (bool, error) {
	cgroups, err := GetProcControlGroups(pid, pid)
	if err != nil {
		return false, err
	}

	if len(cgroups) > 0 {
		return cgroups[0].Path == "/", nil
	}

	return false, nil
}

// cgroupNSDiffersFromHost reports whether pid's cgroup namespace is not the host
// init's, or whether either namespace cannot be read.
func cgroupNSDiffersFromHost(pid uint32) bool {
	own, err := os.Readlink(kernel.HostProc(strconv.FormatUint(uint64(pid), 10), "ns", "cgroup"))
	if err != nil {
		return true
	}
	host, err := os.Readlink(kernel.HostProc("1", "ns", "cgroup"))
	return err != nil || own != host
}

// detectCGroupNamespace detects the current cgroup path in the pid namespace, and
// whether the agent runs in a cgroup namespace. An unreadable link counts as one.
// The procfs check is used only when the mount is the agent's own view.
func (cfs *CGroupFS) detectCGroupNamespace(currentPid, currentNSPid uint32) {
	cfs.detectCurrentCgroupPath(currentPid, currentNSPid)
	cfs.inCGroupNamespace = cfs.rootCGroupPath != "" || cgroupNSDiffersFromHost(currentPid)
	cfs.procfsMembership = cfs.mountListsAgent(currentPid, currentNSPid)
	for _, mountpoint := range cfs.cGroupMountPoints {
		if cfs.rootCGroupPath == mountpoint || strings.HasPrefix(cfs.rootCGroupPath, mountpoint+"/") {
			cfs.hostRootMount = isHierarchyRoot(mountpoint) && sameMount(mountpoint, cfs.rootCGroupPath)
			break
		}
	}
}

// isHierarchyRoot reports whether dir is the root directory of the cgroup v2
// hierarchy: a cgroup2 filesystem whose directory has inode 1, which kernfs gives
// a hierarchy's root node. A cgroup2 mount made in a cgroup namespace is rooted at
// the namespace's cgroup instead, and the roots of other filesystems, such as
// procfs, have inode 1 too. A directory that cannot be read is not a root.
func isHierarchyRoot(dir string) bool {
	var st unix.Stat_t
	if unix.Stat(dir, &st) != nil || st.Ino != 1 {
		return false
	}
	var sfs unix.Statfs_t
	return unix.Statfs(dir, &sfs) == nil && sfs.Type == unix.CGROUP2_SUPER_MAGIC
}

// sameMount reports whether a and b are on the same mount, so that a mount stacked
// below a cannot hold b. A path that cannot be read, or a kernel without
// STATX_MNT_ID (before 5.8), gives false.
func sameMount(a, b string) bool {
	var sa, sb unix.Statx_t
	if unix.Statx(unix.AT_FDCWD, a, 0, unix.STATX_MNT_ID, &sa) != nil || unix.Statx(unix.AT_FDCWD, b, 0, unix.STATX_MNT_ID, &sb) != nil {
		return false
	}
	return sa.Mask&unix.STATX_MNT_ID != 0 && sb.Mask&unix.STATX_MNT_ID != 0 && sa.Mnt_id == sb.Mnt_id
}

// mountListsAgent reports whether the agent's own cgroup, found from its 0:: line
// under a mount point (or under rootCGroupPath in a namespace), lists the agent.
func (cfs *CGroupFS) mountListsAgent(currentPid, currentNSPid uint32) bool {
	var listed bool
	_ = parseProcControlGroups(currentPid, currentPid, func(id, ctrl, path string) (bool, error) {
		if id != "0" || ctrl != "" {
			return false, nil
		}
		for _, mountpoint := range cfs.cGroupMountPoints {
			dir := filepath.Join(mountpoint, path)
			if cfs.rootCGroupPath != "" {
				dir = filepath.Join(cfs.rootCGroupPath, path)
			}
			if ok, err := pidInCGroupProcs(dir, currentNSPid); err == nil && ok {
				listed = true
				return true, nil
			}
		}
		return false, nil
	})
	return listed
}

// DetectCurrentCgroupPath returns the cgroup path of the current process
func (cfs *CGroupFS) detectCurrentCgroupPath(currentPid, currentNSPid uint32) {
	// check if in a namespace
	if inNamespace, err := isInCGroupNamespace(currentPid); err != nil || !inNamespace {
		return
	}

	grepPid := func(dir string) string {
		var cgroupPath string

		_ = filepath.WalkDir(dir, func(path string, _ fs.DirEntry, _ error) error {
			if filepath.Base(path) == "cgroup.procs" || filepath.Base(path) == "cgroup.threads" {
				data, err := os.ReadFile(path)
				if err == nil {
					scanner := bufio.NewScanner(bytes.NewReader(data))
					for scanner.Scan() {
						if pid, err := strconv.ParseUint(strings.TrimSpace(scanner.Text()), 10, 32); err == nil && uint32(pid) == currentNSPid {
							cgroupPath = filepath.Dir(path)
							return fs.SkipAll
						}
					}
				}
			}
			return nil
		})
		return cgroupPath
	}

	var rootCGroupPath string
	for _, mountpoint := range cfs.cGroupMountPoints {
		if cgroupPath := grepPid(mountpoint); cgroupPath != "" {
			rootCGroupPath = cgroupPath
			break
		}
	}

	cfs.rootCGroupPath = rootCGroupPath
}

// GetRootCGroupPath returns the root cgroup path
func (cfs *CGroupFS) GetRootCGroupPath() string {
	return cfs.rootCGroupPath
}

// IsPureCGroupV2Available returns whether the host is running on a pure
// (non-hybrid) cgroup v2 hierarchy.
func IsPureCGroupV2Available() bool {
	_, err := os.Stat(kernel.HostSys("/fs/cgroup/cgroup.controllers"))
	return err == nil
}
