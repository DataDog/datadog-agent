// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package probe holds probe related files
package probe

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/vmihailenco/msgpack/v5"
	"google.golang.org/grpc"

	"github.com/DataDog/datadog-go/v5/statsd"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/events"
	"github.com/DataDog/datadog-agent/pkg/security/probe/kfilters"
	"github.com/DataDog/datadog-agent/pkg/security/proto/ebpfless"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/process"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

const (
	maxMessageSize = ebpfless.MaxMessageSize
)

type client struct {
	conn                 net.Conn
	probe                *EBPFLessProbe
	nsID                 uint64
	cgroupNSID           uint64
	containerID          containerutils.ContainerID
	cgroupID             containerutils.CGroupID
	mode                 ebpfless.Mode
	tracerPID            uint32
	tracerCreateTime     uint64
	killing              bool
	killObservedCGroupID containerutils.CGroupID
	killTimer            *time.Timer
	disconnected         bool
}

type clientMsg struct {
	ebpfless.Message
	*client
}

// EBPFLessProbe defines an eBPF less probe
type EBPFLessProbe struct {
	sync.Mutex

	Resolvers         *resolvers.EBPFLessResolvers
	containerContexts map[containerutils.ContainerID]*ebpfless.ContainerContext

	// Constants and configuration
	opts         Opts
	config       *config.Config
	statsdClient statsd.ClientInterface

	// internals
	event         *model.Event
	server        *grpc.Server
	probe         *Probe
	ctx           context.Context
	cancelFnc     context.CancelFunc
	fieldHandlers *EBPFLessFieldHandlers
	clients       map[net.Conn]*client
	wg            sync.WaitGroup

	// kill action
	processKiller  *ProcessKiller
	ebpfLessKiller *ProcessKillerEBPFLess

	// hash action
	fileHasher *FileHasher
}

// hasPayload reports whether msg carries every payload its handler reads.
func hasPayload(msg *ebpfless.Message) bool {
	switch msg.Type {
	case ebpfless.MessageTypeHello:
		return msg.Hello != nil
	case ebpfless.MessageTypeSyscall:
		return msg.Syscall != nil && hasSyscallPayload(msg.Syscall)
	default:
		return true
	}
}

// hasSyscallPayload mirrors the fields read by handleSyscallMsg and applyProcSnapshot for each type.
func hasSyscallPayload(msg *ebpfless.SyscallMsg) bool {
	switch msg.Type {
	case ebpfless.SyscallTypeExec:
		return msg.Exec != nil
	case ebpfless.SyscallTypeFork:
		return msg.Fork != nil
	case ebpfless.SyscallTypeOpen:
		return msg.Open != nil
	case ebpfless.SyscallTypeExit:
		return msg.Exit != nil
	case ebpfless.SyscallTypeSetUID:
		return msg.SetUID != nil
	case ebpfless.SyscallTypeSetGID:
		return msg.SetGID != nil
	case ebpfless.SyscallTypeSetFSUID:
		return msg.SetFSUID != nil
	case ebpfless.SyscallTypeSetFSGID:
		return msg.SetFSGID != nil
	case ebpfless.SyscallTypeCapset:
		return msg.Capset != nil
	case ebpfless.SyscallTypeUnlink:
		return msg.Unlink != nil
	case ebpfless.SyscallTypeRmdir:
		return msg.Rmdir != nil
	case ebpfless.SyscallTypeRename:
		return msg.Rename != nil
	case ebpfless.SyscallTypeMkdir:
		return msg.Mkdir != nil
	case ebpfless.SyscallTypeUtimes:
		return msg.Utimes != nil
	case ebpfless.SyscallTypeLink:
		return msg.Link != nil
	case ebpfless.SyscallTypeChmod:
		return msg.Chmod != nil
	case ebpfless.SyscallTypeChown:
		return msg.Chown != nil
	case ebpfless.SyscallTypeLoadModule:
		return msg.LoadModule != nil
	case ebpfless.SyscallTypeUnloadModule:
		return msg.UnloadModule != nil
	case ebpfless.SyscallTypeChdir:
		return msg.Chdir != nil
	case ebpfless.SyscallTypeMount:
		return msg.Mount != nil
	case ebpfless.SyscallTypeConnect:
		return msg.Connect != nil
	case ebpfless.SyscallTypeAccept:
		return msg.Accept != nil
	case ebpfless.SyscallTypeBind:
		return msg.Bind != nil
	case ebpfless.SyscallTypeSetsockopt:
		return msg.Setsockopt != nil
	case ebpfless.SyscallTypeSetrlimit:
		return msg.Setrlimit != nil
	case ebpfless.SyscallTypePrctl:
		return msg.Prctl != nil
	case ebpfless.SyscallTypeSocket:
		return msg.SocketEvent != nil
	default:
		return true
	}
}

