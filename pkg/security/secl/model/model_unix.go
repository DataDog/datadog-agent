// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build unix

//go:generate accessors -tags unix -types-file model.go -output accessors_unix.go -field-handlers field_handlers_unix.go -doc ../../../../docs/cloud-workload-security/secl_linux.json -field-accessors-output field_accessors_unix.go
//go:generate event_deep_copy -tags unix -types-file model.go -output event_deep_copy_unix.go

// Package model holds model related files
package model

import (
	"net/netip"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"github.com/google/gopacket"

	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
)

const (
	// FileFieldsSize is the size used by the file_t structure
	FileFieldsSize = 72
)

// NewEvent returns a new Event
func (m *Model) NewEvent() eval.Event {
	return &Event{
		Os: runtime.GOOS,
	}
}

// NewFakeEvent returns a new event using the default field handlers
func NewFakeEvent() *Event {
	return &Event{
		FieldHandlers: &FakeFieldHandlers{
			PCEs: make(map[uint32]*ProcessCacheEntry),
		},
		ProcessContext: &ProcessContext{},
		Os:             runtime.GOOS,
	}
}

// ResolveProcessCacheEntryFromPID stub implementation
func (fh *FakeFieldHandlers) ResolveProcessCacheEntryFromPID(pid uint32) *ProcessCacheEntry {
	if fh.PCEs[pid] != nil {
		return fh.PCEs[pid]
	}
	return GetPlaceholderProcessCacheEntry(PIDContext{Pid: pid})
}

// Event represents an event sent from the kernel
// genaccessors
// gengetter: GetExecCmdargv
// gengetter: GetExecFilePath
// gengetter: GetExitCode
// gengetter: GetMountMountpointPath
// gengetter: GetMountRootPath
// gengetter: GetProcessEnvp
// gengetter: GetProcessExecTime
// gengetter: GetProcessExitTime
// gengetter: GetProcessForkTime
// gengetter: GetProcessGid
// gengetter: GetProcessGroup
// gengetter: GetProcessPid
// gengetter: GetProcessPpid
// gengetter: GetProcessUid
// gengetter: GetProcessUser
// gengetter: GetTimestamp
// gengetter: GetEventService
type Event struct {
	BaseEvent
	Signature string `field:"event.signature,handler:ResolveSignature,weight:500,opts:skip_ad"` // SECLDoc[event.signature] Definition:`Signature of the process pid and its cgroup with agent secret key`

	// globals
	Async bool `field:"event.async,handler:ResolveAsync"` // SECLDoc[event.async] Definition:`True if the syscall was asynchronous`

	// context
	SpanContext    SpanContext     `field:"-"`
	GoLabels       GoLabelsContext `field:"-"`
	NetworkContext NetworkContext  `field:"network" restricted_to:"dns,imds,packet"` // [7.36] [Network] Network context

	// fim events
	Chmod       ChmodEvent    `field:"chmod" event:"chmod"`             // [7.27] [File] A file's permissions were changed
	Chown       ChownEvent    `field:"chown" event:"chown"`             // [7.27] [File] A file's owner was changed
	Open        OpenEvent     `field:"open" event:"open"`               // [7.27] [File] A file was opened
	Mkdir       MkdirEvent    `field:"mkdir" event:"mkdir"`             // [7.27] [File] A directory was created
	Rmdir       RmdirEvent    `field:"rmdir" event:"rmdir"`             // [7.27] [File] A directory was removed
	Rename      RenameEvent   `field:"rename" event:"rename"`           // [7.27] [File] A file/directory was renamed
	Unlink      UnlinkEvent   `field:"unlink" event:"unlink"`           // [7.27] [File] A file was deleted
	Utimes      UtimesEvent   `field:"utimes" event:"utimes"`           // [7.27] [File] Change file access/modification times
	Link        LinkEvent     `field:"link" event:"link"`               // [7.27] [File] Create a new name/alias for a file
	SetXAttr    SetXAttrEvent `field:"setxattr" event:"setxattr"`       // [7.27] [File] Set exteneded attributes
	RemoveXAttr SetXAttrEvent `field:"removexattr" event:"removexattr"` // [7.27] [File] Remove extended attributes
	Splice      SpliceEvent   `field:"splice" event:"splice"`           // [7.36] [File] A splice command was executed
	Mount       MountEvent    `field:"mount" event:"mount"`             // [7.42] [File] [Experimental] A filesystem was mounted
	Chdir       ChdirEvent    `field:"chdir" event:"chdir"`             // [7.52] [File] [Experimental] A process changed the current directory

	// process events
	Exec              ExecEvent          `field:"exec" event:"exec"`                 // [7.27] [Process] A process was executed (does not trigger on fork syscalls).
	SetUID            SetuidEvent        `field:"setuid" event:"setuid"`             // [7.27] [Process] A process changed its effective uid
	SetGID            SetgidEvent        `field:"setgid" event:"setgid"`             // [7.27] [Process] A process changed its effective gid
	Capset            CapsetEvent        `field:"capset" event:"capset"`             // [7.27] [Process] A process changed its capacity set
	Signal            SignalEvent        `field:"signal" event:"signal"`             // [7.35] [Process] A signal was sent
	Exit              ExitEvent          `field:"exit" event:"exit"`                 // [7.38] [Process] A process was terminated
	Setrlimit         SetrlimitEvent     `field:"setrlimit" event:"setrlimit"`       // [7.68] [Process] A setrlimit command was executed
	CapabilitiesUsage CapabilitiesEvent  `field:"capabilities" event:"capabilities"` // [7.70] [Process] [Experimental] A process used some capabilities
	Syscalls          SyscallsEvent      `field:"-"`
	LoginUIDWrite     LoginUIDWriteEvent `field:"-"`
	PrCtl             PrCtlEvent         `field:"prctl" event:"prctl"` // [7.71] [Process] A prctl command was executed

	// network syscalls
	Bind       BindEvent       `field:"bind" event:"bind"`             // [7.37] [Network] A bind was executed
	Connect    ConnectEvent    `field:"connect" event:"connect"`       // [7.60] [Network] A connect was executed
	Accept     AcceptEvent     `field:"accept" event:"accept"`         // [7.63] [Network] An accept was executed
	SetSockOpt SetSockOptEvent `field:"setsockopt" event:"setsockopt"` // [7.68] [Network] A setsockopt was executed
	Socket     SocketEvent     `field:"socket" event:"socket"`         // [7.81] [Network] A socket was created

	// kernel events
	SELinux      SELinuxEvent      `field:"selinux" event:"selinux"`             // [7.30] [Kernel] An SELinux operation was run
	BPF          BPFEvent          `field:"bpf" event:"bpf"`                     // [7.33] [Kernel] A BPF command was executed
	PTrace       PTraceEvent       `field:"ptrace" event:"ptrace"`               // [7.35] [Kernel] A ptrace command was executed
	MMap         MMapEvent         `field:"mmap" event:"mmap"`                   // [7.35] [Kernel] A mmap command was executed
	MProtect     MProtectEvent     `field:"mprotect" event:"mprotect"`           // [7.35] [Kernel] A mprotect command was executed
	LoadModule   LoadModuleEvent   `field:"load_module" event:"load_module"`     // [7.35] [Kernel] A new kernel module was loaded
	UnloadModule UnloadModuleEvent `field:"unload_module" event:"unload_module"` // [7.35] [Kernel] A kernel module was deleted
	SysCtl       SysCtlEvent       `field:"sysctl" event:"sysctl"`               // [7.65] [Kernel] A sysctl parameter was read or modified
	CgroupWrite  CgroupWriteEvent  `field:"cgroup_write" event:"cgroup_write"`   // [7.68] [Kernel] A process migrated another process to a cgroup
	Unshare      UnshareEvent      `field:"unshare" event:"unshare"`             // [7.84] [Kernel] A process created new namespaces
	SetNS        SetNSEvent        `field:"setns" event:"setns"`                 // [7.86] [Kernel] A thread joined an existing namespace

	// network events
	DNS                DNSEvent                `field:"dns" event:"dns"`                                   // [7.36] [Network] A DNS request was sent
	IMDS               IMDSEvent               `field:"imds" event:"imds"`                                 // [7.55] [Network] An IMDS event was captured
	RawPacket          RawPacketEvent          `field:"packet" event:"packet"`                             // [7.60] [Network] A raw network packet was captured
	NetworkFlowMonitor NetworkFlowMonitorEvent `field:"network_flow_monitor" event:"network_flow_monitor"` // [7.63] [Network] A network monitor event was sent
	FailedDNS          FailedDNSEvent          `field:"failed_dns" event:"failed_dns"`                     // [7.7X] [Network] A DNS packet failed to be decoded

	// on-demand events
	OnDemand OnDemandEvent `field:"ondemand" event:"ondemand"`

	// internal usage
	Umount           UmountEvent           `field:"-"`
	InvalidateDentry InvalidateDentryEvent `field:"-"`
	ArgsEnvs         ArgsEnvsEvent         `field:"-"`
	MountReleased    MountReleasedEvent    `field:"-"`
	MountWritten     MountWrittenEvent     `field:"-"`
	CgroupTracing    CgroupTracingEvent    `field:"-"`
	NetDevice        NetDeviceEvent        `field:"-"`
	VethPair         VethPairEvent         `field:"-"`
	UnshareMountNS   UnshareMountNSEvent   `field:"-"`
	TracerMemfdSeal  TracerMemfdSealEvent  `field:"-"`
}

