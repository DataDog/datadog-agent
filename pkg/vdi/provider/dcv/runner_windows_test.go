// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package dcv

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestVerifyPathPermissions(t *testing.T) {
	for _, tc := range []struct {
		name string
		sddl string
		ok   bool
	}{
		{"protected", "O:SYD:(A;;FA;;;SY)(A;;FA;;;BA)(A;;FRFX;;;BU)", true},
		{"user-owned", "O:BUD:(A;;FA;;;SY)(A;;FRFX;;;BU)", false},
		{"user-writable", "O:SYD:(A;;FA;;;SY)(A;;FW;;;BU)", false},
		{"user-can-delete-children", "O:SYD:(A;;FA;;;SY)(A;;DC;;;BU)", false},
		{"missing-dacl", "O:SY", false},
		{"inherit-only", "O:SYD:(A;;FA;;;SY)(A;CIIO;FA;;;CO)", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sd, err := windows.SecurityDescriptorFromString(tc.sddl)
			require.NoError(t, err)
			err = verifyPathPermissions(sd, pathMutationRights)
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestCommandOutputBoundWhileCopying(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	output := &commandOutput{cancel: cancel}
	_, err := io.Copy(output, io.LimitReader(strings.NewReader(strings.Repeat("x", maxOutputBytes+1)), maxOutputBytes+1))
	require.Error(t, err)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.LessOrEqual(t, output.buffer.Len(), maxOutputBytes)
}