func (p *EBPFLessProbe) handleClientMsg(cl *client, msg *ebpfless.Message) {
	if !hasPayload(msg) {
		var syscallType ebpfless.SyscallType
		if msg.Syscall != nil {
			syscallType = msg.Syscall.Type
		}
		seclog.Errorf("dropping message of type %d (syscall type %d) without the expected payload", msg.Type, syscallType)
		return
	}

	switch msg.Type {
	case ebpfless.MessageTypeHello:
		if cl.nsID == 0 {
			p.probe.DispatchCustomEvent(
				NewEBPFLessHelloMsgEvent(p.GetAgentContainerContext(), msg.Hello, p.probe.scrubber, p.probe.Opts.Tagger),
			)

			var containerID containerutils.ContainerID
			if msg.Hello.ContainerContext != nil {
				containerID = msg.Hello.ContainerContext.ID
			}

			var tracerCreateTime uint64
			if msg.Hello.PID != 0 && p.ebpfLessKiller != nil && p.ebpfLessKiller.samePIDNamespace(msg.Hello.NSID) {
				tracerCreateTime = p.ebpfLessKiller.getTracerCreateTime(msg.Hello.PID, ebpflessKillScope{
					nsID:        msg.Hello.NSID,
					cgroupNSID:  msg.Hello.CGroupNSID,
					containerID: containerID,
					cgroupID:    msg.Hello.CGroupID,
				})
			}

			p.Lock()
			cl.nsID = msg.Hello.NSID
			cl.cgroupNSID = msg.Hello.CGroupNSID
			cl.mode = msg.Hello.Mode
			cl.cgroupID = msg.Hello.CGroupID
			cl.tracerPID = msg.Hello.PID
			cl.tracerCreateTime = tracerCreateTime
			cl.containerID = containerID
			p.Unlock()

			if msg.Hello.ContainerContext != nil {
				p.containerContexts[msg.Hello.ContainerContext.ID] = msg.Hello.ContainerContext
				seclog.Infof("tracing started for container ID [%s] with entrypoint %q", msg.Hello.ContainerContext.ID, msg.Hello.EntrypointArgs)
			}
		}
	case ebpfless.MessageTypeSyscall:
		p.handleSyscallMsg(cl, msg.Syscall)
	default:
		seclog.Errorf("unknown message type: %d", msg.Type)
	}
}

func (p *EBPFLessProbe) handleClientGoodbye(cl *client) {
	p.Lock()
	cl.disconnected = true
	cl.killing = false
	cl.killObservedCGroupID = ""
	if cl.killTimer != nil {
		cl.killTimer.Stop()
		cl.killTimer = nil
	}
	containerID := cl.containerID
	p.Unlock()

	if containerID != "" {
		delete(p.containerContexts, containerID)
		seclog.Infof("tracing stopped for container ID [%s]", containerID)
	}

	p.processKiller.FlushPendingReports()
	p.fileHasher.FlushPendingReports()
}

func (p *EBPFLessProbe) findClientLocked(nsID uint64, containerID containerutils.ContainerID, cgroupID containerutils.CGroupID) *client {
	for _, cl := range p.clients {
		if cl.disconnected {
			continue
		}
		if nsID != 0 && cl.nsID != 0 && cl.nsID != nsID {
			continue
		}
		if (containerID != "" && cl.containerID == containerID) ||
			(cgroupID != "" && cl.cgroupID == cgroupID) {
			return cl
		}
	}
	return nil
}

func (p *EBPFLessProbe) getClientTracerInfo(nsID uint64, containerID containerutils.ContainerID, cgroupID containerutils.CGroupID) (uint32, uint64) {
	p.Lock()
	defer p.Unlock()

	if cl := p.findClientLocked(nsID, containerID, cgroupID); cl != nil {
		return cl.tracerPID, cl.cgroupNSID
	}
	return 0, 0
}

func (p *EBPFLessProbe) armContainerKillFallback(scope ebpflessKillScope) {
	p.Lock()
	defer p.Unlock()

	if p.ctx != nil && p.ctx.Err() != nil {
		return
	}

	cl := p.findClientLocked(scope.nsID, scope.containerID, scope.cgroupID)
	if cl == nil || cl.mode != ebpfless.WrappedMode || cl.tracerPID == 0 {
		return
	}

	if cl.killObservedCGroupID == "" && scope.observedCGroupID != "" {
		cl.killObservedCGroupID = scope.observedCGroupID
	}
	cl.killing = true
	if cl.killTimer != nil {
		return
	}

	delay := ebpflessTracerKillFallbackDelay
	if p.ebpfLessKiller != nil && p.ebpfLessKiller.fallbackDelay > 0 {
		delay = p.ebpfLessKiller.fallbackDelay
	}
	cl.killTimer = time.AfterFunc(delay, func() {
		p.onTracerKillFallbackTimeout(cl, delay)
	})
}

func (p *EBPFLessProbe) onTracerKillFallbackTimeout(cl *client, delay time.Duration) {
	p.Lock()
	if cl.disconnected || !cl.killing || (p.ctx != nil && p.ctx.Err() != nil) {
		p.Unlock()
		return
	}
	tracerPID := cl.tracerPID
	tracerCreateTime := cl.tracerCreateTime
	target := ebpflessKillScope{
		nsID:             cl.nsID,
		cgroupNSID:       cl.cgroupNSID,
		containerID:      cl.containerID,
		cgroupID:         cl.cgroupID,
		observedCGroupID: cl.killObservedCGroupID,
	}
	cl.killTimer = nil
	if tracerPID == 0 || tracerCreateTime == 0 || p.ebpfLessKiller == nil || !p.ebpfLessKiller.samePIDNamespace(target.nsID) {
		cl.killing = false
		cl.killObservedCGroupID = ""
		p.Unlock()
		return
	}
	p.Unlock()

	seclog.Warnf("tracer pid %d for container [%s] did not exit within %s after container kill, sending SIGKILL", tracerPID, target.containerID, delay)
	if err := p.ebpfLessKiller.killTracer(tracerPID, tracerCreateTime, target); err != nil {
		seclog.Warnf("failed to kill tracer pid %d for container [%s]: %s", tracerPID, target.containerID, err)
		p.Lock()
		if cl.killTimer == nil {
			cl.killing = false
			cl.killObservedCGroupID = ""
		}
		p.Unlock()
	}
}