// NewEventZeroer returns a function that can be used to zero an Event
func NewEventZeroer() func(*Event) {
	var eventZero = Event{Os: runtime.GOOS}

	return func(e *Event) {
		e.Signature = eventZero.Signature
		e.Async = eventZero.Async
		e.SpanContext = eventZero.SpanContext
		e.GoLabels = eventZero.GoLabels
		e.NetworkContext = eventZero.NetworkContext

		switch e.GetEventType() {
		case PrCtlEventType:

			e.PrCtl = eventZero.PrCtl
			e.BaseEvent = eventZero.BaseEvent
		case FileOpenEventType:
			e.Open = eventZero.Open
			e.BaseEvent = eventZero.BaseEvent
		case SetSockOptEventType:
			e.SetSockOpt = eventZero.SetSockOpt
			e.BaseEvent = eventZero.BaseEvent
		case ArgsEnvsEventType:
			e.ArgsEnvs = eventZero.ArgsEnvs
			e.BaseEvent = eventZero.BaseEvent
		case ConnectEventType:
			e.Connect = eventZero.Connect
			e.BaseEvent = eventZero.BaseEvent
		case MMapEventType:
			e.MMap = eventZero.MMap
			e.BaseEvent = eventZero.BaseEvent
		case DNSEventType:
			e.DNS = eventZero.DNS
			e.BaseEvent = eventZero.BaseEvent
		case FileUnlinkEventType:
			e.Unlink = eventZero.Unlink
			e.BaseEvent = eventZero.BaseEvent
		case AcceptEventType:
			e.Accept = eventZero.Accept
			e.BaseEvent = eventZero.BaseEvent
		case MountWrittenEventType:
			e.MountWritten = eventZero.MountWritten
			e.BaseEvent = eventZero.BaseEvent
		default:
			*e = eventZero
		}

	}
}

// GetContainerID returns event's process container ID if any
func (e *Event) GetContainerID() string {
	if e.ProcessContext == nil {
		return ""
	}
	return string(e.ProcessContext.Process.ContainerContext.ContainerID)
}

// CGroupSource indicates the origin of a cgroup entry
type CGroupSource uint64

const (
	// CGroupSourceUnknown defines a cgroup entry from an unknown source
	CGroupSourceUnknown CGroupSource = iota
	// CGroupSourceEvent defines a cgroup entry populated from a kernel event
	CGroupSourceEvent
	// CGroupSourceProcFS defines a cgroup entry populated from the procfs fallback
	CGroupSourceProcFS
)

// String returns a string representation of the cgroup source
func (s CGroupSource) String() string {
	switch s {
	case CGroupSourceEvent:
		return "event"
	case CGroupSourceProcFS:
		return "procfs"
	default:
		return "unknown"
	}
}

// CGroupContext holds the cgroup context of an event
type CGroupContext struct {
	*Releasable
	CGroupID      containerutils.CGroupID `field:"id"` // SECLDoc[id] Definition:`ID of the cgroup`
	CGroupPathKey PathKey                 `field:"file"`
	CGroupVersion int                     `field:"version,handler:ResolveCGroupVersion"` // SECLDoc[version] Definition:`[Experimental] Version of the cgroup API`
	CGroupSource  CGroupSource            `field:"-"`
	CreatedAt     uint64                  `field:"created_at,opts:gen_getters"` // SECLDoc[created_at] Definition:`Timestamp of the creation of the cgroup`
}

// UnixCreatedAt returns the creation time of the cgroup
func (cg *CGroupContext) UnixCreatedAt() time.Time {
	return time.Unix(0, int64(cg.CreatedAt))
}

// IsNull returns true if the cgroup context is null
func (cg *CGroupContext) IsNull() bool {
	return cg.CGroupPathKey.IsNull() && cg.CGroupID == ""
}

// IsResolved returns true if the cgroup context is resolved & not null
func (cg *CGroupContext) IsResolved() bool {
	return cg.CGroupID != "" && !cg.CGroupPathKey.IsNull()
}

// Equals returns true if the two cgroup contexts are equal
func (cg *CGroupContext) Equals(cg2 *CGroupContext) bool {
	return cg.CGroupPathKey.Inode == cg2.CGroupPathKey.Inode
}

// Hash returns a unique key for the entity
func (cg *CGroupContext) Hash() eval.ScopeHashKey {
	return eval.ScopeHashKey{
		String: string(cg.CGroupID),
	}
}

// ParentScope returns the parent entity scope
func (cg *CGroupContext) ParentScope() (eval.VariableScope, bool) {
	return nil, false
}

// SyscallEvent contains common fields for all the event
type SyscallEvent struct {
	Retval int64 `field:"retval"` // SECLDoc[retval] Definition:`Return value of the syscall` Constants:`Error constants`
}

// SyscallContext contains syscall context
type SyscallContext struct {
	ID uint32 `field:"-"`

	StrArg1 string `field:"syscall.str1,handler:ResolveSyscallCtxArgsStr1,weight:900,opts:getters_only|skip_ad"`
	StrArg2 string `field:"syscall.str2,handler:ResolveSyscallCtxArgsStr2,weight:900,opts:getters_only|skip_ad"`
	StrArg3 string `field:"syscall.str3,handler:ResolveSyscallCtxArgsStr3,weight:900,opts:getters_only|skip_ad"`

	IntArg1 int64 `field:"syscall.int1,handler:ResolveSyscallCtxArgsInt1,weight:900,opts:getters_only|skip_ad"`
	IntArg2 int64 `field:"syscall.int2,handler:ResolveSyscallCtxArgsInt2,weight:900,opts:getters_only|skip_ad"`
	IntArg3 int64 `field:"syscall.int3,handler:ResolveSyscallCtxArgsInt3,weight:900,opts:getters_only|skip_ad"`

	Resolved bool `field:"-"`
}

// GoLabelsContext is a handle to a set of Go pprof labels captured at syscall
// entry and stored in the go_labels_ctx ring. The raw labels are parsed
// in user space to resolve span/trace ids (see the golabelsctx resolver).
type GoLabelsContext struct {
	ID       uint32 `field:"-"`
	Resolved bool   `field:"-"`
}

// ChmodEvent represents a chmod event
type ChmodEvent struct {
	SyscallEvent
	SyscallContext
	File FileEvent `field:"file"`
	Mode uint32    `field:"file.destination.mode; file.destination.rights"` // SECLDoc[file.destination.mode] Definition:`New mode of the chmod-ed file` Constants:`File mode constants` SECLDoc[file.destination.rights] Definition:`New rights of the chmod-ed file` Constants:`File mode constants`

	// Syscall context aliases
	SyscallPath string `field:"syscall.path,ref:chmod.syscall.str1"` // SECLDoc[syscall.path] Definition:`path argument of the syscall`
	SyscallMode int64  `field:"syscall.mode,ref:chmod.syscall.int2"` // SECLDoc[syscall.mode] Definition:`mode argument of the syscall`
}

// ChownEvent represents a chown event
type ChownEvent struct {
	SyscallEvent
	SyscallContext
	File  FileEvent `field:"file"`
	UID   int64     `field:"file.destination.uid"`                           // SECLDoc[file.destination.uid] Definition:`New UID of the chown-ed file's owner`
	User  string    `field:"file.destination.user,handler:ResolveChownUID"`  // SECLDoc[file.destination.user] Definition:`New user of the chown-ed file's owner`
	GID   int64     `field:"file.destination.gid"`                           // SECLDoc[file.destination.gid] Definition:`New GID of the chown-ed file's owner`
	Group string    `field:"file.destination.group,handler:ResolveChownGID"` // SECLDoc[file.destination.group] Definition:`New group of the chown-ed file's owner`

	// Syscall context aliases
	SyscallPath string `field:"syscall.path,ref:chown.syscall.str1"` // SECLDoc[syscall.path] Definition:`Path argument of the syscall`
	SyscallUID  int64  `field:"syscall.uid,ref:chown.syscall.int2"`  // SECLDoc[syscall.uid] Definition:`UID argument of the syscall`
	SyscallGID  int64  `field:"syscall.gid,ref:chown.syscall.int3"`  // SECLDoc[syscall.gid] Definition:`GID argument of the syscall`
}

// SetuidEvent represents a setuid event
type SetuidEvent struct {
	UID    uint32 `field:"uid"`                                // SECLDoc[uid] Definition:`New UID of the process`
	User   string `field:"user,handler:ResolveSetuidUser"`     // SECLDoc[user] Definition:`New user of the process`
	EUID   uint32 `field:"euid"`                               // SECLDoc[euid] Definition:`New effective UID of the process`
	EUser  string `field:"euser,handler:ResolveSetuidEUser"`   // SECLDoc[euser] Definition:`New effective user of the process`
	FSUID  uint32 `field:"fsuid"`                              // SECLDoc[fsuid] Definition:`New FileSystem UID of the process`
	FSUser string `field:"fsuser,handler:ResolveSetuidFSUser"` // SECLDoc[fsuser] Definition:`New FileSystem user of the process`
}

