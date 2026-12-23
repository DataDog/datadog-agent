// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package probes

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

// TestTakePathResolutionSelectors checks which hooks are attached regardless of the loaded rules, with
// and without path resolution, and that the path resolution key never ends up as an event type.
func TestTakePathResolutionSelectors(t *testing.T) {
	tests := []struct {
		name                  string
		pathResolutionEnabled bool
		enableAllProbes       bool
		wantPathResolution    bool
	}{
		{name: "path resolution off", wantPathResolution: false},
		{name: "path resolution on", pathResolutionEnabled: true, wantPathResolution: true},
		{name: "all probes enabled", enableAllProbes: true, wantPathResolution: true},
	}

	for _, hasFentry := range []bool{false, true} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("%s/fentry=%t", tt.name, hasFentry), func(t *testing.T) {
				selectorsPerEventType := GetSelectorsPerEventType(hasFentry, true)
				require.Contains(t, selectorsPerEventType, PathResolutionSelectorsKey)

				activated := TakePathResolutionSelectors(selectorsPerEventType, tt.pathResolutionEnabled, tt.enableAllProbes)
				activated = append(activated, selectorsPerEventType["*"]...)

				funcs := make(map[string]bool)
				for _, selector := range activated {
					for _, id := range selector.GetProbesIdentificationPairList() {
						funcs[id.EBPFFuncName] = true
					}
				}

				// Process lifecycle hooks are always attached
				assert.True(t, funcs["hook_do_exit"], "hook_do_exit should always be attached")
				assert.True(t, funcs["hook_do_dentry_open"], "hook_do_dentry_open should always be attached")
				// eRPC needs the ioctl hook even without CWS
				assert.True(t, funcs["hook_security_file_ioctl"], "hook_security_file_ioctl should always be attached")

				// File, mount and credential hooks only come with path resolution
				for _, hook := range []string{"hook_vfs_open", "hook_security_inode_setattr", "hook_vfs_rename", "hook_clone_mnt"} {
					assert.Equal(t, tt.wantPathResolution, funcs[hook], "unexpected selection of %s", hook)
				}

				// The path resolution key is gone, and every remaining key is "*" or an event type
				assert.NotContains(t, selectorsPerEventType, PathResolutionSelectorsKey)
				for eventType := range selectorsPerEventType {
					if eventType == "*" {
						continue
					}
					_, err := model.ParseEvalEventType(eventType)
					assert.NoError(t, err, "key %q isn't an event type", eventType)
				}
			})
		}
	}

	_, err := model.ParseEvalEventType(PathResolutionSelectorsKey)
	assert.Error(t, err, "the path resolution key must never parse as an event type")
}
