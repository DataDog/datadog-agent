// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package probe holds probe related files
package probe

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/net/bpf"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/otelthreadctx"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/mount"
	spath "github.com/DataDog/datadog-agent/pkg/security/resolvers/path"
	sprocess "github.com/DataDog/datadog-agent/pkg/security/resolvers/process"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model/usersession"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/security/utils/lru/simplelru"

	"github.com/DataDog/datadog-agent/pkg/security/secl/args"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

// EBPFFieldHandlers defines a field handlers
type EBPFFieldHandlers struct {
	*BaseFieldHandlers
	resolvers *resolvers.EBPFResolvers
	onDemand  *OnDemandProbesManager

	cgroupIDcache *simplelru.LRU[containerutils.CGroupID, containerutils.ContainerID]
}

const cgroupIDCacheSize = 256

// NewEBPFFieldHandlers returns a new EBPFFieldHandlers
func NewEBPFFieldHandlers(config *config.Config, resolvers *resolvers.EBPFResolvers, hostname string, onDemand *OnDemandProbesManager) (*EBPFFieldHandlers, error) {
	bfh, err := NewBaseFieldHandlers(config, hostname)
	if err != nil {
		return nil, err
	}

	cgroupIDcache, err := simplelru.NewLRU[containerutils.CGroupID, containerutils.ContainerID](cgroupIDCacheSize, nil)
	if err != nil {
		return nil, err
	}

	return &EBPFFieldHandlers{
		BaseFieldHandlers: bfh,
		resolvers:         resolvers,
		onDemand:          onDemand,
		cgroupIDcache:     cgroupIDcache,
	}, nil
}

// ResolveProcessCacheEntry queries the ProcessResolver to retrieve the ProcessContext of the event
func (fh *EBPFFieldHandlers) ResolveProcessCacheEntry(ev *model.Event, newEntryCb func(*model.ProcessCacheEntry, error)) (*model.ProcessCacheEntry, bool) {
	if ev.PIDContext.IsKworker {
		return model.GetPlaceholderProcessCacheEntry(ev.PIDContext), false
	}

	if ev.ProcessCacheEntry == nil && ev.PIDContext.Pid != 0 {
		ev.ProcessCacheEntry = fh.resolvers.ProcessResolver.Resolve(ev.PIDContext.Pid, ev.PIDContext.Tid, ev.PIDContext.PPid, ev.PIDContext.ExecInode, true, newEntryCb)
	}

	if ev.ProcessCacheEntry == nil {
		ev.ProcessCacheEntry = model.GetPlaceholderProcessCacheEntry(ev.PIDContext)
		return ev.ProcessCacheEntry, false
	}

	return ev.ProcessCacheEntry, true
}

// ResolveProcessCacheEntryFromPID queries the ProcessResolver to retrieve the ProcessContext of the provided PID
func (fh *EBPFFieldHandlers) ResolveProcessCacheEntryFromPID(pid uint32) *model.ProcessCacheEntry {
	return fh.resolvers.ProcessResolver.Resolve(pid, pid, 0, 0, true, nil)
}

// ResolveFilePath resolves the inode to a full path
func (fh *EBPFFieldHandlers) ResolveFilePath(ev *model.Event, f *model.FileEvent) string {
	if !f.IsPathnameStrResolved && len(f.PathnameStr) == 0 {
		if isFailedSyscallUnresolvedFile(ev, f) {
			f.SetPathnameStr("")
			return f.PathnameStr
		}
		path, mountPath, source, origin, err := fh.resolvers.PathResolver.ResolveFullFilePath(&f.FileFields, &ev.PIDContext)
		if err != nil {
			ev.SetPathResolutionError(f, err)
		}
		f.SetPathnameStr(path)
		f.MountPath = mountPath
		f.MountSource = source
		f.MountOrigin = origin
		err = fh.resolvers.PathResolver.ResolveMountAttributes(f, &ev.PIDContext)
		if err != nil && f.PathResolutionError == nil {
			seclog.Warnf("error while resolving the attributes for mountid %d: %s", f.MountID, err)
			ev.SetPathResolutionError(f, err)
		}
	}

	return f.PathnameStr
}

// ResolveFileBasename resolves the inode to a full path
func (fh *EBPFFieldHandlers) ResolveFileBasename(_ *model.Event, f *model.FileEvent) string {
	if !f.IsBasenameStrResolved && len(f.BasenameStr) == 0 {
		if f.PathnameStr != "" {
			f.SetBasenameStr(path.Base(f.PathnameStr))
		} else if f.PathKey.Inode == 0 {
			f.SetBasenameStr("")
		} else if fh.resolvers != nil && fh.resolvers.PathResolver != nil {
			if basename := fh.resolvers.PathResolver.ResolveBasename(&f.FileFields); basename != "" {
				f.SetBasenameStr(basename)
			} else if dentryPath, err := fh.resolvers.PathResolver.ResolveDentryFilePath(&f.FileFields); err == nil && dentryPath != "" && dentryPath != "/" {
				f.SetBasenameStr(path.Base(dentryPath))
			}
		}
	}
	return f.BasenameStr
}

// ResolveFileFilesystem resolves the filesystem a file resides in
func (fh *EBPFFieldHandlers) ResolveFileFilesystem(ev *model.Event, f *model.FileEvent) string {
	if f.Filesystem == "" {
		if f.IsFileless() {
			f.Filesystem = model.TmpFS
		} else if f.PathKey.MountID == 0 && isFailedSyscallUnresolvedFile(ev, f) {
			f.Filesystem = model.UnknownFS
		} else {
			fs, err := fh.resolvers.MountResolver.ResolveFilesystem(f.FileFields.MountID, ev.PIDContext.Pid)
			if err != nil && f.PathResolutionError == nil {
				ev.SetPathResolutionError(f, filesystemResolutionError(f.FileFields.MountID, ev.PIDContext.Pid, err))
			}
			f.Filesystem = fs
		}
	}
	return f.Filesystem
}

