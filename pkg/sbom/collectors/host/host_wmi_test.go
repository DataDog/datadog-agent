// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !trivy && windows

package host

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/util/option"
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

// TestQueryHotfixes checks that the WMI query of the hotfixes returns what it
// reads, ends with the context of the scan when the provider hangs, and runs
// one query at a time.
func TestQueryHotfixes(t *testing.T) {
	c := &Collector{query: make(chan struct{}, 1)}
	kb := Win32_QuickFixEngineering{HotFixID: "KB5034441"}
	read := func(_ string, dst interface{}, _ ...interface{}) error {
		*dst.(*[]Win32_QuickFixEngineering) = []Win32_QuickFixEngineering{kb}
		return nil
	}
	kbs, err := c.queryHotfixes(t.Context(), read)
	require.NoError(t, err)
	assert.Equal(t, []Win32_QuickFixEngineering{kb}, kbs)

	release := make(chan struct{})
	started := make(chan struct{}, 2)
	hung := func(string, interface{}, ...interface{}) error {
		started <- struct{}{}
		<-release
		return nil
	}
	firstScan, endFirstScan := context.WithCancel(t.Context())
	errc := make(chan error, 1)
	go func() {
		_, err := c.queryHotfixes(firstScan, hung)
		errc <- err
	}()
	<-started
	endFirstScan()
	assert.ErrorIs(t, <-errc, context.Canceled)

	secondScan, endSecondScan := context.WithTimeout(t.Context(), 10*time.Millisecond)
	_, err = c.queryHotfixes(secondScan, hung)
	endSecondScan()
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Empty(t, started, "the second scan waits for the query of the first")

	close(release)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	kbs, err = c.queryHotfixes(ctx, read)
	require.NoError(t, err, "a query runs once the hung one ends")
	assert.Equal(t, []Win32_QuickFixEngineering{kb}, kbs)
}

// TestInit checks that Init gives the scans of the host the timeout of the
// configuration, as OS scans, and readies the WMI query.
func TestInit(t *testing.T) {
	var c Collector
	require.NoError(t, c.Init(config.NewMock(t), option.None[workloadmeta.Component]()))
	assert.Equal(t, 10*time.Minute, c.Options().Timeout)
	assert.True(t, c.Options().OSOnly())

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_, err := c.queryHotfixes(ctx, func(string, interface{}, ...interface{}) error { return nil })
	assert.NoError(t, err)
}
