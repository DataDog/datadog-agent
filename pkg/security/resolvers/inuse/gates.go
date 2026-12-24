// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package inuse records the files that processes run in each workload, the
// containers of an image and the host, for the runtime usage reports that
// system-probe sends the core agent.
package inuse

import (
	"path"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/DataDog/datadog-agent/pkg/security/probe/procfs/procmaps"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
)

// codeSuffixes are the suffixes of the files that loaders and interpreters
// run, beside executables and shared libraries.
var codeSuffixes = []string{
	".py", ".pyc", ".pyo", ".pl", ".pm", ".rb", ".js", ".mjs", ".cjs", ".node",
	".jar", ".war", ".ear", ".egg", ".class", ".lua", ".php", ".phar", ".tcl", ".sh", ".beam", ".dll",
	".wasm", ".ko", ".ko.gz", ".ko.xz", ".ko.zst",
}

// sharedLibrary matches the names of shared libraries: libfoo.so, and with a
// version, libfoo.so.1 or libssl.so.1.0.2k.
var sharedLibrary = regexp.MustCompile(`\.so(\.[0-9][0-9A-Za-z_]*)*$`)

// HoldsCode reports whether file can hold code that a process runs: an
// executable, a shared library, a kernel module or a module of an interpreter,
// all regular files, as the mode of the event tells when it names a kind.
// Files under /etc hold configuration, the shell snippets of profile.d that
// every login sources included.
func HoldsCode(file *model.FileEvent) bool {
	if kind := file.Mode & syscall.S_IFMT; kind != 0 && kind != syscall.S_IFREG {
		return false
	}
	if strings.HasPrefix(file.PathnameStr, "/etc/") {
		return false
	}
	return file.Mode&0111 != 0 || CodeName(path.Base(file.PathnameStr))
}

// CodeName reports whether name is that of a shared library or ends with one
// of the suffixes of code files.
func CodeName(name string) bool {
	if sharedLibrary.MatchString(name) {
		return true
	}
	return slices.ContainsFunc(codeSuffixes, func(suffix string) bool {
		return strings.HasSuffix(name, suffix)
	})
}

// codeReaders are the names of the processes that read code without running
// it: the indexers of shared libraries and kernel modules, the builders of
// initramfs images and archives, the verifiers and scanners of files, the
// tools that hash, inspect or search files, and the package managers of the
// system and of languages, which read and write the packages they install or
// verify. The kernel cuts a process name to 15 bytes.
var codeReaders = []string{
	"ldconfig", "ldconfig.real", "depmod", "modinfo", "weak-modules",
	"dracut-install", "cpio", "cp", "install", "tar", "rsync",
	"rpmverify", "debsums", "aide", "fapolicyd", "clamscan", "clamd",
	"wazuh-syscheckd", "ossec-syscheckd", "oscap", "oscap-io",
	"md5sum", "sha1sum", "sha224sum", "sha256sum", "sha384sum", "sha512sum",
	"b2sum", "cksum", "file", "strings", "readelf", "objdump", "nm", "gdb",
	"perf", "systemd-coredum", "grep", "egrep", "fgrep", "rg",
	"rpm", "rpmdb", "dpkg", "dpkg-deb", "apk", "dnf", "dnf5", "yum", "microdnf", "tdnf", "zypper",
	"pip", "pip3", "uv", "poetry", "pipenv", "gem", "npm", "yarn", "pnpm", "composer",
}

// installers are the names of the processes whose children read on their
// behalf the packages they install: the package managers of Python and Ruby,
// which build and compile in children, and the compilers of Python bytecode.
var installers = []string{"pip", "pip3", "gem", "py3compile", "pycompile", "pypy3compile"}

// loaderNames are the prefixes of the names of the dynamic loader run as a
// program, as ldd runs it to list the libraries of a binary.
var loaderNames = []string{"ld-linux", "ld-musl", "ld64.so"}

// ReadsCode reports whether the process of pc reads code without running it,
// itself or as the child of an installer. The child of another reader runs its
// code, as the application uv run starts does. A process name may carry a
// version, as pip3.11 does.
func ReadsCode(pc *model.ProcessContext) bool {
	if named(pc.Comm, codeReaders) || named(pc.Comm, installers) {
		return true
	}
	if pc.Parent != nil && named(pc.Parent.Comm, installers) {
		return true
	}
	return slices.ContainsFunc(loaderNames, func(prefix string) bool {
		return strings.HasPrefix(pc.Comm, prefix)
	})
}

// agentPath is the executable of the core agent of the install that
// system-probe belongs to.
var agentPath = path.Join(defaultpaths.GetInstallPath(), "bin/agent/agent")

// archiveSuffixes are the suffixes of the archives of code that a scan opens.
var archiveSuffixes = []string{".jar", ".war", ".ear", ".egg"}

// AgentScans reports whether the core agent of a host install opens file as its
// SBOM scans do: an executable, a library of mode 0755 included, or an archive.
// Its other opens of code count, since Python checks load in its own process.
func AgentScans(pc *model.ProcessContext, file *model.FileEvent) bool {
	// The scans of an Agent in a container read files of other mounts than its
	// root, which the recorder skips.
	if pc.ContainerContext.ContainerID != "" || strings.TrimSuffix(pc.FileEvent.PathnameStr, procmaps.DeletedSuffix) != agentPath {
		return false
	}
	return file.Mode&0111 != 0 || slices.ContainsFunc(archiveSuffixes, func(suffix string) bool {
		return strings.HasSuffix(file.PathnameStr, suffix)
	})
}

// named reports whether comm, a process name, is one of names, with or without
// a version.
func named(comm string, names []string) bool {
	return slices.Contains(names, comm) || slices.Contains(names, strings.TrimRight(comm, "0123456789."))
}

// IsDir reports whether mode, the mode of the file of an event, is that of a
// directory.
func IsDir(mode uint16) bool {
	return mode&syscall.S_IFMT == syscall.S_IFDIR
}

// RunsAsRoot reports whether a process runs as root, by its real or effective
// UID, as a setuid-root binary run by another user does.
func RunsAsRoot(pc *model.ProcessContext) bool {
	return pc.UID == 0 || pc.EUID == 0
}

// IsPlaceholder reports whether pc is the placeholder the probe gives the
// event of a process it could not resolve. The placeholder holds the container
// of the cgroup the kernel reports, with zero credentials and an empty name,
// so the gates on the name and the root flag would misread it.
func IsPlaceholder(pc *model.ProcessContext) bool {
	return pc.Source == model.ProcessCacheEntryFromPlaceholder
}