func isFailedSyscallUnresolvedFile(ev *model.Event, f *model.FileEvent) bool {
	if ev == nil || f.PathKey.Inode != 0 {
		return false
	}
	switch ev.GetEventType() {
	case model.FileOpenEventType:
		return ev.Open.Retval < 0 && f == &ev.Open.File
	case model.FileMkdirEventType:
		return ev.Mkdir.Retval < 0 && f == &ev.Mkdir.File
	case model.FileRmdirEventType:
		return ev.Rmdir.Retval < 0 && f == &ev.Rmdir.File
	case model.FileUnlinkEventType:
		return ev.Unlink.Retval < 0 && f == &ev.Unlink.File
	case model.FileRenameEventType:
		return ev.Rename.Retval < 0 && (f == &ev.Rename.Old || f == &ev.Rename.New)
	case model.FileChdirEventType:
		return ev.Chdir.Retval < 0 && f == &ev.Chdir.File
	case model.FileChmodEventType:
		return ev.Chmod.Retval < 0 && f == &ev.Chmod.File
	case model.FileChownEventType:
		return ev.Chown.Retval < 0 && f == &ev.Chown.File
	case model.FileUtimesEventType:
		return ev.Utimes.Retval < 0 && f == &ev.Utimes.File
	case model.FileLinkEventType:
		return ev.Link.Retval < 0 && (f == &ev.Link.Source || f == &ev.Link.Target)
	case model.FileSetXAttrEventType:
		return ev.SetXAttr.Retval < 0 && f == &ev.SetXAttr.File
	case model.FileRemoveXAttrEventType:
		return ev.RemoveXAttr.Retval < 0 && f == &ev.RemoveXAttr.File
	case model.MMapEventType:
		return ev.MMap.Retval < 0 && f == &ev.MMap.File
	case model.LoadModuleEventType:
		return ev.LoadModule.Retval < 0 && f == &ev.LoadModule.File
	case model.SpliceEventType:
		return ev.Splice.Retval < 0 && f == &ev.Splice.File
	}
	return false
}

// filesystemResolutionError returns the error of a filesystem that couldn't be resolved, not critical on a
// kernel-internal mount, where the dentry path of the file is all there is
func filesystemResolutionError(mountID uint32, pid uint32, err error) error {
	err = fmt.Errorf("filesystem resolution failed (mount_id=%d, pid=%d): %w", mountID, pid, err)
	if errors.Is(err, mount.ErrMountKernelID) {
		return &spath.ErrPathResolutionNotCritical{Err: err}
	}
	return err
}

// ResolveProcessArgsFlags resolves the arguments flags of the event
func (fh *EBPFFieldHandlers) ResolveProcessArgsFlags(ev *model.Event, process *model.Process) (flags []string) {
	return args.ParseProcessFlags(fh.ResolveProcessArgv(ev, process))
}

// ResolveProcessArgsOptions resolves the arguments options of the event
func (fh *EBPFFieldHandlers) ResolveProcessArgsOptions(ev *model.Event, process *model.Process) (options []string) {
	return args.ParseProcessOptions(fh.ResolveProcessArgv(ev, process))
}

// ResolveFileFieldsInUpperLayer resolves whether the file is in an upper layer
func (fh *EBPFFieldHandlers) ResolveFileFieldsInUpperLayer(_ *model.Event, f *model.FileFields) bool {
	return f.IsInUpperLayer()
}

// ResolveXAttrName returns the string representation of the extended attribute name
func (fh *EBPFFieldHandlers) ResolveXAttrName(_ *model.Event, e *model.SetXAttrEvent) string {
	if len(e.Name) == 0 {
		e.Name, _ = model.UnmarshalString(e.NameRaw[:], 200)
	}
	return e.Name
}

// ResolveXAttrNamespace returns the string representation of the extended attribute namespace
func (fh *EBPFFieldHandlers) ResolveXAttrNamespace(ev *model.Event, e *model.SetXAttrEvent) string {
	if len(e.Namespace) == 0 {
		ns, _, found := strings.Cut(fh.ResolveXAttrName(ev, e), ".")
		if found {
			e.Namespace = ns
		}
	}
	return e.Namespace
}

// ResolveMountPointPath resolves a mount point path
func (fh *EBPFFieldHandlers) ResolveMountPointPath(ev *model.Event, e *model.MountEvent) string {
	if e.Detached {
		return "/"
	}
	if len(e.MountPointPath) == 0 {
		mountPointPath, _, _, err := fh.resolvers.MountResolver.ResolveMountPath(e.MountID, ev.PIDContext.Pid)
		if err != nil {
			e.MountPointPathResolutionError = err
			return ""
		}
		e.MountPointPath = mountPointPath
		e.MountPointPathResolutionError = nil
	}
	return e.MountPointPath
}

// ResolveMountSourcePath resolves a mount source path
func (fh *EBPFFieldHandlers) ResolveMountSourcePath(ev *model.Event, e *model.MountEvent) string {
	if e.BindSrcMountID != 0 && len(e.MountSourcePath) == 0 {
		bindSourceMountPath, _, _, err := fh.resolvers.MountResolver.ResolveMountPath(e.BindSrcMountID, ev.PIDContext.Pid)
		if err != nil {
			e.MountSourcePathResolutionError = err
			return ""
		}
		bindSourceMountRoot, _, _, err := fh.resolvers.MountResolver.ResolveMountRoot(e.BindSrcMountID, ev.PIDContext.Pid)
		if err != nil {
			e.MountSourcePathResolutionError = err
			return ""
		}
		rootStr, err := fh.resolvers.PathResolver.ResolveMountRoot(ev, &e.Mount)
		if err != nil {
			e.MountSourcePathResolutionError = err
			return ""
		}
		rootStr = mount.TrimMountRoot(rootStr, bindSourceMountRoot)
		e.MountSourcePath = path.Join(bindSourceMountPath, rootStr)
		e.MountSourcePathResolutionError = nil
	}
	return e.MountSourcePath
}

// ResolveMountRootPath resolves a mount root path
func (fh *EBPFFieldHandlers) ResolveMountRootPath(ev *model.Event, e *model.MountEvent) string {
	if len(e.MountRootPath) == 0 {
		mountRootPath, _, _, err := fh.resolvers.MountResolver.ResolveMountRoot(e.MountID, ev.PIDContext.Pid)
		if err != nil {
			e.MountRootPathResolutionError = err
			return ""
		}
		e.MountRootPath = mountRootPath
		e.MountRootPathResolutionError = nil
	}
	return e.MountRootPath
}

// ResolveRights resolves the rights of a file
func (fh *EBPFFieldHandlers) ResolveRights(_ *model.Event, e *model.FileFields) int {
	return int(e.Mode) & (syscall.S_ISUID | syscall.S_ISGID | syscall.S_ISVTX | syscall.S_IRWXU | syscall.S_IRWXG | syscall.S_IRWXO)
}

// ResolveChownUID resolves the user id of a chown event to a username
func (fh *EBPFFieldHandlers) ResolveChownUID(ev *model.Event, e *model.ChownEvent) string {
	if len(e.User) == 0 {
		e.User, _ = fh.resolvers.UserGroupResolver.ResolveUser(int(e.UID), ev.ProcessContext.ContainerContext.ContainerID)
	}
	return e.User
}

// ResolveChownGID resolves the group id of a chown event to a group name
func (fh *EBPFFieldHandlers) ResolveChownGID(ev *model.Event, e *model.ChownEvent) string {
	if len(e.Group) == 0 {
		e.Group, _ = fh.resolvers.UserGroupResolver.ResolveGroup(int(e.GID), ev.ProcessContext.ContainerContext.ContainerID)
	}
	return e.Group
}