// SetgidEvent represents a setgid event
type SetgidEvent struct {
	GID     uint32 `field:"gid"`                                  // SECLDoc[gid] Definition:`New GID of the process`
	Group   string `field:"group,handler:ResolveSetgidGroup"`     // SECLDoc[group] Definition:`New group of the process`
	EGID    uint32 `field:"egid"`                                 // SECLDoc[egid] Definition:`New effective GID of the process`
	EGroup  string `field:"egroup,handler:ResolveSetgidEGroup"`   // SECLDoc[egroup] Definition:`New effective group of the process`
	FSGID   uint32 `field:"fsgid"`                                // SECLDoc[fsgid] Definition:`New FileSystem GID of the process`
	FSGroup string `field:"fsgroup,handler:ResolveSetgidFSGroup"` // SECLDoc[fsgroup] Definition:`New FileSystem group of the process`
}

// CapsetEvent represents a capset event
type CapsetEvent struct {
	CapEffective uint64 `field:"cap_effective"` // SECLDoc[cap_effective] Definition:`Effective capability set of the process` Constants:`Kernel Capability constants`
	CapPermitted uint64 `field:"cap_permitted"` // SECLDoc[cap_permitted] Definition:`Permitted capability set of the process` Constants:`Kernel Capability constants`
}

// Credentials represents the kernel credentials of a process
type Credentials struct {
	UID   uint32 `field:"uid"`   // SECLDoc[uid] Definition:`UID of the process`
	GID   uint32 `field:"gid"`   // SECLDoc[gid] Definition:`GID of the process`
	User  string `field:"user"`  // SECLDoc[user] Definition:`User of the process` Example:`process.user == "root"` Description:`Constrain an event to be triggered by a process running as the root user.`
	Group string `field:"group"` // SECLDoc[group] Definition:`Group of the process`

	EUID   uint32 `field:"euid"`   // SECLDoc[euid] Definition:`Effective UID of the process`
	EGID   uint32 `field:"egid"`   // SECLDoc[egid] Definition:`Effective GID of the process`
	EUser  string `field:"euser"`  // SECLDoc[euser] Definition:`Effective user of the process`
	EGroup string `field:"egroup"` // SECLDoc[egroup] Definition:`Effective group of the process`

	FSUID   uint32 `field:"fsuid"`   // SECLDoc[fsuid] Definition:`FileSystem-uid of the process`
	FSGID   uint32 `field:"fsgid"`   // SECLDoc[fsgid] Definition:`FileSystem-gid of the process`
	FSUser  string `field:"fsuser"`  // SECLDoc[fsuser] Definition:`FileSystem-user of the process`
	FSGroup string `field:"fsgroup"` // SECLDoc[fsgroup] Definition:`FileSystem-group of the process`

	AUID uint32 `field:"auid"` // SECLDoc[auid] Definition:`Login UID of the process`

	CapEffective uint64 `field:"cap_effective"` // SECLDoc[cap_effective] Definition:`Effective capability set of the process` Constants:`Kernel Capability constants`
	CapPermitted uint64 `field:"cap_permitted"` // SECLDoc[cap_permitted] Definition:`Permitted capability set of the process` Constants:`Kernel Capability constants`
}

// LinuxBinprm contains content from the linux_binprm struct, which holds the arguments used for loading binaries
type LinuxBinprm struct {
	FileEvent FileEvent `field:"file"`
}

// SetInterpreterFields set the proper field so that this will be seen as a valid interpreter, see HasInterpreter
func SetInterpreterFields(bprm *LinuxBinprm, subField string, _ interface{}) (bool, error) {
	// set a fake inode so that the interpreter becomes valid
	if bprm.FileEvent.Inode == 0 && subField != "file.inode" {
		bprm.FileEvent.Inode = fakeInodeMSW
	}
	return true, nil
}

// FileCapabilities contains capabilities attached to the executable, independently
// of the process credentials and observed capability usage. Kernel exec events
// collect the file sets before bounding-set filtering. Procfs snapshot/fallback
// reads the current executable's xattr, which may have changed since exec.
type FileCapabilities struct {
	Permitted   uint64 `field:"permitted"`   // SECLDoc[permitted] Definition:`Permitted capabilities attached to the executable file, before any process bounding-set filtering` Constants:`Kernel Capability constants`
	Inheritable uint64 `field:"inheritable"` // SECLDoc[inheritable] Definition:`Inheritable capabilities attached to the executable file` Constants:`Kernel Capability constants`
	Effective   bool   `field:"effective"`   // SECLDoc[effective] Definition:`File effective capability bit, which requests that capabilities granted during exec also become effective`
	Available   bool   `field:"available"`   // SECLDoc[available] Definition:`Whether valid file capability data was collected during exec or read from the current executable during procfs snapshot/fallback; false also covers absent attributes and unavailable collection`
}

// Process represents a process
type Process struct {
	PIDContext

	FileEvent        FileEvent        `field:"file,check:IsNotKworker"`
	FileCapabilities FileCapabilities `field:"file.capabilities,check:IsNotKworker"`

	CGroup           CGroupContext    `field:"cgroup"`    // SECLDoc[cgroup] Definition:`CGroup`
	ContainerContext ContainerContext `field:"container"` // SECLDoc[container] Definition:`Container`

	TTYName     string      `field:"tty_name"`                                                          // SECLDoc[tty_name] Definition:`Name of the TTY associated with the process`
	Comm        string      `field:"comm"`                                                              // SECLDoc[comm] Definition:`Comm attribute of the process`
	LinuxBinprm LinuxBinprm `field:"interpreter,check:HasInterpreter,set_handler:SetInterpreterFields"` // Script interpreter as identified by the shebang

	// pid_cache_t
	ForkTime time.Time `field:"fork_time,opts:getters_only"`
	ExecTime time.Time `field:"exec_time,opts:getters_only"`
	// ExitTime is set only when the process exits (do_exit).
	ExitTime time.Time `field:"exit_time,opts:getters_only"`
	// StopExecutionTime is set when this process cache entry stops being the
	// currently executing image, either because it was replaced by a later exec
	// or because the process exited. Unlike ExitTime, it is intentionally not
	// exposed as a SECL field and must not be used as proof of a final process exit.
	StopExecutionTime time.Time `field:"-"`
	// ProcfsReadTime records when /proc/<pid>/exe was observed for entries
	// populated from procfs (distinct from ExecTime, which holds process
	// creation/fork time from /proc).
	ProcfsReadTime time.Time `field:"-"`

	ForkFlags uint64 `field:"-"`

	// InitialMntNS is the MntNS the process had at fork or exec, saved when MntNS is first
	// updated by a later unshare or setns, 0 until then. Use GetInitialMntNS to read it
	InitialMntNS uint32 `field:"-"`

	// TODO: merge with ExecTime
	CreatedAt uint64 `field:"created_at,handler:ResolveProcessCreatedAt"` // SECLDoc[created_at] Definition:`Timestamp of the creation of the process`

	Cookie uint64 `field:"-"`

	// credentials_t section of pid_cache_t
	Credentials

	CapsAttempted uint64 `field:"caps_attempted"` // SECLDoc[caps_attempted] Definition:`Bitmask of the capabilities that the process attempted to use` Constants:`Kernel Capability constants`
	CapsUsed      uint64 `field:"caps_used"`      // SECLDoc[caps_used] Definition:`Bitmask of the capabilities that the process successfully used` Constants:`Kernel Capability constants`

	CapsAttemptedHostUserNS uint64 `field:"caps_attempted_host_userns"` // SECLDoc[caps_attempted_host_userns] Definition:`Bitmask of the capabilities that the process attempted to use through checks that always target the initial user namespace` Constants:`Kernel Capability constants`
	CapsUsedHostUserNS      uint64 `field:"caps_used_host_userns"`      // SECLDoc[caps_used_host_userns] Definition:`Bitmask of the capabilities that the process successfully used through checks that always target the initial user namespace` Constants:`Kernel Capability constants`

	UserSession UserSessionContext `field:"user_session"` // SECLDoc[user_session] Definition:`User Session context of this process`

	AWSSecurityCredentials []AWSSecurityCredentials `field:"aws_security_credentials,iterator:AWSSecurityCredentialsIterator,opts:exposed_at_event_root_only"` // AWS security credentials this process resolved from IMDS; only exposed at the root of a process context, the accessors generator keeps a single iterator per field so it cannot be nested under the ancestors one

	Tracer Tracer `field:"-"`

	ArgsID uint64 `field:"-"`
	EnvsID uint64 `field:"-"`

	ArgsEntry *ArgsEntry `field:"-"`
	EnvsEntry *EnvsEntry `field:"-"`

	// defined to generate accessors, ArgsTruncated and EnvsTruncated are used during by unmarshaller
	Argv0         string   `field:"argv0,handler:ResolveProcessArgv0,weight:100"`                                                                                                                                                                            // SECLDoc[argv0] Definition:`First argument of the process`
	Args          string   `field:"args,handler:ResolveProcessArgs,weight:500,opts:skip_ad"`                                                                                                                                                                 // SECLDoc[args] Definition:`Arguments of the process (as a string, excluding argv0)` Example:`exec.args == "-sV -p 22,53,110,143,4564 198.116.0-255.1-127"` Description:`Matches any process with these exact arguments.` Example:`exec.args =~ "* -F * http*"` Description:`Matches any process that has the "-F" argument anywhere before an argument starting with "http".`
	Argv          []string `field:"argv,handler:ResolveProcessArgv,weight:500; cmdargv,handler:ResolveProcessCmdArgv,opts:getters_only; args_flags,handler:ResolveProcessArgsFlags,opts:helper; args_options,handler:ResolveProcessArgsOptions,opts:helper"` // SECLDoc[argv] Definition:`Arguments of the process (as an array, excluding argv0)` Example:`exec.argv in ["127.0.0.1"]` Description:`Matches any process that has this IP address as one of its arguments.` SECLDoc[args_flags] Definition:`Flags in the process arguments` Example:`exec.args_flags in ["s"] && exec.args_flags in ["V"]` Description:`Matches any process with both "-s" and "-V" flags in its arguments. Also matches "-sV".` SECLDoc[args_options] Definition:`Argument of the process as options` Example:`exec.args_options in ["p=0-1024"]` Description:`Matches any process that has either "-p 0-1024" or "--p=0-1024" in its arguments.`
	ArgsTruncated bool     `field:"args_truncated,handler:ResolveProcessArgsTruncated"`                                                                                                                                                                      // SECLDoc[args_truncated] Definition:`Indicator of arguments truncation`
	Envs          []string `field:"envs,handler:ResolveProcessEnvs,weight:100"`                                                                                                                                                                              // SECLDoc[envs] Definition:`Environment variable names of the process`
	Envp          []string `field:"envp,handler:ResolveProcessEnvp,weight:100"`                                                                                                                                                                              // SECLDoc[envp] Definition:`Environment variables of the process`
	EnvsTruncated bool     `field:"envs_truncated,handler:ResolveProcessEnvsTruncated"`                                                                                                                                                                      // SECLDoc[envs_truncated] Definition:`Indicator of environment variables truncation`

	Env map[string]string `field:"env,handler:ResolveProcessEnv,weight:100,opts:helper"` // SECLDoc[env] Definition:`Environment variables of the process, read by name: the first value of a variable set more than once, as getenv` Example:`exec.env["LD_PRELOAD"] != ""` Description:`Matches the execution of a process with the LD_PRELOAD environment variable set to a value.`

	ArgsScrubbed string   `field:"args_scrubbed,handler:ResolveProcessArgsScrubbed,opts:getters_only"`
	ArgvScrubbed []string `field:"argv_scrubbed,handler:ResolveProcessArgvScrubbed,opts:getters_only"`

	// symlink to the process binary
	SymlinkPathnameStr [MaxSymlinks]string `field:"-"`
	SymlinkBasenameStr string              `field:"-"`

	// IsThread is the negation of IsExec and should be manipulated directly
	IsThread                bool `field:"is_thread,handler:ResolveProcessIsThread"` // SECLDoc[is_thread] Definition:`Indicates whether the process is considered a thread (that is, a child process that hasn't executed another program)`
	IsExec                  bool `field:"is_exec"`                                  // SECLDoc[is_exec] Definition:`Indicates whether the process entry is from a new binary execution`
	IsExecExec              bool `field:"-"`                                        // Indicates whether the process is an exec following another exec
	IsParentMissing         bool `field:"-"`                                        // Indicates the direct parent is missing
	IsProcfsInodeMismatched bool `field:"-"`                                        // Indicates a procfs fallback entry whose executable image disagreed with the event inode

	Source uint64 `field:"-"`

	IsThroughSymLink bool `field:"-"` // Indicates whether the process is through a symlink
}