func (p *EBPFLessProbe) maybeKillRacingProcess(cl *client, syscallMsg *ebpfless.SyscallMsg, entry *model.ProcessCacheEntry) {
	if p.ebpfLessKiller == nil || (syscallMsg.Type != ebpfless.SyscallTypeFork && syscallMsg.Type != ebpfless.SyscallTypeExec) {
		return
	}

	p.Lock()
	killing := cl.killing && !cl.disconnected
	tracerPID := cl.tracerPID
	clContainerID := cl.containerID
	clCGroupID := cl.cgroupID
	nsID := cl.nsID
	cgroupNSID := cl.cgroupNSID
	p.Unlock()

	if !killing || syscallMsg.PID <= 1 || (tracerPID != 0 && syscallMsg.PID == tracerPID) {
		return
	}

	// Only kill processes belonging to the container/cgroup being terminated; in pidMode: task,
	// procfs scanning can report sibling containers (including the agent sidecar itself).
	matchesContainer := clContainerID != "" && (syscallMsg.ContainerID == clContainerID || entry.ContainerContext.ContainerID == clContainerID)
	matchesCGroup := clCGroupID != "" && (syscallMsg.CGroupID == clCGroupID || entry.CGroup.CGroupID == clCGroupID)
	if !matchesContainer && !matchesCGroup {
		return
	}

	fallbackPath := entry.FileEvent.PathnameStr
	if fallbackPath == "" && syscallMsg.Exec != nil {
		fallbackPath = syscallMsg.Exec.File.Filename
	}

	p.ebpfLessKiller.killRacingProcess(ebpflessKillScope{
		nsID:        nsID,
		cgroupNSID:  cgroupNSID,
		containerID: clContainerID,
		cgroupID:    clCGroupID,
	}, syscallMsg.PID, entryCreateTimeMillis(entry), fallbackPath)
}

func copyFileAttributes(src *ebpfless.FileSyscallMsg, dst *model.FileEvent) {
	if strings.HasPrefix(src.Filename, "memfd:") {
		dst.SetPathnameStr("")
		dst.SetBasenameStr(src.Filename)
	} else {
		dst.SetPathnameStr(src.Filename)
		dst.SetBasenameStr(filepath.Base(src.Filename))
	}
	dst.CTime = src.CTime
	dst.MTime = src.MTime
	dst.Mode = uint16(src.Mode)
	dst.Inode = src.Inode
	if src.Credentials != nil {
		dst.UID = src.Credentials.UID
		dst.User = src.Credentials.User
		dst.GID = src.Credentials.GID
		dst.Group = src.Credentials.Group
	}
}

func copyProcessCredentials(src *ebpfless.Credentials, dst *model.Credentials) {
	if src == nil {
		return
	}
	dst.UID, dst.EUID, dst.User, dst.EUser = src.UID, src.EUID, src.User, src.EUser
	dst.GID, dst.EGID, dst.Group, dst.EGroup = src.GID, src.EGID, src.Group, src.EGroup
}

// applyProcSnapshot consumes Exec as metadata on a non-exec event. PID and
// container/cgroup come from the existing envelope, or Fork's explicit parent
// fields. Installing the snapshot must never dispatch an extra exec or fork.
func (p *EBPFLessProbe) applyProcSnapshot(cl *client, msg *ebpfless.SyscallMsg) bool {
	image := msg.Exec
	if msg.Type == ebpfless.SyscallTypeExec || image == nil || !image.FromProcFS {
		return true
	}
	pid, containerID, cgroupID := msg.PID, msg.ContainerID, msg.CGroupID
	if msg.Type == ebpfless.SyscallTypeFork {
		pid, containerID, cgroupID = msg.Fork.PPID, msg.Fork.ParentContainerID, msg.Fork.ParentCGroupID
		if !p.Resolvers.ProcessResolver.PrepareProcessGeneration(
			process.CacheResolverKey{Pid: pid, NSID: cl.nsID}, msg.Fork.ParentStartTime, true) {
			return false
		}
	}
	key := process.CacheResolverKey{Pid: pid, NSID: cl.nsID}
	entry := p.Resolvers.ProcessResolver.NewEntry(key, image.PPID, image.File.Filename,
		image.Args, image.ArgsTruncated, image.Envs, image.EnvsTruncated,
		containerID, cgroupID, image.CreateTime, image.TTY, model.ProcessCacheEntryFromProcFS)
	copyFileAttributes(&image.File, &entry.FileEvent)
	if image.File.Filename == "" {
		entry.FileEvent.SetBasenameStr("")
	}
	copyProcessCredentials(image.Credentials, &entry.Credentials)
	p.Resolvers.ProcessResolver.AddContextEntry(key, entry, image.CreateTime)
	return true
}