// ResolveProcessArgv0 resolves the first arg of the event
func (fh *EBPFFieldHandlers) ResolveProcessArgv0(_ *model.Event, process *model.Process) string {
	arg0, _ := sprocess.GetProcessArgv0(process)
	return arg0
}

// ResolveProcessArgs resolves the args of the event
func (fh *EBPFFieldHandlers) ResolveProcessArgs(ev *model.Event, process *model.Process) string {
	if process.Args == "" {
		process.Args = strings.Join(fh.ResolveProcessArgv(ev, process), " ")
	}
	return process.Args
}

// ResolveProcessArgsScrubbed resolves the args of the event
func (fh *EBPFFieldHandlers) ResolveProcessArgsScrubbed(ev *model.Event, process *model.Process) string {
	if process.ArgsScrubbed == "" {
		process.ArgsScrubbed = strings.Join(fh.ResolveProcessArgvScrubbed(ev, process), " ")
	}
	return process.ArgsScrubbed
}

// ResolveProcessArgv resolves the unscrubbed args of the process as an array. Use with caution.
func (fh *EBPFFieldHandlers) ResolveProcessArgv(_ *model.Event, process *model.Process) []string {
	argv, _ := sprocess.GetProcessArgv(process)
	return argv
}

// ResolveProcessArgvScrubbed resolves the args of the process as an array
func (fh *EBPFFieldHandlers) ResolveProcessArgvScrubbed(_ *model.Event, process *model.Process) []string {
	argv, _ := fh.resolvers.ProcessResolver.GetProcessArgvScrubbed(process)
	return argv
}

// ResolveProcessEnvp resolves the envp of the event as an array
func (fh *EBPFFieldHandlers) ResolveProcessEnvp(_ *model.Event, process *model.Process) []string {
	envp, _ := fh.resolvers.ProcessResolver.GetProcessEnvp(process)
	return envp
}

// ResolveProcessEnv resolves the environment variables of the process, by name
func (fh *EBPFFieldHandlers) ResolveProcessEnv(_ *model.Event, process *model.Process) map[string]string {
	if process.EnvsEntry == nil {
		return process.Env
	}
	return process.EnvsEntry.KeyValues()
}

// ResolveProcessArgsTruncated returns whether the args are truncated
func (fh *EBPFFieldHandlers) ResolveProcessArgsTruncated(_ *model.Event, process *model.Process) bool {
	_, truncated := sprocess.GetProcessArgv(process)
	return truncated
}

// ResolveProcessEnvsTruncated returns whether the envs are truncated
func (fh *EBPFFieldHandlers) ResolveProcessEnvsTruncated(_ *model.Event, process *model.Process) bool {
	_, truncated := fh.resolvers.ProcessResolver.GetProcessEnvs(process)
	return truncated
}

// ResolveProcessEnvs resolves the unscrubbed envs of the event. Use with caution.
func (fh *EBPFFieldHandlers) ResolveProcessEnvs(_ *model.Event, process *model.Process) []string {
	envs, _ := fh.resolvers.ProcessResolver.GetProcessEnvs(process)
	return envs
}

// ResolveProcessIsThread returns true is the process is a thread
func (fh *EBPFFieldHandlers) ResolveProcessIsThread(_ *model.Event, process *model.Process) bool {
	return !process.IsExec
}

// ResolveSetuidUser resolves the user of the Setuid event
func (fh *EBPFFieldHandlers) ResolveSetuidUser(ev *model.Event, e *model.SetuidEvent) string {
	if len(e.User) == 0 {
		e.User, _ = fh.resolvers.UserGroupResolver.ResolveUser(int(e.UID), ev.ProcessContext.ContainerContext.ContainerID)
	}
	return e.User
}

// ResolveSetuidEUser resolves the effective user of the Setuid event
func (fh *EBPFFieldHandlers) ResolveSetuidEUser(ev *model.Event, e *model.SetuidEvent) string {
	if len(e.EUser) == 0 {
		e.EUser, _ = fh.resolvers.UserGroupResolver.ResolveUser(int(e.EUID), ev.ProcessContext.ContainerContext.ContainerID)
	}
	return e.EUser
}

// ResolveSetuidFSUser resolves the file-system user of the Setuid event
func (fh *EBPFFieldHandlers) ResolveSetuidFSUser(ev *model.Event, e *model.SetuidEvent) string {
	if len(e.FSUser) == 0 {
		e.FSUser, _ = fh.resolvers.UserGroupResolver.ResolveUser(int(e.FSUID), ev.ProcessContext.ContainerContext.ContainerID)
	}
	return e.FSUser
}

// ResolveSetgidGroup resolves the group of the Setgid event
func (fh *EBPFFieldHandlers) ResolveSetgidGroup(ev *model.Event, e *model.SetgidEvent) string {
	if len(e.Group) == 0 {
		e.Group, _ = fh.resolvers.UserGroupResolver.ResolveUser(int(e.GID), ev.ProcessContext.ContainerContext.ContainerID)
	}
	return e.Group
}

// ResolveSetgidEGroup resolves the effective group of the Setgid event
func (fh *EBPFFieldHandlers) ResolveSetgidEGroup(ev *model.Event, e *model.SetgidEvent) string {
	if len(e.EGroup) == 0 {
		e.EGroup, _ = fh.resolvers.UserGroupResolver.ResolveUser(int(e.EGID), ev.ProcessContext.ContainerContext.ContainerID)
	}
	return e.EGroup
}

// ResolveSetgidFSGroup resolves the file-system group of the Setgid event
func (fh *EBPFFieldHandlers) ResolveSetgidFSGroup(ev *model.Event, e *model.SetgidEvent) string {
	if len(e.FSGroup) == 0 {
		e.FSGroup, _ = fh.resolvers.UserGroupResolver.ResolveUser(int(e.FSGID), ev.ProcessContext.ContainerContext.ContainerID)
	}
	return e.FSGroup
}

// ResolveSELinuxBoolName resolves the boolean name of the SELinux event
func (fh *EBPFFieldHandlers) ResolveSELinuxBoolName(_ *model.Event, e *model.SELinuxEvent) string {
	if e.EventKind != model.SELinuxBoolChangeEventKind {
		return ""
	}

	if len(e.BoolName) == 0 {
		e.BoolName = fh.resolvers.PathResolver.ResolveBasename(&e.File.FileFields)
	}
	return e.BoolName
}

// ResolveFileFieldsGroup resolves the group id of the file to a group name
func (fh *EBPFFieldHandlers) ResolveFileFieldsGroup(ev *model.Event, e *model.FileFields) string {
	if len(e.Group) == 0 {
		e.Group, _ = fh.resolvers.UserGroupResolver.ResolveGroup(int(e.GID), ev.ProcessContext.ContainerContext.ContainerID)
	}
	return e.Group
}

