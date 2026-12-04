// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package processmanager

import (
	"errors"
	"fmt"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
)

func exitWith(code int) error {
	return exec.Command("cmd", "/c", fmt.Sprintf("exit %d", code)).Run()
}

func TestReloadRefusedExitCodeIsTheCLIContract(t *testing.T) {
	assert.Equal(t, 3, ddProcmgrReloadRefusedExitCode)
}

func TestIsReloadRefused(t *testing.T) {
	assert.False(t, isReloadRefused(nil))
	assert.False(t, isReloadRefused(errors.New("not an exit error")))
	assert.False(t, isReloadRefused(exitWith(1)))
	assert.True(t, isReloadRefused(exitWith(ddProcmgrReloadRefusedExitCode)))
	assert.True(t, isReloadRefused(fmt.Errorf("wrapped: %w", exitWith(ddProcmgrReloadRefusedExitCode))))
}