func (p *EBPFLessProbe) handleSyscallMsg(cl *client, syscallMsg *ebpfless.SyscallMsg) {
	hasSnapshot := syscallMsg.Type != ebpfless.SyscallTypeExec && syscallMsg.Exec != nil && syscallMsg.Exec.FromProcFS
	if !p.Resolvers.ProcessResolver.PrepareProcessGeneration(
		process.CacheResolverKey{Pid: syscallMsg.PID, NSID: cl.nsID}, syscallMsg.StartTime,
		hasSnapshot && syscallMsg.Type != ebpfless.SyscallTypeFork) {
		return
	}
	if !p.applyProcSnapshot(cl, syscallMsg) {
		return
	}
	event := p.zeroEvent()
	event.PIDContext.NSID = cl.nsID
	event.TimestampRaw = syscallMsg.Timestamp

	switch syscallMsg.Type {
	case ebpfless.SyscallTypeExec:
		event.Type = uint32(model.ExecEventType)

		var entry *model.ProcessCacheEntry
		if syscallMsg.Exec.FromProcFS {
			entry = p.Resolvers.ProcessResolver.AddProcFSEntry(
				process.CacheResolverKey{Pid: syscallMsg.PID, NSID: cl.nsID}, syscallMsg.Exec.PPID, syscallMsg.Exec.File.Filename,
				syscallMsg.Exec.Args, syscallMsg.Exec.ArgsTruncated, syscallMsg.Exec.Envs, syscallMsg.Exec.EnvsTruncated,
				syscallMsg.ContainerID, syscallMsg.CGroupID, syscallMsg.Timestamp, syscallMsg.Exec.TTY)
		} else {
			entry = p.Resolvers.ProcessResolver.AddExecEntry(
				process.CacheResolverKey{Pid: syscallMsg.PID, NSID: cl.nsID}, syscallMsg.Exec.PPID, syscallMsg.Exec.File.Filename,
				syscallMsg.Exec.Args, syscallMsg.Exec.ArgsTruncated, syscallMsg.Exec.Envs, syscallMsg.Exec.EnvsTruncated,
				syscallMsg.ContainerID, syscallMsg.CGroupID, syscallMsg.Timestamp, syscallMsg.Exec.TTY)
		}

		copyProcessCredentials(syscallMsg.Exec.Credentials, &entry.Credentials)
		event.Exec.Process = &entry.Process
		copyFileAttributes(&syscallMsg.Exec.File, &event.Exec.FileEvent)

	case ebpfless.SyscallTypeFork:
		event.Type = uint32(model.ForkEventType)
		if entry := p.Resolvers.ProcessResolver.AddForkEntry(process.CacheResolverKey{Pid: syscallMsg.PID, NSID: cl.nsID}, syscallMsg.Fork.PPID, syscallMsg.Timestamp); entry != nil {
			if syscallMsg.ContainerID != "" {
				entry.ContainerContext.ContainerID = syscallMsg.ContainerID
			}
			if syscallMsg.CGroupID != "" {
				entry.Process.CGroup.CGroupID = syscallMsg.CGroupID
			}
			p.Resolvers.ProcessResolver.ResolveECSTaskID(entry)
		}

	case ebpfless.SyscallTypeOpen:
		event.Type = uint32(model.FileOpenEventType)
		event.Open.Retval = syscallMsg.Retval
		copyFileAttributes(&syscallMsg.Open.FileSyscallMsg, &event.Open.File)
		event.Open.Mode = syscallMsg.Open.Mode
		event.Open.Flags = syscallMsg.Open.Flags

	case ebpfless.SyscallTypeSetUID:
		p.Resolvers.ProcessResolver.UpdateUser(process.CacheResolverKey{Pid: syscallMsg.PID, NSID: cl.nsID}, syscallMsg.SetUID.UID, syscallMsg.SetUID.EUID, syscallMsg.SetUID.User, syscallMsg.SetUID.EUser)
		event.Type = uint32(model.SetuidEventType)
		event.SetUID.UID = uint32(syscallMsg.SetUID.UID)
		event.SetUID.User = syscallMsg.SetUID.User
		event.SetUID.EUID = uint32(syscallMsg.SetUID.EUID)
		event.SetUID.EUser = syscallMsg.SetUID.EUser

	case ebpfless.SyscallTypeSetGID:
		p.Resolvers.ProcessResolver.UpdateGroup(process.CacheResolverKey{Pid: syscallMsg.PID, NSID: cl.nsID}, syscallMsg.SetGID.GID, syscallMsg.SetGID.EGID, syscallMsg.SetGID.Group, syscallMsg.SetGID.EGroup)
		event.Type = uint32(model.SetgidEventType)
		event.SetGID.GID = uint32(syscallMsg.SetGID.GID)
		event.SetGID.Group = syscallMsg.SetGID.Group
		event.SetGID.EGID = uint32(syscallMsg.SetGID.EGID)
		event.SetGID.EGroup = syscallMsg.SetGID.EGroup

	case ebpfless.SyscallTypeSetFSUID:
		event.Type = uint32(model.SetuidEventType)
		event.SetUID.FSUID = uint32(syscallMsg.SetFSUID.FSUID)
		event.SetUID.FSUser = syscallMsg.SetFSUID.FSUser

	case ebpfless.SyscallTypeSetFSGID:
		event.Type = uint32(model.SetgidEventType)
		event.SetGID.FSGID = uint32(syscallMsg.SetFSGID.FSGID)
		event.SetGID.FSGroup = syscallMsg.SetFSGID.FSGroup

	case ebpfless.SyscallTypeCapset:
		event.Type = uint32(model.CapsetEventType)
		event.Capset.CapEffective = syscallMsg.Capset.Effective
		event.Capset.CapPermitted = syscallMsg.Capset.Permitted

	case ebpfless.SyscallTypeUnlink:
		event.Type = uint32(model.FileUnlinkEventType)
		event.Unlink.Retval = syscallMsg.Retval
		copyFileAttributes(&syscallMsg.Unlink.File, &event.Unlink.File)

	case ebpfless.SyscallTypeRmdir:
		event.Type = uint32(model.FileRmdirEventType)
		event.Rmdir.Retval = syscallMsg.Retval
		copyFileAttributes(&syscallMsg.Rmdir.File, &event.Rmdir.File)

	case ebpfless.SyscallTypeRename:
		event.Type = uint32(model.FileRenameEventType)
		event.Rename.Retval = syscallMsg.Retval
		copyFileAttributes(&syscallMsg.Rename.OldFile, &event.Rename.Old)
		copyFileAttributes(&syscallMsg.Rename.NewFile, &event.Rename.New)

	case ebpfless.SyscallTypeMkdir:
		event.Type = uint32(model.FileMkdirEventType)
		event.Mkdir.Retval = syscallMsg.Retval
		event.Mkdir.Mode = syscallMsg.Mkdir.Mode
		copyFileAttributes(&syscallMsg.Mkdir.Dir, &event.Mkdir.File)

	case ebpfless.SyscallTypeUtimes:
		event.Type = uint32(model.FileUtimesEventType)
		event.Utimes.Retval = syscallMsg.Retval
		event.Utimes.Atime = time.Unix(0, int64(syscallMsg.Utimes.ATime))
		event.Utimes.Mtime = time.Unix(0, int64(syscallMsg.Utimes.MTime))
		copyFileAttributes(&syscallMsg.Utimes.File, &event.Utimes.File)

	case ebpfless.SyscallTypeLink:
		event.Type = uint32(model.FileLinkEventType)
		event.Link.Retval = syscallMsg.Retval
		copyFileAttributes(&syscallMsg.Link.Target, &event.Link.Source)
		copyFileAttributes(&syscallMsg.Link.Link, &event.Link.Target)

	case ebpfless.SyscallTypeChmod:
		event.Type = uint32(model.FileChmodEventType)
		event.Chmod.Retval = syscallMsg.Retval
		event.Chmod.Mode = syscallMsg.Chmod.Mode
		copyFileAttributes(&syscallMsg.Chmod.File, &event.Chmod.File)

	case ebpfless.SyscallTypeChown:
		event.Type = uint32(model.FileChownEventType)
		event.Chown.Retval = syscallMsg.Retval
		event.Chown.UID = int64(syscallMsg.Chown.UID)
		event.Chown.User = syscallMsg.Chown.User
		event.Chown.GID = int64(syscallMsg.Chown.GID)
		event.Chown.Group = syscallMsg.Chown.Group
		copyFileAttributes(&syscallMsg.Chown.File, &event.Chown.File)

	case ebpfless.SyscallTypeUnloadModule:
		event.Type = uint32(model.UnloadModuleEventType)
		event.UnloadModule.Retval = syscallMsg.Retval
		event.UnloadModule.Name = syscallMsg.UnloadModule.Name

	case ebpfless.SyscallTypeLoadModule:
		event.Type = uint32(model.LoadModuleEventType)
		event.LoadModule.Retval = syscallMsg.Retval
		event.LoadModule.Name = syscallMsg.LoadModule.Name
		event.LoadModule.Args = syscallMsg.LoadModule.Args
		event.LoadModule.Argv = strings.Fields(syscallMsg.LoadModule.Args)
		event.LoadModule.LoadedFromMemory = syscallMsg.LoadModule.LoadedFromMemory
		if !syscallMsg.LoadModule.LoadedFromMemory {
			copyFileAttributes(&syscallMsg.LoadModule.File, &event.LoadModule.File)
		}

	case ebpfless.SyscallTypeChdir:
		event.Type = uint32(model.FileChdirEventType)
		event.Chdir.Retval = syscallMsg.Retval
		copyFileAttributes(&syscallMsg.Chdir.Dir, &event.Chdir.File)

	case ebpfless.SyscallTypeMount:
		event.Type = uint32(model.FileMountEventType)
		event.Mount.Retval = syscallMsg.Retval

		event.Mount.MountSourcePath = syscallMsg.Mount.Source
		event.Mount.MountPointPath = syscallMsg.Mount.Target
		event.Mount.MountPointStr = "/" + filepath.Base(syscallMsg.Mount.Target) // ??
		if syscallMsg.Mount.FSType == "bind" {
			event.Mount.FSType = utils.GetFSTypeFromFilePath(syscallMsg.Mount.Source)
		} else {
			event.Mount.FSType = syscallMsg.Mount.FSType
		}

	case ebpfless.SyscallTypeUmount:
		event.Type = uint32(model.FileUmountEventType)
		event.Umount.Retval = syscallMsg.Retval

	case ebpfless.SyscallTypeConnect:
		event.Type = uint32(model.ConnectEventType)
		event.Connect.Addr = model.IPPortContext{
			IPNet: *eval.IPNetFromIP(syscallMsg.Connect.Addr),
			Port:  syscallMsg.Connect.Port,
		}
		event.Connect.AddrFamily = syscallMsg.Connect.AddressFamily
		event.Connect.Protocol = syscallMsg.Connect.Protocol
		event.Connect.Retval = syscallMsg.Retval

	case ebpfless.SyscallTypeAccept:
		event.Type = uint32(model.AcceptEventType)
		event.Accept.Addr = model.IPPortContext{
			IPNet: *eval.IPNetFromIP(syscallMsg.Accept.Addr),
			Port:  syscallMsg.Accept.Port,
		}
		event.Accept.AddrFamily = syscallMsg.Accept.AddressFamily
		event.Accept.Retval = syscallMsg.Retval

	case ebpfless.SyscallTypeBind:
		event.Type = uint32(model.BindEventType)
		if syscallMsg.Bind.AddressFamily == unix.AF_UNIX {
			event.Bind.Addr = model.IPPortContext{
				IPNet: net.IPNet{
					IP:   net.IP(nil),
					Mask: net.IPMask(nil),
				},
				Port: 0,
			}
		} else {
			event.Bind.Addr = model.IPPortContext{
				IPNet: *eval.IPNetFromIP(syscallMsg.Bind.Addr),
				Port:  syscallMsg.Bind.Port,
			}
		}

		event.Bind.AddrFamily = syscallMsg.Bind.AddressFamily
		event.Bind.Protocol = syscallMsg.Bind.Protocol
		event.Bind.Retval = syscallMsg.Retval
	case ebpfless.SyscallTypeSetsockopt:
		event.Type = uint32(model.SetSockOptEventType)
		event.SetSockOpt.SocketFamily = syscallMsg.Setsockopt.SocketFamily
		event.SetSockOpt.SocketProtocol = syscallMsg.Setsockopt.SocketProtocol
		event.SetSockOpt.SocketType = syscallMsg.Setsockopt.SocketType
		event.SetSockOpt.Level = syscallMsg.Setsockopt.Level
		event.SetSockOpt.OptName = syscallMsg.Setsockopt.OptName
		event.SetSockOpt.RawFilter = syscallMsg.Setsockopt.Filter
		event.SetSockOpt.FilterLen = syscallMsg.Setsockopt.FilterLen
		event.SetSockOpt.SizeToRead = uint32(syscallMsg.Setsockopt.FilterLen)
	case ebpfless.SyscallTypeSetrlimit:
		event.Type = uint32(model.SetrlimitEventType)
		event.Setrlimit.Resource = syscallMsg.Setrlimit.Resource
		event.Setrlimit.RlimCur = syscallMsg.Setrlimit.CurLimit
		event.Setrlimit.RlimMax = syscallMsg.Setrlimit.MaxLimit
		event.Setrlimit.TargetPid = syscallMsg.Setrlimit.Pid

		// resolve target process context
		var pce *model.ProcessCacheEntry
		if event.Setrlimit.TargetPid > 0 {
			pce = p.Resolvers.ProcessResolver.Resolve(process.CacheResolverKey{Pid: event.Setrlimit.TargetPid, NSID: cl.nsID})
		}
		if pce == nil {
			pce = model.NewPlaceholderProcessCacheEntry(event.Setrlimit.TargetPid, event.Setrlimit.TargetPid, false)
		}
		event.Setrlimit.Target = &pce.ProcessContext
	case ebpfless.SyscallTypePrctl:
		event.Type = uint32(model.PrCtlEventType)
		event.PrCtl.Option = syscallMsg.Prctl.Option
		event.PrCtl.NewName = syscallMsg.Prctl.NewName
	case ebpfless.SyscallTypeSocket:
		event.Type = uint32(model.SocketEventType)
		event.Socket.Domain = syscallMsg.SocketEvent.Domain
		event.Socket.Type = syscallMsg.SocketEvent.Type
		event.Socket.Protocol = syscallMsg.SocketEvent.Protocol
		event.Socket.Retval = syscallMsg.Retval
	}

	// container context
	event.ProcessContext.ContainerContext.ContainerID = containerutils.ContainerID(syscallMsg.ContainerID)
	if containerContext, exists := p.containerContexts[syscallMsg.ContainerID]; exists {
		event.ProcessContext.ContainerContext.CreatedAt = containerContext.CreatedAt
	}

	// copy span context if any
	if syscallMsg.SpanContext != nil && p.config.Probe.SpanTrackingEnabled {
		event.SpanContext.SpanID = syscallMsg.SpanContext.SpanID
		event.SpanContext.TraceID = syscallMsg.SpanContext.TraceID
		event.SpanContext.Attributes = syscallMsg.SpanContext.Attributes
	}

	// use ProcessCacheEntry process context as process context
	event.ProcessCacheEntry = p.Resolvers.ProcessResolver.Resolve(process.CacheResolverKey{Pid: syscallMsg.PID, NSID: cl.nsID})
	if event.ProcessCacheEntry == nil {
		event.ProcessCacheEntry = model.NewPlaceholderProcessCacheEntry(syscallMsg.PID, syscallMsg.PID, false)
		event.ProcessCacheEntry.PIDContext.NSID = cl.nsID
	}
	if event.ProcessCacheEntry.Process.CGroup.CGroupID == "" && syscallMsg.CGroupID != "" {
		event.ProcessCacheEntry.Process.CGroup.CGroupID = syscallMsg.CGroupID
		p.Resolvers.ProcessResolver.ResolveECSTaskID(event.ProcessCacheEntry)
	}
	event.ProcessContext = &event.ProcessCacheEntry.ProcessContext

	p.maybeKillRacingProcess(cl, syscallMsg, event.ProcessCacheEntry)

	p.fieldHandlers.ResolveSpanContext(event)

	if syscallMsg.Type == ebpfless.SyscallTypeExit {
		event.Type = uint32(model.ExitEventType)
		event.ProcessContext.ExitTime = time.Unix(0, int64(syscallMsg.Timestamp))
		event.Exit.Process = &event.ProcessCacheEntry.Process
		event.Exit.Cause = uint32(syscallMsg.Exit.Cause)
		event.Exit.Code = syscallMsg.Exit.Code
		defer p.Resolvers.ProcessResolver.DeleteEntry(process.CacheResolverKey{Pid: syscallMsg.PID, NSID: cl.nsID}, event.ProcessContext.ExitTime)

		// update action reports
		p.processKiller.HandleProcessExited(event)
		p.fileHasher.HandleProcessExited(event)
	}

	p.DispatchEvent(event)

	// flush pending actions
	p.processKiller.FlushPendingReports()
	p.fileHasher.FlushPendingReports()
}

