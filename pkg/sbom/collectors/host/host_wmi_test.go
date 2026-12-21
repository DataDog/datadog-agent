// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !trivy && windows

package host

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestReportID checks that the ID of a Windows host report is set before its
// SBOM, which the sbom check builds after it reads the ID, and that it follows
// every field the SBOM lists, whatever the order of the hotfixes.
func TestReportID(t *testing.T) {
	report := Report{
		KBS:      []Win32_QuickFixEngineering{{HotFixID: "KB5034441"}, {HotFixID: "KB5035857"}},
		version:  "10.0.20348",
		platform: "Windows Server 2022 Datacenter",
		family:   "Server",
		build:    "20348.2227",
		arch:     "x86_64",
	}
	id := report.ID()
	assert.NotEmpty(t, id)
	report.ToCycloneDX()
	assert.Equal(t, id, report.ID())

	reordered := report
	reordered.KBS = []Win32_QuickFixEngineering{{HotFixID: "KB5035857"}, {HotFixID: "KB5034441"}}
	assert.Equal(t, id, reordered.ID(), "hotfixes in another order")

	changes := map[string]func(*Report){
		"version":  func(r *Report) { r.version = "10.0.26100" },
		"platform": func(r *Report) { r.platform = "Windows Server 2022 Standard" },
		"family":   func(r *Report) { r.family = "Workstation" },
		"build":    func(r *Report) { r.build = "20348.2340" },
		"arch":     func(r *Report) { r.arch = "arm64" },
		"new hotfix": func(r *Report) {
			r.KBS = append(slices.Clone(r.KBS), Win32_QuickFixEngineering{HotFixID: "KB5036909"})
		},
		"replaced hotfix": func(r *Report) {
			r.KBS = []Win32_QuickFixEngineering{{HotFixID: "KB5034441"}, {HotFixID: "KB5036909"}}
		},
		"empty hotfix": func(r *Report) {
			r.KBS = append(slices.Clone(r.KBS), Win32_QuickFixEngineering{})
		},
		"field boundary": func(r *Report) { r.version, r.platform = r.version+r.platform, "" },
	}
	for name, change := range changes {
		changed := report
		change(&changed)
		assert.NotEqual(t, id, changed.ID(), name)
	}
}
