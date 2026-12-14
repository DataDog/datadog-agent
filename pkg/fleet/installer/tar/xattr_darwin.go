// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package tar

import (
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// paxXattrPrefix is the pax record prefix used by GNU tar, bsdtar and Go's
// archive/tar to store extended attributes.
const paxXattrPrefix = "SCHILY.xattr."

// setXattrs applies the extended attributes stored in the pax records of a tar entry.
//
// On macOS, the code signature of non Mach-O files (scripts, resources) is stored
// in com.apple.cs.* extended attributes. Restoring them keeps those files, and the
// bundles that seal them, valid after extraction.
func setXattrs(f *os.File, paxRecords map[string]string) error {
	for key, value := range paxRecords {
		name, ok := strings.CutPrefix(key, paxXattrPrefix)
		if !ok || name == "" {
			continue
		}
		if err := unix.Fsetxattr(int(f.Fd()), name, []byte(value), 0); err != nil {
			return &os.PathError{Op: "setxattr " + name, Path: f.Name(), Err: err}
		}
	}
	return nil
}
