// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package units

import "testing"

// SetAmbientCapabilities makes Content select the rendering for hosts with or without ambient
// capabilities, whatever the host running the test supports.
func SetAmbientCapabilities(t testing.TB, supported bool) {
	original := ambientCapabilitiesSupported
	ambientCapabilitiesSupported = func() bool { return supported }
	t.Cleanup(func() { ambientCapabilitiesSupported = original })
}
