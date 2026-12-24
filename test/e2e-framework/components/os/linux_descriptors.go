// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package os

// Implements commonly used descriptors for easier usage
// See platforms.go for the AMIs used for each OS
var (
	UbuntuDefault = Ubuntu2204
	// Ubuntu2604 has no prebaked AMI in platforms.json yet, so AWS runs fail
	// with "version '26-04' not found" until ami-builder builds one
	Ubuntu2604 = NewDescriptor(Ubuntu, "26-04")
	Ubuntu2404 = NewDescriptor(Ubuntu, "24-04")
	Ubuntu2204 = NewDescriptor(Ubuntu, "22-04")
	Ubuntu2004 = NewDescriptor(Ubuntu, "20-04")

	UbuntuKindDefault = Ubuntu2404Kind
	Ubuntu2404Kind    = NewDescriptor(Ubuntu, "24-04-kind")

	DebianDefault = Debian12
	Debian11      = NewDescriptor(Debian, "11")
	Debian12      = NewDescriptor(Debian, "12")

	AmazonLinuxDefault = AmazonLinux2023
	AmazonLinux2023    = NewDescriptor(AmazonLinux, "2023")
	AmazonLinux2       = NewDescriptor(AmazonLinux, "2")

	AmazonLinuxECSDefault = AmazonLinuxECS2
	AmazonLinuxECS2023    = NewDescriptor(AmazonLinuxECS, "2023")
	AmazonLinuxECS2       = NewDescriptor(AmazonLinuxECS, "2")

	RedHatDefault     = RedHat9
	RedHat8           = NewDescriptor(RedHat, "8")
	RedHat9           = NewDescriptor(RedHat, "9")
	RedHat9SELinuxNPM = NewDescriptor(RedHat, "9-selinux-npm")
	RedHat10          = NewDescriptor(RedHat, "10")

	SuseDefault = Suse15
	Suse15      = NewDescriptor(Suse, "15-4")

	CentOSDefault = CentOS7
	CentOS7       = NewDescriptor(CentOS, "79")

	AlmaLinuxDefault = AlmaLinux9
	// AlmaLinux 9. Pinned to a single Datadog-built AMI (published from
	// ami-builder's alma-linux 9-e2e image) in platforms.json, rather than
	// resolved by live search against AlmaLinux's own publisher account.
	AlmaLinux9 = NewDescriptor(AlmaLinux, "9")
)

var LinuxDescriptorsDefault = map[Flavor]Descriptor{
	Ubuntu:         UbuntuDefault,
	AmazonLinux:    AmazonLinuxDefault,
	AmazonLinuxECS: AmazonLinuxECSDefault,
	Debian:         DebianDefault,
	RedHat:         RedHatDefault,
	Suse:           SuseDefault,
	CentOS:         CentOSDefault,
	AlmaLinux:      AlmaLinuxDefault,
}