// SetAncestorFields force the process cache entry to be valid
func SetAncestorFields(pce *ProcessCacheEntry, subField string, _ interface{}) (bool, error) {
	if subField != "is_kworker" {
		pce.IsKworker = false
	}
	return true, nil
}

// Hash returns a unique key for the entity
func (pc *ProcessCacheEntry) Hash() eval.ScopeHashKey {
	return eval.ScopeHashKey{
		Uintptr: uintptr(unsafe.Pointer(pc)),
	}
}

// ParentScope returns the parent entity scope
func (pc *ProcessCacheEntry) ParentScope() (eval.VariableScope, bool) {
	return pc.Ancestor, pc.Ancestor != nil
}

// ExecEvent represents a exec event
type ExecEvent struct {
	SyscallContext
	*Process
	FileMetadata FileMetadata `field:"file.metadata"`

	// Syscall context aliases
	SyscallPath string `field:"syscall.path,ref:exec.syscall.str1"` // SECLDoc[syscall.path] Definition:`path argument of the syscall`
}

// FileFields holds the information required to identify a file
type FileFields struct {
	UID   uint32 `field:"uid"`                                           // SECLDoc[uid] Definition:`UID of the file's owner`
	User  string `field:"user,handler:ResolveFileFieldsUser"`            // SECLDoc[user] Definition:`User of the file's owner`
	GID   uint32 `field:"gid"`                                           // SECLDoc[gid] Definition:`GID of the file's owner`
	Group string `field:"group,handler:ResolveFileFieldsGroup"`          // SECLDoc[group] Definition:`Group of the file's owner`
	Mode  uint16 `field:"mode;rights,handler:ResolveRights,opts:helper"` // SECLDoc[mode] Definition:`Mode of the file` Constants:`Inode mode constants` SECLDoc[rights] Definition:`Rights of the file` Constants:`File mode constants`
	CTime uint64 `field:"change_time"`                                   // SECLDoc[change_time] Definition:`Change time (ctime) of the file`
	MTime uint64 `field:"modification_time"`                             // SECLDoc[modification_time] Definition:`Modification time (mtime) of the file`

	PathKey
	Device uint32 `field:"-"`

	InUpperLayer bool `field:"in_upper_layer,handler:ResolveFileFieldsInUpperLayer"` // SECLDoc[in_upper_layer] Definition:`Indicator of the file layer, for example, in an OverlayFS`

	NLink uint32 `field:"-"`
	Flags int32  `field:"-"`
}

// IsDir reports whether the file mode represents a directory.
func (f *FileFields) IsDir() bool {
	return f.Mode&syscall.S_IFMT == syscall.S_IFDIR
}

// FileEvent is the common file event type
type FileEvent struct {
	FileFields

	PathnameStr string `field:"path,handler:ResolveFilePath,opts:length" op_override:"ProcessSymlinkPathname,OverlayFSPathname"` // SECLDoc[path] Definition:`File's path` Example:`exec.file.path == "/usr/bin/apt"` Description:`Matches the execution of the file located at /usr/bin/apt` Example:`open.file.path == "/etc/passwd"` Description:`Matches any process opening the /etc/passwd file.`
	BasenameStr string `field:"name,handler:ResolveFileBasename,opts:length" op_override:"ProcessSymlinkBasename"`               // SECLDoc[name] Definition:`File's basename` Example:`exec.file.name == "apt"` Description:`Matches the execution of any file named apt.`
	Filesystem  string `field:"filesystem,handler:ResolveFileFilesystem"`                                                        // SECLDoc[filesystem] Definition:`File's filesystem`
	Extension   string `field:"extension,handler:ResolveFileExtension" op_override:"eval.ExtensionCmp"`                          // SECLDoc[extension] Definition:`File's extension`

	MountPath               string `field:"-"`
	MountSource             uint32 `field:"-"`
	MountOrigin             uint32 `field:"-"`
	MountVisible            bool   `field:"mount_visible"`  // SECLDoc[mount_visible] Definition:`Indicates whether the file's mount is visible in the VFS`
	MountDetached           bool   `field:"mount_detached"` // SECLDoc[mount_detached] Definition:`Indicates whether the file's mount is detached from the VFS`
	MountVisibilityResolved bool   `field:"-"`

	PathResolutionError error `field:"-"`

	PkgName       string `field:"package.name,handler:ResolvePackageName"`                    // SECLDoc[package.name] Definition:`[Experimental] Name of the package that provided this file`
	PkgVersion    string `field:"package.version,handler:ResolvePackageVersion"`              // SECLDoc[package.version] Definition:`[Experimental] Full version of the package that provided this file`
	PkgEpoch      int    `field:"package.epoch,handler:ResolvePackageEpoch"`                  // SECLDoc[package.epoch] Definition:`[Experimental] Epoch of the package that provided this file`
	PkgRelease    string `field:"package.release,handler:ResolvePackageRelease"`              // SECLDoc[package.release] Definition:`[Experimental] Release of the package that provided this file`
	PkgSrcVersion string `field:"package.source_version,handler:ResolvePackageSourceVersion"` // SECLDoc[package.source_version] Definition:`[Experimental] Full version of the source package of the package that provided this file`
	PkgSrcEpoch   int    `field:"package.source_epoch,handler:ResolvePackageSourceEpoch"`     // SECLDoc[package.source_epoch] Definition:`[Experimental] Epoch of the source package of the package that provided this file`
	PkgSrcRelease string `field:"package.source_release,handler:ResolvePackageSourceRelease"` // SECLDoc[package.source_release] Definition:`[Experimental] Release of the source package of the package that provided this file`

	HashState HashState `field:"-"`
	Hashes    []string  `field:"hashes,handler:ResolveHashesFromEvent,opts:skip_ad,weight:999"` // SECLDoc[hashes] Definition:`[Experimental] List of cryptographic hashes computed for this file`

	// used to mark as already resolved, can be used in case of empty path
	IsPathnameStrResolved bool `field:"-"`
	IsBasenameStrResolved bool `field:"-"`
}

// InvalidateDentryEvent defines a invalidate dentry event
type InvalidateDentryEvent struct {
	Inode   uint64
	MountID uint32
}

// MountReleasedEvent defines a mount released event
type MountReleasedEvent struct {
	MountID       uint32
	MountIDUnique uint64
}

