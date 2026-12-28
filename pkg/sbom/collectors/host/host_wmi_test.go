// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !trivy && windows

package host

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/shirou/gopsutil/v4/host"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/yusufpapurcu/wmi"

	"github.com/DataDog/datadog-agent/comp/core/config"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
	"github.com/DataDog/datadog-agent/pkg/util/winutil"
)

// TestReportID checks that the ID of a Windows host report is set before its
// SBOM is built, as the sbom check reads it, and that it follows the fields
// the SBOM lists, and those alone, whatever the order of the hotfixes.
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
	reordered.KBS = []Win32_QuickFixEngineering{
		{HotFixID: "KB5035857", Name: "second", Status: "OK", Description: "Update"},
		{HotFixID: "KB5034441", Name: "first", Status: "OK", Description: "Security Update"},
	}
	assert.Equal(t, id, reordered.ID(), "hotfixes in another order, with fields that the SBOM leaves out")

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
	bare := report
	bare.KBS = nil
	for name, change := range changes {
		for _, base := range []Report{report, bare} {
			changed := base
			change(&changed)
			assert.NotEqual(t, base.ID(), changed.ID(), "%s, from %d hotfixes", name, len(base.KBS))
		}
	}
}

// TestReportToCycloneDX checks that the SBOM of a Windows host lists the
// operating system with its properties, then each hotfix by its ID.
func TestReportToCycloneDX(t *testing.T) {
	report := Report{
		KBS: []Win32_QuickFixEngineering{
			{Name: "first", HotFixID: "KB5034441", Description: "Security Update"},
			{Name: "second", HotFixID: "KB5035857", Description: "Update"},
		},
		version:  "10.0.20348",
		platform: "Windows Server 2022 Datacenter",
		family:   "Server",
		build:    "20348.2227",
		arch:     "x86_64",
	}
	want := []*cyclonedx_v1_4.Component{
		{
			Type:    cyclonedx_v1_4.Classification_CLASSIFICATION_OPERATING_SYSTEM,
			Name:    "windows",
			Version: "10.0.20348",
			Properties: []*cyclonedx_v1_4.Property{
				{Name: "Platform", Value: pointer.Ptr("Windows Server 2022 Datacenter")},
				{Name: "Family", Value: pointer.Ptr("Server")},
				{Name: "Build", Value: pointer.Ptr("20348.2227")},
				{Name: "Architecture", Value: pointer.Ptr("x86_64")},
			},
		},
		{Type: cyclonedx_v1_4.Classification_CLASSIFICATION_FILE, Name: "KB5034441"},
		{Type: cyclonedx_v1_4.Classification_CLASSIFICATION_FILE, Name: "KB5035857"},
	}
	assert.Equal(t, want, report.ToCycloneDX().GetComponents())

	report.KBS = nil
	assert.Equal(t, want[:1], report.ToCycloneDX().GetComponents(), "a host without hotfixes")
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
		want := []Win32_QuickFixEngineering{{HotFixID: "KB5035857"}, {HotFixID: "KB5034441"}, {HotFixID: "KB5036909"}}
		read := hotfixes(want...)
		queryCtx, endQueries := context.WithTimeout(t.Context(), time.Hour)
		defer endQueries()
		kbs, err := c.queryHotfixes(queryCtx, read)
		require.NoError(t, err)
		assert.Equal(t, want, kbs)

		release := make(chan struct{})
		releaseHung := sync.OnceFunc(func() { close(release) })
		t.Cleanup(releaseHung)
		started := make(chan struct{}, 2)
		hung := func(_ string, dst interface{}, _ ...interface{}) error {
			if p, ok := dst.(*[]Win32_QuickFixEngineering); ok {
				*p = slices.Clone(want)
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

		time.AfterFunc(59*time.Minute, releaseHung)
		kbs, err = c.queryHotfixes(queryCtx, read)
		require.NoError(t, err, "a query runs once the hung one ends")
		assert.Equal(t, want, kbs)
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
			require.Equal(t, context.Canceled, err, "the error of a scan that had ended")
		}
		synctest.Wait()
		assert.Zero(t, queries.Load(), "scans that had ended started queries")
		_, err = c.queryHotfixes(queryCtx, read)
		require.NoError(t, err, "a query runs after scans that had ended")
	})
}

