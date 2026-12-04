// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package os

// AIX 7.x is the only supported AIX line; the minor version comes from the host
// at provision time and may be overridden through the descriptor.
var AixDefault = Descriptor{
	family:       AIXFamily,
	Flavor:       AixOS,
	Version:      "7.3",
	Architecture: PPC64Arch,
}

// AIXDescriptor returns a descriptor for a given AIX version (e.g. "7.2", "7.3").
func AIXDescriptor(version string) Descriptor {
	d := AixDefault
	d.Version = version
	return d
}
