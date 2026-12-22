// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !trivy && windows

package host

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yusufpapurcu/wmi"

	"github.com/DataDog/datadog-agent/comp/core/config"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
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

// TestQueryHotfixes checks that queryHotfixes returns what its query reads,
// ends with the context of the scan when the provider hangs, runs one query at
// a time, and keeps a scan that has ended from starting one. It runs in a
// synctest bubble, so a deadline passes only once every goroutine of the test
// waits, and a goroutine still blocked when the test ends panics the test
// binary.
func TestQueryHotfixes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &Collector{running: make(chan struct{}, 1)}
		kb := Win32_QuickFixEngineering{HotFixID: "KB5034441"}
		read := hotfixes(kb)
		queryCtx, endQueries := context.WithTimeout(t.Context(), time.Minute)
		defer endQueries()
		kbs, err := c.queryHotfixes(queryCtx, read)
		require.NoError(t, err)
		assert.Equal(t, []Win32_QuickFixEngineering{kb}, kbs)

		release := make(chan struct{})
		releaseHung := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseHung)
		started := make(chan struct{}, 2)
		hung := func(_ string, dst interface{}, _ ...interface{}) error {
			if p, ok := dst.(*[]Win32_QuickFixEngineering); ok {
				*p = []Win32_QuickFixEngineering{kb}
			}
			started <- struct{}{}
			<-release
			return nil
		}
		type result struct {
			kbs []Win32_QuickFixEngineering
			err error
		}
		scan := func(ctx context.Context) ([]Win32_QuickFixEngineering, error) {
			done := make(chan result, 1)
			go func() {
				kbs, err := c.queryHotfixes(ctx, hung)
				done <- result{kbs, err}
			}()
			select {
			case r := <-done:
				return r.kbs, r.err
			case <-time.After(5 * time.Second):
				t.Fatal("the scan waited on a hung WMI query past its context")
				return nil, nil
			}
		}
		firstScan, endFirstScan := context.WithCancel(t.Context())
		go func() {
			select {
			case <-started:
				endFirstScan()
			case <-firstScan.Done():
			}
		}()
		kbs, err = scan(firstScan)
		assert.Nil(t, kbs, "the first scan returned the hotfixes of its hung query")
		assert.ErrorIs(t, err, context.Canceled)
		assert.ErrorContains(t, err, "the WMI query of the hotfixes is still running")

		secondScan, endSecondScan := context.WithTimeout(t.Context(), 100*time.Millisecond)
		kbs, err = scan(secondScan)
		assert.Nil(t, kbs, "the second scan returned hotfixes")
		endSecondScan()
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.ErrorContains(t, err, "the WMI query of an earlier scan is still running")
		require.Zero(t, len(started), "the second scan waits for the query of the first")

		releaseHung()
		kbs, err = c.queryHotfixes(queryCtx, read)
		require.NoError(t, err, "a query runs once the hung one ends")
		assert.Equal(t, []Win32_QuickFixEngineering{kb}, kbs)
		synctest.Wait()
		assert.Zero(t, len(started), "the second scan started a query after it ended")

		ended, end := context.WithCancel(t.Context())
		end()
		var queries atomic.Int32
		count := func(string, interface{}, ...interface{}) error {
			queries.Add(1)
			return nil
		}
		for range 20 {
			_, err = c.queryHotfixes(ended, count)
			assert.ErrorIs(t, err, context.Canceled)
		}
		synctest.Wait()
		assert.Zero(t, queries.Load(), "scans that had ended started queries")
		_, err = c.queryHotfixes(queryCtx, read)
		require.NoError(t, err, "a query runs after scans that had ended")
	})
}

// TestScan checks that a scan reports the hotfixes that WMI lists, the error
// of a failed query, and an error that wraps the error of its context when the
// query hangs. It runs in a synctest bubble, as TestQueryHotfixes does.
func TestScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &Collector{
			version:  "10.0.20348",
			platform: "Windows Server 2022 Datacenter",
			family:   "Server",
			build:    "20348.2227",
			arch:     "x86_64",
			running:  make(chan struct{}, 1),
		}
		kb := Win32_QuickFixEngineering{HotFixID: "KB5034441"}
		setQuery(t, hotfixes(kb))
		scanCtx, endScans := context.WithTimeout(t.Context(), time.Minute)
		defer endScans()
		result := c.Scan(scanCtx, nil)
		require.NoError(t, result.Error)
		assert.Equal(t, "wmi", result.GenerationMethod)
		assert.Equal(t, &Report{
			KBS:      []Win32_QuickFixEngineering{kb},
			version:  c.version,
			platform: c.platform,
			family:   c.family,
			build:    c.build,
			arch:     c.arch,
		}, result.Report)

		denied := errors.New("WBEM_E_ACCESS_DENIED")
		setQuery(t, func(string, interface{}, ...interface{}) error { return denied })
		result = c.Scan(scanCtx, nil)
		assert.ErrorIs(t, result.Error, denied)
		assert.Nil(t, result.Report)
		assert.Equal(t, "wmi", result.GenerationMethod)

		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		setQuery(t, func(string, interface{}, ...interface{}) error {
			<-release
			return nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
		defer cancel()
		done := make(chan sbom.ScanResult, 1)
		go func() { done <- c.Scan(ctx, nil) }()
		select {
		case result = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the scan waited on a hung WMI query past its context")
		}
		assert.ErrorIs(t, result.Error, context.DeadlineExceeded)
		assert.ErrorContains(t, result.Error, "the WMI query of the hotfixes is still running")
		assert.Nil(t, result.Report)
	})
}

// hotfixes returns a WMI query that lists kbs for the query of all the
// hotfixes, and fails on another query or, as wmi.Query does, on a destination
// passed by value.
func hotfixes(kbs ...Win32_QuickFixEngineering) func(string, interface{}, ...interface{}) error {
	return func(query string, dst interface{}, _ ...interface{}) error {
		if query != wmi.CreateQuery(&[]Win32_QuickFixEngineering{}, "") {
			return errors.New("query of another class or with a condition: " + query)
		}
		p, ok := dst.(*[]Win32_QuickFixEngineering)
		if !ok {
			return errors.New("invalid entity type")
		}
		*p = kbs
		return nil
	}
}

// setQuery makes query the WMI query of the scans until t ends.
func setQuery(t *testing.T, query func(string, interface{}, ...interface{}) error) {
	old := wmiQuery
	wmiQuery = query
	t.Cleanup(func() { wmiQuery = old })
}

// TestInit checks that Init gives the scans of the host the timeout of the
// configuration, as OS scans whatever analyzers the configuration names, and
// readies the WMI query.
func TestInit(t *testing.T) {
	var c Collector
	cfg := config.NewMockWithOverrides(t, map[string]interface{}{
		"sbom.host.scan_timeout": 42,
		"sbom.host.analyzers":    []string{"os", "languages"},
	})
	require.NoError(t, c.Init(cfg, option.None[workloadmeta.Component]()))
	assert.Equal(t, 42*time.Second, c.Options().Timeout)
	assert.True(t, c.Options().OSOnly())
	require.Equal(t, 1, cap(c.running))
	assert.Equal(t, reflect.ValueOf(wmi.Query).Pointer(), reflect.ValueOf(wmiQuery).Pointer(), "the scans run the WMI query of github.com/yusufpapurcu/wmi")

	setQuery(t, func(string, interface{}, ...interface{}) error { return nil })
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	assert.NoError(t, c.Scan(ctx, nil).Error)
}