// ResolveNetworkDeviceIfName returns the network iterface name from the network context
func (fh *EBPFFieldHandlers) ResolveNetworkDeviceIfName(_ *model.Event, device *model.NetworkDeviceContext) string {
	if len(device.IfName) == 0 && fh.resolvers.TCResolver != nil {
		ifName, ok := fh.resolvers.TCResolver.ResolveNetworkDeviceIfName(device.IfIndex, device.NetNS)
		if ok {
			device.IfName = ifName
		}
	}

	return device.IfName
}

// ResolveFileFieldsUser resolves the user id of the file to a username
func (fh *EBPFFieldHandlers) ResolveFileFieldsUser(ev *model.Event, e *model.FileFields) string {
	if len(e.User) == 0 {
		e.User, _ = fh.resolvers.UserGroupResolver.ResolveUser(int(e.UID), ev.ProcessContext.ContainerContext.ContainerID)
	}
	return e.User
}

// ResolveEventTimestamp resolves the monolitic kernel event timestamp to an absolute time
func (fh *EBPFFieldHandlers) ResolveEventTimestamp(ev *model.Event, e *model.BaseEvent) int {
	return int(fh.ResolveEventTime(ev, e).UnixNano())
}

// ResolveEventTime resolves the monolitic kernel event timestamp to an absolute time
func (fh *EBPFFieldHandlers) ResolveEventTime(ev *model.Event, _ *model.BaseEvent) time.Time {
	if ev.Timestamp.IsZero() {
		fh := ev.FieldHandlers.(*EBPFFieldHandlers)

		ev.Timestamp = fh.resolvers.TimeResolver.ResolveMonotonicTimestamp(ev.TimestampRaw)
		if ev.Timestamp.IsZero() {
			ev.Timestamp = time.Now()
		}
	}
	return ev.Timestamp
}

// ResolveAsync resolves the async flag
func (fh *EBPFFieldHandlers) ResolveAsync(ev *model.Event) bool {
	ev.Async = ev.Flags&model.EventFlagsAsync > 0
	return ev.Async
}

func (fh *EBPFFieldHandlers) resolveSBOMFields(ev *model.Event, f *model.FileEvent) {
	if fh.resolvers.SBOMResolver == nil {
		return
	}

	// Force the resolution of file path to be able to map to a package provided file
	if fh.ResolveFilePath(ev, f) == "" {
		return
	}

	if pkg := fh.resolvers.SBOMResolver.LookupPackage(ev.ProcessContext, f); pkg != nil {
		f.PkgName = pkg.Name
		f.PkgVersion = pkg.Version
		f.PkgEpoch = pkg.Epoch
		f.PkgRelease = pkg.Release
		f.PkgSrcVersion = pkg.SrcVersion
		f.PkgSrcEpoch = pkg.SrcEpoch
		f.PkgSrcRelease = pkg.SrcRelease
	}
}

// ResolvePackageName resolves the name of the package providing this file
func (fh *EBPFFieldHandlers) ResolvePackageName(ev *model.Event, f *model.FileEvent) string {
	if f.PkgName == "" {
		fh.resolveSBOMFields(ev, f)
	}
	return f.PkgName
}

// ResolvePackageVersion resolves the version of the package providing this file
func (fh *EBPFFieldHandlers) ResolvePackageVersion(ev *model.Event, f *model.FileEvent) string {
	if f.PkgVersion == "" {
		fh.resolveSBOMFields(ev, f)
	}
	return f.PkgVersion
}

// ResolvePackageEpoch resolves the epoch of the package providing this file
func (fh *EBPFFieldHandlers) ResolvePackageEpoch(ev *model.Event, f *model.FileEvent) int {
	if f.PkgEpoch == 0 {
		fh.resolveSBOMFields(ev, f)
	}
	return f.PkgEpoch
}

// ResolvePackageRelease resolves the release of the package providing this file
func (fh *EBPFFieldHandlers) ResolvePackageRelease(ev *model.Event, f *model.FileEvent) string {
	if f.PkgRelease == "" {
		fh.resolveSBOMFields(ev, f)
	}
	return f.PkgRelease
}

// ResolvePackageSourceVersion resolves the version of the source package of the package providing this file
func (fh *EBPFFieldHandlers) ResolvePackageSourceVersion(ev *model.Event, f *model.FileEvent) string {
	if f.PkgSrcVersion == "" {
		fh.resolveSBOMFields(ev, f)
	}
	return f.PkgSrcVersion
}

// ResolvePackageSourceEpoch resolves the epoch of the source package of the package providing this file
func (fh *EBPFFieldHandlers) ResolvePackageSourceEpoch(ev *model.Event, f *model.FileEvent) int {
	if f.PkgSrcEpoch == 0 {
		fh.resolveSBOMFields(ev, f)
	}
	return f.PkgSrcEpoch
}

// ResolvePackageSourceRelease resolves the release of the source package of the package providing this file
func (fh *EBPFFieldHandlers) ResolvePackageSourceRelease(ev *model.Event, f *model.FileEvent) string {
	if f.PkgSrcRelease == "" {
		fh.resolveSBOMFields(ev, f)
	}
	return f.PkgSrcRelease
}

// ResolveModuleArgv resolves the unscrubbed args of the module as an array. Use with caution.
func (fh *EBPFFieldHandlers) ResolveModuleArgv(_ *model.Event, module *model.LoadModuleEvent) []string {
	// strings.Split return [""] if args is empty, so we do a manual check before
	if len(module.Args) == 0 {
		module.Argv = nil
		return module.Argv
	}

	module.Argv = strings.Split(module.Args, " ")
	if module.ArgsTruncated {
		module.Argv = module.Argv[:len(module.Argv)-1]
	}
	return module.Argv
}

// ResolveModuleArgs resolves the correct args if the arguments were truncated, if not return module.Args
func (fh *EBPFFieldHandlers) ResolveModuleArgs(_ *model.Event, module *model.LoadModuleEvent) string {
	if module.ArgsTruncated {
		argsTmp := strings.Split(module.Args, " ")
		argsTmp = argsTmp[:len(argsTmp)-1]
		return strings.Join(argsTmp, " ")
	}
	return module.Args
}

// ResolveHashesFromEvent resolves the hashes of the requested event
func (fh *EBPFFieldHandlers) ResolveHashesFromEvent(ev *model.Event, f *model.FileEvent) []string {
	return fh.resolvers.HashResolver.ComputeHashesFromEvent(ev, f, 0)
}

// ResolveHashes resolves the hashes of the requested file event
func (fh *EBPFFieldHandlers) ResolveHashes(eventType model.EventType, process *model.Process, file *model.FileEvent) []string {
	return fh.resolvers.HashResolver.ComputeHashes(eventType, process, file, 0)
}

