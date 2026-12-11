// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !trivy && windows

package host

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestReportID checks that the ID of a Windows host report is set before its
// SBOM, which the sbom check builds after it reads the ID, and that it follows
// the operating system and the hotfixes the SBOM lists, whatever their order.
func TestReportID(t *testing.T) {
	report := &Report{
		KBS:     []Win32_QuickFixEngineering{{HotFixID: "KB5034441"}},
		version: "10.0.20348",
		build:   "20348.2227",
	}
	id := report.ID()
	assert.NotEmpty(t, id)
	report.ToCycloneDX()
	assert.Equal(t, id, report.ID())

	updated := *report
	updated.build = "20348.2340"
	patched := *report
	patched.KBS = []Win32_QuickFixEngineering{{HotFixID: "KB5034441"}, {HotFixID: "KB5035857"}}
	reordered := patched
	reordered.KBS = []Win32_QuickFixEngineering{{HotFixID: "KB5035857"}, {HotFixID: "KB5034441"}}
	assert.NotEqual(t, id, updated.ID(), "operating system update")
	assert.NotEqual(t, id, patched.ID(), "new hotfix")
	assert.Equal(t, patched.ID(), reordered.ID(), "hotfixes in another order")
}