// DispatchEvent sends an event to the probe event handler
func (p *EBPFLessProbe) DispatchEvent(event *model.Event) {
	p.probe.logTraceEvent(event.GetEventType(), event)

	// send event to wildcard handlers, like the CWS rule engine, first
	p.probe.sendEventToHandlers(event)

	// send event to specific event handlers, like the event monitor consumers, subsequently
	p.probe.sendEventToConsumers(event)
}

// Init the probe
func (p *EBPFLessProbe) Init() error {
	p.processKiller.Start(p.ctx, &p.wg)

	if err := p.Resolvers.Start(p.ctx); err != nil {
		return err
	}

	return nil
}

// Stop the probe
func (p *EBPFLessProbe) Stop() {
	p.server.GracefulStop()
	// Reject new clients before closing existing ones.
	p.cancelFnc()

	p.Lock()
	for conn, cl := range p.clients {
		cl.disconnected = true
		cl.killing = false
		cl.killObservedCGroupID = ""
		if cl.killTimer != nil {
			cl.killTimer.Stop()
			cl.killTimer = nil
		}
		conn.Close()
	}
	p.Unlock()

	p.wg.Wait()
}

// Close the probe
func (p *EBPFLessProbe) Close() error {
	p.Lock()
	defer p.Unlock()

	for conn, cl := range p.clients {
		cl.disconnected = true
		cl.killing = false
		cl.killObservedCGroupID = ""
		if cl.killTimer != nil {
			cl.killTimer.Stop()
			cl.killTimer = nil
		}
		conn.Close()
		delete(p.clients, conn)
	}

	return nil
}