// LinkEvent represents a link event
type LinkEvent struct {
	SyscallEvent
	SyscallContext
	Source FileEvent `field:"file"`
	Target FileEvent `field:"file.destination"`

	// Syscall context aliases
	SyscallPath            string `field:"syscall.path,ref:link.syscall.str1"`             // SECLDoc[syscall.path] Definition:`Path argument of the syscall`
	SyscallDestinationPath string `field:"syscall.destination.path,ref:link.syscall.str2"` // SECLDoc[syscall.destination.path] Definition:`Destination path argument of the syscall`
}

// MkdirEvent represents a mkdir event
type MkdirEvent struct {
	SyscallEvent
	SyscallContext
	File FileEvent `field:"file"`
	Mode uint32    `field:"file.destination.mode; file.destination.rights"` // SECLDoc[file.destination.mode] Definition:`Mode of the new directory` Constants:`File mode constants` SECLDoc[file.destination.rights] Definition:`Rights of the new directory` Constants:`File mode constants`

	// Syscall context aliases
	SyscallPath string `field:"syscall.path,ref:mkdir.syscall.str1"` // SECLDoc[syscall.path] Definition:`Path argument of the syscall`
	SyscallMode uint32 `field:"syscall.mode,ref:mkdir.syscall.int2"` // SECLDoc[syscall.mode] Definition:`Mode of the new directory`
}

// ArgsEnvsEvent defines a args/envs event
type ArgsEnvsEvent struct {
	ArgsEnvs
}

// Mount represents a mountpoint (used by MountEvent, FsmountEvent and UnshareMountNSEvent)
type Mount struct {
	MountID              uint32   `field:"-"`
	MountIDUnique        uint64   `field:"-"`
	Device               uint32   `field:"-"`
	ParentPathKey        PathKey  `field:"-"`
	Children             []uint32 `field:"-"`
	RootPathKey          PathKey  `field:"-"`
	BindSrcMountID       uint32   `field:"-"`
	BindSrcMountIDUnique uint64   `field:"-"`
	ParentMountIDUnique  uint64   `field:"-"`
	FSType               string   `field:"fs_type"` // SECLDoc[fs_type] Definition:`Type of the mounted file system`
	MountPointStr        string   `field:"-"`
	RootStr              string   `field:"-"`
	Path                 string   `field:"-"`
	Origin               uint32   `field:"-"`
	Detached             bool     `field:"detached"` // SECLDoc[detached] Definition:`Mount is detached from the VFS`
	Visible              bool     `field:"visible"`  // SECLDoc[visible] Definition:`Mount is visible in the VFS`
	NamespaceInode       uint32   `field:"-"`
	MountFlags           uint32   `field:"flags"` // SECLDoc[flags] Definition:`Per-mount attributes represented as a bitmask using the canonical MOUNT_ATTR_* layout`
}

// MountEvent represents a mount event
type MountEvent struct {
	SyscallEvent
	SyscallContext
	Mount
	MountPointPath                 string `field:"mountpoint.path,handler:ResolveMountPointPath"` // SECLDoc[mountpoint.path] Definition:`Path of the mount point`
	MountSourcePath                string `field:"source.path,handler:ResolveMountSourcePath"`    // SECLDoc[source.path] Definition:`Source path of a bind mount`
	MountRootPath                  string `field:"root.path,handler:ResolveMountRootPath"`        // SECLDoc[root.path] Definition:`Root path of the mount`
	MountPointPathResolutionError  error  `field:"-"`
	MountSourcePathResolutionError error  `field:"-"`
	MountRootPathResolutionError   error  `field:"-"`

	// Syscall context aliases
	SyscallSourcePath     string `field:"syscall.source.path,ref:mount.syscall.str1"`     // SECLDoc[syscall.source.path] Definition:`Source path argument of the syscall`
	SyscallMountpointPath string `field:"syscall.mountpoint.path,ref:mount.syscall.str2"` // SECLDoc[syscall.mountpoint.path] Definition:`Mount point path argument of the syscall`
	SyscallFSType         string `field:"syscall.fs_type,ref:mount.syscall.str3"`         // SECLDoc[syscall.fs_type] Definition:`File system type argument of the syscall`
}

// UnshareMountNSEvent represents a mount cloned from a newly created mount namespace
type UnshareMountNSEvent struct {
	Mount
}

// UnshareEvent represents a namespace creation via the unshare syscall
type UnshareEvent struct {
	SyscallEvent
	Flags uint64 `field:"flags"` // SECLDoc[flags] Definition:`Namespace flags requested by the unshare call` Constants:`Clone flags`
}

// ChdirEvent represents a chdir event
type ChdirEvent struct {
	SyscallEvent
	SyscallContext
	File FileEvent `field:"file"`

	// Syscall context aliases
	SyscallPath string `field:"syscall.path,ref:chdir.syscall.str1"` // SECLDoc[syscall.path] Definition:`path argument of the syscall`
}

// OpenEvent represents an open event
type OpenEvent struct {
	SyscallEvent
	SyscallContext
	File  FileEvent `field:"file"`
	Flags uint32    `field:"flags"`                 // SECLDoc[flags] Definition:`Flags used when opening the file` Constants:`Open flags`
	Mode  uint32    `field:"file.destination.mode"` // SECLDoc[file.destination.mode] Definition:`Mode of the created file` Constants:`File mode constants`

	SampleCookie uint64 `field:"-"`

	// Syscall context aliases
	SyscallPath  string `field:"syscall.path,ref:open.syscall.str1"`  // SECLDoc[syscall.path] Definition:`Path argument of the syscall`
	SyscallFlags uint32 `field:"syscall.flags,ref:open.syscall.int2"` // SECLDoc[syscall.flags] Definition:`Flags argument of the syscall`
	SyscallMode  uint32 `field:"syscall.mode,ref:open.syscall.int3"`  // SECLDoc[syscall.mode] Definition:`Mode argument of the syscall`
}

// SELinuxEvent represents a selinux event
type SELinuxEvent struct {
	File            FileEvent        `field:"-"`
	EventKind       SELinuxEventKind `field:"-"`
	BoolName        string           `field:"bool.name,handler:ResolveSELinuxBoolName"` // SECLDoc[bool.name] Definition:`SELinux boolean name`
	BoolChangeValue string           `field:"bool.state"`                               // SECLDoc[bool.state] Definition:`SELinux boolean new value`
	BoolCommitValue bool             `field:"bool_commit.state"`                        // SECLDoc[bool_commit.state] Definition:`Indicator of a SELinux boolean commit operation`
	EnforceStatus   string           `field:"enforce.status"`                           // SECLDoc[enforce.status] Definition:`SELinux enforcement status (one of "enforcing", "permissive", "disabled")`
}

// PIDContext holds the process context of a kernel event
type PIDContext struct {
	Pid           uint32 `field:"pid"`        // SECLDoc[pid] Definition:`Process ID of the process (also called thread group ID)`
	Tid           uint32 `field:"tid"`        // SECLDoc[tid] Definition:`Thread ID of the thread`
	NetNS         uint32 `field:"netns"`      // SECLDoc[netns] Definition:`NetNS ID of the process`
	MntNS         uint32 `field:"mntns"`      // SECLDoc[mntns] Definition:`MNTNS ID of the process`
	IsKworker     bool   `field:"is_kworker"` // SECLDoc[is_kworker] Definition:`Indicates whether the process is a kworker/kthread`
	PPid          uint32 `field:"ppid"`       // SECLDoc[ppid] Definition:`Parent process ID`
	SID           uint32 `field:"sid"`        // SECLDoc[sid] Definition:`Session ID of the process`
	ExecInode     uint64 `field:"-"`          // used to track exec and event loss
	UserSessionID uint64 `field:"-"`          // used to track user sessions from kernel space
	// used for ebpfless
	NSID uint64 `field:"-"`
}

// RenameEvent represents a rename event
type RenameEvent struct {
	SyscallEvent
	SyscallContext
	Old FileEvent `field:"file"`
	New FileEvent `field:"file.destination"`

	// Syscall context aliases
	SyscallPath            string `field:"syscall.path,ref:rename.syscall.str1"`             // SECLDoc[syscall.path] Definition:`Path argument of the syscall`
	SyscallDestinationPath string `field:"syscall.destination.path,ref:rename.syscall.str2"` // SECLDoc[syscall.destination.path] Definition:`Destination path argument of the syscall`
}

// RmdirEvent represents a rmdir event
type RmdirEvent struct {
	SyscallEvent
	SyscallContext
	File FileEvent `field:"file"`

	// Syscall context aliases
	SyscallPath string `field:"syscall.path,ref:rmdir.syscall.str1"` // SECLDoc[syscall.path] Definition:`Path argument of the syscall`
}

// SetXAttrEvent represents an extended attributes event
type SetXAttrEvent struct {
	SyscallEvent
	File      FileEvent `field:"file"`
	Namespace string    `field:"file.destination.namespace,handler:ResolveXAttrNamespace"` // SECLDoc[file.destination.namespace] Definition:`Namespace of the extended attribute`
	Name      string    `field:"file.destination.name,handler:ResolveXAttrName"`           // SECLDoc[file.destination.name] Definition:`Name of the extended attribute`

	NameRaw [200]byte `field:"-"`
}