// ResolveCGroupVersion resolves the version of the cgroup API
func (fh *EBPFFieldHandlers) ResolveCGroupVersion(ev *model.Event, e *model.CGroupContext) int {
	if e.CGroupVersion == 0 {
		if filesystem, _ := fh.resolvers.MountResolver.ResolveFilesystem(e.CGroupPathKey.MountID, ev.PIDContext.Pid); filesystem == "cgroup2" {
			e.CGroupVersion = 2
		} else {
			e.CGroupVersion = 1
		}
	}
	return e.CGroupVersion
}

// ResolveContainerID resolves the container ID of the event
func (fh *EBPFFieldHandlers) ResolveContainerID(ev *model.Event, e *model.ContainerContext) string {
	if len(e.ContainerID) == 0 {
		if entry, _ := fh.ResolveProcessCacheEntry(ev, nil); entry != nil {
			e.ContainerID = containerutils.ContainerID(entry.ProcessContext.ContainerContext.ContainerID)
			return string(e.ContainerID)
		}
	}
	return string(e.ContainerID)
}

// ResolveContainerTags resolves the container tags of the event
func (fh *EBPFFieldHandlers) ResolveContainerTags(_ *model.Event, e *model.ContainerContext) []string {
	if len(e.Tags) == 0 && e.ContainerID != "" {
		e.Tags = fh.resolvers.TagsResolver.Resolve(e.ContainerID)
	}
	return e.Tags
}

// ResolveProcessContainerID resolves the container ID of the event
func (fh *EBPFFieldHandlers) ResolveProcessContainerID(ev *model.Event, _ *model.Process) string {
	return fh.ResolveContainerID(ev, &ev.ProcessContext.ContainerContext)
}

// ResolveProcessCreatedAt resolves process creation time
func (fh *EBPFFieldHandlers) ResolveProcessCreatedAt(_ *model.Event, e *model.Process) int {
	return int(e.ExecTime.UnixNano())
}

// ResolveK8SUserSessionContext resolves and updates the provided user session context
func (fh *EBPFFieldHandlers) ResolveK8SUserSessionContext(event *model.Event, evtCtx *model.K8SSessionContext) {
	if !evtCtx.K8SResolved {
		id := evtCtx.K8SSessionID
		if id == 0 {
			id = event.ProcessContext.UserSessionID
		}
		ctx := fh.resolvers.UserSessionsResolver.ResolveK8SUserSession(id)
		if ctx != nil {
			*evtCtx = *ctx
		}
	}
}

// ResolveFileMetadata resolves file metadata
func (fh *EBPFFieldHandlers) ResolveFileMetadata(event *model.Event) *model.FileMetadata {
	if !fh.resolvers.FileMetadataResolver.Enabled {
		return nil
	}
	if event.Type == uint32(model.ExecEventType) {
		if event.Exec.FileMetadata.Resolved {
			return &event.Exec.FileMetadata
		}
		metadata, err := fh.resolvers.FileMetadataResolver.ResolveFileMetadata(event, &event.Exec.Process.FileEvent)
		if err != nil || metadata == nil {
			seclog.Debugf("failed to resolve exec binary metadata: %s", err)
			return nil
		}
		event.Exec.FileMetadata = *metadata
		event.Exec.FileMetadata.Resolved = true
		return metadata
	}
	return nil
}

// ResolveFileMetadataSize resolves file metadata size
func (fh *EBPFFieldHandlers) ResolveFileMetadataSize(event *model.Event, _ *model.FileMetadata) int {
	fm := fh.ResolveFileMetadata(event)
	if fm != nil {
		return int(fm.Size)
	}
	return 0
}

// ResolveFileMetadataType resolves file metadata type
func (fh *EBPFFieldHandlers) ResolveFileMetadataType(event *model.Event, _ *model.FileMetadata) int {
	fm := fh.ResolveFileMetadata(event)
	if fm != nil {
		return int(fm.Type)
	}
	return 0
}

// ResolveFileMetadataIsExecutable resolves file metadata is_executable
func (fh *EBPFFieldHandlers) ResolveFileMetadataIsExecutable(event *model.Event, _ *model.FileMetadata) bool {
	fm := fh.ResolveFileMetadata(event)
	if fm != nil {
		return fm.IsExecutable
	}
	return false
}

// ResolveFileMetadataArchitecture resolves file metadata architecture
func (fh *EBPFFieldHandlers) ResolveFileMetadataArchitecture(event *model.Event, _ *model.FileMetadata) int {
	fm := fh.ResolveFileMetadata(event)
	if fm != nil {
		return int(fm.Architecture)
	}
	return 0
}

// ResolveFileMetadataABI resolves file metadata ABI
func (fh *EBPFFieldHandlers) ResolveFileMetadataABI(event *model.Event, _ *model.FileMetadata) int {
	fm := fh.ResolveFileMetadata(event)
	if fm != nil {
		return int(fm.ABI)
	}
	return 0
}

// ResolveFileMetadataIsUPXPacked resolves file metadata is_upx_packed
func (fh *EBPFFieldHandlers) ResolveFileMetadataIsUPXPacked(event *model.Event, _ *model.FileMetadata) bool {
	fm := fh.ResolveFileMetadata(event)
	if fm != nil {
		return fm.IsUPXPacked
	}
	return false
}

// ResolveFileMetadataCompression resolves file metadata compression
func (fh *EBPFFieldHandlers) ResolveFileMetadataCompression(event *model.Event, _ *model.FileMetadata) int {
	fm := fh.ResolveFileMetadata(event)
	if fm != nil {
		return int(fm.Compression)
	}
	return 0
}

// ResolveFileMetadataIsGarbleObfuscated resolves file metadata is_garble_obfuscated
func (fh *EBPFFieldHandlers) ResolveFileMetadataIsGarbleObfuscated(event *model.Event, _ *model.FileMetadata) bool {
	fm := fh.ResolveFileMetadata(event)
	if fm != nil {
		return fm.IsGarbleObfuscated
	}
	return false
}

// ResolveK8SUsername resolves the k8s username of the event
func (fh *EBPFFieldHandlers) ResolveK8SUsername(event *model.Event, evtCtx *model.K8SSessionContext) string {
	fh.ResolveK8SUserSessionContext(event, evtCtx)
	return evtCtx.K8SUsername
}

// ResolveK8SUID resolves the k8s UID of the event
func (fh *EBPFFieldHandlers) ResolveK8SUID(event *model.Event, evtCtx *model.K8SSessionContext) string {
	fh.ResolveK8SUserSessionContext(event, evtCtx)
	return evtCtx.K8SUID
}

// ResolveK8SGroups resolves the k8s groups of the event
func (fh *EBPFFieldHandlers) ResolveK8SGroups(event *model.Event, evtCtx *model.K8SSessionContext) []string {
	fh.ResolveK8SUserSessionContext(event, evtCtx)
	return evtCtx.K8SGroups
}