func (p *EBPFLessProbe) readMsg(conn net.Conn, msg *ebpfless.Message) error {
	sizeBuf := make([]byte, 4)

	n, err := conn.Read(sizeBuf)
	if err != nil {
		return err
	}

	if n < 4 {
		// TODO return EOF
		return errors.New("not enough data")
	}

	size := binary.NativeEndian.Uint32(sizeBuf)
	if size > maxMessageSize {
		return fmt.Errorf("data overflow the max size: %d", size)
	}

	buf := make([]byte, size)

	var read uint32
	for read < size {
		n, err = conn.Read(buf[read:size])
		if err != nil {
			return err
		}
		read += uint32(n)
	}

	return msgpack.Unmarshal(buf[0:size], msg)
}

// GetClientsCount returns the number of connected clients
func (p *EBPFLessProbe) GetClientsCount() int {
	p.Lock()
	defer p.Unlock()
	return len(p.clients)
}

func (p *EBPFLessProbe) handleNewClient(conn net.Conn, ch chan clientMsg) {
	client := &client{
		conn:  conn,
		probe: p,
	}

	p.Lock()
	// A late client could miss shutdown's close loop and block in Read.
	if p.ctx.Err() != nil {
		p.Unlock()
		conn.Close()
		return
	}
	p.clients[conn] = client
	p.Unlock()

	seclog.Debugf("new connection from: %v", conn.RemoteAddr())

	p.wg.Go(func() {
		msg := clientMsg{
			client: client,
		}
		for {

			msg.Reset()
			if err := p.readMsg(conn, &msg.Message); err != nil {
				if errors.Is(err, io.EOF) {
					seclog.Warnf("connection closed by client: %v", conn.RemoteAddr())
				} else {
					seclog.Warnf("error while reading message: %v", err)
				}

				p.Lock()
				client.disconnected = true
				client.killing = false
				client.killObservedCGroupID = ""
				if client.killTimer != nil {
					client.killTimer.Stop()
					client.killTimer = nil
				}
				delete(p.clients, conn)
				p.Unlock()
				conn.Close()

				msg.Type = ebpfless.MessageTypeGoodbye
				select {
				case ch <- msg:
				case <-p.ctx.Done():
				}

				return
			}

			select {
			case ch <- msg:
			case <-p.ctx.Done():
				return
			}
		}
	})
}