// UnlinkEvent represents an unlink event
type UnlinkEvent struct {
	SyscallEvent
	SyscallContext
	File  FileEvent `field:"file"`
	Flags uint32    `field:"flags"` // SECLDoc[flags] Definition:`Flags of the unlink syscall` Constants:`Unlink flags`

	// Syscall context aliases
	SyscallDirFd uint64 `field:"syscall.dirfd,ref:unlink.syscall.int1"` // SECLDoc[syscall.dirfd] Definition:`Directory file descriptor argument of the syscall`
	SyscallPath  string `field:"syscall.path,ref:unlink.syscall.str2"`  // SECLDoc[syscall.path] Definition:`Path argument of the syscall`
	SyscallFlags uint64 `field:"syscall.flags,ref:unlink.syscall.int3"` // SECLDoc[syscall.flags] Definition:`Flags argument of the syscall`
}

// UmountEvent represents an umount event
type UmountEvent struct {
	SyscallEvent
	MountID uint32
}

// UtimesEvent represents a utime event
type UtimesEvent struct {
	SyscallEvent
	SyscallContext
	File  FileEvent `field:"file"`
	Atime time.Time `field:"-"`
	Mtime time.Time `field:"-"`

	// Syscall context aliases
	SyscallPath string `field:"syscall.path,ref:utimes.syscall.str1"` // SECLDoc[syscall.path] Definition:`Path argument of the syscall`
}

// BPFEvent represents a BPF event
type BPFEvent struct {
	SyscallEvent

	Map     BPFMap     `field:"map"`  // eBPF map involved in the BPF command
	Program BPFProgram `field:"prog"` // eBPF program involved in the BPF command
	Cmd     uint32     `field:"cmd"`  // SECLDoc[cmd] Definition:`BPF command name` Constants:`BPF commands`
}

// BPFMap represents a BPF map
type BPFMap struct {
	ID   uint32 `field:"-"`    // ID of the eBPF map
	Type uint32 `field:"type"` // SECLDoc[type] Definition:`Type of the eBPF map` Constants:`BPF map types`
	Name string `field:"name"` // SECLDoc[name] Definition:`Name of the eBPF map (added in 7.35)`
}

// BPFProgram represents a BPF program
type BPFProgram struct {
	ID         uint32   `field:"-"`           // ID of the eBPF program
	Type       uint32   `field:"type"`        // SECLDoc[type] Definition:`Type of the eBPF program` Constants:`BPF program types`
	AttachType uint32   `field:"attach_type"` // SECLDoc[attach_type] Definition:`Attach type of the eBPF program` Constants:`BPF attach types`
	Helpers    []uint32 `field:"helpers"`     // SECLDoc[helpers] Definition:`eBPF helpers used by the eBPF program (added in 7.35)` Constants:`BPF helper functions`
	Name       string   `field:"name"`        // SECLDoc[name] Definition:`Name of the eBPF program (added in 7.35)`
	Tag        string   `field:"tag"`         // SECLDoc[tag] Definition:`Hash (sha1) of the eBPF program (added in 7.35)`
}

// PTraceEvent represents a ptrace event
type PTraceEvent struct {
	SyscallEvent

	Request uint32          `field:"request"` // SECLDoc[request] Definition:`ptrace request` Constants:`Ptrace constants`
	PID     uint32          `field:"-"`
	NSPID   uint32          `field:"-"`
	Address uint64          `field:"-"`
	Tracee  *ProcessContext `field:"tracee"` // process context of the tracee
}

// MMapEvent represents a mmap event
type MMapEvent struct {
	SyscallEvent

	File       FileEvent `field:"file"`
	Addr       uint64    `field:"-"`
	Offset     uint64    `field:"-"`
	Len        uint64    `field:"-"`
	Protection uint64    `field:"protection"` // SECLDoc[protection] Definition:`memory segment protection` Constants:`Protection constants`
	Flags      uint64    `field:"flags"`      // SECLDoc[flags] Definition:`memory segment flags` Constants:`MMap flags`
}

// MProtectEvent represents a mprotect event
type MProtectEvent struct {
	SyscallEvent

	VMStart       uint64 `field:"-"`
	VMEnd         uint64 `field:"-"`
	VMProtection  int    `field:"vm_protection"`  // SECLDoc[vm_protection] Definition:`initial memory segment protection` Constants:`Virtual Memory flags`
	ReqProtection int    `field:"req_protection"` // SECLDoc[req_protection] Definition:`new memory segment protection` Constants:`Virtual Memory flags`
}

// LoadModuleEvent represents a load_module event
type LoadModuleEvent struct {
	SyscallEvent

	File             FileEvent `field:"file"`                           // Path to the kernel module file
	LoadedFromMemory bool      `field:"loaded_from_memory"`             // SECLDoc[loaded_from_memory] Definition:`Indicates if the kernel module was loaded from memory`
	Name             string    `field:"name"`                           // SECLDoc[name] Definition:`Name of the new kernel module`
	Args             string    `field:"args,handler:ResolveModuleArgs"` // SECLDoc[args] Definition:`Parameters (as a string) of the new kernel module`
	Argv             []string  `field:"argv,handler:ResolveModuleArgv"` // SECLDoc[argv] Definition:`Parameters (as an array) of the new kernel module`
	ArgsTruncated    bool      `field:"args_truncated"`                 // SECLDoc[args_truncated] Definition:`Indicates if the arguments were truncated or not`
}

// UnloadModuleEvent represents an unload_module event
type UnloadModuleEvent struct {
	SyscallEvent

	Name string `field:"name"` // SECLDoc[name] Definition:`Name of the kernel module that was deleted`
}

// SignalEvent represents a signal event
type SignalEvent struct {
	SyscallEvent

	Type   uint32          `field:"type"`   // SECLDoc[type] Definition:`Signal type (ex: SIGHUP, SIGINT, SIGQUIT, etc)` Constants:`Signal constants`
	PID    uint32          `field:"pid"`    // SECLDoc[pid] Definition:`Target PID`
	Target *ProcessContext `field:"target"` // Target process context
}

// SpliceEvent represents a splice event
type SpliceEvent struct {
	SyscallEvent

	File          FileEvent `field:"file"`            // File modified by the splice syscall
	PipeEntryFlag uint32    `field:"pipe_entry_flag"` // SECLDoc[pipe_entry_flag] Definition:`Entry flag of the "fd_out" pipe passed to the splice syscall` Constants:`Pipe buffer flags`
	PipeExitFlag  uint32    `field:"pipe_exit_flag"`  // SECLDoc[pipe_exit_flag] Definition:`Exit flag of the "fd_out" pipe passed to the splice syscall` Constants:`Pipe buffer flags`
}

// CgroupTracingEvent is used to signal that a new cgroup should be traced by the activity dump manager
type CgroupTracingEvent struct {
	ContainerContext ContainerContext
	CGroupContext    CGroupContext
	Config           ActivityDumpLoadConfig
	Pid              uint32
	ConfigCookie     uint64
}

// CgroupWriteEvent is used to signal that a new cgroup was created
type CgroupWriteEvent struct {
	File   FileEvent `field:"file"` // File pointing to the cgroup
	Pid    uint32    `field:"pid"`  // SECLDoc[pid] Definition:`PID of the process added to the cgroup`
	Retval int32     `field:"-"`
}

// ActivityDumpLoadConfig represents the load configuration of an activity dump
type ActivityDumpLoadConfig struct {
	TracedEventTypes     []EventType
	Timeout              time.Duration
	WaitListTimestampRaw uint64
	StartTimestampRaw    uint64
	EndTimestampRaw      uint64
	Rate                 uint16 // max number of events per sec
	Paused               uint32
}

// NetworkDeviceContext represents the network device context of a network event
type NetworkDeviceContext struct {
	NetNS   uint32 `field:"netns"` // SECLDoc[netns] Definition:`Interface NetNS ID`
	IfIndex uint32 `field:"-"`
	IfName  string `field:"ifname,handler:ResolveNetworkDeviceIfName"` // SECLDoc[ifname] Definition:`Interface ifname`
}

// BindEvent represents a bind event
type BindEvent struct {
	SyscallEvent

	Addr         IPPortContext `field:"addr"`        // Bound address
	AddrFamily   uint16        `field:"addr.family"` // SECLDoc[addr.family] Definition:`Address family`
	Protocol     uint16        `field:"protocol"`    // SECLDoc[protocol] Definition:`Socket Protocol`
	SampleCookie uint64        `field:"-"`
}

// ConnectEvent represents a connect event
type ConnectEvent struct {
	SyscallEvent

	Addr         IPPortContext `field:"addr"`                                                                          // Connection address
	Hostnames    []string      `field:"addr.hostname,handler:ResolveConnectHostnames,opts:skip_ad|root_domain|length"` // SECLDoc[addr.hostname] Definition:`Address hostname (if available)`
	AddrFamily   uint16        `field:"addr.family"`                                                                   // SECLDoc[addr.family] Definition:`Address family`
	Protocol     uint16        `field:"protocol"`                                                                      // SECLDoc[protocol] Definition:`Socket Protocol`
	SampleCookie uint64        `field:"-"`
}

// SampleRefreshEvent is a lightweight internal event sent when a dedup map
// detects a duplicate and wants to refresh the cookie timestamp in userspace.
type SampleRefreshEvent struct {
	Cookie uint64
}

// OTelProcessCtxEvent is an internal event sent when a process publishes its OTel process context.
type OTelProcessCtxEvent struct {
	Pid uint32
}

