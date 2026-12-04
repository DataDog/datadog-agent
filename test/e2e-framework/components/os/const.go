// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package os

import (
	"fmt"
	"strings"
)

type Architecture string

const (
	AMD64Arch = Architecture("x86_64")
	ARM64Arch = Architecture("arm64")
	PPC64Arch = Architecture("ppc64")
)

func ArchitectureFromString(archStr string) Architecture {
	archStr = strings.ToLower(archStr)
	switch archStr {
	case "x86_64", "amd64", "", "x86_64_mac": // Default architecture is AMD64
		return AMD64Arch
	case "arm64", "aarch64", "arm64_mac":
		return ARM64Arch
	case "ppc64", "powerpc64":
		return PPC64Arch
	default:
		panic(fmt.Sprintf("unknown architecture: %s", archStr))
	}
}

type Family int

const (
	UnknownFamily Family = iota

	LinuxFamily
	WindowsFamily
	MacOSFamily
	AIXFamily
)

type Flavor int

const (
	Unknown Flavor = iota

	// Linux
	Ubuntu Flavor = (100 + iota)
	AmazonLinux
	AmazonLinuxECS
	Debian
	RedHat
	Suse
	Fedora
	CentOS
	RockyLinux

	// Windows
	WindowsServer Flavor = (500 + iota)
	WindowsClient

	// MacOS
	MacosOS Flavor = (1000 + iota)

	// AIX (IBM AIX on ppc64). Explicit value outside the iota runs above, so
	// adding it cannot shift any persisted value.
	AixOS Flavor = 1500
	// AlmaLinux is in the Red Hat family. It is given an explicit value, outside the
	// iota run above, so that adding it does not shift the iota-derived Windows and
	// MacOS values, which are persisted as integers in Pulumi state.
	AlmaLinux Flavor = 110
)

func FlavorFromString(flavorStr string) Flavor {
	flavorStr = strings.ToLower(flavorStr)
	switch flavorStr {
	case "", "ubuntu": // Default flavor is Ubuntu
		return Ubuntu
	case "amazon-linux", "amazonlinux":
		return AmazonLinux
	case "amazon-linux-ecs", "amazonlinuxecs":
		return AmazonLinuxECS
	case "debian":
		return Debian
	case "redhat":
		return RedHat
	case "suse":
		return Suse
	case "fedora":
		return Fedora
	case "centos":
		return CentOS
	case "rocky-linux", "rockylinux":
		return RockyLinux
	case "alma-linux", "almalinux":
		return AlmaLinux
	case "windows", "windows-server":
		return WindowsServer
	case "windows-client":
		return WindowsClient
	case "macos":
		return MacosOS
	case "aix":
		return AixOS
	default:
		panic(fmt.Sprintf("unknown OS flavor: %s", flavorStr))
	}
}

func (f Flavor) Type() Family {
	switch {
	case f < WindowsServer:
		return LinuxFamily
	case f < MacosOS:
		return WindowsFamily
	case f == MacosOS:
		return MacOSFamily
	case f == AixOS:
		return AIXFamily
	default:
		panic("unknown OS flavor")
	}
}

func (f Flavor) String() string {
	switch f {
	case Ubuntu:
		return "ubuntu"
	case AmazonLinux:
		return "amazon-linux"
	case AmazonLinuxECS:
		return "amazon-linux-ecs"
	case Debian:
		return "debian"
	case RedHat:
		return "redhat"
	case Suse:
		return "suse"
	case Fedora:
		return "fedora"
	case CentOS:
		return "centos"
	case RockyLinux:
		return "rocky-linux"
	case AlmaLinux:
		return "alma-linux"
	case WindowsServer:
		return "windows-server"
	case WindowsClient:
		return "windows-client"
	case MacosOS:
		return "macos"
	case AixOS:
		return "aix"
	case Unknown:
		fallthrough
	default:
		panic("unknown OS flavor")
	}
}