// Start the probe
func (p *EBPFLessProbe) Start() error {
	tcpAddr, err := net.ResolveTCPAddr("tcp4", p.config.RuntimeSecurity.EBPFLessSocket)
	if err != nil {
		return err
	}

	// Start listening for TCP connections on the given address
	listener, err := net.ListenTCP("tcp", tcpAddr)
	if err != nil {
		return err
	}

	ch := make(chan clientMsg, 100)

	p.wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				select {
				case <-p.ctx.Done():
					return
				default:
					seclog.Errorf("unable to accept new connection: %s", err)
					continue
				}
			}
			p.handleNewClient(conn, ch)
		}
	})

	p.wg.Go(func() {
		flushTicker := time.NewTicker(ebpflessFlushReportsInterval)
		defer flushTicker.Stop()

		for {
			select {
			case <-p.ctx.Done():
				listener.Close()

				return
			case <-flushTicker.C:
				p.processKiller.FlushPendingReports()
				p.fileHasher.FlushPendingReports()
			case msg := <-ch:
				if msg.Type == ebpfless.MessageTypeGoodbye {
					p.handleClientGoodbye(msg.client)
					continue
				}
				p.handleClientMsg(msg.client, &msg.Message)
			}
		}
	})

	seclog.Infof("starting listening for ebpf less events on : %s", p.config.RuntimeSecurity.EBPFLessSocket)

	return nil
}

// Snapshot the already existing entities
func (p *EBPFLessProbe) Snapshot() error {
	return nil
}

// Walk iterates through the entire tree and call the provided callback on each entry
func (p *EBPFLessProbe) Walk(callback func(*model.ProcessCacheEntry)) {
	p.Resolvers.ProcessResolver.Walk(callback)
}

// ShouldEvaluateDiscarders returns whether discarder evaluation should proceed for the given event
func (p *EBPFLessProbe) ShouldEvaluateDiscarders(_ *model.Event) bool {
	return false
}

// OnNewDiscarder handles discarders
func (p *EBPFLessProbe) OnNewDiscarder(_ *rules.RuleSet, _ *model.Event, _ eval.Field, _ eval.EventType) {
}

// NewModel returns a new Model
func (p *EBPFLessProbe) NewModel() *model.Model {
	return NewEBPFLessModel()
}

// SendStats send the stats
func (p *EBPFLessProbe) SendStats() error {
	p.processKiller.SendStats(p.statsdClient)
	return nil
}

// DumpDiscarders dump the discarders
func (p *EBPFLessProbe) DumpDiscarders() (string, error) {
	return "", errors.New("not supported")
}