// ResolveProcessCmdArgv resolves the command line
func (fh *EBPFFieldHandlers) ResolveProcessCmdArgv(ev *model.Event, process *model.Process) []string {
	cmdline := []string{fh.ResolveProcessArgv0(ev, process)}
	return append(cmdline, fh.ResolveProcessArgv(ev, process)...)
}

// ResolveAWSSecurityCredentials resolves and updates the AWS security credentials of the input process entry
func (fh *EBPFFieldHandlers) ResolveAWSSecurityCredentials(e *model.Event, process *model.Process) []model.AWSSecurityCredentials {
	return fh.resolvers.ProcessResolver.FetchAWSSecurityCredentials(e, process)
}

// ResolveSyscallCtxArgs resolve syscall ctx
func (fh *EBPFFieldHandlers) ResolveSyscallCtxArgs(_ *model.Event, e *model.SyscallContext) {
	if !e.Resolved {
		err := fh.resolvers.SyscallCtxResolver.Resolve(e.ID, e)
		if err != nil {
			return
		}
		e.Resolved = true
	}
}

// ResolveSyscallCtxArgsStr1 resolve syscall ctx
func (fh *EBPFFieldHandlers) ResolveSyscallCtxArgsStr1(ev *model.Event, e *model.SyscallContext) string {
	fh.ResolveSyscallCtxArgs(ev, e)
	return e.StrArg1
}

// ResolveSyscallCtxArgsStr2 resolve syscall ctx
func (fh *EBPFFieldHandlers) ResolveSyscallCtxArgsStr2(ev *model.Event, e *model.SyscallContext) string {
	fh.ResolveSyscallCtxArgs(ev, e)
	return e.StrArg2
}

// ResolveSyscallCtxArgsStr3 resolve syscall ctx
func (fh *EBPFFieldHandlers) ResolveSyscallCtxArgsStr3(ev *model.Event, e *model.SyscallContext) string {
	fh.ResolveSyscallCtxArgs(ev, e)
	return e.StrArg3
}

// ResolveSyscallCtxArgsInt1 resolve syscall ctx
func (fh *EBPFFieldHandlers) ResolveSyscallCtxArgsInt1(ev *model.Event, e *model.SyscallContext) int {
	fh.ResolveSyscallCtxArgs(ev, e)
	return int(e.IntArg1)
}

// ResolveSyscallCtxArgsInt2 resolve syscall ctx
func (fh *EBPFFieldHandlers) ResolveSyscallCtxArgsInt2(ev *model.Event, e *model.SyscallContext) int {
	fh.ResolveSyscallCtxArgs(ev, e)
	return int(e.IntArg2)
}

// ResolveSyscallCtxArgsInt3 resolve syscall ctx
func (fh *EBPFFieldHandlers) ResolveSyscallCtxArgsInt3(ev *model.Event, e *model.SyscallContext) int {
	fh.ResolveSyscallCtxArgs(ev, e)
	return int(e.IntArg3)
}

// ResolveSpanContext completes the parts of the event span context that the
// kernel only left a reference to. Runs lazily during serialization or for fork and exec.
func (fh *EBPFFieldHandlers) ResolveSpanContext(ev *model.Event) *model.SpanContext {
	fh.resolveGoLabelsSpanContext(ev)
	fh.resolveOTelSpanAttrs(ev)
	propagateSpanContext(ev)

	return &ev.SpanContext
}

// resolveGoLabelsSpanContext fills the span/trace ids from the Go pprof labels id.
func (fh *EBPFFieldHandlers) resolveGoLabelsSpanContext(ev *model.Event) {
	// nothing to do once the lookup ran, when the kernel already filled the ids
	// in, or when it captured no labels snapshot for this event
	if ev.GoLabels.Resolved || ev.SpanContext.SpanID != 0 || ev.GoLabels.ID == 0 || fh.resolvers.GoLabelsCtxResolver == nil {
		return
	}
	ev.GoLabels.Resolved = true

	spanID, traceID, err := fh.resolvers.GoLabelsCtxResolver.Resolve(ev.GoLabels.ID)
	fh.resolvers.ProcessResolver.CountGoLabelsLookup(err)
	if err != nil {
		seclog.Tracef("unable to resolve the go labels span context: %s", err)
		return
	}

	ev.SpanContext.SpanID = spanID
	ev.SpanContext.TraceID = traceID
}

// resolveOTelSpanAttrs fills the event attributes from the OTel thread local
// context record snapshot the kernel staged under ExtraAttrsID.
func (fh *EBPFFieldHandlers) resolveOTelSpanAttrs(ev *model.Event) {
	if !ev.SpanContext.HasExtraAttrs {
		return
	}
	ev.SpanContext.HasExtraAttrs = false
	if fh.resolvers.OTelAttrsResolver == nil {
		return
	}

	rawAttrs, err := fh.resolvers.OTelAttrsResolver.Resolve(ev.SpanContext.ExtraAttrsID)
	fh.resolvers.ProcessResolver.CountOTelAttrsLookup(err)
	if err != nil {
		seclog.Tracef("unable to resolve the otel span attributes: %s", err)
		return
	}
	if len(rawAttrs) == 0 {
		return
	}

	ev.SpanContext.Attributes = otelthreadctx.NamedAttributes(fh.otelAttributeKeyNames(ev), rawAttrs)
}

// otelAttributeKeyNames returns the ordered key names the process published, which
// the key indices of a record index into. The list lands on the cache entry that
// was current when the process published its context, so an entry created by a
// later exec carries none and the lookup has to walk up to an ancestor.
func (fh *EBPFFieldHandlers) otelAttributeKeyNames(ev *model.Event) []string {
	if ev.ProcessContext == nil {
		return nil
	}

	fh.resolvers.ProcessResolver.RLock()
	defer fh.resolvers.ProcessResolver.RUnlock()

	if keyNames := ev.ProcessContext.Process.Tracer.ThreadlocalAttributeKeys; len(keyNames) > 0 {
		return keyNames
	}

	for pce := ev.ProcessContext.Ancestor; pce != nil; pce = pce.Ancestor {
		if keyNames := pce.Process.Tracer.ThreadlocalAttributeKeys; len(keyNames) > 0 {
			return keyNames
		}
	}

	return nil
}

// ResolveOnDemandName resolves the on-demand event name
func (fh *EBPFFieldHandlers) ResolveOnDemandName(_ *model.Event, e *model.OnDemandEvent) string {
	if fh.onDemand == nil {
		return ""
	}
	if len(e.Name) != 0 {
		return e.Name
	}
	e.Name = fh.onDemand.getHookNameFromID(int(e.ID))
	return e.Name
}

func resolveOnDemandArgStr(e *model.OnDemandEvent, index int) string {
	if !(1 <= index && index <= model.OnDemandParsedArgsCount) {
		panic(fmt.Sprintf("index must be between 1 and %d", model.OnDemandParsedArgsCount))
	}

	start := (index - 1) * model.OnDemandPerArgSize
	data := e.Data[start : start+model.OnDemandPerArgSize]
	return model.NullTerminatedString(data)
}