// AcceptEvent represents an accept event
type AcceptEvent struct {
	SyscallEvent

	Addr       IPPortContext `field:"addr"`                                                                         // Connection address
	Hostnames  []string      `field:"addr.hostname,handler:ResolveAcceptHostnames,opts:skip_ad|root_domain|length"` // SECLDoc[addr.hostname] Definition:`Address hostname (if available)`
	AddrFamily uint16        `field:"addr.family"`                                                                  // SECLDoc[addr.family] Definition:`Address family`
}

// NetDevice represents a network device
type NetDevice struct {
	Name        string
	NetNS       uint32
	IfIndex     uint32
	PeerNetNS   uint32
	PeerIfIndex uint32
}

// NetDeviceEvent represents a network device event
type NetDeviceEvent struct {
	SyscallEvent

	Device NetDevice
}

// VethPairEvent represents a veth pair event
type VethPairEvent struct {
	SyscallEvent

	HostDevice NetDevice
	PeerDevice NetDevice
}

// SyscallsEvent represents a syscalls event
type SyscallsEvent struct {
	EventReason SyscallDriftEventReason
	Syscalls    []Syscall // 64 * 8 = 512 > 450, bytes should be enough to hold all 450 syscalls
}

// PathKey identifies an entry in the dentry cache
type PathKey struct {
	Inode   uint64 `field:"inode"`    // SECLDoc[inode] Definition:`Inode of the file`
	MountID uint32 `field:"mount_id"` // SECLDoc[mount_id] Definition:`Mount ID of the file`
	PathID  uint32 `field:"-"`
}

// OnDemandPerArgSize is the size of each argument in Data in the on-demand event
const OnDemandPerArgSize = 64

// OnDemandParsedArgsCount is the number of parsed arguments in the on-demand event
const OnDemandParsedArgsCount = 6

// OnDemandEvent identifies an on-demand event generated from on-demand probes
type OnDemandEvent struct {
	ID       uint32                                             `field:"-"`
	Name     string                                             `field:"name,handler:ResolveOnDemandName" op_override:"OnDemandNameOverrides"`
	Data     [OnDemandParsedArgsCount * OnDemandPerArgSize]byte `field:"-"`
	Arg1Str  string                                             `field:"arg1.str,handler:ResolveOnDemandArg1Str"`
	Arg1Uint uint64                                             `field:"arg1.uint,handler:ResolveOnDemandArg1Uint"`
	Arg2Str  string                                             `field:"arg2.str,handler:ResolveOnDemandArg2Str"`
	Arg2Uint uint64                                             `field:"arg2.uint,handler:ResolveOnDemandArg2Uint"`
	Arg3Str  string                                             `field:"arg3.str,handler:ResolveOnDemandArg3Str"`
	Arg3Uint uint64                                             `field:"arg3.uint,handler:ResolveOnDemandArg3Uint"`
	Arg4Str  string                                             `field:"arg4.str,handler:ResolveOnDemandArg4Str"`
	Arg4Uint uint64                                             `field:"arg4.uint,handler:ResolveOnDemandArg4Uint"`
	Arg5Str  string                                             `field:"arg5.str,handler:ResolveOnDemandArg5Str"`
	Arg5Uint uint64                                             `field:"arg5.uint,handler:ResolveOnDemandArg5Uint"`
	Arg6Str  string                                             `field:"arg6.str,handler:ResolveOnDemandArg6Str"`
	Arg6Uint uint64                                             `field:"arg6.uint,handler:ResolveOnDemandArg6Uint"`
}

// LoginUIDWriteEvent is used to propagate login UID updates to user space
type LoginUIDWriteEvent struct {
	AUID uint32 `field:"-"`
}

// RawPacketEvent represents a packet event
type RawPacketEvent struct {
	NetworkContext
	TLSContext  TLSContext           `field:"tls"`                                       // SECLDoc[tls] Definition:`TLS context`
	Filter      string               `field:"filter" op_override:"PacketFilterMatching"` // SECLDoc[filter] Definition:`pcap filter expression`
	CaptureInfo gopacket.CaptureInfo `field:"-"`
	Data        []byte               `field:"-"`
}

// NetworkStats is used to record network statistics
type NetworkStats struct {
	DataSize    uint64 `field:"data_size"`    // SECLDoc[data_size] Definition:`Amount of data transmitted or received`
	PacketCount uint64 `field:"packet_count"` // SECLDoc[packet_count] Definition:`Count of network packets transmitted or received`
}

// Add the input stats to the current stats
func (ns *NetworkStats) Add(input NetworkStats) {
	ns.DataSize += input.DataSize
	ns.PacketCount += input.PacketCount
}

// FiveTuple is used to uniquely identify a flow
type FiveTuple struct {
	Source      netip.AddrPort
	Destination netip.AddrPort
	L4Protocol  uint16
}

// Flow is used to represent a network 5-tuple with statistics
type Flow struct {
	Source      IPPortContext `field:"source"`      // source of the network packet
	Destination IPPortContext `field:"destination"` // destination of the network packet
	L3Protocol  uint16        `field:"l3_protocol"` // SECLDoc[l3_protocol] Definition:`L3 protocol of the network packet` Constants:`L3 protocols`
	L4Protocol  uint16        `field:"l4_protocol"` // SECLDoc[l4_protocol] Definition:`L4 protocol of the network packet` Constants:`L4 protocols`

	Ingress NetworkStats `field:"ingress"` // SECLDoc[ingress] Definition:`Network statistics about ingress traffic`
	Egress  NetworkStats `field:"egress"`  // SECLDoc[egress] Definition:`Network statistics about egress traffic`
}

// GetFiveTuple returns the five tuple identifying the flow
func (f *Flow) GetFiveTuple() FiveTuple {
	return FiveTuple{
		Source:      f.Source.GetComparable(),
		Destination: f.Destination.GetComparable(),
		L4Protocol:  f.L4Protocol,
	}
}

// NetworkFlowMonitorEvent represents a network flow monitor event
type NetworkFlowMonitorEvent struct {
	Device     NetworkDeviceContext `field:"device"` // network device on which the network flows were captured
	FlowsCount uint64               `field:"-"`
	Flows      []Flow               `field:"flows,iterator:FlowsIterator"` // list of captured flows
}

// AWSSecurityCredentialsIterator defines an iterator of the AWS security credentials of a process
type AWSSecurityCredentialsIterator struct {
	Root []AWSSecurityCredentials
	prev int
}

// Front returns the first element
func (it *AWSSecurityCredentialsIterator) Front(_ *eval.Context) *AWSSecurityCredentials {
	if len(it.Root) == 0 {
		return nil
	}

	it.prev = 0
	return &it.Root[0]
}

// Next returns the next element
func (it *AWSSecurityCredentialsIterator) Next(_ *eval.Context) *AWSSecurityCredentials {
	if len(it.Root) > it.prev+1 {
		it.prev++
		return &it.Root[it.prev]
	}
	return nil
}

// At returns the element at the given position
func (it *AWSSecurityCredentialsIterator) At(ctx *eval.Context, regID eval.RegisterID, pos int) *AWSSecurityCredentials {
	if entry := ctx.RegisterCache[regID]; entry != nil && entry.Pos == pos {
		return entry.Value.(*AWSSecurityCredentials)
	}

	if len(it.Root) > pos {
		creds := &it.Root[pos]
		ctx.RegisterCache[regID] = &eval.RegisterCacheEntry{
			Pos:   pos,
			Value: creds,
		}
		return creds
	}

	return nil
}

// Len returns the len
func (it *AWSSecurityCredentialsIterator) Len(_ *eval.Context) int {
	return len(it.Root)
}

// FlowsIterator defines an iterator of flows
type FlowsIterator struct {
	Root interface{} // not used, direct access from the event
	prev int
}

// Front returns the first element
func (it *FlowsIterator) Front(ctx *eval.Context) *Flow {
	if len(ctx.Event.(*Event).NetworkFlowMonitor.Flows) == 0 {
		return nil
	}

	front := ctx.Event.(*Event).NetworkFlowMonitor.Flows[0]
	it.prev = 0
	return &front
}

// Next returns the next element
func (it *FlowsIterator) Next(ctx *eval.Context) *Flow {
	if len(ctx.Event.(*Event).NetworkFlowMonitor.Flows) > it.prev+1 {
		it.prev++
		return &(ctx.Event.(*Event).NetworkFlowMonitor.Flows[it.prev])
	}
	return nil
}

// At returns the element at the given position
func (it *FlowsIterator) At(ctx *eval.Context, regID eval.RegisterID, pos int) *Flow {
	if entry := ctx.RegisterCache[regID]; entry != nil && entry.Pos == pos {
		return entry.Value.(*Flow)
	}

	if len(ctx.Event.(*Event).NetworkFlowMonitor.Flows) > pos {
		flow := &(ctx.Event.(*Event).NetworkFlowMonitor.Flows[pos])
		ctx.RegisterCache[regID] = &eval.RegisterCacheEntry{
			Pos:   pos,
			Value: flow,
		}
		return flow
	}

	return nil
}

// Len returns the len
func (it *FlowsIterator) Len(ctx *eval.Context) int {
	return len(ctx.Event.(*Event).NetworkFlowMonitor.Flows)
}

