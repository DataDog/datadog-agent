// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package path holds path related files
package path

import (
	"errors"
	"fmt"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/security/resolvers/dentry"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/mount"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

type dentryResolver interface {
	ResolveName(pathKey model.PathKey, cache bool, caller dentry.Caller) string
	Resolve(pathKey model.PathKey, cache bool, caller dentry.Caller) (string, error)
	DelCacheEntriesForMountID(mountID uint32)
}

// Resolver describes a resolvers for path and file names
type Resolver struct {
	dentryResolver dentryResolver
	mountResolver  mount.ResolverInterface
}

// NewResolver returns a new path resolver
func NewResolver(dentryResolver *dentry.Resolver, mountResolver mount.ResolverInterface) *Resolver {
	r := &Resolver{mountResolver: mountResolver}
	if dentryResolver != nil {
		r.dentryResolver = dentryResolver
	}
	return r
}

// fileCaller returns the dentry resolution caller of a file, files with hard links bypass the dentry cache
func fileCaller(e *model.FileFields) dentry.Caller {
	if e.HasHardLinks() {
		return dentry.CallerFileHardLink
	}
	return dentry.CallerFile
}

// ResolveBasename resolves an inode/mount ID pair to a file basename
func (r *Resolver) ResolveBasename(e *model.FileFields) string {
	return r.dentryResolver.ResolveName(e.PathKey, !e.HasHardLinks(), fileCaller(e))
}

// ResolveDentryFilePath resolves an inode/mount ID pair to a path
func (r *Resolver) ResolveDentryFilePath(e *model.FileFields) (string, error) {
	pathStr, err := r.dentryResolver.Resolve(e.PathKey, !e.HasHardLinks(), fileCaller(e))
	if err != nil {
		if _, mountErr := r.mountResolver.IsMountIDValid(e.MountID); errors.Is(mountErr, mount.ErrMountKernelID) {
			return pathStr, &ErrPathResolutionNotCritical{Err: fmt.Errorf("dentry resolution failed (mount_id=%d invalid: %w): %w", e.MountID, mountErr, err)}
		}
		return pathStr, &ErrPathResolution{Err: fmt.Errorf("dentry resolution failed: %w", err)}
	}

	return pathStr, nil
}

// ResolveMountAttributes resolves the mount attributes of the mountpoint of a file
func (r *Resolver) ResolveMountAttributes(e *model.FileEvent, pidCtx *model.PIDContext) error {
	if e.MountVisibilityResolved || e.IsFileless() {
		return nil
	}

	mnt, _, _, err := r.mountResolver.ResolveMount(e.MountID, pidCtx.Pid)
	if err != nil {
		return fmt.Errorf("mount attribute resolution failed (mount_id=%d, pid=%d): %w", e.MountID, pidCtx.Pid, err)
	}

	e.MountVisibilityResolved = true
	e.MountVisible = mnt.Visible
	e.MountDetached = mnt.Detached
	e.Filesystem = mnt.FSType

	return nil
}

// ResolveFullFilePath resolves an inode/mount ID pair to a full path along with its mount path
func (r *Resolver) ResolveFullFilePath(e *model.FileFields, pidCtx *model.PIDContext) (string, string, model.MountSource, model.MountOrigin, error) {
	pathStr, err := r.ResolveDentryFilePath(e)
	if err != nil {
		return pathStr, "", model.MountSourceUnknown, model.MountOriginUnknown, err
	}

	return r.resolveFullFilePathWithDentry(pathStr, e, pidCtx)
}

// ResolveKernelFilePath returns the path the kernel resolved with bpf_d_path, which already includes the mount point,
// with the mount of the file.
func (r *Resolver) ResolveKernelFilePath(e *model.FileEvent, pidCtx *model.PIDContext) (string, string, model.MountSource, model.MountOrigin, error) {
	mountPath, source, origin, err := r.mountResolver.ResolveMountPath(e.MountID, pidCtx.Pid)
	if err != nil {
		return e.KernelPathnameStr, "", source, origin, &ErrPathResolutionNotCritical{Err: fmt.Errorf("mount path resolution failed for %q (mount_id=%d, pid=%d): %w", e.KernelPathnameStr, e.MountID, pidCtx.Pid, err)}
	}
	return e.KernelPathnameStr, mountPath, source, origin, nil
}

func (r *Resolver) resolveFullFilePathWithDentry(pathStr string, e *model.FileFields, pidCtx *model.PIDContext) (string, string, model.MountSource, model.MountOrigin, error) {
	if e.IsFileless() {
		return pathStr, "", model.MountSourceMountID, model.MountOriginEvent, nil
	}

	mountPath, source, origin, err := r.mountResolver.ResolveMountPath(e.MountID, pidCtx.Pid)
	if err != nil {
		if _, mountErr := r.mountResolver.IsMountIDValid(e.MountID); errors.Is(mountErr, mount.ErrMountKernelID) {
			return pathStr, "", source, origin, &ErrPathResolutionNotCritical{Err: fmt.Errorf("mount path resolution failed for dentry %q (mount_id=%d, pid=%d, mount_check=%w): %w", pathStr, e.MountID, pidCtx.Pid, mountErr, err)}
		}
		return pathStr, "", source, origin, &ErrPathResolution{Err: fmt.Errorf("mount path resolution failed for dentry %q (mount_id=%d, pid=%d): %w", pathStr, e.MountID, pidCtx.Pid, err)}
	}

	rootPath, source, origin, err := r.mountResolver.ResolveMountRoot(e.MountID, pidCtx.Pid)
	if err != nil {
		if _, mountErr := r.mountResolver.IsMountIDValid(e.MountID); errors.Is(mountErr, mount.ErrMountKernelID) {
			return pathStr, "", source, origin, &ErrPathResolutionNotCritical{Err: fmt.Errorf("mount root resolution failed for dentry %q on mount %q (mount_id=%d, pid=%d, mount_check=%w): %w", pathStr, mountPath, e.MountID, pidCtx.Pid, mountErr, err)}
		}
		return pathStr, "", source, origin, &ErrPathResolution{Err: fmt.Errorf("mount root resolution failed for dentry %q on mount %q (mount_id=%d, pid=%d): %w", pathStr, mountPath, e.MountID, pidCtx.Pid, err)}
	}

	prevMnt, _, _, _ := r.mountResolver.ResolveMount(e.MountID, pidCtx.Pid)
	staleReason := staleMountReason(e, prevMnt, pathStr, rootPath)
	dentryRetried := false
	if staleReason == mount.StaleMountReasonRootMismatch && r.dentryResolver != nil && !e.HasHardLinks() {
		dentryRetried = true
		if freshPath, dentryErr := r.dentryResolver.Resolve(e.PathKey, false, fileCaller(e)); dentryErr == nil && len(freshPath) > 0 {
			if freshPath != pathStr {
				r.dentryResolver.DelCacheEntriesForMountID(e.MountID)
				pathStr = freshPath
				staleReason = staleMountReason(e, prevMnt, pathStr, rootPath)
			}
		}
	}
	if staleReason != "" {
		replaced, syncErr := r.mountResolver.SyncMountIfStale(e.MountID, pidCtx.Pid, staleReason)
		if replaced && r.dentryResolver != nil {
			r.dentryResolver.DelCacheEntriesForMountID(e.MountID)
		}
		if syncErr != nil {
			return pathStr, "", source, origin, &ErrPathResolution{Err: fmt.Errorf("mount re-resolution failed for dentry %q (mount_id=%d, pid=%d, reason=%s): %w", pathStr, e.MountID, pidCtx.Pid, staleReason, syncErr)}
		}
		mountPath, source, origin, err = r.mountResolver.ResolveMountPath(e.MountID, pidCtx.Pid)
		if err != nil {
			return pathStr, "", source, origin, &ErrPathResolution{Err: fmt.Errorf("mount path re-resolution failed for dentry %q (mount_id=%d, pid=%d): %w", pathStr, e.MountID, pidCtx.Pid, err)}
		}
		rootPath, source, origin, err = r.mountResolver.ResolveMountRoot(e.MountID, pidCtx.Pid)
		if err != nil {
			return pathStr, "", source, origin, &ErrPathResolution{Err: fmt.Errorf("mount root re-resolution failed for dentry %q on mount %q (mount_id=%d, pid=%d): %w", pathStr, mountPath, e.MountID, pidCtx.Pid, err)}
		}
		mnt, _, _, _ := r.mountResolver.ResolveMount(e.MountID, pidCtx.Pid)
		mountReplaced := replaced || (prevMnt != nil && (mnt == nil || !mount.SameMountInstance(prevMnt, mnt)))
		if mountReplaced && !replaced && r.dentryResolver != nil {
			r.dentryResolver.DelCacheEntriesForMountID(e.MountID)
		}
		if r.dentryResolver != nil && (mountReplaced || !dentryRetried) {
			freshPath, dentryErr := r.dentryResolver.Resolve(e.PathKey, mountReplaced && !e.HasHardLinks(), fileCaller(e))
			if dentryErr == nil && len(freshPath) > 0 {
				if !mountReplaced && freshPath != pathStr {
					r.dentryResolver.DelCacheEntriesForMountID(e.MountID)
				}
				pathStr = freshPath
			} else if mountReplaced {
				if dentryErr != nil {
					return "", "", source, origin, &ErrPathResolution{Err: fmt.Errorf("dentry re-resolution failed after mount replacement (mount_id=%d, pid=%d): %w", e.MountID, pidCtx.Pid, dentryErr)}
				}
				return "", "", source, origin, &ErrPathResolution{Err: fmt.Errorf("dentry re-resolution returned empty path after mount replacement (mount_id=%d, pid=%d)", e.MountID, pidCtx.Pid)}
			}
		}
		if postSyncReason := staleMountReason(e, mnt, pathStr, rootPath); postSyncReason != "" {
			return pathStr, "", source, origin, &ErrPathResolution{Err: fmt.Errorf("dentry %q is inconsistent with mount %q (root=%q, mount_id=%d, pid=%d, reason=%s)", pathStr, mountPath, rootPath, e.MountID, pidCtx.Pid, postSyncReason)}
		}
	}

	// This aims to handle bind mounts
	pathStr = trimMountRoot(pathStr, rootPath)

	if mountPath != "/" {
		if pathStr != "/" {
			pathStr = mountPath + pathStr
		} else {
			pathStr = mountPath
		}
	}

	return pathStr, mountPath, source, origin, nil
}

func staleMountReason(e *model.FileFields, mnt *model.Mount, pathStr, rootPath string) string {
	if mnt == nil {
		return ""
	}
	inUpper := e.IsInUpperLayer() || e.InUpperLayer
	if inUpper && mnt.FSType != "" && mnt.FSType != "overlay" {
		return mount.StaleMountReasonUpperLayerMismatch
	}
	if !inUpper && e.Device != 0 && mnt.Device != 0 && mount.IsReliableDeviceFSType(mnt.FSType) && e.Device != mnt.Device {
		return mount.StaleMountReasonDeviceMismatch
	}
	if mount.IsReliableRootFSType(mnt.FSType) && !isPathConsistentWithMountRoot(pathStr, rootPath) {
		return mount.StaleMountReasonRootMismatch
	}
	return ""
}

func (r *Resolver) staleMountReason(e *model.FileFields, pid uint32, pathStr, rootPath string) string {
	mnt, _, _, _ := r.mountResolver.ResolveMount(e.MountID, pid)
	return staleMountReason(e, mnt, pathStr, rootPath)
}

func (r *Resolver) isStaleMount(e *model.FileFields, pid uint32, pathStr, rootPath string) bool {
	return r.staleMountReason(e, pid, pathStr, rootPath) != ""
}

func isPathConsistentWithMountRoot(pathStr, rootPath string) bool {
	return mount.IsPathConsistentWithMountRoot(pathStr, rootPath)
}

func trimMountRoot(pathStr, rootPath string) string {
	rootPath = mount.CleanMountRoot(rootPath)
	if rootPath != "/" && rootPath != "" {
		if pathStr == rootPath {
			return "/"
		}
		if after, ok := strings.CutPrefix(pathStr, rootPath+"/"); ok {
			return "/" + after
		}
	}
	return pathStr
}

// SetMountRoot set the mount point information
func (r *Resolver) SetMountRoot(_ *model.Event, e *model.Mount) error {
	// a namespace dentry has an empty name before Linux 5.2 (4.19.y aside), which reads as a failed resolution
	if e.GetFSType() == "nsfs" {
		e.RootStr = "/"
		return nil
	}

	var err error

	e.RootStr, err = r.dentryResolver.Resolve(e.RootPathKey, true, dentry.CallerMountRoot)
	if err != nil {
		return &ErrPathResolutionNotCritical{Err: fmt.Errorf("mount root dentry resolution failed (mount_id=%d): %w", e.MountID, err)}
	}
	return nil
}

// ResolveMountRoot resolves the mountpoint to a full path
func (r *Resolver) ResolveMountRoot(ev *model.Event, e *model.Mount) (string, error) {
	if len(e.RootStr) == 0 {
		if err := r.SetMountRoot(ev, e); err != nil {
			return "", err
		}
	}
	return e.RootStr, nil
}

// SetMountPoint set the mount point information
func (r *Resolver) SetMountPoint(_ *model.Event, e *model.Mount) error {
	var err error

	e.MountPointStr, err = r.dentryResolver.Resolve(e.ParentPathKey, true, dentry.CallerMountPoint)
	if err != nil {
		return &ErrPathResolutionNotCritical{Err: fmt.Errorf("mount point dentry resolution failed (mount_id=%d, parent_mount_id=%d): %w", e.MountID, e.ParentPathKey.MountID, err)}
	}
	return nil
}

// ResolveMountPoint resolves the mountpoint to a full path
func (r *Resolver) ResolveMountPoint(ev *model.Event, e *model.Mount) (string, error) {
	if len(e.MountPointStr) == 0 {
		if err := r.SetMountPoint(ev, e); err != nil {
			return "", err
		}
	}
	return e.MountPointStr, nil
}