func resolveOnDemandArgUint(e *model.OnDemandEvent, index int) int {
	if !(1 <= index && index <= model.OnDemandParsedArgsCount) {
		panic(fmt.Sprintf("index must be between 1 and %d", model.OnDemandParsedArgsCount))
	}

	start := (index - 1) * model.OnDemandPerArgSize
	return int(binary.NativeEndian.Uint64(e.Data[start : start+8]))
}

// ResolveOnDemandArg1Str resolves the string value of the first argument of hooked function
func (fh *EBPFFieldHandlers) ResolveOnDemandArg1Str(_ *model.Event, e *model.OnDemandEvent) string {
	return resolveOnDemandArgStr(e, 1)
}

// ResolveOnDemandArg1Uint resolves the uint value of the first argument of hooked function
func (fh *EBPFFieldHandlers) ResolveOnDemandArg1Uint(_ *model.Event, e *model.OnDemandEvent) int {
	return resolveOnDemandArgUint(e, 1)
}

// ResolveOnDemandArg2Str resolves the string value of the second argument of hooked function
func (fh *EBPFFieldHandlers) ResolveOnDemandArg2Str(_ *model.Event, e *model.OnDemandEvent) string {
	return resolveOnDemandArgStr(e, 2)
}

// ResolveOnDemandArg2Uint resolves the uint value of the second argument of hooked function
func (fh *EBPFFieldHandlers) ResolveOnDemandArg2Uint(_ *model.Event, e *model.OnDemandEvent) int {
	return resolveOnDemandArgUint(e, 2)
}

// ResolveOnDemandArg3Str resolves the string value of the third argument of hooked function
func (fh *EBPFFieldHandlers) ResolveOnDemandArg3Str(_ *model.Event, e *model.OnDemandEvent) string {
	return resolveOnDemandArgStr(e, 3)
}

// ResolveOnDemandArg3Uint resolves the uint value of the third argument of hooked function
func (fh *EBPFFieldHandlers) ResolveOnDemandArg3Uint(_ *model.Event, e *model.OnDemandEvent) int {
	return resolveOnDemandArgUint(e, 3)
}

// ResolveOnDemandArg4Str resolves the string value of the fourth argument of hooked function
func (fh *EBPFFieldHandlers) ResolveOnDemandArg4Str(_ *model.Event, e *model.OnDemandEvent) string {
	return resolveOnDemandArgStr(e, 4)
}

// ResolveOnDemandArg4Uint resolves the uint value of the fourth argument of hooked function
func (fh *EBPFFieldHandlers) ResolveOnDemandArg4Uint(_ *model.Event, e *model.OnDemandEvent) int {
	return resolveOnDemandArgUint(e, 4)
}

// ResolveOnDemandArg5Str resolves the string value of the fifth argument of hooked function
func (fh *EBPFFieldHandlers) ResolveOnDemandArg5Str(_ *model.Event, e *model.OnDemandEvent) string {
	return resolveOnDemandArgStr(e, 5)
}

// ResolveOnDemandArg5Uint resolves the uint value of the fifth argument of hooked function
func (fh *EBPFFieldHandlers) ResolveOnDemandArg5Uint(_ *model.Event, e *model.OnDemandEvent) int {
	return resolveOnDemandArgUint(e, 5)
}

// ResolveOnDemandArg6Str resolves the string value of the sixth argument of hooked function
func (fh *EBPFFieldHandlers) ResolveOnDemandArg6Str(_ *model.Event, e *model.OnDemandEvent) string {
	return resolveOnDemandArgStr(e, 6)
}

// ResolveOnDemandArg6Uint resolves the uint value of the sixth argument of hooked function
func (fh *EBPFFieldHandlers) ResolveOnDemandArg6Uint(_ *model.Event, e *model.OnDemandEvent) int {
	return resolveOnDemandArgUint(e, 6)
}

// ResolveProcessNSID resolves the process namespace ID
func (fh *EBPFFieldHandlers) ResolveProcessNSID(e *model.Event) (uint64, error) {
	if e.ProcessCacheEntry.Process.NSID != 0 {
		return e.ProcessCacheEntry.Process.NSID, nil
	}

	nsid, err := utils.GetProcessPidNamespace(e.ProcessCacheEntry.Process.Pid)
	if err != nil {
		return 0, err
	}
	e.ProcessCacheEntry.Process.NSID = nsid
	return nsid, nil
}

func (fh *EBPFFieldHandlers) resolveHostnames(ip net.IP) []string {
	if !fh.config.Probe.DNSResolutionEnabled {
		return nil
	}

	nip, ok := netip.AddrFromSlice(ip)
	if ok {
		return fh.resolvers.DNSResolver.HostListFromIP(nip)
	}
	return nil
}

// ResolveConnectHostnames resolves the hostnames of a connect event
func (fh *EBPFFieldHandlers) ResolveConnectHostnames(_ *model.Event, e *model.ConnectEvent) []string {
	if len(e.Hostnames) == 0 {
		e.Hostnames = fh.resolveHostnames(e.Addr.IPNet.IP)
	}

	return e.Hostnames
}

// ResolveAcceptHostnames resolves the hostnames of an accept event
func (fh *EBPFFieldHandlers) ResolveAcceptHostnames(_ *model.Event, e *model.AcceptEvent) []string {
	if len(e.Hostnames) == 0 {
		e.Hostnames = fh.resolveHostnames(e.Addr.IPNet.IP)
	}

	return e.Hostnames
}
func parseFilter(e *model.SetSockOptEvent) []bpf.RawInstruction {
	raw := []bpf.RawInstruction{}
	filterSize := 8
	sizeToRead := int(e.SizeToRead)
	actualNumberOfFilters := sizeToRead / filterSize
	rawFilter := e.RawFilter
	for i := range actualNumberOfFilters {
		offset := i * filterSize

		Code := binary.NativeEndian.Uint16(rawFilter[offset : offset+2])
		Jt := rawFilter[offset+2]
		Jf := rawFilter[offset+3]
		K := binary.NativeEndian.Uint32(rawFilter[offset+4 : offset+8])

		raw = append(raw, bpf.RawInstruction{
			Op: Code,
			Jt: Jt,
			Jf: Jf,
			K:  K,
		})
	}
	return raw
}

// ResolveSetSockOptFilterHash resolves the filter hash of a setsockopt event
func (fh *EBPFFieldHandlers) ResolveSetSockOptFilterHash(_ *model.Event, e *model.SetSockOptEvent) string {
	if len(e.FilterHash) == 0 {
		h := sha256.New()
		h.Write(e.RawFilter)
		bs := h.Sum(nil)
		e.FilterHash = hex.EncodeToString(bs)
		return e.FilterHash
	}
	return e.FilterHash
}