// SysCtlEvent is used to represent a system control parameter event
type SysCtlEvent struct {
	Action            uint32 `field:"action"`              // SECLDoc[action] Definition:`Action performed on the system control parameter` Constants:`SysCtl Actions`
	FilePosition      uint32 `field:"file_position"`       // SECLDoc[file_position] Definition:`Position in the sysctl control parameter file at which the action occurred`
	Name              string `field:"name"`                // SECLDoc[name] Definition:`Name of the system control parameter`
	NameTruncated     bool   `field:"name_truncated"`      // SECLDoc[name_truncated] Definition:`Indicates that the name field is truncated`
	OldValue          string `field:"old_value"`           // SECLDoc[old_value] Definition:`Old value of the system control parameter`
	OldValueTruncated bool   `field:"old_value_truncated"` // SECLDoc[old_value_truncated] Definition:`Indicates that the old value field is truncated`
	Value             string `field:"value"`               // SECLDoc[value] Definition:`New and/or current value for the system control parameter depending on the action type`
	ValueTruncated    bool   `field:"value_truncated"`     // SECLDoc[value_truncated] Definition:`Indicates that the value field is truncated`
}

// SetrlimitEvent represents a setrlimit event
type SetrlimitEvent struct {
	SyscallEvent
	Resource  int             `field:"resource"` // SECLDoc[resource] Definition:`Resource type being limited` Constants:`Resource limit types`
	RlimCur   uint64          `field:"rlim_cur"` // SECLDoc[rlim_cur] Definition:`Current (soft) limit value`
	RlimMax   uint64          `field:"rlim_max"` // SECLDoc[rlim_max] Definition:`Maximum (hard) limit value`
	TargetPid uint32          `field:"-"`        // Internal field, not exposed to users
	Target    *ProcessContext `field:"target"`   // SECLDoc[target] Definition:`Process context of the target process`
}

// SetNSEvent represents a setns event
type SetNSEvent struct {
	SyscallEvent
	NSType int `field:"nstype"` // SECLDoc[nstype] Definition:`Namespace types requested by the caller, or resolved from the file descriptor when the caller passed 0. Reported even when the join was denied. 0 if it couldn't be determined` Constants:`Clone flags`
	NamespaceIDs
	Previous         NamespaceIDs `field:"previous"`           // SECLDoc[previous] Definition:`Namespace IDs of the thread before the syscall`
	MntNSHost        bool         `field:"mntns_host"`         // SECLDoc[mntns_host] Definition:`Indicates that the mount namespace of the thread after the syscall is the host's initial one, the namespace that PID 1 on the host lives in. false if either namespace couldn't be resolved`
	MntNSOutsideBase bool         `field:"mntns_outside_base"` // SECLDoc[mntns_outside_base] Definition:`Indicates that the thread is in a container and its mount namespace after the syscall isn't the container's base one, the namespace of the container's root process. false if either namespace couldn't be resolved`
}

// NamespaceIDs holds the namespace IDs of a thread, as listed in /proc/<tid>/ns/. An ID is 0 if it
// couldn't be resolved.
type NamespaceIDs struct {
	MntNS    uint32 `field:"mntns"`    // SECLDoc[mntns] Definition:`Mount namespace ID, 0 if it couldn't be resolved`
	NetNS    uint32 `field:"netns"`    // SECLDoc[netns] Definition:`Network namespace ID, 0 if it couldn't be resolved`
	PIDNS    uint32 `field:"pidns"`    // SECLDoc[pidns] Definition:`ID of the PID namespace future children are created in (pid_for_children), 0 if it couldn't be resolved`
	UserNS   uint32 `field:"userns"`   // SECLDoc[userns] Definition:`User namespace ID, 0 if it couldn't be resolved`
	UTSNS    uint32 `field:"utsns"`    // SECLDoc[utsns] Definition:`UTS namespace ID, 0 if it couldn't be resolved`
	IPCNS    uint32 `field:"ipcns"`    // SECLDoc[ipcns] Definition:`IPC namespace ID, 0 if it couldn't be resolved`
	CgroupNS uint32 `field:"cgroupns"` // SECLDoc[cgroupns] Definition:`Cgroup namespace ID, 0 if it couldn't be resolved`
	TimeNS   uint32 `field:"timens"`   // SECLDoc[timens] Definition:`Time namespace ID, 0 if it couldn't be resolved or the kernel doesn't support time namespaces`
}

// SetSockOptEvent represents a set socket option event
type SetSockOptEvent struct {
	SyscallEvent
	SocketType         uint16 `field:"socket_type"`                                                         // SECLDoc[socket_type] Definition:`Socket type`
	SocketFamily       uint16 `field:"socket_family"`                                                       // SECLDoc[socket_family] Definition:`Socket family`
	FilterLen          uint16 `field:"filter_len"`                                                          // SECLDoc[filter_len] Definition:`Length of the currently attached filter. Only available if the optname is \`SO_ATTACH_FILTER\``
	SocketProtocol     uint16 `field:"socket_protocol"`                                                     // SECLDoc[socket_protocol] Definition:`Socket protocol`
	Level              uint32 `field:"level"`                                                               // SECLDoc[level] Definition:`Socket level`
	OptName            uint32 `field:"optname"`                                                             // SECLDoc[optname] Definition:`Socket option name`
	SizeToRead         uint32 `field:"-"`                                                                   // Internal field, not exposed to users
	IsFilterTruncated  bool   `field:"is_filter_truncated"`                                                 // SECLDoc[is_filter_truncated] Definition:`Indicates that the currently attached filter is truncated. Only available if the optname is \`SO_ATTACH_FILTER\``
	RawFilter          []byte `field:"-"`                                                                   // Internal field, not exposed to users
	FilterInstructions string `field:"filter_instructions,handler:ResolveSetSockOptFilterInstructions"`     // SECLDoc[filter_instructions] Definition:`Instructions of the currently attached filter. Only available if the optname is \`SO_ATTACH_FILTER\``
	FilterHash         string `field:"filter_hash,handler:ResolveSetSockOptFilterHash:"`                    // SECLDoc[filter_hash] Definition:`Hash of the currently attached filter using sha256. Only available if the optname is \`SO_ATTACH_FILTER\``
	UsedImmediates     []int  `field:"used_immediates,handler:ResolveSetSockOptUsedImmediates, weight:999"` // SECLDoc[used_immediates] Definition:`List of immediate values used in the currently attached filter. Only available if the optname is \`SO_ATTACH_FILTER\``
}

// SocketEvent represents a socket event
type SocketEvent struct {
	SyscallEvent
	Domain   uint16 `field:"domain"`   // SECLDoc[domain] Definition:`Socket domain`
	Type     uint16 `field:"type"`     // SECLDoc[type] Definition:`Socket type`
	Protocol uint16 `field:"protocol"` // SECLDoc[protocol] Definition:`Socket protocol`
}

// CapabilitiesEvent is used to report capabilities usage
type CapabilitiesEvent struct {
	Attempted uint64 `field:"attempted,handler:ResolveCapabilitiesAttempted"` // SECLDoc[attempted] Definition:`Bitmask of the capabilities that the process attempted to use since it started running` Constants:`Kernel Capability constants`
	Used      uint64 `field:"used,handler:ResolveCapabilitiesUsed"`           // SECLDoc[used] Definition:`Bitmask of the capabilities that the process successfully used since it started running` Constants:`Kernel Capability constants`

	// A check against the initial user namespace is denied as soon as the process lives in a
	// descendant one, so these two subsets are what running in a user namespace would take away.
	AttemptedHostUserNS uint64 `field:"attempted_host_userns,handler:ResolveCapabilitiesAttemptedHostUserNS"` // SECLDoc[attempted_host_userns] Definition:`Bitmask of the capabilities that the process attempted to use since it started running, through checks that always target the initial user namespace` Constants:`Kernel Capability constants`
	UsedHostUserNS      uint64 `field:"used_host_userns,handler:ResolveCapabilitiesUsedHostUserNS"`           // SECLDoc[used_host_userns] Definition:`Bitmask of the capabilities that the process successfully used since it started running, through checks that always target the initial user namespace` Constants:`Kernel Capability constants`

	// Cookie identifies the program the usage was aggregated for. It is matched against the
	// resolved process cache entry, which is the wrong one whenever the exec or fork event
	// that introduced that program was missed.
	Cookie uint64 `field:"-"`
}

// PrCtlEvent represents a prctl event
type PrCtlEvent struct {
	SyscallEvent
	Option          int    `field:"option"`            // SECLDoc[option] Definition:`prctl option`
	NewName         string `field:"new_name"`          // SECLDoc[new_name] Definition:`New name of the process`
	IsNameTruncated bool   `field:"is_name_truncated"` // SECLDoc[is_name_truncated] Definition:`Indicates that the name field is truncated`
}

// TracerMemfdSealEvent represents a tracer memfd seal event
type TracerMemfdSealEvent struct {
	SyscallEvent
	Fd uint32
}

// MountWrittenEvent represents a per-mount write sample event
type MountWrittenEvent struct {
	Mount   Mount
	MountID uint32
}

func (e *Event) initPlatformPointerFields() {
	if e.GetEventType() == PTraceEventType {
		if e.PTrace.Tracee == nil {
			e.PTrace.Tracee = &ProcessContext{}
		}
		if e.PTrace.Tracee.Ancestor == nil {
			e.PTrace.Tracee.Ancestor = &ProcessCacheEntry{}
		}
		if e.PTrace.Tracee.Parent == nil {
			e.PTrace.Tracee.Parent = &e.PTrace.Tracee.Ancestor.ProcessContext.Process
		}
	}
}
