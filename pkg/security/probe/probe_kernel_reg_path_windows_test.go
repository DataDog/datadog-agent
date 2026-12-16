// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package probe

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestJoinRegistryPath(t *testing.T) {
	for _, tc := range []struct {
		base, relative, expected string
	}{
		{`HKEY_LOCAL_MACHINE\SOFTWARE`, `Microsoft`, `HKEY_LOCAL_MACHINE\SOFTWARE\Microsoft`},
		{`HKEY_LOCAL_MACHINE\SOFTWARE`, ``, `HKEY_LOCAL_MACHINE\SOFTWARE`},
		{``, `Microsoft`, `Microsoft`},
		{``, ``, ``},
	} {
		assert.Equal(t, tc.expected, joinRegistryPath(tc.base, tc.relative), "base=%q relative=%q", tc.base, tc.relative)
	}
}
