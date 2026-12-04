// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package os

// AixDefault carries no version: AIX hosts are not provisioned with a chosen
// version, it is only known from the host itself.
var AixDefault = Descriptor{
	family:       AIXFamily,
	Flavor:       AixOS,
	Architecture: PPC64Arch,
}

// AIXDescriptor returns a descriptor for a given AIX version (e.g. "7.2", "7.3").
func AIXDescriptor(version string) Descriptor {
	d := AixDefault
	d.Version = version
	return d
}