// ResolveSetSockOptFilterInstructions resolves the filter instructions of a setsockopt event
func (fh *EBPFFieldHandlers) ResolveSetSockOptFilterInstructions(_ *model.Event, e *model.SetSockOptEvent) string {
	if len(e.FilterInstructions) == 0 {
		raw := parseFilter(e)

		instructions, allDecoded := bpf.Disassemble(raw)
		if !allDecoded {
			seclog.Warnf("failed to decode setsockopt filter instructions: %s", e.FilterHash)
			return ""
		}

		for i, inst := range instructions {
			e.FilterInstructions += fmt.Sprintf("%03d: %s\n", i, inst)
		}

		return e.FilterInstructions
	}
	return e.FilterInstructions
}

// ResolveSetSockOptUsedImmediates resolves the immediates in the bpf filter of a setsockopt event
func (fh *EBPFFieldHandlers) ResolveSetSockOptUsedImmediates(_ *model.Event, e *model.SetSockOptEvent) []int {
	if e.UsedImmediates != nil {
		return e.UsedImmediates
	}
	raw := parseFilter(e)
	var kValues []int
	for _, inst := range raw {
		// Check if we load or branch on a magic value
		if !slices.Contains(kValues, int(inst.K)) {
			kValues = append(kValues, int(inst.K))
		}

	}
	e.UsedImmediates = kValues
	return e.UsedImmediates
}

// ResolveCapabilitiesAttempted resolves the accumulated attempted capabilities of a capabilities event
func (fh *EBPFFieldHandlers) ResolveCapabilitiesAttempted(evt *model.Event, ce *model.CapabilitiesEvent) int {
	attemptedCapabilities := int(ce.Attempted)
	if pce, resolved := fh.ResolveProcessCacheEntry(evt, nil); resolved && pce != nil {
		attemptedCapabilities |= int(pce.CapsAttempted)
	}
	return attemptedCapabilities
}

// ResolveCapabilitiesUsed resolves the accumulated used capabilities of a capabilities event
func (fh *EBPFFieldHandlers) ResolveCapabilitiesUsed(evt *model.Event, ce *model.CapabilitiesEvent) int {
	usedCapabilities := int(ce.Used)
	if pce, resolved := fh.ResolveProcessCacheEntry(evt, nil); resolved && pce != nil {
		usedCapabilities |= int(pce.CapsUsed)
	}
	return usedCapabilities
}

// ResolveCapabilitiesAttemptedHostUserNS resolves the accumulated attempted capabilities that were checked against the initial/host user namespace
func (fh *EBPFFieldHandlers) ResolveCapabilitiesAttemptedHostUserNS(evt *model.Event, ce *model.CapabilitiesEvent) int {
	attemptedCapabilities := int(ce.AttemptedHostUserNS)
	if pce, resolved := fh.ResolveProcessCacheEntry(evt, nil); resolved && pce != nil {
		attemptedCapabilities |= int(pce.CapsAttemptedHostUserNS)
	}
	return attemptedCapabilities
}

// ResolveCapabilitiesUsedHostUserNS resolves the accumulated used capabilities that were obtained from the initial/host user namespace
func (fh *EBPFFieldHandlers) ResolveCapabilitiesUsedHostUserNS(evt *model.Event, ce *model.CapabilitiesEvent) int {
	usedCapabilities := int(ce.UsedHostUserNS)
	if pce, resolved := fh.ResolveProcessCacheEntry(evt, nil); resolved && pce != nil {
		usedCapabilities |= int(pce.CapsUsedHostUserNS)
	}
	return usedCapabilities
}

// ResolveSSHClientIP resolves the ssh username of the event
func (fh *EBPFFieldHandlers) ResolveSSHClientIP(_ *model.Event, evtCtx *model.SSHSessionContext) net.IPNet {
	return evtCtx.SSHClientIP
}

// ResolveSSHClientPort resolves the public key of the event
func (fh *EBPFFieldHandlers) ResolveSSHClientPort(_ *model.Event, evtCtx *model.SSHSessionContext) int {
	return evtCtx.SSHClientPort
}

// ResolveSessionType resolves the session type of the event
func (fh *EBPFFieldHandlers) ResolveSessionType(e *model.Event, evtCtx *model.UserSessionContext) int {
	// Resolve K8S user session to have the ID if it exists
	fh.ResolveK8SUserSessionContext(e, &evtCtx.K8SSessionContext)
	var sessionType int
	if evtCtx.K8SSessionID != 0 {
		sessionType = int(usersession.UserSessionTypeK8S)
	} else if evtCtx.SSHSessionID != 0 {
		sessionType = int(usersession.UserSessionTypeSSH)
	} else {
		sessionType = int(usersession.UserSessionTypeUnknown)
	}
	evtCtx.SessionType = sessionType
	return sessionType
}

// ResolveSessionID resolves the session id of the event
func (fh *EBPFFieldHandlers) ResolveSessionID(e *model.Event, evtCtx *model.UserSessionContext) string {
	// Resolve K8S user session to have the ID if it exists
	fh.ResolveK8SUserSessionContext(e, &evtCtx.K8SSessionContext)
	var sessionID string
	if evtCtx.K8SSessionID != 0 {
		sessionID = strconv.FormatUint(uint64(evtCtx.K8SSessionID), 16)
	} else if evtCtx.SSHSessionID != 0 {
		sessionID = strconv.FormatUint(uint64(evtCtx.SSHSessionID), 16)
	} else {
		sessionID = ""
	}
	evtCtx.ID = sessionID
	return sessionID
}

// ResolveSessionIdentity resolves the user of the event
func (fh *EBPFFieldHandlers) ResolveSessionIdentity(e *model.Event, evtCtx *model.UserSessionContext) string {
	// Resolve K8S user session to have the ID if it exists
	fh.ResolveK8SUserSessionContext(e, &evtCtx.K8SSessionContext)
	var sessionIdentity string
	if evtCtx.K8SUsername != "" {
		sessionIdentity = evtCtx.K8SUsername
	} else if evtCtx.SSHClientPort != 0 {
		sessionIdentity = utils.GetIPStringFromIPNet(evtCtx.SSHClientIP) + ":" + strconv.Itoa(evtCtx.SSHClientPort)
	} else {
		sessionIdentity = e.ProcessContext.User
	}
	evtCtx.Identity = sessionIdentity
	return sessionIdentity
}

// ResolveSignature resolves the event signature
func (fh *EBPFFieldHandlers) ResolveSignature(e *model.Event) string {
	if e.Signature == "" && e.ProcessContext != nil {
		if sign, err := fh.resolvers.SignatureResolver.Sign(e.ProcessContext); err == nil && sign != "" {
			e.Signature = sign
		}
	}
	return e.Signature
}
