//go:generate go run github.com/mailru/easyjson/easyjson -gen_build_flags=-mod=readonly -no_std_marshalers -build_tags linux $GOFILE
//go:generate go run github.com/mailru/easyjson/easyjson -gen_build_flags=-mod=readonly -no_std_marshalers -build_tags linux -output_filename serializers_base_linux_easyjson.go serializers_base.go
//go:generate go run github.com/DataDog/datadog-agent/pkg/security/generators/backend_doc -output ../../../docs/cloud-workload-security/backend_linux.schema.json

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package serializers holds serializers related files
package serializers

import (
	"fmt"
	"path"
	"strconv"
	"syscall"
	"time"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
	"golang.org/x/sys/unix"

	tracermetadata "github.com/DataDog/datadog-agent/pkg/discovery/tracermetadata/model"
	"github.com/DataDog/datadog-agent/pkg/security/events"
	"github.com/DataDog/datadog-agent/pkg/security/probe/sysctl"
	sprocess "github.com/DataDog/datadog-agent/pkg/security/resolvers/process"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model/usersession"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

const processTreeMaxDepth = 200

// FileSerializer serializes a file to JSON
// easyjson:json
type FileSerializer struct {
	// File path
	Path string `json:"path,omitempty"`
	// File basename
	Name string `json:"name,omitempty"`
	// File extension
	Extension string `json:"extension,omitempty"`
	// Error message from path resolution
	PathResolutionError string `json:"path_resolution_error,omitempty"`
	// File inode number
	Inode *uint64 `json:"inode,omitempty"`
	// File mode
	Mode *uint32 `json:"mode,omitempty"`
	// Indicator of file OverlayFS layer
	InUpperLayer *bool `json:"in_upper_layer,omitempty"`
	// File mount ID
	MountID *uint32 `json:"mount_id,omitempty"`
	// File filesystem name
	Filesystem string `json:"filesystem,omitempty"`
	// File User ID
	UID int64 `json:"uid"`
	// File Group ID
	GID int64 `json:"gid"`
	// File user
	User string `json:"user,omitempty"`
	// File group
	Group string `json:"group,omitempty"`
	// File extended attribute name
	XAttrName string `json:"attribute_name,omitempty"`
	// File extended attribute namespace
	XAttrNamespace string `json:"attribute_namespace,omitempty"`
	// File flags
	Flags []string `json:"flags,omitempty"`
	// File access time
	Atime *utils.EasyjsonTime `json:"access_time,omitempty"`
	// File modified time
	Mtime *utils.EasyjsonTime `json:"modification_time,omitempty"`
	// File change time
	Ctime *utils.EasyjsonTime `json:"change_time,omitempty"`
	// System package name
	PackageName string `json:"package_name,omitempty"`
	// System package version
	PackageVersion string `json:"package_version,omitempty"`
	// System package epoch
	PackageEpoch int `json:"package_epoch,omitempty"`
	// System package release
	PackageRelease string `json:"package_release,omitempty"`
	// System package source version
	PackageSrcVersion string `json:"package_source_version,omitempty"`
	// System package source epoch
	PackageSrcEpoch int `json:"package_source_epoch,omitempty"`
	// System package source release
	PackageSrcRelease string `json:"package_source_release,omitempty"`
	// List of cryptographic hashes of the file
	Hashes []string `json:"hashes,omitempty"`
	// State of the hashes or reason why they weren't computed
	HashState string `json:"hash_state,omitempty"`
	// MountPath path of the mount
	MountPath string `json:"mount_path,omitempty"`
	// MountSource source of the mount
	MountSource string `json:"mount_source,omitempty"`
	// MountOrigin origin of the mount
	MountOrigin string `json:"mount_origin,omitempty"`
	// MountVisible origin of the mount
	MountVisible *bool `json:"mount_visible,omitempty"`
	// MountDetached origin of the mount
	MountDetached *bool `json:"mount_detached,omitempty"`

	FileMetadata *FileMetadataSerializer `json:"metadata,omitempty"`
	// Capability sets attached to an executable, collected during exec or procfs resolution, not observed usage.
	Capabilities *FileCapabilitiesSerializer `json:"capabilities,omitempty"`
}

// FileCapabilitiesSerializer serializes the executable's file capabilities.
// easyjson:json
type FileCapabilitiesSerializer struct {
	// Permitted capabilities attached to the executable, before the bounding-set check.
	Permitted []string `json:"permitted"`
	// Inheritable capabilities attached to the executable.
	Inheritable []string `json:"inheritable"`
	// File effective capability bit, not a capability set.
	Effective bool `json:"effective"`
	// Whether valid file capabilities were collected during exec or procfs resolution.
	Available bool `json:"available"`
}

// FileMetadataSerializer serializes a file metadata
// easyjson:json
type FileMetadataSerializer struct {
	Size               int64  `json:"size,omitempty"`
	Type               string `json:"type,omitempty"`
	IsExecutable       bool   `json:"is_executable,omitempty"`
	Architecture       string `json:"architecture,omitempty"`
	ABI                string `json:"abi,omitempty"`
	IsUPXPacked        bool   `json:"is_upx_packed,omitempty"`
	Compression        string `json:"compression,omitempty"`
	IsGarbleObfuscated bool   `json:"is_garble_obfuscated,omitempty"`
	// Linkage            string `json:"linkage,omitempty"`
}

// UserContextSerializer serializes a user context to JSON
// easyjson:json
type UserContextSerializer struct {
	// User name
	User string `json:"id,omitempty"`
	// Group name
	Group string `json:"group,omitempty"`
}

// CredentialsSerializer serializes a set credentials to JSON
// easyjson:json
type CredentialsSerializer struct {
	// User ID
	UID int `json:"uid"`
	// User name
	User string `json:"user,omitempty"`
	// Group ID
	GID int `json:"gid"`
	// Group name
	Group string `json:"group,omitempty"`
	// Effective User ID
	EUID int `json:"euid"`
	// Effective User name
	EUser string `json:"euser,omitempty"`
	// Effective Group ID
	EGID int `json:"egid"`
	// Effective Group name
	EGroup string `json:"egroup,omitempty"`
	// Filesystem User ID
	FSUID int `json:"fsuid"`
	// Filesystem User name
	FSUser string `json:"fsuser,omitempty"`
	// Filesystem Group ID
	FSGID int `json:"fsgid"`
	// Filesystem Group name
	FSGroup string `json:"fsgroup,omitempty"`
	// Login UID
	AUID int `json:"auid"`
	// Effective Capability set
	CapEffective []string `json:"cap_effective"`
	// Permitted Capability set
	CapPermitted []string `json:"cap_permitted"`
}

// SetuidSerializer serializes a setuid event
// easyjson:json
type SetuidSerializer struct {
	// User ID
	UID int `json:"uid"`
	// User name
	User string `json:"user,omitempty"`
	// Effective User ID
	EUID int `json:"euid"`
	// Effective User name
	EUser string `json:"euser,omitempty"`
	// Filesystem User ID
	FSUID int `json:"fsuid"`
	// Filesystem User name
	FSUser string `json:"fsuser,omitempty"`
}

// SetgidSerializer serializes a setgid event
// easyjson:json
type SetgidSerializer struct {
	// Group ID
	GID int `json:"gid"`
	// Group name
	Group string `json:"group,omitempty"`
	// Effective Group ID
	EGID int `json:"egid"`
	// Effective Group name
	EGroup string `json:"egroup,omitempty"`
	// Filesystem Group ID
	FSGID int `json:"fsgid"`
	// Filesystem Group name
	FSGroup string `json:"fsgroup,omitempty"`
}

// CapsetSerializer serializes a capset event
// easyjson:json
type CapsetSerializer struct {
	// Effective Capability set
	CapEffective []string `json:"cap_effective"`
	// Permitted Capability set
	CapPermitted []string `json:"cap_permitted"`
}

// ProcessCredentialsSerializer serializes the process credentials to JSON
// easyjson:json
type ProcessCredentialsSerializer struct {
	*CredentialsSerializer
	// Credentials after the operation
	Destination interface{} `json:"destination,omitempty"`
}

// UserSessionContextSerializer serializes the user session context to JSON
// easyjson:json
type UserSessionContextSerializer struct {
	// Type of the user session
	SessionType string `json:"session_type,omitempty"`
	// Unique identifier of the user session on the host
	ID string `json:"id,omitempty"`
	// Identity of the user session
	Identity string `json:"identity,omitempty"`
	K8SSessionContextSerializer
	SSHSessionContextSerializer
}

// K8SSessionContextSerializer serializes the kubernetes session context to JSON
// easyjson:json
type K8SSessionContextSerializer struct {
	// Unique identifier of the user session on the host
	K8SSessionID string `json:"k8s_session_id,omitempty"`
	// Username of the Kubernetes "kubectl exec" session
	K8SUsername string `json:"k8s_username,omitempty"`
	// UID of the Kubernetes "kubectl exec" session
	K8SUID string `json:"k8s_uid,omitempty"`
	// Groups of the Kubernetes "kubectl exec" session
	K8SGroups []string `json:"k8s_groups,omitempty"`
	// Extra of the Kubernetes "kubectl exec" session
	K8SExtra map[string][]string `json:"k8s_extra,omitempty"`
}

// SSHSessionContextSerializer serializes the SSH session context to JSON
// easyjson:json
type SSHSessionContextSerializer struct {
	// Unique identifier of the SSH session
	SSHSessionID string `json:"ssh_session_id,omitempty"`
	// Port of the SSH session
	SSHClientPort int `json:"ssh_client_port,omitempty"`
	// Client IP of the SSH session
	SSHClientIP string `json:"ssh_client_ip,omitempty"`
	// Authentication method of the SSH session
	SSHAuthMethod string `json:"ssh_auth_method,omitempty"`
	// Public key of the SSH session
	SSHPublicKey string `json:"ssh_public_key,omitempty"`
}

// ProcessSerializer serializes a process to JSON
// easyjson:json
type ProcessSerializer struct {
	// Process ID
	Pid uint32 `json:"pid,omitempty"`
	// Parent Process ID
	PPid *uint32 `json:"ppid,omitempty"`
	// Session ID
	SID uint32 `json:"sid"`
	// Thread ID
	Tid uint32 `json:"tid,omitempty"`
	// ForkFlags
	ForkFlags int `json:"fork_flags"`
	// User ID
	UID int `json:"uid"`
	// Group ID
	GID int `json:"gid"`
	// User name
	User string `json:"user,omitempty"`
	// Group name
	Group string `json:"group,omitempty"`
	// Description of an error in the path resolution
	PathResolutionError string `json:"path_resolution_error,omitempty"`
	// Command name
	Comm string `json:"comm,omitempty"`
	// TTY associated with the process
	TTY string `json:"tty,omitempty"`
	// Fork time of the process
	ForkTime *utils.EasyjsonTime `json:"fork_time,omitempty"`
	// Exec time of the process
	ExecTime *utils.EasyjsonTime `json:"exec_time,omitempty"`
	// Exit time of the process
	ExitTime *utils.EasyjsonTime `json:"exit_time,omitempty"`
	// Credentials associated with the process
	Credentials *ProcessCredentialsSerializer `json:"credentials,omitempty"`
	// CapsAttempted lists the capabilities that this process tried to use
	CapsAttempted []string `json:"caps_attempted,omitempty"`
	// CapsUsed lists the capabilities that this process effectively made use of
	CapsUsed []string `json:"caps_used,omitempty"`
	// CapsAttemptedHostUserNS lists the capabilities that this process tried to use through checks that always target the initial user namespace
	CapsAttemptedHostUserNS []string `json:"caps_attempted_host_userns,omitempty"`
	// CapsUsedHostUserNS lists the capabilities that this process effectively made use of through checks that always target the initial user namespace
	CapsUsedHostUserNS []string `json:"caps_used_host_userns,omitempty"`
	// Context of the user session for this event
	UserSession *UserSessionContextSerializer `json:"user_session,omitempty"`
	// File information of the executable
	Executable *FileSerializer `json:"executable,omitempty"`
	// File information of the interpreter
	Interpreter *FileSerializer `json:"interpreter,omitempty"`
	// CGroup context
	CGroup *CGroupContextSerializer `json:"cgroup,omitempty"`
	// Container context
	Container *ContainerContextSerializer `json:"container,omitempty"`
	// First command line argument
	Argv0 string `json:"argv0,omitempty"`
	// Command line arguments
	Args []string `json:"args,omitempty"`
	// Indicator of arguments truncation
	ArgsTruncated bool `json:"args_truncated,omitempty"`
	// Environment variables of the process
	Envs []string `json:"envs,omitempty"`
	// Indicator of environments variable truncation
	EnvsTruncated bool `json:"envs_truncated,omitempty"`
	// Indicates whether the process is considered a thread (that is, a child process that hasn't executed another program)
	IsThread bool `json:"is_thread,omitempty"`
	// Indicates whether the process is a kworker
	IsKworker bool `json:"is_kworker,omitempty"`
	// Indicates whether the process entry is from a new binary execution
	IsExec bool `json:"is_exec,omitempty"`
	// Indicates whether the process is an exec following another exec
	IsExecExec bool `json:"is_exec_child,omitempty"`
	// Indicates whether the direct parent is missing
	IsParentMissing bool `json:"is_parent_missing,omitempty"`
	// Process source
	Source string `json:"source,omitempty"`
	// List of syscalls captured to generate the event
	Syscalls *SyscallsEventSerializer `json:"syscalls,omitempty"`
	// List of syscalls that the seccomp filters of the process prevented from running
	BlockedSyscalls *SyscallsEventSerializer `json:"blocked_syscalls,omitempty"`
	// List of AWS Security Credentials that the process had access to
	AWSSecurityCredentials []*AWSSecurityCredentialsSerializer `json:"aws_security_credentials,omitempty"`
	// Tracer bundles the per-process APM tracer state: the captured span
	// (trace_id / span_id / attributes) under "trace", and the tracer
	// metadata under "metadata". For a process that fork+exec'd a
	// subprocess, .trace carries the parent's span captured by
	// fill_span_context at sched_process_fork; the top-level event
	// "dd"/"trace" fields are built by newTraceSerializer which walks the
	// ancestor lineage to find the same value.
	Tracer *TracerSerializer `json:"tracer,omitempty"`
	// Variable values
	Variables Variables `json:"variables,omitempty"`
}

// TracerSerializer groups the per-process APM tracer information surfaced
// under the "tracer" key in the serialized process: the captured span
// context (.trace) and the static tracer metadata (.metadata).
// easyjson:json
type TracerSerializer struct {
	// Captured APM span context for this process.
	Trace *TraceSerializer `json:"trace,omitempty"`
	// Metadata from APM tracer instrumentation (for example, schema version,
	// language, or version).
	Metadata *tracermetadata.TracerMetadata `json:"metadata,omitempty"`
}

// FileEventSerializer serializes a file event to JSON
// easyjson:json
type FileEventSerializer struct {
	FileSerializer
	// Target file information
	Destination *FileSerializer `json:"destination,omitempty"`

	// Specific to mount events

	// New Mount ID
	NewMountID uint32 `json:"new_mount_id,omitempty"`
	// Device associated with the file
	Device uint32 `json:"device,omitempty"`
	// Filesystem type
	FSType string `json:"fstype,omitempty"`
}

// SELinuxBoolChangeSerializer serializes a SELinux boolean change to JSON
// easyjson:json
type SELinuxBoolChangeSerializer struct {
	// SELinux boolean name
	Name string `json:"name,omitempty"`
	// SELinux boolean state ('on' or 'off')
	State string `json:"state,omitempty"`
}

// SELinuxEnforceStatusSerializer serializes a SELinux enforcement status change to JSON
// easyjson:json
type SELinuxEnforceStatusSerializer struct {
	// SELinux enforcement status (one of 'enforcing', 'permissive' or 'disabled')
	Status string `json:"status,omitempty"`
}

// SELinuxBoolCommitSerializer serializes a SELinux boolean commit to JSON
// easyjson:json
type SELinuxBoolCommitSerializer struct {
	// SELinux boolean commit operation
	State bool `json:"state,omitempty"`
}

// SELinuxEventSerializer serializes a SELinux context to JSON
// easyjson:json
type SELinuxEventSerializer struct {
	// SELinux boolean operation
	BoolChange *SELinuxBoolChangeSerializer `json:"bool,omitempty"`
	// SELinux enforcement change
	EnforceStatus *SELinuxEnforceStatusSerializer `json:"enforce,omitempty"`
	// SELinux boolean commit
	BoolCommit *SELinuxBoolCommitSerializer `json:"bool_commit,omitempty"`
}

// BPFMapSerializer serializes a BPF map to JSON
// easyjson:json
type BPFMapSerializer struct {
	// Name of the BPF map
	Name string `json:"name,omitempty"`
	// Type of the BPF map
	MapType string `json:"map_type,omitempty"`
}

// BPFProgramSerializer serializes a BPF map to JSON
// easyjson:json
type BPFProgramSerializer struct {
	// Name of the BPF program
	Name string `json:"name,omitempty"`
	// Hash (sha1) of the BPF program
	Tag string `json:"tag,omitempty"`
	// Type of the BPF program
	ProgramType string `json:"program_type,omitempty"`
	// Attach type of the BPF program
	AttachType string `json:"attach_type,omitempty"`
	// List of helpers used by the BPF program
	Helpers []string `json:"helpers,omitempty"`
}

// BPFEventSerializer serializes a BPF event to JSON
// easyjson:json
type BPFEventSerializer struct {
	// BPF command
	Cmd string `json:"cmd"`
	// BPF map
	Map *BPFMapSerializer `json:"map,omitempty"`
	// BPF program
	Program *BPFProgramSerializer `json:"program,omitempty"`
}

// MMapEventSerializer serializes a mmap event to JSON
// easyjson:json
type MMapEventSerializer struct {
	// memory segment address
	Address string `json:"address"`
	// file offset
	Offset uint64 `json:"offset"`
	// memory segment length
	Len uint64 `json:"length"`
	// memory segment protection
	Protection string `json:"protection"`
	// memory segment flags
	Flags string `json:"flags"`
}

// MProtectEventSerializer serializes a mmap event to JSON
// easyjson:json
type MProtectEventSerializer struct {
	// memory segment start address
	VMStart string `json:"vm_start"`
	// memory segment end address
	VMEnd string `json:"vm_end"`
	// initial memory segment protection
	VMProtection string `json:"vm_protection"`
	// new memory segment protection
	ReqProtection string `json:"req_protection"`
}

// PTraceEventSerializer serializes a mmap event to JSON
// easyjson:json
type PTraceEventSerializer struct {
	// ptrace request
	Request string `json:"request"`
	// address at which the ptrace request was executed
	Address string `json:"address"`
	// process context of the tracee
	Tracee *ProcessContextSerializer `json:"tracee,omitempty"`
}

// SignalEventSerializer serializes a signal event to JSON
// easyjson:json
type SignalEventSerializer struct {
	// signal type
	Type string `json:"type"`
	// signal target pid
	PID uint32 `json:"pid"`
	// process context of the signal target
	Target *ProcessContextSerializer `json:"target,omitempty"`
}

// NetworkDeviceSerializer serializes the network device context to JSON
// easyjson:json
type NetworkDeviceSerializer struct {
	// netns is the interface ifindex
	NetNS uint32 `json:"netns"`
	// ifindex is the network interface ifindex
	IfIndex uint32 `json:"ifindex"`
	// ifname is the network interface name
	IfName string `json:"ifname"`
}

// ModuleEventSerializer serializes a module event to JSON
// easyjson:json
type ModuleEventSerializer struct {
	// module name
	Name string `json:"name"`
	// indicates if a module was loaded from memory, as opposed to a file
	LoadedFromMemory *bool    `json:"loaded_from_memory,omitempty"`
	Argv             []string `json:"argv,omitempty"`
	ArgsTruncated    *bool    `json:"args_truncated,omitempty"`
}

// SpliceEventSerializer serializes a splice event to JSON
// easyjson:json
type SpliceEventSerializer struct {
	// Entry flag of the fd_out pipe passed to the splice syscall
	PipeEntryFlag string `json:"pipe_entry_flag"`
	// Exit flag of the fd_out pipe passed to the splice syscall
	PipeExitFlag string `json:"pipe_exit_flag"`
}

// AcceptEventSerializer serializes a bind event to JSON
// easyjson:json
type AcceptEventSerializer struct {
	// Bound address (if any)
	Addr      IPPortFamilySerializer `json:"addr"`
	Hostnames []string               `json:"hostnames"`
}

// BindEventSerializer serializes a bind event to JSON
// easyjson:json
type BindEventSerializer struct {
	// Bound address (if any)
	Addr     IPPortFamilySerializer `json:"addr"`
	Protocol string                 `json:"protocol"`
}

// ConnectEventSerializer serializes a connect event to JSON
// easyjson:json
type ConnectEventSerializer struct {
	Addr      IPPortFamilySerializer `json:"addr"`
	Hostnames []string               `json:"hostnames"`
	Protocol  string                 `json:"protocol"`
}

// MountEventSerializer serializes a mount event to JSON
// easyjson:json
type MountEventSerializer struct {
	// Mount point file information
	MountPoint *FileSerializer `json:"mp,omitempty"`
	// Root file information
	Root *FileSerializer `json:"root,omitempty"`
	// Mount ID of the new mount
	MountID uint32 `json:"mount_id"`
	// Mount ID of the parent mount
	ParentMountID uint32 `json:"parent_mount_id"`
	// Mount ID of the source of a bind mount
	BindSrcMountID uint32 `json:"bind_src_mount_id"`
	// Device associated with the file
	Device uint32 `json:"device"`
	// Filesystem type
	FSType string `json:"fs_type,omitempty"`
	// Mount point path
	MountPointPath string `json:"mountpoint.path,omitempty"`
	// Mount source path
	MountSourcePath string `json:"source.path,omitempty"`
	// Mount point path error
	MountPointPathResolutionError string `json:"mountpoint.path_error,omitempty"`
	// Mount source path error
	MountSourcePathResolutionError string `json:"source.path_error,omitempty"`
	// Mount is not attached to the VFS tree
	Detached bool `json:"detached,omitempty"`
	// Mount is visible in the VFS tree
	Visible bool `json:"visible,omitempty"`
	// Per-mount attribute flags expressed as MOUNT_ATTR_* names
	Flags []string `json:"flags,omitempty"`
}

// SecurityProfileContextSerializer serializes the security profile context in an event
// easyjson:json
type SecurityProfileContextSerializer struct {
	// Name of the security profile
	Name string `json:"name"`
	// Version of the profile in use
	Version string `json:"version"`
	// List of tags associated to this profile
	Tags []string `json:"tags"`
	// True if the corresponding event is part of this profile
	EventInProfile bool `json:"event_in_profile"`
	// State of the event type in this profile
	EventTypeState string `json:"event_type_state"`
	// True if the profile had already been persisted to the backend when this event was emitted
	ProfileAlreadySent bool `json:"profile_already_sent"`
}

// SyscallSerializer serializes a syscall
type SyscallSerializer struct {
	// Name of the syscall
	Name string `json:"name"`
	// ID of the syscall in the host architecture
	ID int `json:"id"`
}

// SyscallsEventSerializer serializes the syscalls from a syscalls event
type SyscallsEventSerializer []SyscallSerializer

// AnomalyDetectionSyscallEventSerializer serializes an anomaly detection for a syscall event
// easyjson:json
type AnomalyDetectionSyscallEventSerializer struct {
	// Name of the syscall that triggered the anomaly detection event
	Syscall string `json:"syscall"`
}

// SyscallArgsSerializer args serializer
// easyjson:json
type SyscallArgsSerializer struct {
	// Path argument
	Path *string `json:"path,omitempty"`
	// Flags argument
	Flags *int `json:"flags,omitempty"`
	// Mode argument
	Mode *int `json:"mode,omitempty"`
	// UID argument
	UID *int `json:"uid,omitempty"`
	// GID argument
	GID *int `json:"gid,omitempty"`
	// Directory file descriptor argument
	DirFd *int `json:"dirfd,omitempty"`
	// Destination path argument
	DestinationPath *string `json:"destination_path,omitempty"`
	// File system type argument
	FSType *string `json:"fs_type,omitempty"`
}

// SetSockOptEventSerializer defines a setsockopt event serializer
// easyjson:json
type SetSockOptEventSerializer struct {
	// Socket type
	SocketType string `json:"socket_type"`
	// Socket family
	SocketFamily string `json:"socket_family"`
	// Socket protocol
	SocketProtocol string `json:"socket_protocol"`
	// Level at which the option is defined
	Level string `json:"level"`
	// Name of the option being set
	OptName string `json:"optname"`
	// Length of the BPF filter (available when OptName == SO_ATTACH_FILTER)
	FilterLen uint16 `json:"filter_len,omitempty"`
	// Filter truncation flag (available when OptName == SO_ATTACH_FILTER)
	IsFilterTruncated bool `json:"is_filter_truncated,omitempty"`
	// Instructions of the BPF filter (available when OptName == SO_ATTACH_FILTER)
	FilterInstructions string `json:"filter,omitempty"`
	// Hash of the BPF filter (available when OptName == SO_ATTACH_FILTER)
	FilterHash string `json:"filter_hash,omitempty"`
}

// SocketEventSerializer serializes a socket event to JSON
// easyjson:json
type SocketEventSerializer struct {
	// Socket domain
	Domain string `json:"domain"`
	// Socket type
	Type string `json:"type"`
	// Socket protocol
	Protocol string `json:"protocol"`
}

// PrCtlEventSerializer serializes a prctl event
// easyjson:json
type PrCtlEventSerializer struct {
	// PrCtl Option
	Option string `json:"option"`
	// New name of the process
	NewName string `json:"new_name,omitempty"`
	// Name truncated
	IsNameTruncated bool `json:"is_name_truncated,omitempty"`
}

// SetrlimitEventSerializer serializes a setrlimit event
// easyjson:json
type SetrlimitEventSerializer struct {
	// Resource being limited
	Resource string `json:"resource"`
	// Current limit
	Current uint64 `json:"rlim_cur"`
	// Maximum limit
	Max uint64 `json:"rlim_max"`
	// process context of the setrlimit target
	Target *ProcessContextSerializer `json:"target,omitempty"`
}

// UnshareEventSerializer serializes an unshare event
// easyjson:json
type UnshareEventSerializer struct {
	// Namespace flags requested by the unshare call
	Flags []string `json:"flags,omitempty"`
}

// SetNSEventSerializer serializes a setns event
// easyjson:json
type SetNSEventSerializer struct {
	// Namespace types requested by the caller, or resolved from the file descriptor when the caller passed 0
	NSType []string `json:"nstype,omitempty"`
	// Namespace IDs of the thread once the syscall returned
	NamespaceIDsSerializer
	// Namespace IDs of the thread before the syscall
	Previous *NamespaceIDsSerializer `json:"previous,omitempty"`
	// Indicates that the mount namespace of the thread after the syscall is the host's initial one
	MntNSHost bool `json:"mntns_host,omitempty"`
	// Indicates that the thread is in a container and its mount namespace after the syscall isn't the container's base one
	MntNSOutsideBase bool `json:"mntns_outside_base,omitempty"`
}

// NamespaceIDsSerializer serializes the namespace IDs of a thread, an ID is omitted if it couldn't be resolved
// easyjson:json
type NamespaceIDsSerializer struct {
	// Mount namespace ID
	MntNS uint32 `json:"mntns,omitempty"`
	// Network namespace ID
	NetNS uint32 `json:"netns,omitempty"`
	// ID of the PID namespace future children are created in (pid_for_children)
	PIDNS uint32 `json:"pidns,omitempty"`
	// User namespace ID
	UserNS uint32 `json:"userns,omitempty"`
	// UTS namespace ID
	UTSNS uint32 `json:"utsns,omitempty"`
	// IPC namespace ID
	IPCNS uint32 `json:"ipcns,omitempty"`
	// Cgroup namespace ID
	CgroupNS uint32 `json:"cgroupns,omitempty"`
	// Time namespace ID
	TimeNS uint32 `json:"timens,omitempty"`
}

// CGroupWriteEventSerializer serializes a cgroup_write event
// easyjson:json
type CGroupWriteEventSerializer struct {
	// File pointing to the cgroup
	File *FileSerializer `json:"file,omitempty"`
	// PID of the process added to the cgroup
	Pid uint32 `json:"pid,omitempty"`
}

func newSyscallArgsSerializer(sc *model.SyscallContext, e *model.Event) *SyscallArgsSerializer {

	switch e.GetEventType() {
	case model.FileChmodEventType:
		path := e.FieldHandlers.ResolveSyscallCtxArgsStr1(e, sc)
		mode := e.FieldHandlers.ResolveSyscallCtxArgsInt2(e, sc)
		return &SyscallArgsSerializer{
			Path: &path,
			Mode: &mode,
		}
	case model.FileChdirEventType, model.ExecEventType, model.FileUtimesEventType:
		path := e.FieldHandlers.ResolveSyscallCtxArgsStr1(e, sc)
		return &SyscallArgsSerializer{
			Path: &path,
		}
	case model.FileOpenEventType:
		path := e.FieldHandlers.ResolveSyscallCtxArgsStr1(e, sc)
		flags := e.FieldHandlers.ResolveSyscallCtxArgsInt2(e, sc)
		mode := e.FieldHandlers.ResolveSyscallCtxArgsInt3(e, sc)
		return &SyscallArgsSerializer{
			Path:  &path,
			Flags: &flags,
			Mode:  &mode,
		}
	case model.FileChownEventType:
		path := e.FieldHandlers.ResolveSyscallCtxArgsStr1(e, sc)
		uid := e.FieldHandlers.ResolveSyscallCtxArgsInt2(e, sc)
		gid := e.FieldHandlers.ResolveSyscallCtxArgsInt3(e, sc)
		return &SyscallArgsSerializer{
			Path: &path,
			UID:  &uid,
			GID:  &gid,
		}
	case model.FileUnlinkEventType:
		dirfd := e.FieldHandlers.ResolveSyscallCtxArgsInt1(e, sc)
		path := e.FieldHandlers.ResolveSyscallCtxArgsStr2(e, sc)
		flags := e.FieldHandlers.ResolveSyscallCtxArgsInt3(e, sc)
		return &SyscallArgsSerializer{
			DirFd: &dirfd,
			Path:  &path,
			Flags: &flags,
		}
	case model.FileLinkEventType, model.FileRenameEventType:
		path := e.FieldHandlers.ResolveSyscallCtxArgsStr1(e, sc)
		destinationPath := e.FieldHandlers.ResolveSyscallCtxArgsStr2(e, sc)
		return &SyscallArgsSerializer{
			Path:            &path,
			DestinationPath: &destinationPath,
		}
	case model.FileMountEventType:
		sourcePath := e.FieldHandlers.ResolveSyscallCtxArgsStr1(e, sc)
		mountPointPath := e.FieldHandlers.ResolveSyscallCtxArgsStr2(e, sc)
		fstype := e.FieldHandlers.ResolveSyscallCtxArgsStr3(e, sc)
		return &SyscallArgsSerializer{
			Path:            &sourcePath,
			DestinationPath: &mountPointPath,
			FSType:          &fstype,
		}
	case model.FileMkdirEventType:
		path := e.FieldHandlers.ResolveSyscallCtxArgsStr1(e, sc)
		mode := e.FieldHandlers.ResolveSyscallCtxArgsInt2(e, sc)
		return &SyscallArgsSerializer{
			Path: &path,
			Mode: &mode,
		}
	case model.FileRmdirEventType:
		path := e.FieldHandlers.ResolveSyscallCtxArgsStr1(e, sc)
		return &SyscallArgsSerializer{
			Path: &path,
		}
	}

	return nil
}

// SyscallContextSerializer serializes syscall context
// easyjson:json
type SyscallContextSerializer struct {
	Chmod      *SyscallArgsSerializer `json:"chmod,omitempty"`
	Chown      *SyscallArgsSerializer `json:"chown,omitempty"`
	Chdir      *SyscallArgsSerializer `json:"chdir,omitempty"`
	Exec       *SyscallArgsSerializer `json:"exec,omitempty"`
	Open       *SyscallArgsSerializer `json:"open,omitempty"`
	Unlink     *SyscallArgsSerializer `json:"unlink,omitempty"`
	Link       *SyscallArgsSerializer `json:"link,omitempty"`
	Rename     *SyscallArgsSerializer `json:"rename,omitempty"`
	Utimes     *SyscallArgsSerializer `json:"utimes,omitempty"`
	Mount      *SyscallArgsSerializer `json:"mount,omitempty"`
	Mkdir      *SyscallArgsSerializer `json:"mkdir,omitempty"`
	Rmdir      *SyscallArgsSerializer `json:"rmdir,omitempty"`
	SetSockOpt *SyscallArgsSerializer `json:"setsockopt,omitempty"`
	PrCtl      *SyscallArgsSerializer `json:"prctl,omitempty"`
}

func newSyscallContextSerializer(sc *model.SyscallContext, e *model.Event, attachEventypeCb func(*SyscallContextSerializer, *SyscallArgsSerializer)) *SyscallContextSerializer {
	e.FieldHandlers.ResolveSyscallCtxArgs(e, sc)
	if !sc.Resolved {
		return nil
	}

	syscallArgsSerializer := newSyscallArgsSerializer(sc, e)
	if syscallArgsSerializer == nil {
		return nil
	}

	syscallContextSerializer := &SyscallContextSerializer{}
	attachEventypeCb(syscallContextSerializer, syscallArgsSerializer)

	return syscallContextSerializer
}

// EventSerializer serializes an event to JSON
// easyjson:json
type EventSerializer struct {
	*BaseEventSerializer
	Signature string `json:"signature,omitempty"`

	*NetworkContextSerializer `json:"network,omitempty"`
	// DD holds the APM correlation span context under the "dd" key, the
	// shape the Datadog backend expects at ingest. This field is consumed
	// by the intake and not surfaced back to end users.
	DD *TraceSerializer `json:"dd,omitempty"`
	// Trace is the same span/trace/attributes payload, exposed under a
	// user-facing key. Built from newTraceSerializer just like the "dd"
	// field above — the two pointers reference the same serializer
	// instance, so the two views can never drift.
	Trace                             *TraceSerializer `json:"trace,omitempty"`
	*SecurityProfileContextSerializer `json:"security_profile,omitempty"`
	*CGroupContextSerializer          `json:"cgroup,omitempty"`

	*SELinuxEventSerializer       `json:"selinux,omitempty"`
	*BPFEventSerializer           `json:"bpf,omitempty"`
	*MMapEventSerializer          `json:"mmap,omitempty"`
	*MProtectEventSerializer      `json:"mprotect,omitempty"`
	*PTraceEventSerializer        `json:"ptrace,omitempty"`
	*ModuleEventSerializer        `json:"module,omitempty"`
	*SignalEventSerializer        `json:"signal,omitempty"`
	*SpliceEventSerializer        `json:"splice,omitempty"`
	*DNSEventSerializer           `json:"dns,omitempty"`
	*IMDSEventSerializer          `json:"imds,omitempty"`
	*AcceptEventSerializer        `json:"accept,omitempty"`
	*BindEventSerializer          `json:"bind,omitempty"`
	*ConnectEventSerializer       `json:"connect,omitempty"`
	*MountEventSerializer         `json:"mount,omitempty"`
	*SyscallsEventSerializer      `json:"syscalls,omitempty"`
	*UserContextSerializer        `json:"usr,omitempty"`
	*SyscallContextSerializer     `json:"syscall,omitempty"`
	*RawPacketSerializer          `json:"packet,omitempty"`
	*NetworkFlowMonitorSerializer `json:"network_flow_monitor,omitempty"`
	*SysCtlEventSerializer        `json:"sysctl,omitempty"`
	*SetSockOptEventSerializer    `json:"setsockopt,omitempty"`
	*CGroupWriteEventSerializer   `json:"cgroup_write,omitempty"`
	*CapabilitiesEventSerializer  `json:"capabilities,omitempty"`
	*PrCtlEventSerializer         `json:"prctl,omitempty"`
	*SetrlimitEventSerializer     `json:"setrlimit,omitempty"`
	*SetNSEventSerializer         `json:"setns,omitempty"`
	*SocketEventSerializer        `json:"socket,omitempty"`
	*UnshareEventSerializer       `json:"unshare,omitempty"`

	// List of syscalls that the seccomp filters of the process prevented from running
	BlockedSyscalls *SyscallsEventSerializer `json:"blocked_syscalls,omitempty"`
}

func newSyscallsEventSerializer(syscalls []model.Syscall) *SyscallsEventSerializer {
	ses := SyscallsEventSerializer{}
	for _, s := range syscalls {
		ses = append(ses, SyscallSerializer{
			ID:   int(s),
			Name: s.String(),
		})
	}
	return &ses
}

// newBlockedSyscallsEventSerializer returns nil when no syscall was blocked, so that the field is omitted
func newBlockedSyscallsEventSerializer(e *model.SyscallsEvent) *SyscallsEventSerializer {
	if len(e.BlockedSyscalls) == 0 {
		return nil
	}
	return newSyscallsEventSerializer(e.BlockedSyscalls)
}

// CapabilitiesEventSerializer serializes a capabilities usage event
// easyjson:json
type CapabilitiesEventSerializer struct {
	// Capabilities that the process attempted to use since it started running
	CapsAttempted []string `json:"caps_attempted,omitempty"`
	// Capabilities that the process successfully used since it started running
	CapsUsed []string `json:"caps_used,omitempty"`
	// Capabilities that the process attempted to use since it started running, through checks that always target the initial user namespace
	CapsAttemptedHostUserNS []string `json:"caps_attempted_host_userns,omitempty"`
	// Capabilities that the process successfully used since it started running, through checks that always target the initial user namespace
	CapsUsedHostUserNS []string `json:"caps_used_host_userns,omitempty"`
}

func newCapabilitiesEventSerializer(e *model.Event, ce *model.CapabilitiesEvent) *CapabilitiesEventSerializer {
	return &CapabilitiesEventSerializer{
		CapsAttempted:           model.KernelCapability(e.FieldHandlers.ResolveCapabilitiesAttempted(e, ce)).StringArray(),
		CapsUsed:                model.KernelCapability(e.FieldHandlers.ResolveCapabilitiesUsed(e, ce)).StringArray(),
		CapsAttemptedHostUserNS: model.KernelCapability(e.FieldHandlers.ResolveCapabilitiesAttemptedHostUserNS(e, ce)).StringArray(),
		CapsUsedHostUserNS:      model.KernelCapability(e.FieldHandlers.ResolveCapabilitiesUsedHostUserNS(e, ce)).StringArray(),
	}
}

func getInUpperLayer(f *model.FileFields) *bool {
	lowerLayer := f.IsInLowerLayer()
	upperLayer := f.IsInUpperLayer()
	if !lowerLayer && !upperLayer {
		return nil
	}
	return &upperLayer
}

func newFileSerializer(fe *model.FileEvent, e *model.Event, forceInode uint64, metadata *model.FileMetadata) *FileSerializer {
	inode := fe.Inode
	if forceInode > 0 {
		inode = forceInode
	}

	fs := &FileSerializer{
		Path:                e.FieldHandlers.ResolveFilePath(e, fe),
		PathResolutionError: fe.GetPathResolutionError(),
		Name:                e.FieldHandlers.ResolveFileBasename(e, fe),
		Extension:           e.FieldHandlers.ResolveFileExtension(e, fe),
		Inode:               createNumPointer(inode),
		MountID:             createNumPointer(fe.MountID),
		Filesystem:          e.FieldHandlers.ResolveFileFilesystem(e, fe),
		Mode:                createNumPointer(uint32(fe.FileFields.Mode)), // only used by open events
		UID:                 int64(fe.UID),
		GID:                 int64(fe.GID),
		User:                e.FieldHandlers.ResolveFileFieldsUser(e, &fe.FileFields),
		Group:               e.FieldHandlers.ResolveFileFieldsGroup(e, &fe.FileFields),
		Mtime:               utils.NewEasyjsonTimeIfNotZero(time.Unix(0, int64(fe.MTime))),
		Ctime:               utils.NewEasyjsonTimeIfNotZero(time.Unix(0, int64(fe.CTime))),
		InUpperLayer:        getInUpperLayer(&fe.FileFields),
		PackageName:         e.FieldHandlers.ResolvePackageName(e, fe),
		PackageVersion:      e.FieldHandlers.ResolvePackageVersion(e, fe),
		PackageEpoch:        e.FieldHandlers.ResolvePackageEpoch(e, fe),
		PackageRelease:      e.FieldHandlers.ResolvePackageRelease(e, fe),
		PackageSrcVersion:   e.FieldHandlers.ResolvePackageSourceVersion(e, fe),
		PackageSrcEpoch:     e.FieldHandlers.ResolvePackageSourceEpoch(e, fe),
		PackageSrcRelease:   e.FieldHandlers.ResolvePackageSourceRelease(e, fe),
		HashState:           fe.HashState.String(),
		MountPath:           fe.MountPath,
		MountSource:         model.MountSourceToString(fe.MountSource),
		MountOrigin:         model.MountOriginToString(fe.MountOrigin),
	}

	if fe.MountVisibilityResolved {
		visible := fe.MountVisible
		detached := fe.MountDetached
		fs.MountVisible = &visible
		fs.MountDetached = &detached
	}

	if metadata != nil {
		fs.FileMetadata = newFileMetadataSerializer(metadata)
	}

	// lazy hash serialization: we don't want to hash files for every event
	if fe.HashState == model.Done {
		fs.Hashes = fe.Hashes
	} else if e.IsAnomalyDetectionEvent() {
		fs.Hashes = e.FieldHandlers.ResolveHashesFromEvent(e, fe)
		fs.HashState = fe.HashState.String()
	}
	return fs
}

func newFileCapabilitiesSerializer(caps *model.FileCapabilities) *FileCapabilitiesSerializer {
	if !caps.Available {
		return nil
	}
	permitted := model.KernelCapability(caps.Permitted).StringArray()
	if permitted == nil {
		permitted = []string{}
	}
	inheritable := model.KernelCapability(caps.Inheritable).StringArray()
	if inheritable == nil {
		inheritable = []string{}
	}
	return &FileCapabilitiesSerializer{
		Permitted:   permitted,
		Inheritable: inheritable,
		Effective:   caps.Effective,
		Available:   true,
	}
}

func newFileMetadataSerializer(m *model.FileMetadata) *FileMetadataSerializer {
	return &FileMetadataSerializer{
		Size:               m.Size,
		Type:               model.FileType(m.Type).String(),
		IsExecutable:       m.IsExecutable,
		Architecture:       model.Architecture(m.Architecture).String(),
		ABI:                model.ABI(m.ABI).String(),
		IsUPXPacked:        m.IsUPXPacked,
		Compression:        model.CompressionType(m.Compression).String(),
		IsGarbleObfuscated: m.IsGarbleObfuscated,
		// Linkage:            model.LinkageType(m.Linkage).String(),
	}
}

func newCredentialsSerializer(ce *model.Credentials) *CredentialsSerializer {
	return &CredentialsSerializer{
		UID:          int(ce.UID),
		User:         ce.User,
		EUID:         int(ce.EUID),
		EUser:        ce.EUser,
		FSUID:        int(ce.FSUID),
		FSUser:       ce.FSUser,
		GID:          int(ce.GID),
		Group:        ce.Group,
		EGID:         int(ce.EGID),
		EGroup:       ce.EGroup,
		FSGID:        int(ce.FSGID),
		FSGroup:      ce.FSGroup,
		AUID:         int(ce.AUID),
		CapEffective: model.KernelCapability(ce.CapEffective).StringArray(),
		CapPermitted: model.KernelCapability(ce.CapPermitted).StringArray(),
	}
}

func newProcessSerializer(ps *model.Process, e *model.Event) *ProcessSerializer {
	if ps.IsNotKworker() {
		argv := e.FieldHandlers.ResolveProcessArgvScrubbed(e, ps)
		argvTruncated := e.FieldHandlers.ResolveProcessArgsTruncated(e, ps)
		envs := e.FieldHandlers.ResolveProcessEnvs(e, ps)
		envsTruncated := e.FieldHandlers.ResolveProcessEnvsTruncated(e, ps)
		argv0, _ := sprocess.GetProcessArgv0(ps)

		psSerializer := &ProcessSerializer{
			ForkTime: utils.NewEasyjsonTimeIfNotZero(ps.ForkTime),
			ExecTime: utils.NewEasyjsonTimeIfNotZero(ps.ExecTime),
			ExitTime: utils.NewEasyjsonTimeIfNotZero(ps.ExitTime),

			Pid:             ps.Pid,
			Tid:             ps.Tid,
			PPid:            createNumPointer(ps.PPid),
			SID:             ps.SID,
			ForkFlags:       int(ps.ForkFlags),
			Comm:            ps.Comm,
			TTY:             ps.TTYName,
			Executable:      newFileSerializer(&ps.FileEvent, e, 0, nil),
			Argv0:           argv0,
			Args:            argv,
			ArgsTruncated:   argvTruncated,
			Envs:            envs,
			EnvsTruncated:   envsTruncated,
			IsThread:        ps.IsThread,
			IsKworker:       ps.IsKworker,
			IsExec:          ps.IsExec,
			IsExecExec:      ps.IsExecExec,
			IsParentMissing: ps.IsParentMissing,
			Source:          model.ProcessSourceToString(ps.Source),
			CapsAttempted:   model.KernelCapability(ps.CapsAttempted).StringArray(),
			CapsUsed:        model.KernelCapability(ps.CapsUsed).StringArray(),

			CapsAttemptedHostUserNS: model.KernelCapability(ps.CapsAttemptedHostUserNS).StringArray(),
			CapsUsedHostUserNS:      model.KernelCapability(ps.CapsUsedHostUserNS).StringArray(),
		}

		psSerializer.Executable.Capabilities = newFileCapabilitiesSerializer(&ps.FileCapabilities)

		if ps.HasInterpreter() {
			psSerializer.Interpreter = newFileSerializer(&ps.LinuxBinprm.FileEvent, e, 0, nil)
		}

		credsSerializer := newCredentialsSerializer(&ps.Credentials)
		// Populate legacy user / group fields
		psSerializer.UID = credsSerializer.UID
		psSerializer.User = credsSerializer.User
		psSerializer.GID = credsSerializer.GID
		psSerializer.Group = credsSerializer.Group
		psSerializer.Credentials = &ProcessCredentialsSerializer{
			CredentialsSerializer: credsSerializer,
		}

		if ps.UserSession.K8SSessionID != 0 || ps.UserSession.SSHSessionID != 0 {
			psSerializer.UserSession = newUserSessionContextSerializer(&ps.UserSession, e)
		}

		awsSecurityCredentials := e.FieldHandlers.ResolveAWSSecurityCredentials(e, ps)
		if len(awsSecurityCredentials) > 0 {
			for _, creds := range awsSecurityCredentials {
				psSerializer.AWSSecurityCredentials = append(psSerializer.AWSSecurityCredentials, newAWSSecurityCredentialsSerializer(&creds))
			}
		}

		// Build the per-process "tracer" object lazily — it appears only
		// when either the static metadata or the captured span is set.
		var tracer *TracerSerializer
		if !ps.Tracer.Metadata.IsZero() {
			tmetaCopy := ps.Tracer.Metadata
			if tracer == nil {
				tracer = &TracerSerializer{}
			}
			tracer.Metadata = &tmetaCopy
		}
		if ps.Tracer.Trace.SpanID != 0 && (ps.Tracer.Trace.TraceID.Hi != 0 || ps.Tracer.Trace.TraceID.Lo != 0) {
			if tracer == nil {
				tracer = &TracerSerializer{}
			}
			tracer.Trace = &TraceSerializer{
				SpanID:     strconv.FormatUint(ps.Tracer.Trace.SpanID, 10),
				TraceID:    ps.Tracer.Trace.TraceID.HexString(),
				Attributes: ps.Tracer.Trace.Attributes,
			}
		}
		if tracer != nil {
			psSerializer.Tracer = tracer
		}

		if ps.ContainerContext.ContainerID != "" || ps.ContainerContext.PodUID != "" {
			psSerializer.Container = &ContainerContextSerializer{
				ID:        string(ps.ContainerContext.ContainerID),
				PodUID:    ps.ContainerContext.PodUID,
				ECSTaskID: ps.ContainerContext.ECSTaskID,
				Source:    ps.ContainerContext.ContainerSource.String(),
				CreatedAt: utils.NewEasyjsonTimeIfNotZero(ps.ContainerContext.UnixCreatedAt()),
			}
		}

		if len(ps.CGroup.CGroupID) > 0 {
			psSerializer.CGroup = &CGroupContextSerializer{
				ID:        string(ps.CGroup.CGroupID),
				Source:    ps.CGroup.CGroupSource.String(),
				CreatedAt: utils.NewEasyjsonTimeIfNotZero(ps.CGroup.UnixCreatedAt()),
			}
		}

		return psSerializer
	}
	return &ProcessSerializer{
		Pid:             ps.Pid,
		Tid:             ps.Tid,
		SID:             ps.SID,
		IsKworker:       ps.IsKworker,
		IsExec:          ps.IsExec,
		IsExecExec:      ps.IsExecExec,
		IsParentMissing: ps.IsParentMissing,
		Source:          model.ProcessSourceToString(ps.Source),
		Credentials: &ProcessCredentialsSerializer{
			CredentialsSerializer: &CredentialsSerializer{},
		},
	}
}

func serializeK8sContext(e *model.Event, ctx *model.UserSessionContext, userSessionContextSerializer *UserSessionContextSerializer) {
	e.FieldHandlers.ResolveK8SUserSessionContext(e, &ctx.K8SSessionContext)
	userSessionContextSerializer.K8SSessionID = strconv.FormatUint(uint64(ctx.K8SSessionID), 16)
	userSessionContextSerializer.K8SUsername = ctx.K8SUsername
	userSessionContextSerializer.K8SUID = ctx.K8SUID
	userSessionContextSerializer.K8SGroups = ctx.K8SGroups
	userSessionContextSerializer.K8SExtra = ctx.K8SExtra

}

func serializeSSHContext(ctx *model.UserSessionContext, userSessionContextSerializer *UserSessionContextSerializer) {
	userSessionContextSerializer.SSHSessionID = strconv.FormatUint(uint64(ctx.SSHSessionID), 16)
	userSessionContextSerializer.SSHClientPort = ctx.SSHClientPort
	userSessionContextSerializer.SSHClientIP = utils.GetIPStringFromIPNet(ctx.SSHClientIP)
	userSessionContextSerializer.SSHAuthMethod = model.SSHAuthMethodToString(usersession.AuthType(ctx.SSHAuthMethod))
	userSessionContextSerializer.SSHPublicKey = ctx.SSHPublicKey
}

func newUserSessionContextSerializer(ctx *model.UserSessionContext, e *model.Event) *UserSessionContextSerializer {
	userSessionContextSerializer := &UserSessionContextSerializer{}

	if ctx.K8SSessionID != 0 {
		serializeK8sContext(e, ctx, userSessionContextSerializer)
	}
	if ctx.SSHSessionID != 0 {
		serializeSSHContext(ctx, userSessionContextSerializer)
	}

	userSessionContextSerializer.SessionType = model.UserSessionTypeToString(usersession.Type(e.FieldHandlers.ResolveSessionType(e, ctx)))
	userSessionContextSerializer.ID = e.FieldHandlers.ResolveSessionID(e, ctx)
	userSessionContextSerializer.Identity = e.FieldHandlers.ResolveSessionIdentity(e, ctx)
	return userSessionContextSerializer
}

func newUserContextSerializer(e *model.Event) *UserContextSerializer {
	return &UserContextSerializer{
		User:  e.ProcessContext.User,
		Group: e.ProcessContext.Group,
	}
}

func newSELinuxSerializer(e *model.Event) *SELinuxEventSerializer {
	switch e.SELinux.EventKind {
	case model.SELinuxBoolChangeEventKind:
		return &SELinuxEventSerializer{
			BoolChange: &SELinuxBoolChangeSerializer{
				Name:  e.FieldHandlers.ResolveSELinuxBoolName(e, &e.SELinux),
				State: e.SELinux.BoolChangeValue,
			},
		}
	case model.SELinuxStatusChangeEventKind:
		return &SELinuxEventSerializer{
			EnforceStatus: &SELinuxEnforceStatusSerializer{
				Status: e.SELinux.EnforceStatus,
			},
		}
	case model.SELinuxBoolCommitEventKind:
		return &SELinuxEventSerializer{
			BoolCommit: &SELinuxBoolCommitSerializer{
				State: e.SELinux.BoolCommitValue,
			},
		}
	default:
		return nil
	}
}

func newBPFMapSerializer(e *model.Event) *BPFMapSerializer {
	if e.BPF.Map.ID == 0 {
		return nil
	}
	return &BPFMapSerializer{
		Name:    e.BPF.Map.Name,
		MapType: model.BPFMapType(e.BPF.Map.Type).String(),
	}
}

func newBPFProgramSerializer(e *model.Event) *BPFProgramSerializer {
	if e.BPF.Program.ID == 0 {
		return nil
	}

	return &BPFProgramSerializer{
		Name:        e.BPF.Program.Name,
		Tag:         e.BPF.Program.Tag,
		ProgramType: model.BPFProgramType(e.BPF.Program.Type).String(),
		AttachType:  model.BPFAttachType(e.BPF.Program.AttachType).String(),
		Helpers:     model.StringifyHelpersList(e.BPF.Program.Helpers),
	}
}

func newBPFEventSerializer(e *model.Event) *BPFEventSerializer {
	return &BPFEventSerializer{
		Cmd:     model.BPFCmd(e.BPF.Cmd).String(),
		Map:     newBPFMapSerializer(e),
		Program: newBPFProgramSerializer(e),
	}
}

func newMMapEventSerializer(e *model.Event) *MMapEventSerializer {
	return &MMapEventSerializer{
		Address:    fmt.Sprintf("0x%x", e.MMap.Addr),
		Offset:     e.MMap.Offset,
		Len:        e.MMap.Len,
		Protection: model.Protection(e.MMap.Protection).String(),
		Flags:      model.MMapFlag(e.MMap.Flags).String(),
	}
}

func newMProtectEventSerializer(e *model.Event) *MProtectEventSerializer {
	return &MProtectEventSerializer{
		VMStart:       fmt.Sprintf("0x%x", e.MProtect.VMStart),
		VMEnd:         fmt.Sprintf("0x%x", e.MProtect.VMEnd),
		VMProtection:  model.VMFlag(e.MProtect.VMProtection).String(),
		ReqProtection: model.VMFlag(e.MProtect.ReqProtection).String(),
	}
}

func newPTraceEventSerializer(e *model.Event) *PTraceEventSerializer {
	if e.PTrace.Tracee == nil {
		return nil
	}

	fakeTraceeEvent := &model.Event{
		BaseEvent: model.BaseEvent{
			FieldHandlers:  e.FieldHandlers,
			ProcessContext: e.PTrace.Tracee,
		},
	}

	return &PTraceEventSerializer{
		Request: model.PTraceRequest(e.PTrace.Request).String(),
		Address: fmt.Sprintf("0x%x", e.PTrace.Address),
		Tracee:  newProcessContextSerializer(e.PTrace.Tracee, fakeTraceeEvent, nil, nil),
	}
}

func newLoadModuleEventSerializer(e *model.Event) *ModuleEventSerializer {
	loadedFromMemory := e.LoadModule.LoadedFromMemory
	argsTruncated := e.LoadModule.ArgsTruncated
	return &ModuleEventSerializer{
		Name:             e.LoadModule.Name,
		LoadedFromMemory: &loadedFromMemory,
		Argv:             e.FieldHandlers.ResolveModuleArgv(e, &e.LoadModule),
		ArgsTruncated:    &argsTruncated,
	}
}

func newUnloadModuleEventSerializer(e *model.Event) *ModuleEventSerializer {
	return &ModuleEventSerializer{
		Name: e.UnloadModule.Name,
	}
}

func newSignalEventSerializer(e *model.Event) *SignalEventSerializer {
	ses := &SignalEventSerializer{
		Type:   model.Signal(e.Signal.Type).String(),
		PID:    e.Signal.PID,
		Target: newProcessContextSerializer(e.Signal.Target, e, nil, nil),
	}
	return ses
}

func newSpliceEventSerializer(e *model.Event) *SpliceEventSerializer {
	return &SpliceEventSerializer{
		PipeEntryFlag: model.PipeBufFlag(e.Splice.PipeEntryFlag).String(),
		PipeExitFlag:  model.PipeBufFlag(e.Splice.PipeExitFlag).String(),
	}
}

func newAcceptEventSerializer(e *model.Event) *AcceptEventSerializer {
	aes := &AcceptEventSerializer{
		Addr: newIPPortFamilySerializer(&e.Accept.Addr,
			model.AddressFamily(e.Accept.AddrFamily).String()),
		Hostnames: e.FieldHandlers.ResolveAcceptHostnames(e, &e.Accept),
	}
	return aes
}

func newBindEventSerializer(e *model.Event) *BindEventSerializer {
	bes := &BindEventSerializer{
		Addr: newIPPortFamilySerializer(&e.Bind.Addr,
			model.AddressFamily(e.Bind.AddrFamily).String()),
		Protocol: model.L4Protocol(e.Connect.Protocol).String(),
	}
	return bes
}

func newConnectEventSerializer(e *model.Event) *ConnectEventSerializer {
	ces := &ConnectEventSerializer{
		Addr: newIPPortFamilySerializer(&e.Connect.Addr,
			model.AddressFamily(e.Connect.AddrFamily).String()),
		Protocol:  model.L4Protocol(e.Connect.Protocol).String(),
		Hostnames: e.FieldHandlers.ResolveConnectHostnames(e, &e.Connect),
	}
	return ces
}

func newMountEventSerializer(e *model.Event) *MountEventSerializer {
	fh := e.FieldHandlers

	mountPointPath := fh.ResolveMountPointPath(e, &e.Mount)
	mountSourcePath := fh.ResolveMountSourcePath(e, &e.Mount)

	mountSerializer := &MountEventSerializer{
		MountPoint: &FileSerializer{
			Path:    mountPointPath,
			MountID: createNumPointer(e.Mount.ParentPathKey.MountID),
			Inode:   createNumPointer(e.Mount.ParentPathKey.Inode),
		},
		Root: &FileSerializer{
			Path:    fh.ResolveMountRootPath(e, &e.Mount),
			MountID: createNumPointer(e.Mount.RootPathKey.MountID),
			Inode:   createNumPointer(e.Mount.RootPathKey.Inode),
		},
		MountID:         e.Mount.MountID,
		ParentMountID:   e.Mount.ParentPathKey.MountID,
		BindSrcMountID:  e.Mount.BindSrcMountID,
		Device:          e.Mount.Device,
		FSType:          e.Mount.GetFSType(),
		MountPointPath:  mountPointPath,
		MountSourcePath: mountSourcePath,
		Detached:        e.Mount.Detached,
		Visible:         e.Mount.Visible,
		Flags:           model.MountFlagsStrings(e.Mount.MountFlags),
	}

	// potential errors retrieved from ResolveMountPointPath, ResolveMountRootPath and ResolveMountSourcePath
	if e.Mount.MountPointPathResolutionError != nil {
		mountSerializer.MountPointPathResolutionError = e.Mount.MountPointPathResolutionError.Error()
	}
	if e.Mount.MountRootPathResolutionError != nil {
		mountSerializer.Root.PathResolutionError = e.Mount.MountRootPathResolutionError.Error()
	}
	if e.Mount.MountSourcePathResolutionError != nil {
		mountSerializer.MountSourcePathResolutionError = e.Mount.MountSourcePathResolutionError.Error()
	}

	return mountSerializer
}

func newNetworkDeviceSerializer(deviceCtx *model.NetworkDeviceContext, e *model.Event) *NetworkDeviceSerializer {
	return &NetworkDeviceSerializer{
		NetNS:   deviceCtx.NetNS,
		IfIndex: deviceCtx.IfIndex,
		IfName:  e.FieldHandlers.ResolveNetworkDeviceIfName(e, deviceCtx),
	}
}

func newRawPacketEventSerializer(rp *model.RawPacketEvent, e *model.Event) *RawPacketSerializer {
	rps := &RawPacketSerializer{
		NetworkContextSerializer: newNetworkContextSerializer(e, &rp.NetworkContext),
		TLSContext: &TLSContextSerializer{
			Version: model.TLSVersion(rp.TLSContext.Version).String(),
		},
	}

	if e.GetEventType() == model.RawPacketActionEventType {
		rps.Dropped = new(bool)
		*rps.Dropped = true
	}

	packet := gopacket.NewPacket(rp.Data, layers.LayerTypeEthernet, gopacket.DecodeOptions{NoCopy: true, Lazy: true, DecodeStreamsAsDatagrams: true})

	for _, layer := range packet.Layers() {
		rps.Layers = append(rps.Layers, &LayerSerializer{Type: layer.LayerType().String(), Layer: layer})
	}

	return rps
}

func newNetworkStatsSerializer(networkStats *model.NetworkStats, _ *model.Event) *NetworkStatsSerializer {
	return &NetworkStatsSerializer{
		DataSize:    networkStats.DataSize,
		PacketCount: networkStats.PacketCount,
	}
}

func newFlowSerializer(flow *model.Flow, e *model.Event) *FlowSerializer {
	return &FlowSerializer{
		L3Protocol:  model.L3Protocol(flow.L3Protocol).String(),
		L4Protocol:  model.L4Protocol(flow.L4Protocol).String(),
		Source:      newIPPortSerializer(&flow.Source),
		Destination: newIPPortSerializer(&flow.Destination),
		Ingress:     newNetworkStatsSerializer(&flow.Ingress, e),
		Egress:      newNetworkStatsSerializer(&flow.Egress, e),
	}
}

func newNetworkFlowMonitorSerializer(nm *model.NetworkFlowMonitorEvent, e *model.Event) *NetworkFlowMonitorSerializer {
	s := &NetworkFlowMonitorSerializer{
		Device: newNetworkDeviceSerializer(&nm.Device, e),
	}

	for _, flow := range nm.Flows {
		s.Flows = append(s.Flows, newFlowSerializer(&flow, e))
	}

	return s
}

func newSysCtlEventSerializer(sce *model.SysCtlEvent, _ *model.Event) *SysCtlEventSerializer {
	snapshot := sysctl.NewSnapshot()
	relPath := path.Join("sys", sce.Name)
	snapshot.InsertSnapshotEntry(snapshot.Proc, relPath, sce.Value)

	return &SysCtlEventSerializer{
		Proc:              snapshot.Proc,
		Action:            model.SysCtlAction(sce.Action).String(),
		FilePosition:      sce.FilePosition,
		Name:              sce.Name,
		NameTruncated:     sce.NameTruncated,
		Value:             sce.Value,
		ValueTruncated:    sce.ValueTruncated,
		OldValue:          sce.OldValue,
		OldValueTruncated: sce.OldValueTruncated,
	}
}

func serializeOutcome(retval int64) string {
	switch {
	case retval < 0:
		if syscall.Errno(-retval) == syscall.EACCES || syscall.Errno(-retval) == syscall.EPERM {
			return "Refused"
		}
		return "Error"
	default:
		return "Success"
	}
}

func newProcessContextSerializer(pc *model.ProcessContext, e *model.Event, rule *rules.Rule, scrubber *utils.Scrubber) *ProcessContextSerializer {
	if pc == nil || pc.Pid == 0 || e == nil {
		return nil
	}

	ps := ProcessContextSerializer{
		ProcessSerializer: newProcessSerializer(&pc.Process, e),
	}

	ps.Variables = newVariablesContext(e, rule, "process.", scrubber)

	// add the syscalls from the event only for the top level parent
	if e.GetEventType() == model.SyscallsEventType {
		ps.Syscalls = newSyscallsEventSerializer(e.Syscalls.Syscalls)
		ps.BlockedSyscalls = newBlockedSyscallsEventSerializer(&e.Syscalls)
	}

	ctx := eval.NewContext(e)

	it := &model.ProcessAncestorsIterator{Root: e.ProcessContext.Ancestor}
	ptr := it.Front(ctx)

	var ancestor *model.ProcessCacheEntry
	var prev *ProcessSerializer

	first := true

	originalPCE := e.ProcessCacheEntry

	for ptr != nil {
		pce := (*model.ProcessCacheEntry)(ptr)
		savedErr := e.Error
		s := newProcessSerializer(&pce.Process, e)
		if !first && &pce.Process != pc.Parent {
			e.Error = savedErr
		}

		// evaluate variables scoped to this ancestor
		e.ProcessCacheEntry = pce
		s.Variables = newVariablesContext(e, rule, "process.", scrubber)
		e.ProcessCacheEntry = originalPCE

		ps.Ancestors = append(ps.Ancestors, s)

		if first {
			ps.Parent = s
		}
		first = false

		// dedup args/envs
		if ancestor != nil && ancestor.ArgsEntry != nil && ancestor.ArgsEntry == pce.ArgsEntry {
			prev.Args, prev.ArgsTruncated = prev.Args[0:0], false
			prev.Envs, prev.EnvsTruncated = prev.Envs[0:0], false
			prev.Argv0 = ""
		}
		ancestor = pce
		prev = s

		ptr = it.Next(ctx)
	}

	// shrink the middle of the ancestors list if it is too long
	if len(ps.Ancestors) > processTreeMaxDepth {
		subLen := processTreeMaxDepth / 2
		// we add one extra element to the leaf slice in case processTreeMaxDepth is an odd number
		// this is to make sure the length of the resulting slice matches the value of processTreeMaxDepth
		extraElem := processTreeMaxDepth % 2
		ps.Ancestors = append(ps.Ancestors[0:subLen+extraElem], ps.Ancestors[len(ps.Ancestors)-subLen:]...)
		ps.TruncatedAncestors = true
	}

	return &ps
}

// TraceSerializer serializes a span context to JSON
// easyjson:json
type TraceSerializer struct {
	// Span ID used for APM correlation
	SpanID string `json:"span_id,omitempty"`
	// Trace ID used for APM correlation
	TraceID string `json:"trace_id,omitempty"`
	// Custom OTel thread-local attributes from the span context
	Attributes map[string]string `json:"attributes,omitempty"`
}

// newTraceSerializer builds a TraceSerializer from the event's span context,
// falling back to the closest process in the lineage that carries tracer data.
// It returns nil when no span context is available so that the "dd" and "trace"
// JSON keys (both omitempty pointers) are omitted entirely rather than emitted
// as empty objects.
func newTraceSerializer(e *model.Event) *TraceSerializer {
	// this is the point where the lazily-filled parts of the span context are
	// actually needed, and thus resolved
	sc := e.FieldHandlers.ResolveSpanContext(e)
	if sc.SpanID != 0 && (sc.TraceID.Hi != 0 || sc.TraceID.Lo != 0) {
		return &TraceSerializer{
			SpanID:     strconv.FormatUint(sc.SpanID, 10),
			TraceID:    sc.TraceID.HexString(),
			Attributes: sc.Attributes,
		}
	}

	for pc := e.ProcessContext; pc != nil; {
		if pc.Tracer.Trace.SpanID != 0 && (pc.Tracer.Trace.TraceID.Hi != 0 || pc.Tracer.Trace.TraceID.Lo != 0) {
			return &TraceSerializer{
				SpanID:     strconv.FormatUint(pc.Tracer.Trace.SpanID, 10),
				TraceID:    pc.Tracer.Trace.TraceID.HexString(),
				Attributes: pc.Tracer.Trace.Attributes,
			}
		}

		if pc.Ancestor == nil {
			break
		}
		pc = &pc.Ancestor.ProcessContext
	}

	return nil
}

//nolint:unused
func newNetworkContextSerializer(e *model.Event, networkCtx *model.NetworkContext) *NetworkContextSerializer {
	return &NetworkContextSerializer{
		Device:           newNetworkDeviceSerializer(&networkCtx.Device, e),
		L3Protocol:       model.L3Protocol(networkCtx.L3Protocol).String(),
		L4Protocol:       model.L4Protocol(networkCtx.L4Protocol).String(),
		Source:           newIPPortSerializer(&networkCtx.Source),
		Destination:      newIPPortSerializer(&networkCtx.Destination),
		Size:             networkCtx.Size,
		NetworkDirection: model.NetworkDirection(networkCtx.NetworkDirection).String(),
		Type:             model.NetworkProtocolType(networkCtx.Type).String(),
	}
}

func newSecurityProfileContextSerializer(event *model.Event, e *model.SecurityProfileContext) *SecurityProfileContextSerializer {
	tags := make([]string, len(e.Tags))
	copy(tags, e.Tags)
	return &SecurityProfileContextSerializer{
		Name:               e.Name,
		Version:            e.Version,
		Tags:               tags,
		EventInProfile:     event.IsInProfile(),
		EventTypeState:     e.EventTypeState.String(),
		ProfileAlreadySent: e.ProfileAlreadySent,
	}
}

func newSetSockOptEventSerializer(e *model.Event) *SetSockOptEventSerializer {
	SetSockOptEventSerializer := SetSockOptEventSerializer{
		SocketType:         model.SocketType(e.SetSockOpt.SocketType).String(),
		SocketProtocol:     model.SocketProtocol(e.SetSockOpt.SocketProtocol).String(),
		SocketFamily:       model.SocketFamily(e.SetSockOpt.SocketFamily).String(),
		Level:              model.SetSockOptLevel(e.SetSockOpt.Level).String(),
		IsFilterTruncated:  e.SetSockOpt.IsFilterTruncated,
		FilterLen:          e.SetSockOpt.FilterLen,
		FilterInstructions: e.FieldHandlers.ResolveSetSockOptFilterInstructions(e, &e.SetSockOpt),
		FilterHash:         e.FieldHandlers.ResolveSetSockOptFilterHash(e, &e.SetSockOpt),
	}
	switch e.SetSockOpt.Level {
	case syscall.SOL_SOCKET:
		SetSockOptEventSerializer.OptName = model.SetSockOptOptNameSolSocket(e.SetSockOpt.OptName).String()
	case syscall.SOL_TCP:
		SetSockOptEventSerializer.OptName = model.SetSockOptOptNameTCP(e.SetSockOpt.OptName).String()
	case syscall.SOL_IP:
		SetSockOptEventSerializer.OptName = model.SetSockOptOptNameIP(e.SetSockOpt.OptName).String()
	case syscall.SOL_IPV6:
		SetSockOptEventSerializer.OptName = model.SetSockOptOptNameIPv6(e.SetSockOpt.OptName).String()
	default:
		SetSockOptEventSerializer.OptName = strconv.FormatUint(uint64(e.SetSockOpt.OptName), 10)
	}
	return &SetSockOptEventSerializer
}

func newPrCtlEventSerializer(e *model.Event) *PrCtlEventSerializer {
	return &PrCtlEventSerializer{
		Option:          model.PrCtlOption(e.PrCtl.Option).String(),
		NewName:         e.PrCtl.NewName,
		IsNameTruncated: e.PrCtl.IsNameTruncated,
	}
}

func newSetrlimitEventSerializer(e *model.Event) *SetrlimitEventSerializer {
	fakeTargetEvent := &model.Event{
		BaseEvent: model.BaseEvent{
			FieldHandlers:  e.FieldHandlers,
			ProcessContext: e.Setrlimit.Target,
		},
	}

	return &SetrlimitEventSerializer{
		Resource: model.RlimitResource(e.Setrlimit.Resource).String(),
		Current:  e.Setrlimit.RlimCur,
		Max:      e.Setrlimit.RlimMax,
		Target:   newProcessContextSerializer(e.Setrlimit.Target, fakeTargetEvent, nil, nil),
	}
}

func newUnshareEventSerializer(e *model.Event) *UnshareEventSerializer {
	return &UnshareEventSerializer{
		Flags: model.CloneFlags(e.Unshare.Flags).StringArray(),
	}
}

func newSetNSEventSerializer(e *model.Event) *SetNSEventSerializer {
	previous := NamespaceIDsSerializer(e.SetNS.Previous)
	return &SetNSEventSerializer{
		NSType:                 model.CloneFlags(e.SetNS.NSType).StringArray(),
		NamespaceIDsSerializer: NamespaceIDsSerializer(e.SetNS.NamespaceIDs),
		Previous:               &previous,
		MntNSHost:              e.SetNS.MntNSHost,
		MntNSOutsideBase:       e.SetNS.MntNSOutsideBase,
	}
}

func newSocketEventSerializer(e *model.Event) *SocketEventSerializer {
	return &SocketEventSerializer{
		Domain:   model.SocketDomain(e.Socket.Domain).String(),
		Type:     model.SocketType(e.Socket.Type).String(),
		Protocol: model.SocketProtocol(e.Socket.Protocol).String(),
	}
}

func newCGroupWriteEventSerializer(e *model.Event) *CGroupWriteEventSerializer {
	return &CGroupWriteEventSerializer{
		File: newFileSerializer(&e.CgroupWrite.File, e, 0, nil),
		Pid:  e.CgroupWrite.Pid,
	}
}

// ToJSON returns json
func (e *EventSerializer) ToJSON() ([]byte, error) {
	return utils.MarshalEasyJSON(e)
}

// MarshalJSON returns json
func (e *EventSerializer) MarshalJSON() ([]byte, error) {
	return utils.MarshalEasyJSON(e)
}

// MarshalEvent marshal the event
func MarshalEvent(event *model.Event, rule *rules.Rule, scrubber *utils.Scrubber) ([]byte, error) {
	s := NewEventSerializer(event, rule, scrubber)
	return utils.MarshalEasyJSON(s)
}

// MarshalCustomEvent marshal the custom event
func MarshalCustomEvent(event *events.CustomEvent) ([]byte, error) {
	return event.MarshalJSON()
}

// NewEventSerializer creates a new event serializer based on the event type
func NewEventSerializer(event *model.Event, rule *rules.Rule, scrubber *utils.Scrubber) *EventSerializer {
	// One trace serializer powers two top-level JSON keys: "dd" (consumed
	// by the Datadog intake, not visible to users) and "trace" (user-
	// facing). Sharing the pointer guarantees both views stay in lock step
	// with no risk of divergence.
	spanCtx := newTraceSerializer(event)
	s := &EventSerializer{
		BaseEventSerializer:   NewBaseEventSerializer(event, rule, scrubber),
		UserContextSerializer: newUserContextSerializer(event),
		DD:                    spanCtx,
		Trace:                 spanCtx,
	}
	s.Async = event.FieldHandlers.ResolveAsync(event)
	s.Signature = event.FieldHandlers.ResolveSignature(event)

	if !event.NetworkContext.IsZero() {
		s.NetworkContextSerializer = newNetworkContextSerializer(event, &event.NetworkContext)
	}

	if event.SecurityProfileContext.Name != "" {
		s.SecurityProfileContextSerializer = newSecurityProfileContextSerializer(event, &event.SecurityProfileContext)
	}

	if event.ProcessContext.ContainerContext.ContainerID != "" || event.ProcessContext.ContainerContext.PodUID != "" {
		s.ContainerContextSerializer = &ContainerContextSerializer{
			ID:        string(event.ProcessContext.ContainerContext.ContainerID),
			PodUID:    event.ProcessContext.ContainerContext.PodUID,
			ECSTaskID: event.ProcessContext.ContainerContext.ECSTaskID,
			Source:    event.ProcessContext.ContainerContext.ContainerSource.String(),
			CreatedAt: utils.NewEasyjsonTimeIfNotZero(time.Unix(0, int64(event.ProcessContext.ContainerContext.CreatedAt))),
			Variables: newVariablesContext(event, rule, "container.", scrubber),
		}
	}

	if !event.ProcessContext.CGroup.IsNull() {
		s.CGroupContextSerializer = &CGroupContextSerializer{
			ID:        string(event.ProcessContext.CGroup.CGroupID),
			Source:    event.ProcessContext.CGroup.CGroupSource.String(),
			CreatedAt: utils.NewEasyjsonTimeIfNotZero(event.ProcessContext.CGroup.UnixCreatedAt()),
			Variables: newVariablesContext(event, rule, "cgroup.", scrubber),
		}
	}

	eventType := model.EventType(event.Type)

	switch eventType {
	case model.FileChmodEventType:
		s.FileEventSerializer = &FileEventSerializer{
			FileSerializer: *newFileSerializer(&event.Chmod.File, event, 0, nil),
			Destination: &FileSerializer{
				Mode: createNumPointer(event.Chmod.Mode),
			},
		}
		s.EventContextSerializer.Outcome = serializeOutcome(event.Chmod.Retval)
		s.SyscallContextSerializer = newSyscallContextSerializer(&event.Chmod.SyscallContext, event, func(ctx *SyscallContextSerializer, args *SyscallArgsSerializer) {
			ctx.Chmod = args
		})
	case model.FileChownEventType:
		s.FileEventSerializer = &FileEventSerializer{
			FileSerializer: *newFileSerializer(&event.Chown.File, event, 0, nil),
			Destination: &FileSerializer{
				UID: event.Chown.UID,
				GID: event.Chown.GID,
			},
		}
		s.EventContextSerializer.Outcome = serializeOutcome(event.Chown.Retval)
		s.SyscallContextSerializer = newSyscallContextSerializer(&event.Chown.SyscallContext, event, func(ctx *SyscallContextSerializer, args *SyscallArgsSerializer) {
			ctx.Chown = args
		})
	case model.FileLinkEventType:
		// use the source inode as the target one is a fake inode
		s.FileEventSerializer = &FileEventSerializer{
			FileSerializer: *newFileSerializer(&event.Link.Source, event, 0, nil),
			Destination:    newFileSerializer(&event.Link.Target, event, event.Link.Source.Inode, nil),
		}
		s.EventContextSerializer.Outcome = serializeOutcome(event.Link.Retval)
		s.SyscallContextSerializer = newSyscallContextSerializer(&event.Link.SyscallContext, event, func(ctx *SyscallContextSerializer, args *SyscallArgsSerializer) {
			ctx.Link = args
		})
	case model.FileOpenEventType:
		s.FileEventSerializer = &FileEventSerializer{
			FileSerializer: *newFileSerializer(&event.Open.File, event, 0, nil),
		}

		if event.Open.Flags&syscall.O_CREAT > 0 {
			s.FileEventSerializer.Destination = &FileSerializer{
				Mode: createNumPointer(event.Open.Mode),
			}
		}

		s.FileSerializer.Flags = model.OpenFlags(event.Open.Flags).StringArray()
		s.EventContextSerializer.Outcome = serializeOutcome(event.Open.Retval)
		s.SyscallContextSerializer = newSyscallContextSerializer(&event.Open.SyscallContext, event, func(ctx *SyscallContextSerializer, args *SyscallArgsSerializer) {
			ctx.Open = args
		})
	case model.FileMkdirEventType:
		s.FileEventSerializer = &FileEventSerializer{
			FileSerializer: *newFileSerializer(&event.Mkdir.File, event, 0, nil),
			Destination: &FileSerializer{
				Mode: createNumPointer(event.Mkdir.Mode),
			},
		}
		s.EventContextSerializer.Outcome = serializeOutcome(event.Mkdir.Retval)
		s.SyscallContextSerializer = newSyscallContextSerializer(&event.Mkdir.SyscallContext, event, func(ctx *SyscallContextSerializer, args *SyscallArgsSerializer) {
			ctx.Mkdir = args
		})

	case model.FileRmdirEventType:
		s.FileEventSerializer = &FileEventSerializer{
			FileSerializer: *newFileSerializer(&event.Rmdir.File, event, 0, nil),
		}
		s.EventContextSerializer.Outcome = serializeOutcome(event.Rmdir.Retval)
		s.SyscallContextSerializer = newSyscallContextSerializer(&event.Rmdir.SyscallContext, event, func(ctx *SyscallContextSerializer, args *SyscallArgsSerializer) {
			ctx.Rmdir = args
		})
	case model.FileChdirEventType:
		s.FileEventSerializer = &FileEventSerializer{
			FileSerializer: *newFileSerializer(&event.Chdir.File, event, 0, nil),
		}
		s.EventContextSerializer.Outcome = serializeOutcome(event.Chdir.Retval)
		s.SyscallContextSerializer = newSyscallContextSerializer(&event.Chdir.SyscallContext, event, func(ctx *SyscallContextSerializer, args *SyscallArgsSerializer) {
			ctx.Chdir = args
		})
	case model.FileUnlinkEventType:
		s.FileEventSerializer = &FileEventSerializer{
			FileSerializer: *newFileSerializer(&event.Unlink.File, event, 0, nil),
		}
		s.FileSerializer.Flags = model.UnlinkFlags(event.Unlink.Flags).StringArray()
		s.EventContextSerializer.Outcome = serializeOutcome(event.Unlink.Retval)
		s.SyscallContextSerializer = newSyscallContextSerializer(&event.Unlink.SyscallContext, event, func(ctx *SyscallContextSerializer, args *SyscallArgsSerializer) {
			ctx.Unlink = args
		})
	case model.FileRenameEventType:
		// use the new inode as the old one is a fake inode
		s.FileEventSerializer = &FileEventSerializer{
			FileSerializer: *newFileSerializer(&event.Rename.Old, event, event.Rename.New.Inode, nil),
			Destination:    newFileSerializer(&event.Rename.New, event, 0, nil),
		}
		s.EventContextSerializer.Outcome = serializeOutcome(event.Rename.Retval)
		s.SyscallContextSerializer = newSyscallContextSerializer(&event.Rename.SyscallContext, event, func(ctx *SyscallContextSerializer, args *SyscallArgsSerializer) {
			ctx.Rename = args
		})
	case model.FileRemoveXAttrEventType:
		s.FileEventSerializer = &FileEventSerializer{
			FileSerializer: *newFileSerializer(&event.RemoveXAttr.File, event, 0, nil),
			Destination: &FileSerializer{
				XAttrName:      event.FieldHandlers.ResolveXAttrName(event, &event.RemoveXAttr),
				XAttrNamespace: event.FieldHandlers.ResolveXAttrNamespace(event, &event.RemoveXAttr),
			},
		}
		s.EventContextSerializer.Outcome = serializeOutcome(event.RemoveXAttr.Retval)
	case model.FileSetXAttrEventType:
		s.FileEventSerializer = &FileEventSerializer{
			FileSerializer: *newFileSerializer(&event.SetXAttr.File, event, 0, nil),
			Destination: &FileSerializer{
				XAttrName:      event.FieldHandlers.ResolveXAttrName(event, &event.SetXAttr),
				XAttrNamespace: event.FieldHandlers.ResolveXAttrNamespace(event, &event.SetXAttr),
			},
		}
		s.EventContextSerializer.Outcome = serializeOutcome(event.SetXAttr.Retval)
	case model.FileUtimesEventType:
		s.FileEventSerializer = &FileEventSerializer{
			FileSerializer: *newFileSerializer(&event.Utimes.File, event, 0, nil),
			Destination: &FileSerializer{
				Atime: utils.NewEasyjsonTimeIfNotZero(event.Utimes.Atime),
				Mtime: utils.NewEasyjsonTimeIfNotZero(event.Utimes.Mtime),
			},
		}
		s.EventContextSerializer.Outcome = serializeOutcome(event.Utimes.Retval)
		s.SyscallContextSerializer = newSyscallContextSerializer(&event.Utimes.SyscallContext, event, func(ctx *SyscallContextSerializer, args *SyscallArgsSerializer) {
			ctx.Utimes = args
		})
	case model.FileMountEventType, model.PivotRootEventType:
		s.MountEventSerializer = newMountEventSerializer(event)
		s.EventContextSerializer.Outcome = serializeOutcome(event.Mount.Retval)
		s.SyscallContextSerializer = newSyscallContextSerializer(&event.Mount.SyscallContext, event, func(ctx *SyscallContextSerializer, args *SyscallArgsSerializer) {
			ctx.Mount = args
		})
	case model.FileUmountEventType:
		s.FileEventSerializer = &FileEventSerializer{
			NewMountID: event.Umount.MountID,
		}
		s.EventContextSerializer.Outcome = serializeOutcome(event.Umount.Retval)
	case model.SetuidEventType:
		s.ProcessContextSerializer.Credentials.Destination = &SetuidSerializer{
			UID:    int(event.SetUID.UID),
			User:   event.FieldHandlers.ResolveSetuidUser(event, &event.SetUID),
			EUID:   int(event.SetUID.EUID),
			EUser:  event.FieldHandlers.ResolveSetuidEUser(event, &event.SetUID),
			FSUID:  int(event.SetUID.FSUID),
			FSUser: event.FieldHandlers.ResolveSetuidFSUser(event, &event.SetUID),
		}
		s.EventContextSerializer.Outcome = serializeOutcome(0)
	case model.SetgidEventType:
		s.ProcessContextSerializer.Credentials.Destination = &SetgidSerializer{
			GID:     int(event.SetGID.GID),
			Group:   event.FieldHandlers.ResolveSetgidGroup(event, &event.SetGID),
			EGID:    int(event.SetGID.EGID),
			EGroup:  event.FieldHandlers.ResolveSetgidEGroup(event, &event.SetGID),
			FSGID:   int(event.SetGID.FSGID),
			FSGroup: event.FieldHandlers.ResolveSetgidFSGroup(event, &event.SetGID),
		}
		s.EventContextSerializer.Outcome = serializeOutcome(0)
	case model.CapsetEventType:
		s.ProcessContextSerializer.Credentials.Destination = &CapsetSerializer{
			CapEffective: model.KernelCapability(event.Capset.CapEffective).StringArray(),
			CapPermitted: model.KernelCapability(event.Capset.CapPermitted).StringArray(),
		}
		s.EventContextSerializer.Outcome = serializeOutcome(0)
	case model.ForkEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(0)
	case model.SELinuxEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(0)
		s.FileEventSerializer = &FileEventSerializer{
			FileSerializer: *newFileSerializer(&event.SELinux.File, event, 0, nil),
		}
		s.SELinuxEventSerializer = newSELinuxSerializer(event)
	case model.BPFEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(0)
		s.BPFEventSerializer = newBPFEventSerializer(event)
	case model.MMapEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(event.MMap.Retval)
		if event.MMap.Flags&unix.MAP_ANONYMOUS == 0 {
			s.FileEventSerializer = &FileEventSerializer{
				FileSerializer: *newFileSerializer(&event.MMap.File, event, 0, nil),
			}
		}
		s.MMapEventSerializer = newMMapEventSerializer(event)
	case model.MProtectEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(event.MProtect.Retval)
		s.MProtectEventSerializer = newMProtectEventSerializer(event)
	case model.PTraceEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(event.PTrace.Retval)
		s.PTraceEventSerializer = newPTraceEventSerializer(event)
	case model.LoadModuleEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(event.LoadModule.Retval)
		if !event.LoadModule.LoadedFromMemory {
			s.FileEventSerializer = &FileEventSerializer{
				FileSerializer: *newFileSerializer(&event.LoadModule.File, event, 0, nil),
			}
		}
		s.ModuleEventSerializer = newLoadModuleEventSerializer(event)
	case model.UnloadModuleEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(event.UnloadModule.Retval)
		s.ModuleEventSerializer = newUnloadModuleEventSerializer(event)
	case model.SignalEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(event.Signal.Retval)
		s.SignalEventSerializer = newSignalEventSerializer(event)
	case model.SpliceEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(event.Splice.Retval)
		s.SpliceEventSerializer = newSpliceEventSerializer(event)
		if event.Splice.File.Inode != 0 {
			s.FileEventSerializer = &FileEventSerializer{
				FileSerializer: *newFileSerializer(&event.Splice.File, event, 0, nil),
			}
		}
	case model.AcceptEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(event.Accept.Retval)
		s.AcceptEventSerializer = newAcceptEventSerializer(event)
	case model.BindEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(event.Bind.Retval)
		s.BindEventSerializer = newBindEventSerializer(event)
	case model.ConnectEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(event.Connect.Retval)
		s.ConnectEventSerializer = newConnectEventSerializer(event)
	case model.SyscallsEventType:
		s.SyscallsEventSerializer = newSyscallsEventSerializer(event.Syscalls.Syscalls)
		s.BlockedSyscalls = newBlockedSyscallsEventSerializer(&event.Syscalls)
	case model.DNSEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(0)
		s.DNSEventSerializer = newDNSEventSerializer(&event.DNS)
	case model.IMDSEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(0)
		s.IMDSEventSerializer = newIMDSEventSerializer(&event.IMDS)
	case model.ExecEventType:
		// only calling the first one, it will resolve all metadata fields
		event.FieldHandlers.ResolveFileMetadataSize(event, &event.Exec.FileMetadata)

		s.FileEventSerializer = &FileEventSerializer{
			FileSerializer: *newFileSerializer(&event.ProcessContext.Process.FileEvent, event, 0, &event.Exec.FileMetadata),
		}
		s.FileEventSerializer.Capabilities = newFileCapabilitiesSerializer(&event.ProcessContext.Process.FileCapabilities)
		s.EventContextSerializer.Outcome = serializeOutcome(0)
		s.SyscallContextSerializer = newSyscallContextSerializer(&event.Exec.SyscallContext, event, func(ctx *SyscallContextSerializer, args *SyscallArgsSerializer) {
			ctx.Exec = args
		})
	case model.RawPacketFilterEventType, model.RawPacketActionEventType:
		s.RawPacketSerializer = newRawPacketEventSerializer(&event.RawPacket, event)
	case model.NetworkFlowMonitorEventType:
		s.NetworkFlowMonitorSerializer = newNetworkFlowMonitorSerializer(&event.NetworkFlowMonitor, event)
	case model.SysCtlEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(0)
		s.SysCtlEventSerializer = newSysCtlEventSerializer(&event.SysCtl, event)
	case model.SetSockOptEventType:
		s.SetSockOptEventSerializer = newSetSockOptEventSerializer(event)
	case model.CgroupWriteEventType:
		s.CGroupWriteEventSerializer = newCGroupWriteEventSerializer(event)
	case model.CapabilitiesEventType:
		s.CapabilitiesEventSerializer = newCapabilitiesEventSerializer(event, &event.CapabilitiesUsage)
	case model.PrCtlEventType:
		s.PrCtlEventSerializer = newPrCtlEventSerializer(event)
	case model.SetrlimitEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(event.Setrlimit.Retval)
		s.SetrlimitEventSerializer = newSetrlimitEventSerializer(event)
	case model.SetNSEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(event.SetNS.Retval)
		s.SetNSEventSerializer = newSetNSEventSerializer(event)
	case model.SocketEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(event.Socket.Retval)
		s.SocketEventSerializer = newSocketEventSerializer(event)
	case model.UnshareEventType:
		s.EventContextSerializer.Outcome = serializeOutcome(event.Unshare.Retval)
		s.UnshareEventSerializer = newUnshareEventSerializer(event)
	}

	return s
}
