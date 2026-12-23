// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package constantfetch

// Struct sizes
const (
	SizeOfInode      = "sizeof_inode"
	SizeOfUPID       = "sizeof_upid"
	SizeOfPipeBuffer = "sizeof_pipe_buffer"
)

// Offset names in the format "OffsetName[Struct Name]Struct[Field Name]"
const (
	OffsetNameSuperBlockStructSFlags    = "sb_flags_offset"
	OffsetNameSuperBlockStructSMagic    = "sb_magic_offset"
	OffsetNameSignalStructLive          = "signal_live_offset"
	OffsetNameSignalStructGroupExitCode = "signal_group_exit_code_offset"
	OffsetNameSignalStructFlags         = "signal_flags_offset"
	OffsetNameSignalStructStructTTY     = "tty_offset"
	OffsetNameTTYStructStructName       = "tty_name_offset"
	OffsetNameCredStructUID             = "creds_uid_offset"
	OffsetNameCredStructCapInheritable  = "creds_cap_inheritable_offset"
	OffsetNameLinuxBinprmP              = "linux_binprm_p_offset"
	OffsetNameLinuxBinprmArgc           = "linux_binprm_argc_offset"
	OffsetNameLinuxBinprmEnvc           = "linux_binprm_envc_offset"
	OffsetNameVMAreaStructFlags         = "vm_area_struct_flags_offset"
	OffsetNameVMAreaStructVMStart       = "vm_area_struct_vm_start_offset"
	OffsetNameVMAreaStructVMEnd         = "vm_area_struct_vm_end_offset"
	OffsetNameKernelCloneArgsExitSignal = "kernel_clone_args_exit_signal_offset"
	OffsetNameFileFinode                = "file_f_inode_offset"
	OffsetNameFileFpath                 = "file_f_path_offset"
	OffsetNameDentryDSb                 = "dentry_d_sb_offset"
	OffsetNameMountMntID                = "mount_id_offset"
	OffsetNameMountMntIDUnique          = "mount_id_unique_offset"
	OffsetNameMountMntNs                = "mount_ns_offset"
	OffsetNameMountParent               = "mount_parent_offset"
	OffsetNameMountMountpoint           = "mount_mountpoint_offset"
	OffsetNameMntNamespaceNs            = "mnt_namespace_ns"
	OffsetNameNsCommonInum              = "ns_common_inum_offset"
	OffsetNameSbDev                     = "sb_dev_offset"
	OffsetNameDentryDInode              = "dentry_d_inode_offset"
	OffsetNamePathDentry                = "path_dentry_offset"
	OffsetNameInodeSuperblock           = "inode_sb_offset"
	OffsetNamePathMnt                   = "path_mnt_offset"
	OffsetNameMountMntMountpoint        = "mount_mnt_mountpoint_offset"
	OffsetNameMountpointDentry          = "mountpoint_dentry_offset"
	OffsetNameVfsmountMntFlags          = "vfsmount_mnt_flags_offset"
	OffsetNameVfsmountMntRoot           = "vfsmount_mnt_root_offset"
	OffsetNameVfsmountMntSb             = "vfsmount_mnt_sb_offset"
	OffsetNameSuperblockSType           = "super_block_s_type_offset"
	OffsetNameDentryDName               = "dentry_d_name_offset"
	OffsetNameQstrName                  = "qstr_name_offset"
	OffsetNameQstrLen                   = "qstr_len_offset"
	OffsetNameDentryDParent             = "dentry_d_parent_offset"

	// inode
	OffsetInodeIno   = "inode_ino_offset"
	OffsetInodeNlink = "inode_nlink_offset"
	OffsetInodeMode  = "inode_mode_offset"
	OffsetInodeUID   = "inode_uid_offset"
	OffsetInodeGid   = "inode_gid_offset"
	OffsetInodeMtime = "inode_mtime_offset"
	OffsetInodeCtime = "inode_ctime_offset"

	// inode times
	OffsetNameInodeCtimeSec  = "inode_ctime_sec_offset"
	OffsetNameInodeCtimeNsec = "inode_ctime_nsec_offset"
	OffsetNameInodeMtimeSec  = "inode_mtime_sec_offset"
	OffsetNameInodeMtimeNsec = "inode_mtime_nsec_offset"

	// rename
	OffsetNameRenameStructOldDentry = "vfs_rename_src_dentry_offset"
	OffsetNameRenameStructNewDentry = "vfs_rename_target_dentry_offset"

	// tracepoints
	OffsetNameSchedProcessForkParentPid = "sched_process_fork_parent_pid_offset"
	OffsetNameSchedProcessForkChildPid  = "sched_process_fork_child_pid_offset"

	// bpf offsets
	OffsetNameBPFMapStructID                  = "bpf_map_id_offset"
	OffsetNameBPFMapStructName                = "bpf_map_name_offset"
	OffsetNameBPFMapStructMapType             = "bpf_map_type_offset"
	OffsetNameBPFProgStructAux                = "bpf_prog_aux_offset"
	OffsetNameBPFProgStructTag                = "bpf_prog_tag_offset"
	OffsetNameBPFProgStructType               = "bpf_prog_type_offset"
	OffsetNameBPFProgStructExpectedAttachType = "bpf_prog_attach_type_offset"
	OffsetNameBPFProgAuxStructID              = "bpf_prog_aux_id_offset"
	OffsetNameBPFProgAuxStructName            = "bpf_prog_aux_name_offset"

	// namespace nr offsets
	OffsetNamePIDStructLevel       = "pid_level_offset"
	OffsetNamePIDStructNumbers     = "pid_numbers_offset"
	OffsetNameDentryStructDSB      = "dentry_sb_offset"
	OffsetNameTaskStructPID        = "task_struct_pid_offset"      // kernels >= 4.19
	OffsetNameTaskStructPIDLink    = "task_struct_pid_link_offset" // kernels < 4.19
	OffsetNamePIDLinkStructPID     = "pid_link_pid_offset"         // kernels < 4.19
	OffsetNameTaskStructRealParent = "task_struct_real_parent_offset"
	OffsetNameTaskStructTGID       = "task_struct_tgid_offset"
	OffsetNameTaskStructCred       = "task_struct_cred_offset"
	OffsetNameTaskStructRealCred   = "task_struct_real_cred_offset"
	OffsetNameTaskStructSignal     = "task_struct_signal_offset"

	// splice event
	OffsetNamePipeInodeInfoStructBufs     = "pipe_inode_info_bufs_offset"
	OffsetNamePipeInodeInfoStructNrbufs   = "pipe_inode_info_nrbufs_offset"    // kernels < 5.5
	OffsetNamePipeInodeInfoStructCurbuf   = "pipe_inode_info_curbuf_offset"    // kernels < 5.5
	OffsetNamePipeInodeInfoStructBuffers  = "pipe_inode_info_buffers_offset"   // kernels < 5.5
	OffsetNamePipeInodeInfoStructHead     = "pipe_inode_info_head_offset"      // kernels >= 5.5
	OffsetNamePipeInodeInfoStructRingsize = "pipe_inode_info_ring_size_offset" // kernels >= 5.5
	OffsetNamePipeBufferStructFlags       = "pipe_buffer_flags_offset"

	// network related constants
	OffsetNameNetDeviceStructIfIndex    = "net_device_ifindex_offset"
	OffsetNameNetDeviceStructName       = "net_device_name_offset"
	OffsetNameNetStructNS               = "net_ns_offset"
	OffsetNameNetStructProcInum         = "net_proc_inum_offset"
	OffsetNameDeviceStructNdNet         = "device_nd_net_net_offset"
	OffsetNameSockCommonStructSKCNet    = "sock_common_skc_net_offset"
	OffsetNameSocketStructSK            = "socket_sock_offset"
	OffsetNameNFConnStructCTNet         = "nf_conn_ct_net_offset"
	OffsetNameNFConnStructTuplehash     = "nf_conn_tuplehash_offset"
	OffsetNameSockCommonStructSKCFamily = "sock_common_skc_family_offset"
	OffsetNameSockCommonStructSKCNum    = "sock_common_skc_num_offset"
	OffsetNameFlowI4StructSADDR         = "flowi4_saddr_offset"
	OffsetNameFlowI6StructSADDR         = "flowi6_saddr_offset"
	OffsetNameFlowI4StructULI           = "flowi4_uli_offset"
	OffsetNameFlowI6StructULI           = "flowi6_uli_offset"
	OffsetNameSockStructSKProtocol      = "sock_sk_protocol_offset" // kernel >= 5.6
	// TODO: needed for l4_protocol resolution, see network/flow.h
	OffsetNameFlowI4StructProto = "flowi4_proto_offset"
	OffsetNameFlowI6StructProto = "flowi6_proto_offset"
	OffsetNameRtnlLinkOpsKind   = "rtnl_link_ops_kind_offset"

	// nsproxy offsets
	OffsetNameNsproxyMntNs            = "nsproxy_mnt_ns_offset"
	OffsetNameNsproxyNetNs            = "nsproxy_net_ns_offset"
	OffsetNameNsproxyPidNsForChildren = "nsproxy_pid_ns_for_children_offset"
	OffsetNameNsproxyUtsNs            = "nsproxy_uts_ns_offset"
	OffsetNameNsproxyIpcNs            = "nsproxy_ipc_ns_offset"
	OffsetNameNsproxyCgroupNs         = "nsproxy_cgroup_ns_offset" // kernels >= 4.6, and backports
	OffsetNameNsproxyTimeNs           = "nsproxy_time_ns_offset"   // kernels >= 5.6, and backports

	// namespace offsets, used to read the namespace IDs of a thread
	OffsetNameTaskStructNsproxy = "task_struct_nsproxy_offset"
	OffsetNameCredStructUserNs  = "cred_user_ns_offset"
	OffsetNamePidNamespaceNs    = "pid_namespace_ns_offset"
	OffsetNameUtsNamespaceNs    = "uts_namespace_ns_offset"
	OffsetNameIpcNamespaceNs    = "ipc_namespace_ns_offset"
	OffsetNameUserNamespaceNs   = "user_namespace_ns_offset"
	OffsetNameCgroupNamespaceNs = "cgroup_namespace_ns_offset" // kernels >= 4.6, and backports
	OffsetNameTimeNamespaceNs   = "time_namespace_ns_offset"   // kernels >= 5.6, and backports

	// offsets of the root of a task and of its mount namespace, to tell a chrooted task
	OffsetNameTaskStructFs     = "task_struct_fs_offset"
	OffsetNameFsStructRoot     = "fs_struct_root_offset"
	OffsetNameMntNamespaceRoot = "mnt_namespace_root_offset"
	OffsetNameMountMnt         = "mount_mnt_offset"

	// OTel TLSDESC thread pointer offsets.
	// Used to read the thread pointer from task_struct for OTel Thread Local Context Record support.
	// x86_64: task_struct->thread.fsbase
	// ARM64:  task_struct->thread.uw.tp_value (tp_value is first member of uw, offset within uw = 0)
	OffsetNameTaskStructThread = "task_struct_thread_offset"
	OffsetNameThreadStructTp   = "thread_struct_tp_offset"

	// Executable file capabilities
	OffsetNameCPUVFSCapDataStructPermitted   = "cpu_vfs_cap_data_permitted_offset"
	OffsetNameCPUVFSCapDataStructInheritable = "cpu_vfs_cap_data_inheritable_offset"

	// Interpreter constants
	OffsetNameLinuxBinprmStructFile     = "binprm_file_offset"
	OffsetNameLinuxBinprmStructFilename = "linux_binprm_filename_offset"
	OffsetNameLinuxBinprmStructInterp   = "linux_binprm_interp_offset"

	// module constants
	OffsetNameModuleName      = "module_name_offset"
	OffsetNameTaskStructFiles = "task_struct_files_offset"
	OffsetNameFilesStructFdt  = "files_struct_fdt_offset"
	OffsetNameFdtableStructFd = "fdtable_fd_offset"

	OffsetNameKernfsOpenFileFile = "kernfs_open_file_file_offset"

	// iouring constants
	OffsetNameIoKiocbStructCtx    = "iokiocb_ctx_offset"
	OffsetNameIoKiocbStructOpcode = "iokiocb_opcode_offset"

	// iouring io_socket (IORING_OP_SOCKET) command field offsets
	OffsetNameIoSocketStructDomain   = "io_socket_domain_offset"
	OffsetNameIoSocketStructType     = "io_socket_type_offset"
	OffsetNameIoSocketStructProtocol = "io_socket_protocol_offset"

	// setsockopt event
	OffsetNameSocketType = "socket_type_offset"
)

// optionalConstants may be missing from a kernel that lacks the feature. When they are unresolved
// they are pushed as 0, which the eBPF code reads as unavailable, and no error is logged
var optionalConstants = map[string]bool{
	OffsetNameNsproxyCgroupNs:   true,
	OffsetNameCgroupNamespaceNs: true,
	OffsetNameNsproxyTimeNs:     true,
	OffsetNameTimeNamespaceNs:   true,
	OffsetNameTaskStructFiles:   true,
	OffsetNameFilesStructFdt:    true,
	OffsetNameFdtableStructFd:   true,
}
