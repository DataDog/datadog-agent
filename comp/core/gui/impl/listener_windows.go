// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package guiimpl

import (
	"errors"

	"golang.org/x/sys/windows"
)

// isAddrFamilyUnavailable reports whether err indicates that an address family
// or loopback address is not enabled on the host (for example, IPv6 disabled).
func isAddrFamilyUnavailable(err error) bool {
	return errors.Is(err, windows.WSAEAFNOSUPPORT) ||
		errors.Is(err, windows.WSAEPROTONOSUPPORT) ||
		errors.Is(err, windows.WSAEADDRNOTAVAIL)
}