// TestScan checks that a scan waits for a slow query, and returns the hotfixes
// that WMI lists, the error alone of a query that fails after it read some, or
// an error that wraps that of its context when the query hangs.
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
		kbs := []Win32_QuickFixEngineering{{HotFixID: "KB5035857"}, {HotFixID: "KB5034441"}, {HotFixID: "KB5036909"}}
		setQuery(t, func(query string, dst interface{}, args ...interface{}) error {
			select {
			case <-time.After(59 * time.Minute):
			case <-t.Context().Done():
			}
			return hotfixes(kbs...)(query, dst, args...)
		})
		scanCtx, endScans := context.WithTimeout(t.Context(), time.Hour)
		defer endScans()
		result := c.Scan(scanCtx, nil, sbom.ScanOptions{})
		require.NoError(t, result.Error, "a query that ends before the deadline of its scan")
		assert.Equal(t, "wmi", result.GenerationMethod)
		assert.Equal(t, &Report{
			KBS:      kbs,
			version:  c.version,
			platform: c.platform,
			family:   c.family,
			build:    c.build,
			arch:     c.arch,
		}, result.Report)

		denied := errors.New("WBEM_E_ACCESS_DENIED")
		setQuery(t, func(query string, dst interface{}, args ...interface{}) error {
			return errors.Join(hotfixes(kbs...)(query, dst, args...), denied)
		})
		result = c.Scan(scanCtx, nil, sbom.ScanOptions{})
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
		go func() { done <- c.Scan(ctx, nil, sbom.ScanOptions{}) }()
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

// hotfixQuery is the query of every hotfix, by properties of the WMI class
// Win32_QuickFixEngineering.
const hotfixQuery = "SELECT Name, Status, HotFixID, Description FROM Win32_QuickFixEngineering "

// hotfixes returns a WMI query that lists kbs for hotfixQuery. It fails on
// another query, on connection arguments, as the default namespace holds the
// class, and, as wmi.Query does, on a destination passed by value.
func hotfixes(kbs ...Win32_QuickFixEngineering) func(string, interface{}, ...interface{}) error {
	return func(query string, dst interface{}, args ...interface{}) error {
		if query != hotfixQuery {
			return errors.New("query other than that of every hotfix: " + query)
		}
		if len(args) != 0 {
			return fmt.Errorf("query with connection arguments: %v", args)
		}
		p, ok := dst.(*[]Win32_QuickFixEngineering)
		if !ok {
			return errors.New("invalid entity type")
		}
		*p = slices.Clone(kbs)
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
// configuration, as OS scans whatever analyzers the configuration names,
// readies the WMI query, and reads the operating system that they report.
func TestInit(t *testing.T) {
	var c Collector
	cfg := config.NewMockWithOverrides(t, map[string]interface{}{
		"sbom.host.scan_timeout": 42,
		"sbom.host.analyzers":    []string{"languages"},
	})
	require.NoError(t, c.Init(cfg, option.None[workloadmeta.Component]()))
	assert.Equal(t, 42*time.Second, c.Options().Timeout)
	assert.True(t, c.Options().OSOnly())
	require.Equal(t, 1, cap(c.running))
	assert.Equal(t, reflect.ValueOf(wmi.Query).Pointer(), reflect.ValueOf(wmiQuery).Pointer(), "the scans run the WMI query of github.com/yusufpapurcu/wmi")

	setQuery(t, func(string, interface{}, ...interface{}) error { return nil })
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	result := c.Scan(ctx, nil, sbom.ScanOptions{})
	require.NoError(t, result.Error)
	version, err := winutil.GetWindowsBuildString()
	require.NoError(t, err)
	platform, family, _, err := host.PlatformInformation()
	require.NoError(t, err)
	build, err := host.KernelVersion()
	require.NoError(t, err)
	arch, err := host.KernelArch()
	require.NoError(t, err)
	assert.Equal(t, &Report{version: version, platform: platform, family: family, build: build, arch: arch}, result.Report)
}
