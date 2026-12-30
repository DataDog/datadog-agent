// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package types

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTaskSystemsOutput(t *testing.T) {
	for name, test := range map[string]struct {
		task    *Task
		disable bool
		wantNil bool
	}{
		"default":  {task: &Task{}},
		"disabled": {task: &Task{}, disable: true, wantNil: true},
		"nil task": {wantNil: true},
	} {
		t.Run(name, func(t *testing.T) {
			if test.disable {
				test.task.DisableSystemsOutput()
			}
			assert.Equal(t, test.wantNil, test.task.SystemsOutput() == nil)
		})
	}
}