// FlushDiscarders flush the discarders
func (p *EBPFLessProbe) FlushDiscarders() error {
	return nil
}

// ApplyRuleSet applies the new ruleset
func (p *EBPFLessProbe) ApplyRuleSet(_ *rules.RuleSet) (*kfilters.FilterReport, bool, error) {
	return &kfilters.FilterReport{}, false, nil
}

// ReplayEvents replays the events from the rule set
func (p *EBPFLessProbe) ReplayEvents() {
}

// OnNewRuleSetLoaded resets statistics and states once a new rule set is loaded
func (p *EBPFLessProbe) OnNewRuleSetLoaded(rs *rules.RuleSet) {
	p.processKiller.Reset(rs)
}

// EnrichRuleEvent is a no-op for the ebpf-less probe. The ptracer-based
// userspace pipeline applies its own truncation in pkg/security/ptracer and
// does not retain the pre-truncation argv/envp, so there is no cheap source
// of fuller values to backfill from at rule-match time.
func (p *EBPFLessProbe) EnrichRuleEvent(_ *model.Event) {}

// HandleActions handles the rule actions
func (p *EBPFLessProbe) HandleActions(ctx *eval.Context, rule *rules.Rule) {
	ev := ctx.Event.(*model.Event)

	for _, action := range rule.Actions {
		if !action.IsAccepted(ctx) {
			continue
		}

		switch {
		case action.Def.Kill != nil:
			// do not handle kill action on event with error
			if ev.Error != nil {
				continue
			}
			tryToKill, _ := p.processKiller.KillAndReport(action.Def.Kill, rule, ev)
			if tryToKill {
				p.probe.onRuleActionPerformed(rule, action.Def)
			}
		case action.Def.Hash != nil:
			fileEvent, err := ev.GetFileField(action.Def.Hash.Field)
			if err != nil {
				seclog.Errorf("failed to get file field %s: %v", action.Def.Hash.Field, err)
				continue
			}

			if p.fieldHandlers.ResolveFilePath(ev, fileEvent) == "" {
				continue
			}

			if p.fileHasher.HashAndReport(rule, action.Def.Hash, ev, fileEvent) {
				p.probe.onRuleActionPerformed(rule, action.Def)
			}
		}
	}
}

// NewEvent returns a new event
func (p *EBPFLessProbe) NewEvent() *model.Event {
	return NewEBPFLessEvent(p.fieldHandlers)
}

// GetFieldHandlers returns the field handlers
func (p *EBPFLessProbe) GetFieldHandlers() model.FieldHandlers {
	return p.fieldHandlers
}

// DumpProcessCache dumps the process cache
func (p *EBPFLessProbe) DumpProcessCache(withArgs bool) (string, error) {
	return p.Resolvers.ProcessResolver.Dump(withArgs)
}

// AddDiscarderPushedCallback add a callback to the list of func that have to be called when a discarder is pushed to kernel
func (p *EBPFLessProbe) AddDiscarderPushedCallback(_ DiscarderPushedCallback) {}

// GetEventTags returns the event tags
func (p *EBPFLessProbe) GetEventTags(containerID containerutils.ContainerID) []string {
	return p.Resolvers.TagsResolver.Resolve(containerID)
}

func (p *EBPFLessProbe) zeroEvent() *model.Event {
	probeEventZeroer(p.event)
	p.event.FieldHandlers = p.fieldHandlers
	p.event.Origin = EBPFLessOrigin
	p.event.ProcessContext = &model.ProcessContext{}
	return p.event
}

// EnableEnforcement sets the enforcement mode
func (p *EBPFLessProbe) EnableEnforcement(state bool) {
	p.processKiller.SetState(state)
}

// SendCustomEventKillAction is a no-op for EBPFLess (remediation custom events use EBPF probe).
func (p *EBPFLessProbe) SendCustomEventKillAction(_ model.ActionReport, _ []string) {}

// GetAgentContainerContext returns the agent container context
func (p *EBPFLessProbe) GetAgentContainerContext() *events.AgentContainerContext {
	return p.probe.GetAgentContainerContext()
}

// NewEBPFLessProbe returns a new eBPF less probe
func NewEBPFLessProbe(probe *Probe, config *config.Config, hostname string, opts Opts) (*EBPFLessProbe, error) {
	opts.normalize()

	ctx, cancelFnc := context.WithCancel(context.Background())

	var grpcOpts []grpc.ServerOption
	p := &EBPFLessProbe{
		probe:             probe,
		config:            config,
		opts:              opts,
		statsdClient:      opts.StatsdClient,
		server:            grpc.NewServer(grpcOpts...),
		ctx:               ctx,
		cancelFnc:         cancelFnc,
		clients:           make(map[net.Conn]*client),
		containerContexts: make(map[containerutils.ContainerID]*ebpfless.ContainerContext),
	}

	resolversOpts := resolvers.Opts{
		Tagger: opts.Tagger,
	}

	var err error
	p.Resolvers, err = resolvers.NewEBPFLessResolvers(config, p.statsdClient, probe.scrubber, resolversOpts)
	if err != nil {
		return nil, err
	}

	p.ebpfLessKiller = NewProcessKillerEBPFLess(p)
	p.processKiller, err = NewProcessKiller(config, p.ebpfLessKiller)
	if err != nil {
		return nil, err
	}

	p.fileHasher = NewFileHasher(config, p.Resolvers.HashResolver)

	fh, err := NewEBPFLessFieldHandlers(config, p.Resolvers, hostname)
	if err != nil {
		return nil, err
	}
	p.fieldHandlers = fh

	p.event = p.NewEvent()

	// be sure to zero the probe event before everything else
	p.zeroEvent()

	return p, nil
}
