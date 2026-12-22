// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package sbom

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/golang-lru/v2/simplelru"
	"github.com/skydive-project/go-debouncer"
	"go.uber.org/atomic"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/security/config"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	sbomtypes "github.com/DataDog/datadog-agent/pkg/security/resolvers/sbom/types"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/tags"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// TestRefreshScanResetsStateForRescan checks that refreshing a workload clears
// its cached SBOM data, resets the SBOM to the pending state, and re-queues it
// for a scan. The state reset matters because analyzeWorkload drops any SBOM
// not in the pending state: a workload is left computed by its initial scan, so
// without the reset the refresh re-scan is silently discarded and the package
// fields keep reading the packages of the first scan.
func TestRefreshScanResetsStateForRescan(t *testing.T) {
	r := newScanResolver(t)
	dataCache := r.dataCache

	sbom := r.newSBOM("container-id", nil, "image:tag")
	sbom.state.Store(computedState)
	dataCache.unused.Add("image:tag", &Data{})

	r.refreshScan(sbom)

	if got := sbom.state.Load(); got != pendingState {
		t.Errorf("state = %d, want pendingState (%d)", got, pendingState)
	}
	if _, ok := dataCache.peek("image:tag"); ok {
		t.Errorf("cached SBOM data was not invalidated")
	}
	select {
	case queued := <-r.scanChan:
		if queued != sbom {
			t.Errorf("queued unexpected SBOM for re-scan")
		}
	default:
		t.Errorf("workload was not re-queued for a scan")
	}
}

// newScanResolver returns a resolver that queues the scans of its workloads
// for the tests to run.
func newScanResolver(t *testing.T) *Resolver {
	t.Helper()
	dataCache := newTestDataCache(t, 10)
	r := &Resolver{
		dataCache:      dataCache,
		scanChan:       make(chan *SBOM, 10),
		sbomsCacheHit:  atomic.NewUint64(0),
		sbomsCacheMiss: atomic.NewUint64(0),
	}
	sboms, err := simplelru.NewLRU(maxSBOMEntries, r.onSBOMEvicted)
	if err != nil {
		t.Fatalf("NewLRU: %v", err)
	}
	r.sboms = sboms
	return r
}

// TestRefreshScanKeepsQueuedWorkload checks that refreshing a container whose
// scan waits in the queue keeps the container and its scan.
func TestRefreshScanKeepsQueuedWorkload(t *testing.T) {
	for _, tt := range []struct {
		name  string
		queue func(*Resolver, *SBOM)
	}{
		{"first scan", func(r *Resolver, sbom *SBOM) { r.queueWorkload(sbom) }},
		{"rescan", func(r *Resolver, sbom *SBOM) {
			sbom.state.Store(computedState)
			r.refreshScan(sbom)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newScanResolver(t)
			sbom := r.newSBOM("container-id", nil, "image:tag")
			t.Cleanup(sbom.stop)
			tt.queue(r, sbom)

			r.refreshScan(sbom)

			if got := sbom.state.Load(); got != pendingState {
				t.Errorf("state = %d, want pendingState (%d)", got, pendingState)
			}
			if _, ok := r.sboms.Peek("container-id"); !ok {
				t.Errorf("the refresh dropped the queued container")
			}
			if n := len(r.scanChan); n != 1 {
				t.Errorf("%d scans queued, want 1", n)
			}
			if want := []containerutils.ContainerID{"container-id"}; !slices.Equal(r.pendingScan, want) {
				t.Errorf("pending scans = %v, want %v", r.pendingScan, want)
			}
		})
	}
}

// TestTriggerScanOnFullQueue checks that a container already queued keeps its
// place when the queue is full, while a container the queue cannot take goes.
func TestTriggerScanOnFullQueue(t *testing.T) {
	r := newScanResolver(t)
	for i := range scanQueueSize - 1 {
		r.pendingScan = append(r.pendingScan, containerutils.ContainerID(fmt.Sprintf("other-%d", i)))
	}
	queued := r.newSBOM("container-id", nil, "image:tag")
	late := r.newSBOM("late-container-id", nil, "image:tag")
	t.Cleanup(queued.stop)

	for _, sbom := range []*SBOM{queued, queued, late} {
		sbom.Lock()
		r.triggerScan(sbom)
		sbom.Unlock()
	}

	if _, ok := r.sboms.Peek("container-id"); !ok {
		t.Errorf("a full queue dropped the container it held")
	}
	if _, ok := r.sboms.Peek("late-container-id"); ok {
		t.Errorf("a full queue kept a container it could not take")
	}
	if n := len(r.scanChan); n != 1 {
		t.Errorf("%d scans queued, want 1", n)
	}
}

// newCacheResolver returns a resolver whose data cache holds 10 workloads.
func newCacheResolver(t *testing.T) *Resolver {
	return &Resolver{dataCache: newTestDataCache(t, 10)}
}

// TestRefreshSBOMSkipsStoppedSBOM checks that a refresh racing the deletion of
// its container starts no refresher, which nothing would stop.
func TestRefreshSBOMSkipsStoppedSBOM(t *testing.T) {
	r := newCacheResolver(t)
	r.cfg = &config.RuntimeSecurityConfig{SBOMResolverRefreshInterval: time.Hour}
	sboms, err := simplelru.NewLRU[containerutils.ContainerID, *SBOM](maxSBOMEntries, nil)
	if err != nil {
		t.Fatalf("NewLRU: %v", err)
	}
	r.sboms = sboms

	sbom := r.newSBOM("container-id", nil, "image")
	sbom.stop()
	if err := r.RefreshSBOM("container-id"); err != nil {
		t.Fatalf("RefreshSBOM: %v", err)
	}
	if sbom.refresher != nil {
		t.Errorf("a stopped SBOM got a refresher")
	}
}

// TestEvictedSBOMStopsUnderItsLock checks that an SBOM evicted while a lookup
// holds its lock stops once the lock is free.
func TestEvictedSBOMStopsUnderItsLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newCacheResolver(t)
		sboms, err := simplelru.NewLRU(1, r.onSBOMEvicted)
		if err != nil {
			t.Fatalf("NewLRU: %v", err)
		}
		r.sboms = sboms

		evicted := NewSBOM("evicted-container-id", nil, "image:tag")
		evicted.state.Store(computedState)
		sboms.Add(evicted.ContainerID, evicted)

		evicted.Lock()
		sboms.Add("container-id", NewSBOM("container-id", nil, "image:tag"))
		if evicted.state.Load() == stoppedState {
			t.Error("the evicted SBOM stopped under the lock of a lookup")
		}
		evicted.Unlock()
		synctest.Wait()

		evicted.Lock()
		defer evicted.Unlock()
		if evicted.state.Load() != stoppedState {
			t.Fatal("the evicted SBOM kept running")
		}
	})
}

// TestDeleteDuringScan checks that the deletion of a container returns while its
// scan holds the lock of its SBOM, which stops once the scan is over.
func TestDeleteDuringScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newCacheResolver(t)
		sboms, err := simplelru.NewLRU(1, r.onSBOMEvicted)
		if err != nil {
			t.Fatalf("NewLRU: %v", err)
		}
		r.sboms = sboms
		sbom := NewSBOM("container-id", nil, "image:tag")
		sbom.state.Store(computedState)
		sboms.Add(sbom.ContainerID, sbom)

		sbom.Lock()
		r.Delete(sbom.ContainerID)
		if r.sboms.Len() != 0 || sbom.state.Load() == stoppedState {
			t.Errorf("%d SBOMs and state %d during the scan, want none and %d", r.sboms.Len(), sbom.state.Load(), computedState)
		}
		sbom.Unlock()
		synctest.Wait()

		sbom.Lock()
		defer sbom.Unlock()
		if sbom.state.Load() != stoppedState {
			t.Error("the SBOM kept running after its scan")
		}
	})
}

// TestRefreshDuringScan checks that the refresh of a container whose scan runs
// leaves the lock of the other containers free, and queues a scan after it.
func TestRefreshDuringScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newScanResolver(t)
		sbom := r.newSBOM("container-id", nil, "image:tag")
		defer sbom.stop()
		sbom.state.Store(computedState)

		sbom.Lock()
		go r.refreshScan(sbom)
		synctest.Wait()
		if !r.sbomsLock.TryLock() {
			t.Fatal("the refresh holds the lock of every container during the scan")
		}
		r.sbomsLock.Unlock()
		sbom.Unlock()

		time.Sleep(scanCheckInterval)
		synctest.Wait()
		if n := len(r.scanChan); n != 1 || sbom.state.Load() != pendingState {
			t.Errorf("%d scans queued and state %d after the scan, want 1 and %d", n, sbom.state.Load(), pendingState)
		}
	})
}

// TestTriggerScanQueuesEveryWorkload checks that every SBOM entry the resolver
// holds can wait for its scan, as at a start on a host of many containers.
func TestTriggerScanQueuesEveryWorkload(t *testing.T) {
	r := newCacheResolver(t)
	sboms, err := simplelru.NewLRU(maxSBOMEntries, r.onSBOMEvicted)
	if err != nil {
		t.Fatalf("NewLRU: %v", err)
	}
	r.sboms = sboms
	r.scanChan = make(chan *SBOM, scanQueueSize)

	for i := range maxSBOMEntries {
		id := containerutils.ContainerID(fmt.Sprintf("container-%d", i))
		sbom := NewSBOM(id, nil, "image:tag")
		sboms.Add(id, sbom)
		sbom.Lock()
		r.triggerScan(sbom)
		sbom.Unlock()
	}

	if n := len(r.scanChan); n != maxSBOMEntries {
		t.Errorf("%d workloads queued for a scan, want %d", n, maxSBOMEntries)
	}
	if n := sboms.Len(); n != maxSBOMEntries {
		t.Errorf("%d SBOM entries left, want %d", n, maxSBOMEntries)
	}
}

// TestAnalyzeWorkloadReusesCachedDataAsComputed checks that a workload whose data
// landed in the cache while it was queued for a scan still ends up computed. Left
// pending, every package lookup for that container finds nothing, which is the
// fate of every replica of an image but the one that gets scanned.
func TestAnalyzeWorkloadReusesCachedDataAsComputed(t *testing.T) {
	dataCache := newTestDataCache(t, 10)
	r := &Resolver{
		dataCache:      dataCache,
		sbomsCacheHit:  atomic.NewUint64(0),
		sbomsCacheMiss: atomic.NewUint64(0),
	}

	dataCache.unused.Add("image:tag", newData([]sbomtypes.PackageWithInstalledFiles{{
		Package:        sbomtypes.Package{Name: "shadow-utils"},
		InstalledFiles: []string{"/usr/bin/su"},
	}}, false))

	sbom := NewSBOM("container-id", nil, "image:tag")
	t.Cleanup(sbom.stop)
	sbom.failedScans = 2

	if err := r.analyzeWorkload(sbom); err != nil {
		t.Fatalf("analyzeWorkload: %v", err)
	}
	if sbom.failedScans != 0 {
		t.Errorf("%d failed scans after the workload took the cached data, want 0", sbom.failedScans)
	}

	if !sbom.IsComputed() {
		t.Errorf("state = %d, want computedState (%d)", sbom.state.Load(), computedState)
	}
	if got := r.sbomsCacheHit.Load(); got != 1 {
		t.Errorf("cache hits = %d, want 1: the scan avoided while queued was not counted", got)
	}
	if got := r.sbomsCacheMiss.Load(); got != 0 {
		t.Errorf("cache misses = %d, want 0: the workload did not scan", got)
	}
}

// captureWarnings returns the buffer that the test logs its warnings to.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	logger, err := log.LoggerFromWriterWithMinLevelAndLvlMsgFormat(&logs, log.WarnLvl)
	if err != nil {
		t.Fatal(err)
	}
	previous := log.Default()
	t.Cleanup(func() { log.SetupLogger(previous, "debug") })
	log.SetupLogger(logger, "warn")
	return &logs
}

// packagesNamed returns the packages of a scan that lists names.
func packagesNamed(names ...string) []sbomtypes.PackageWithInstalledFiles {
	var pkgs []sbomtypes.PackageWithInstalledFiles
	for _, name := range names {
		pkgs = append(pkgs, sbomtypes.PackageWithInstalledFiles{Package: sbomtypes.Package{Name: name}, InstalledFiles: []string{"/bin/" + name}})
	}
	return pkgs
}

// packageNames returns the names of the packages that sbom holds.
func packageNames(sbom *SBOM) []string {
	var names []string
	for _, pkg := range sbom.data.packages {
		names = append(names, pkg.Name)
	}
	return names
}

// TestKeeps checks which packages stay after a scan cut by its deadline.
func TestKeeps(t *testing.T) {
	// report lists a package for each number of files.
	report := func(files ...int) []sbomtypes.PackageWithInstalledFiles {
		pkgs := make([]sbomtypes.PackageWithInstalledFiles, len(files))
		for i, n := range files {
			pkgs[i].InstalledFiles = make([]string, n)
		}
		return pkgs
	}
	for _, tt := range []struct {
		name    string
		has     []int
		partial bool
		listed  []int
		want    bool
	}{
		{"no package", nil, false, []int{1}, false},
		{"whole scan", []int{1}, false, []int{1, 1}, true},
		{"fewer packages", []int{1, 1}, true, []int{1}, true},
		{"fewer packages with as many files", []int{1, 0}, true, []int{1}, true},
		{"fewer packages with more files", []int{1, 1}, true, []int{5}, false},
		{"as many packages with fewer files", []int{1, 1}, true, []int{1, 0}, true},
		{"as many packages with more files", []int{1, 0}, true, []int{1, 1}, false},
		{"as many packages and files", []int{1, 1}, true, []int{1, 1}, false},
		{"more packages", []int{1}, true, []int{1, 0}, false},
	} {
		sbom := NewSBOM("container-id", nil, "image:tag")
		sbom.setReport(report(tt.has...))
		sbom.partial = tt.partial
		if got := sbom.keeps(report(tt.listed...)); got != tt.want {
			t.Errorf("%s: keeps() = %t, want %t", tt.name, got, tt.want)
		}
	}
}

// TestAnalyzeWorkloadOnCutScan checks that a container whose scan is cut by its
// deadline gets the packages it listed, for itself alone, and that a later cut
// scan replaces those of a shorter one and leaves those of a whole one.
func TestAnalyzeWorkloadOnCutScan(t *testing.T) {
	logs := captureWarnings(t)
	r := newScanResolver(t)
	r.sbomGenerations = atomic.NewUint64(0)
	r.failedSBOMGenerations = atomic.NewUint64(0)
	collector := &rootRecorder{}
	r.sbomCollector = collector
	r.scanWorkload = func(*SBOM) ([]sbomtypes.PackageWithInstalledFiles, error) {
		return r.generateSBOM(t.TempDir())
	}
	policies := 0
	r.SetPolicyGeneratorCallback(func(string, containerutils.ContainerID, *rules.PolicyDef) { policies++ })
	sbom := NewSBOM("container-id", nil, "image:tag")
	t.Cleanup(sbom.stop)

	const holds, keeps = "holds what its cut scan listed", "keeps the packages of its last scan"
	for _, step := range []struct {
		name     string
		shared   []string // by a whole scan of another container of the image
		found    []string
		err      error
		want     []string
		cached   int
		policies int
		log      string
	}{
		{"first scan cut", nil, []string{"a", "b"}, context.DeadlineExceeded, []string{"a", "b"}, 0, 0, holds},
		{"fewer packages", nil, []string{"c"}, context.DeadlineExceeded, []string{"a", "b"}, 0, 0, keeps},
		{"more packages", nil, []string{"a", "b", "c"}, context.DeadlineExceeded, []string{"a", "b", "c"}, 0, 0, holds},
		{"whole scan of another container", []string{"y"}, nil, nil, []string{"y"}, 1, 0, ""},
		{"cut after it", nil, []string{"a", "b", "c"}, context.DeadlineExceeded, []string{"y"}, 1, 0, keeps},
		{"whole scan", nil, []string{"z"}, nil, []string{"z"}, 1, 1, ""},
		{"cut after a whole scan", nil, []string{"a", "b", "c"}, context.DeadlineExceeded, []string{"z"}, 1, 1, keeps},
	} {
		collector.report = packagesNamed(step.found...)
		collector.err = step.err
		r.removeSBOMData("image:tag")
		if step.shared != nil {
			r.dataCache.unused.Add("image:tag", newData(packagesNamed(step.shared...), false))
		}
		sbom.state.Store(pendingState)
		logs.Reset()

		if err := r.analyzeWorkload(sbom); err != nil {
			t.Fatalf("%s: analyzeWorkload: %v", step.name, err)
		}
		if got := packageNames(sbom); !sbom.IsComputed() || !slices.Equal(got, step.want) {
			t.Errorf("%s: state = %d, packages = %v, want %v", step.name, sbom.state.Load(), got, step.want)
		}
		if used, unused := r.dataCache.lens(); used+unused != step.cached {
			t.Errorf("%s: the cache holds %d scans, want %d", step.name, used+unused, step.cached)
		}
		if policies != step.policies {
			t.Errorf("%s: the image got %d policies, want %d", step.name, policies, step.policies)
		}
		if got := logs.String(); !strings.Contains(got, step.log) || (step.log == "") != (got == "") {
			t.Errorf("%s: logs = %q, want %q", step.name, got, step.log)
		}
	}
}

// TestDoScanOnCutScan checks that doScan returns what a scan cut by its deadline
// listed in the root of the container.
func TestDoScanOnCutScan(t *testing.T) {
	pid := uint32(os.Getpid())
	const id = containerutils.ContainerID("container-id")

	r := newScanResolver(t)
	r.findCGroup = func(uint32, uint32) (containerutils.ContainerID, utils.CGroupContext, string, error) {
		return id, utils.CGroupContext{}, "", nil
	}
	r.hostRootDevice, r.hostRootInode = tempRoot(t)
	r.sbomGenerations = atomic.NewUint64(0)
	r.failedSBOMGenerations = atomic.NewUint64(0)
	r.sbomCollector = &rootRecorder{
		report: []sbomtypes.PackageWithInstalledFiles{{Package: sbomtypes.Package{Name: "gzip"}}},
		err:    context.DeadlineExceeded,
	}
	container := model.ContainerContext{ContainerID: id}
	sbom := NewSBOM(id, cgroupModel.NewCacheEntry(container, model.CGroupContext{}, pid), "image:tag")
	t.Cleanup(sbom.stop)

	report, err := r.doScan(sbom)
	if !errors.Is(err, context.DeadlineExceeded) || len(report) != 1 {
		t.Errorf("doScan() = %+v, %v, want the package listed and %v", report, err, context.DeadlineExceeded)
	}
	if want := isUsrMerged(utils.ProcRootPath(pid)); sbom.usrMerged != want {
		t.Errorf("usrMerged = %t, want %t", sbom.usrMerged, want)
	}
}

// TestAnalyzeWorkloadSkipsStoppedWorkload checks that a workload stopped while it was
// queued for a scan is left alone, as a stopped workload is unreachable from the
// resolver and its container is gone.
func TestAnalyzeWorkloadSkipsStoppedWorkload(t *testing.T) {
	dataCache := newTestDataCache(t, 10)
	r := &Resolver{
		dataCache:      dataCache,
		sbomsCacheHit:  atomic.NewUint64(0),
		sbomsCacheMiss: atomic.NewUint64(0),
	}

	dataCache.unused.Add("image:tag", newData([]sbomtypes.PackageWithInstalledFiles{{
		Package:        sbomtypes.Package{Name: "shadow-utils"},
		InstalledFiles: []string{"/usr/bin/su"},
	}}, false))

	sbom := NewSBOM("container-id", nil, "image:tag")
	sbom.stop()
	t.Cleanup(sbom.stop)

	if err := r.analyzeWorkload(sbom); err != nil {
		t.Fatalf("analyzeWorkload: %v", err)
	}

	if got := sbom.state.Load(); got != stoppedState {
		t.Errorf("state = %d, want stoppedState (%d)", got, stoppedState)
	}
	if sbom.IsComputed() || sbom.cached {
		t.Errorf("the stopped workload took the cached data")
	}
}

// TestQueueWorkloadSharesDataOfRunningImage checks that a new container shares the
// scan of its running image, however many other images the host ran since.
func TestQueueWorkloadSharesDataOfRunningImage(t *testing.T) {
	r := newCacheResolver(t)
	r.dataCache = newTestDataCache(t, 1)
	r.scanChan = make(chan *SBOM, 1)
	r.sbomsCacheHit = atomic.NewUint64(0)

	running := &Data{}
	r.dataCache.add("image-x", running)
	for _, other := range []workloadKey{"image-y", "image-z"} {
		r.dataCache.add(other, &Data{})
		r.dataCache.release(other)
	}

	sbom := NewSBOM("container-id", nil, "image-x")
	t.Cleanup(sbom.stop)
	r.queueWorkload(sbom)

	if !sbom.IsComputed() || sbom.data != running {
		t.Errorf("state = %d, data = %p, want the data of the running image, %p", sbom.state.Load(), sbom.data, running)
	}
	if len(r.scanChan) != 0 {
		t.Errorf("the container was queued for a scan")
	}
}

// TestDeleteReleasesSharedData checks that the data of an image stays in use until
// its last container leaves, then serves the next container from the cache.
func TestDeleteReleasesSharedData(t *testing.T) {
	r := newCacheResolver(t)
	sboms, err := simplelru.NewLRU(10, r.onSBOMEvicted)
	if err != nil {
		t.Fatalf("NewLRU: %v", err)
	}
	r.sboms = sboms
	r.scanChan = make(chan *SBOM, 1)
	r.sbomsCacheHit = atomic.NewUint64(0)

	scanned := &Data{}
	r.dataCache.unused.Add("image-k", scanned)

	for _, id := range []containerutils.ContainerID{"a", "b"} {
		sbom := NewSBOM(id, nil, "image-k")
		sboms.Add(id, sbom)
		r.queueWorkload(sbom)
	}
	if users := r.dataCache.users("image-k"); users != 2 {
		t.Fatalf("image-k has %d users, want 2", users)
	}

	r.Delete("a")
	if used, unused := r.dataCache.lens(); r.dataCache.users("image-k") != 1 || used != 1 || unused != 0 {
		t.Fatalf("after a leaves: %d users, %d used and %d unused keys, want image-k used by b", r.dataCache.users("image-k"), used, unused)
	}

	r.Delete("b")
	if used, unused := r.dataCache.lens(); used != 0 || unused != 1 {
		t.Fatalf("after b leaves: %d used and %d unused keys, want image-k unused", used, unused)
	}

	sbom := NewSBOM("c", nil, "image-k")
	t.Cleanup(sbom.stop)
	r.queueWorkload(sbom)
	if !sbom.IsComputed() || sbom.data != scanned || len(r.scanChan) != 0 {
		t.Errorf("state = %d, data = %p, %d queued scans, want the unused data, %p, without a scan", sbom.state.Load(), sbom.data, len(r.scanChan), scanned)
	}
}

// TestEvictedSBOMReleasesData checks that an SBOM evicted to make room releases
// the data of its image.
func TestEvictedSBOMReleasesData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newCacheResolver(t)
		sboms, err := simplelru.NewLRU(1, r.onSBOMEvicted)
		if err != nil {
			t.Fatalf("NewLRU: %v", err)
		}
		r.sboms = sboms
		r.sbomsCacheHit = atomic.NewUint64(0)

		r.dataCache.unused.Add("image-k", &Data{})
		evicted := NewSBOM("evicted", nil, "image-k")
		sboms.Add(evicted.ContainerID, evicted)
		r.queueWorkload(evicted)

		sboms.Add("other", NewSBOM("other", nil, "image-o"))
		synctest.Wait()

		if used, unused := r.dataCache.lens(); used != 0 || unused != 1 {
			t.Errorf("image-k has %d users after the eviction of its container, want 0", r.dataCache.users("image-k"))
		}
	})
}

// TestSetScanLeavesEmptyScanUncached checks that an empty scan, as a failing
// scanner returns, serves its container and stays out of the cache.
func TestSetScanLeavesEmptyScanUncached(t *testing.T) {
	r := newCacheResolver(t)

	sbom := NewSBOM("container-id", nil, "image-k")
	t.Cleanup(sbom.stop)
	before := sbom.data
	sbom.Lock()
	r.setScan(sbom, nil, "", true)
	sbom.Unlock()

	if sbom.data == before || sbom.cached {
		t.Errorf("replaced the data: %v, cached = %v, want new data kept out of the cache", sbom.data != before, sbom.cached)
	}
	if _, ok := r.dataCache.acquire("image-k"); ok {
		t.Errorf("the empty scan was cached")
	}
}

// TestStopLeavesBusyRefresher checks that stopping an SBOM returns while its
// refresher is busy. Its callback takes the locks the callers of stop hold, so
// waiting for it deadlocked the resolver. A debouncer started after stop
// returns stands for a busy one.
func TestStopLeavesBusyRefresher(t *testing.T) {
	refresher := debouncer.New(time.Hour, func() {})

	sbom := NewSBOM("container-id", nil, "image:tag")
	sbom.refresher = refresher

	stopped := make(chan struct{})
	go func() {
		sbom.stop()
		close(stopped)
	}()

	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("stop waited for its busy refresher")
	}

	// The refresher takes the Stop that stop left pending, and ends.
	refresher.Start()
}

// TestRefreshScanDeleted checks that a refresh still running after its container
// was deleted leaves its SBOM as it is, stopped or about to stop, keeps the
// cached data of the image for its other containers, and leaves the scan queue
// to a container that is back under the same ID.
func TestRefreshScanDeleted(t *testing.T) {
	for _, state := range []int64{stoppedState, computedState} {
		t.Run(fmt.Sprintf("state %d", state), func(t *testing.T) {
			r := newScanResolver(t)
			deleted := NewSBOM("container-id", nil, "image:tag")
			t.Cleanup(deleted.stop)
			deleted.state.Store(state)
			r.dataCache.unused.Add("image:tag", &Data{})
			r.refreshScan(deleted)
			if n := len(r.scanChan); n != 0 {
				t.Errorf("%d scans queued for the deleted container, want 0", n)
			}

			again := r.newSBOM("container-id", nil, "image:tag")
			t.Cleanup(again.stop)

			r.refreshScan(deleted)
			if got := deleted.state.Load(); got != state {
				t.Errorf("state = %d, want %d", got, state)
			}
			if _, ok := r.dataCache.peek("image:tag"); !ok {
				t.Errorf("the deleted container dropped the cached data of its image")
			}

			r.refreshScan(again)
			if n := len(r.scanChan); n != 1 {
				t.Fatalf("%d scans queued, want 1", n)
			}
			if queued := <-r.scanChan; queued != again {
				t.Errorf("the deleted container was queued for a scan")
			}
		})
	}
}

// imageWorkloadmeta knows the image ID of the containers in images.
type imageWorkloadmeta struct {
	workloadmeta.Component
	images map[string]string
}

func (w imageWorkloadmeta) GetContainer(id string) (*workloadmeta.Container, error) {
	if image, ok := w.images[id]; ok {
		return &workloadmeta.Container{Image: workloadmeta.ContainerImage{ID: image}}, nil
	}
	return nil, fmt.Errorf("container %q not found", id)
}

// TestWorkloadKeyOf checks that containers share a scan by image ID, and that a
// container of an unknown image keeps its scan to itself.
func TestWorkloadKeyOf(t *testing.T) {
	r := &Resolver{wmeta: imageWorkloadmeta{images: map[string]string{"from-wmeta": "sha256:wmeta"}}}
	byName := []string{"image_name:nginx", "image_tag:latest"}

	for _, tc := range []struct {
		name string
		id   containerutils.ContainerID
		tags []string
		want workloadKey
	}{
		{"image ID tag", "tagged", append([]string{"image_id:sha256:tag"}, byName...), "sha256:tag"},
		{"image ID from workloadmeta", "from-wmeta", byName, "sha256:wmeta"},
		{"unknown image", "unknown", byName, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := r.workloadKeyOf(tc.id, &tags.Workload{Tags: tc.tags}); got != tc.want {
				t.Errorf("workloadKeyOf = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("no workloadmeta", func(t *testing.T) {
		r := &Resolver{}
		if got := r.workloadKeyOf("unknown", &tags.Workload{Tags: byName}); got != "unknown" {
			t.Errorf("workloadKeyOf = %q, want %q", got, "unknown")
		}
	})
}

// ownRoot returns the device and the inode of the root of the test process.
func ownRoot(t *testing.T) (dev, ino uint64) {
	t.Helper()

	stat, err := utils.UnixStat(utils.ProcRootPath(uint32(os.Getpid())))
	if err != nil {
		t.Fatalf("stat of the root of the test process: %v", err)
	}
	return stat.Dev, stat.Ino
}

// tempRoot returns the device and the inode of a fresh directory, standing for
// a foreign root.
func tempRoot(t *testing.T) (dev, ino uint64) {
	t.Helper()

	stat, err := utils.UnixStat(t.TempDir())
	if err != nil {
		t.Fatalf("stat of a temporary directory: %v", err)
	}
	return stat.Dev, stat.Ino
}

// newHostSBOMResolver returns a resolver whose host SBOM is computed and holds
// util-linux, the owner of /usr/bin/su and of its documentation directory. The
// host root is the root of the test process.
func newHostSBOMResolver(t *testing.T) *Resolver {
	t.Helper()

	r := &Resolver{}

	r.hostRootDevice, r.hostRootInode = ownRoot(t)

	r.hostSBOM = NewSBOM("", nil, "")
	r.hostSBOM.setReport([]sbomtypes.PackageWithInstalledFiles{{
		Package:        sbomtypes.Package{Name: "util-linux", Version: "2.40.4"},
		InstalledFiles: []string{"/usr/bin/su", "/usr/share/doc/util-linux"},
	}})
	r.hostSBOM.state.Store(computedState)
	t.Cleanup(r.hostSBOM.stop)

	return r
}

// hostAccess returns the test process, a process with an empty container ID,
// running /usr/bin/su, setuid, as the host runs it.
func hostAccess() (*model.ProcessContext, *model.FileEvent) {
	pc := &model.ProcessContext{}
	pc.Pid = uint32(os.Getpid())

	file := &model.FileEvent{}
	file.SetPathnameStr("/usr/bin/su")
	file.Mode = 04755
	return pc, file
}

// TestLookupPackage checks that a lookup, as the package fields of a CWS event
// make, returns the package of a host file.
func TestLookupPackage(t *testing.T) {
	r := newHostSBOMResolver(t)

	pc, file := hostAccess()
	pkg := r.LookupPackage(pc, file)
	if pkg == nil || pkg.Name != "util-linux" {
		t.Fatalf("package = %+v, want util-linux", pkg)
	}
}

// TestHostPackageVersion checks that a systemd service takes the version of the
// host package of its unit file. dpkg lists the units of Debian under /lib,
// which a merged /usr makes an alias of the path the tags resolver asks for.
func TestHostPackageVersion(t *testing.T) {
	r := newHostSBOMResolver(t)
	r.hostSBOM.usrMerged = true
	r.hostSBOM.setReport([]sbomtypes.PackageWithInstalledFiles{{
		Package:        sbomtypes.Package{Name: "openssh-server", Epoch: 1, Version: "9.9p1", Release: "3"},
		InstalledFiles: []string{"/lib/systemd/system/ssh.service"},
	}})

	for path, want := range map[string]string{
		"/usr/lib/systemd/system/ssh.service":       "9.9p1",
		"/usr/lib/systemd/system/transient.service": "",
	} {
		if got := r.HostPackageVersion(path); got != want {
			t.Errorf("version of %s = %q, want %q", path, got, want)
		}
	}
}

// TestHostPackageVersionWithoutHostSBOM checks that the version is empty while
// the host index is off, which the tags resolver turns into version:latest.
func TestHostPackageVersionWithoutHostSBOM(t *testing.T) {
	r := newCacheResolver(t)
	if got := r.HostPackageVersion("/usr/lib/systemd/system/ssh.service"); got != "" {
		t.Errorf("version = %q without a host SBOM, want empty", got)
	}
}

// noFingerprint gives a test package scanner the fingerprint of a root whose
// package databases are unknown.
type noFingerprint struct{}

func (noFingerprint) Fingerprint(string) string { return "" }

// rootRecorder is a package scanner that records the root it was given and
// finds the packages of report there, with the error err.
type rootRecorder struct {
	noFingerprint
	root   string
	report []sbomtypes.PackageWithInstalledFiles
	err    error
}

func (s *rootRecorder) ScanInstalledPackages(_ context.Context, root string) ([]sbomtypes.PackageWithInstalledFiles, error) {
	s.root = root
	return s.report, s.err
}

// TestStartIndexesHostThroughInitRoot checks that the host packages are read
// through the root of init, as those of a container are read through the root
// of one of its processes. A containerized system-probe sees its own image at
// /, and HOST_ROOT, here pointing elsewhere, may be unset.
func TestStartIndexesHostThroughInitRoot(t *testing.T) {
	t.Setenv("HOST_ROOT", t.TempDir())

	scanner := &rootRecorder{}
	r := &Resolver{
		cfg:                   &config.RuntimeSecurityConfig{SBOMResolverHostEnabled: true},
		sbomCollector:         scanner,
		sbomGenerations:       atomic.NewUint64(0),
		failedSBOMGenerations: atomic.NewUint64(0),
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(r.hostSBOM.stop)

	if want := utils.ProcRootPath(1); scanner.root != want {
		t.Errorf("host scanned at %q, want %q", scanner.root, want)
	}
	if !r.hostSBOM.IsComputed() {
		t.Errorf("host SBOM left uncomputed")
	}
}

// TestOnHostRoot checks that a process counts as a host process when its root
// is the root of the host, or when it is gone before its root can be read.
func TestOnHostRoot(t *testing.T) {
	pid := uint32(os.Getpid())

	r := &Resolver{}
	r.hostRootDevice, r.hostRootInode = ownRoot(t)
	if !r.onHostRoot(pid) {
		t.Errorf("the test process, on the host root, counts as foreign")
	}
	if !r.onHostRoot(math.MaxUint32) {
		t.Errorf("a process gone before its root was read counts as foreign")
	}

	r.hostRootDevice, r.hostRootInode = tempRoot(t)
	if r.onHostRoot(pid) {
		t.Errorf("the test process counts as a host process with the host root elsewhere")
	}
}

// TestLookupPackageSkipsForeignRoot checks that LookupPackage returns nil for a
// process with an empty container ID on a root of its own, as in a system
// container or a snap.
func TestLookupPackageSkipsForeignRoot(t *testing.T) {
	r := newHostSBOMResolver(t)
	r.hostRootDevice, r.hostRootInode = tempRoot(t)

	pc, file := hostAccess()
	if pkg := r.LookupPackage(pc, file); pkg != nil {
		t.Errorf("package = %+v, want none for a process on a root of its own", pkg)
	}
}

// TestRefreshScanRescansHost checks that a refresh of the host scans the host
// packages again in place, outside the queue and the cache of the workload
// scans.
func TestRefreshScanRescansHost(t *testing.T) {
	dataCache := newTestDataCache(t, 10)

	r := newHostSBOMResolver(t)
	r.dataCache = dataCache
	r.scanChan = make(chan *SBOM, 1)
	r.sbomGenerations = atomic.NewUint64(0)
	r.failedSBOMGenerations = atomic.NewUint64(0)

	utilLinux := sbomtypes.PackageWithInstalledFiles{
		Package:        sbomtypes.Package{Name: "util-linux", Version: "2.40.4"},
		InstalledFiles: []string{"/usr/bin/su"},
	}
	r.hostSBOM.setReport([]sbomtypes.PackageWithInstalledFiles{utilLinux, {
		Package:        sbomtypes.Package{Name: "gzip", Version: "1.12"},
		InstalledFiles: []string{"/usr/bin/gzip"},
	}})

	r.sbomCollector = &rootRecorder{report: []sbomtypes.PackageWithInstalledFiles{utilLinux, {
		Package:        sbomtypes.Package{Name: "gzip", Version: "1.13"},
		InstalledFiles: []string{"/usr/bin/gzip"},
	}}}
	r.refreshScan(r.hostSBOM)

	pkgs := r.hostSBOM.data.packages
	if len(pkgs) != 2 || pkgs[0].Name != "util-linux" || pkgs[1].Version != "1.13" {
		t.Fatalf("host packages = %+v, want util-linux and gzip 1.13, from the new scan", pkgs)
	}
	pc, file := hostAccess()
	file.SetPathnameStr("/usr/bin/gzip")
	if pkg := r.LookupPackage(pc, file); pkg == nil || pkg.Version != "1.13" {
		t.Errorf("package of /usr/bin/gzip = %+v, want gzip 1.13", pkg)
	}
	if !r.hostSBOM.IsComputed() {
		t.Errorf("state = %d, want computedState (%d)", r.hostSBOM.state.Load(), computedState)
	}
	if len(r.scanChan) != 0 {
		t.Errorf("the host was queued as a workload")
	}
	if used, unused := dataCache.lens(); used+unused != 0 {
		t.Errorf("the host entered the workload cache")
	}
}

// TestScanHostOnEmptyScan checks a rescan that finds no package. Over an index
// holding packages it fails, as a package scanner that fails finds none, and
// leaves the index as it was. Over the empty index of a host without package
// databases it succeeds. Either way, the next check leaves the host packages
// until their databases change.
func TestScanHostOnEmptyScan(t *testing.T) {
	tests := []struct {
		name    string
		indexed []sbomtypes.PackageWithInstalledFiles
		wantErr bool
	}{
		{
			name: "packages indexed",
			indexed: []sbomtypes.PackageWithInstalledFiles{{
				Package:        sbomtypes.Package{Name: "util-linux", Version: "2.40.4"},
				InstalledFiles: []string{"/usr/bin/su"},
			}},
			wantErr: true,
		},
		{name: "no package database"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newHostSBOMResolver(t)
			r.sbomGenerations = atomic.NewUint64(0)
			r.failedSBOMGenerations = atomic.NewUint64(0)
			r.sbomCollector = &rootRecorder{}
			r.hostSBOM.setReport(tt.indexed)
			data := r.hostSBOM.data

			err := r.scanHost()
			if (err != nil) != tt.wantErr {
				t.Errorf("scanHost() = %v, want an error: %t", err, tt.wantErr)
			}
			if tt.wantErr && r.hostSBOM.data != data {
				t.Errorf("the scan replaced the index with an empty one")
			}
			if r.hostChanged(time.Now()) {
				t.Errorf("the next check scans again, with the package databases unchanged")
			}
		})
	}
}

// TestScanHostOnCutScan checks that a scan of the host packages cut by its
// deadline fills an empty index and replaces the packages of a shorter one, and
// that it leaves those of a whole scan.
func TestScanHostOnCutScan(t *testing.T) {
	logs := captureWarnings(t)
	r := newHostSBOMResolver(t)
	r.sbomGenerations = atomic.NewUint64(0)
	r.failedSBOMGenerations = atomic.NewUint64(0)
	collector := &rootRecorder{}
	r.sbomCollector = collector
	r.hostSBOM.setReport(nil)
	r.hostSBOM.state.Store(pendingState)

	for _, step := range []struct {
		name  string
		found []string
		err   error
		want  []string
		kept  bool
	}{
		{"first scan cut", []string{"a", "b"}, context.DeadlineExceeded, []string{"a", "b"}, false},
		{"fewer packages", []string{"c"}, context.DeadlineExceeded, []string{"a", "b"}, true},
		{"more packages", []string{"a", "b", "c"}, context.DeadlineExceeded, []string{"a", "b", "c"}, false},
		{"whole scan", []string{"z"}, nil, []string{"z"}, false},
		{"cut after a whole scan", []string{"a", "b", "c"}, context.DeadlineExceeded, []string{"z"}, true},
	} {
		collector.report = packagesNamed(step.found...)
		collector.err = step.err
		logs.Reset()

		var want error
		if step.kept {
			want = context.DeadlineExceeded
		}
		if err := r.scanHost(); !errors.Is(err, want) {
			t.Errorf("%s: scanHost() = %v, want %v", step.name, err, want)
		}
		if got := packageNames(r.hostSBOM); !r.hostSBOM.IsComputed() || !slices.Equal(got, step.want) {
			t.Errorf("%s: state = %d, packages = %v, want %v", step.name, r.hostSBOM.state.Load(), got, step.want)
		}
		cut := step.err != nil && !step.kept
		if got := strings.Contains(logs.String(), "the sbom of the host holds what its cut scan listed"); got != cut {
			t.Errorf("%s: logs = %q", step.name, logs.String())
		}
	}
}

// fingerprinted is a package scanner finding the packages of report in a root
// whose package databases have fingerprint.
type fingerprinted struct {
	rootRecorder
	fingerprint string
}

func (s *fingerprinted) Fingerprint(string) string { return s.fingerprint }

// TestRootFingerprint checks that the fingerprint of a container comes from a
// process of the container on a root of its own.
func TestRootFingerprint(t *testing.T) {
	const id = containerutils.ContainerID("container-id")
	pid := uint32(os.Getpid())
	ownDev, ownIno := ownRoot(t)
	otherDev, otherIno := tempRoot(t)
	for _, tt := range []struct {
		name     string
		of       containerutils.ContainerID // container of the process
		err      error                      // of the lookup of that container
		dev, ino uint64                     // of the root of the host
		want     string
	}{
		{"container", id, nil, otherDev, otherIno, "dbs"},
		{"process of another container", "other", nil, otherDev, otherIno, ""},
		{"process gone", id, os.ErrNotExist, otherDev, otherIno, ""},
		{"process on the root of the host", id, nil, ownDev, ownIno, ""},
	} {
		r := &Resolver{sbomCollector: &fingerprinted{fingerprint: "dbs"}, hostRootDevice: tt.dev, hostRootInode: tt.ino}
		r.findCGroup = func(p, _ uint32) (containerutils.ContainerID, utils.CGroupContext, string, error) {
			if p != pid {
				return "", utils.CGroupContext{}, "", os.ErrNotExist
			}
			return tt.of, utils.CGroupContext{}, "", tt.err
		}
		cgroup := cgroupModel.NewCacheEntry(model.ContainerContext{ContainerID: id}, model.CGroupContext{}, pid)
		cgroup.AddPID(pid - 1) // gone, and looked up first
		if got := r.rootFingerprint(NewSBOM(id, cgroup, "image:tag")); got != tt.want {
			t.Errorf("%s: fingerprint = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestRescanHostOnCheck checks that a check of the host package databases scans
// the host packages again when the fingerprint of the databases changed since
// the last scan, or when that scan is an hour old, and leaves them otherwise.
func TestRescanHostOnCheck(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name        string
		fingerprint string    // fingerprint of the databases the last scan read
		scanned     time.Time // time of the last scan
		wantScans   uint64
	}{
		{name: "unchanged", fingerprint: "dbs", scanned: now.Add(-time.Minute)},
		{name: "databases changed", fingerprint: "old", scanned: now.Add(-time.Minute), wantScans: 1},
		{name: "hour old", fingerprint: "dbs", scanned: now.Add(-hostRescanInterval), wantScans: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newHostSBOMResolver(t)
			r.sbomGenerations = atomic.NewUint64(0)
			r.failedSBOMGenerations = atomic.NewUint64(0)
			r.sbomCollector = &fingerprinted{
				rootRecorder: rootRecorder{report: []sbomtypes.PackageWithInstalledFiles{{
					Package:        sbomtypes.Package{Name: "gzip", Version: "1.13"},
					InstalledFiles: []string{"/usr/bin/gzip"},
				}}},
				fingerprint: "dbs",
			}
			r.hostFingerprint, r.hostScanned = tt.fingerprint, tt.scanned

			ctx, cancel := context.WithCancel(context.Background())
			tick := make(chan time.Time)
			done := make(chan struct{})
			go func() {
				r.rescanHost(ctx, tick)
				close(done)
			}()
			tick <- now
			cancel()
			<-done

			if n := r.sbomGenerations.Load(); n != tt.wantScans {
				t.Errorf("%d scans of the host packages, want %d", n, tt.wantScans)
			}
			if r.hostFingerprint != "dbs" {
				t.Errorf("fingerprint = %q, want %q, that of the databases", r.hostFingerprint, "dbs")
			}
		})
	}
}

// writingScanner is a package scanner finding gzip in a root whose package
// databases change while it reads them.
type writingScanner struct {
	fingerprint string
}

func (s *writingScanner) Fingerprint(string) string { return s.fingerprint }

func (s *writingScanner) ScanInstalledPackages(context.Context, string) ([]sbomtypes.PackageWithInstalledFiles, error) {
	s.fingerprint = "written"
	return []sbomtypes.PackageWithInstalledFiles{{
		Package:        sbomtypes.Package{Name: "gzip", Version: "1.13"},
		InstalledFiles: []string{"/usr/bin/gzip"},
	}}, nil
}

// TestScanHostFingerprintsBeforeScan checks that a scan of the host packages
// keeps the fingerprint the package databases had before it read them, so that
// a write while it reads them makes the next check scan again.
func TestScanHostFingerprintsBeforeScan(t *testing.T) {
	r := newHostSBOMResolver(t)
	r.sbomGenerations = atomic.NewUint64(0)
	r.failedSBOMGenerations = atomic.NewUint64(0)
	r.sbomCollector = &writingScanner{fingerprint: "read"}

	if err := r.scanHost(); err != nil {
		t.Fatalf("scanHost: %v", err)
	}
	if r.hostFingerprint != "read" {
		t.Errorf("fingerprint = %q, want %q, from before the scan read the databases", r.hostFingerprint, "read")
	}
	if !r.hostChanged(time.Now()) {
		t.Errorf("the check missed the write made while the scan read the databases")
	}
}

// blockingScanner is a package scanner that signals each scan it starts and
// finishes it, finding gzip, once release is closed.
type blockingScanner struct {
	noFingerprint
	started chan struct{}
	release chan struct{}
}

func (s *blockingScanner) ScanInstalledPackages(context.Context, string) ([]sbomtypes.PackageWithInstalledFiles, error) {
	s.started <- struct{}{}
	<-s.release
	return []sbomtypes.PackageWithInstalledFiles{{
		Package:        sbomtypes.Package{Name: "gzip", Version: "1.13"},
		InstalledFiles: []string{"/usr/bin/gzip"},
	}}, nil
}

// TestScanHostHoldsScanLock checks that a scan of the host packages holds the
// scan lock from the read of the package databases to the swap of the index,
// so the scan that read last swaps last.
func TestScanHostHoldsScanLock(t *testing.T) {
	r := newHostSBOMResolver(t)
	r.sbomGenerations = atomic.NewUint64(0)
	r.failedSBOMGenerations = atomic.NewUint64(0)
	scanner := &blockingScanner{started: make(chan struct{}), release: make(chan struct{})}
	r.sbomCollector = scanner

	done := make(chan error)
	go func() {
		done <- r.scanHost()
	}()
	<-scanner.started

	if r.hostScanLock.TryLock() {
		r.hostScanLock.Unlock()
		t.Errorf("the scan lock was free while the scan read the package databases")
	}

	close(scanner.release)
	if err := <-done; err != nil {
		t.Fatalf("scanHost: %v", err)
	}
	if !r.hostScanLock.TryLock() {
		t.Fatalf("the scan kept the scan lock")
	}
	r.hostScanLock.Unlock()
}

// TestDataKeyedByPackageDatabases checks that containers of an image share a scan
// when their package databases match, and scan their own root otherwise.
func TestDataKeyedByPackageDatabases(t *testing.T) {
	r := &Resolver{dataCache: newTestDataCache(t, 10)}
	report := []sbomtypes.PackageWithInstalledFiles{{
		Package:        sbomtypes.Package{Name: "openssl", Version: "3.0.15"},
		InstalledFiles: []string{"/usr/bin/openssl"},
	}}

	upgraded := NewSBOM("upgraded", nil, "image")
	t.Cleanup(upgraded.stop)
	r.setScan(upgraded, report, "upgraded-dbs", true)

	pristine := NewSBOM("pristine", nil, "image")
	t.Cleanup(pristine.stop)
	if r.acquireData(pristine, "image-dbs") {
		t.Errorf("a container got the data of a container of its image with other package databases")
	}

	twin := NewSBOM("twin", nil, "image")
	t.Cleanup(twin.stop)
	if !r.acquireData(twin, "upgraded-dbs") || twin.data != upgraded.data {
		t.Errorf("a container missed the data of a container of its image with the same package databases")
	}

	upgraded.Lock()
	r.stopSBOM(upgraded)
	upgraded.Unlock()
	twin.Lock()
	r.stopSBOM(twin)
	twin.Unlock()
	key := dataKey("image", "upgraded-dbs")
	if n := r.dataCache.users(key); n != 0 {
		t.Errorf("%d users of the data after its containers stopped, want 0", n)
	}
	if _, ok := r.dataCache.peek(key); !ok {
		t.Errorf("the data of the stopped containers left the cache instead of waiting unused")
	}
}

// TestRescanKeepsScanOfOldDatabases checks that a container whose package
// databases changed leaves the scan of the old ones cached for its siblings.
func TestRescanKeepsScanOfOldDatabases(t *testing.T) {
	for _, tc := range []struct {
		name        string
		fingerprint string // of the databases the rescan finds
		kept        bool   // whether a sibling on the old databases finds their scan
	}{
		{"databases changed", "upgraded-dbs", true},
		{"databases unchanged", "image-dbs", false},
		{"databases unknown", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newScanResolver(t)
			report := []sbomtypes.PackageWithInstalledFiles{{
				Package:        sbomtypes.Package{Name: "gzip"},
				InstalledFiles: []string{"/usr/bin/gzip"},
			}}

			changed := r.newSBOM("changed", nil, "image")
			t.Cleanup(changed.stop)
			changed.Lock()
			r.setScan(changed, report, "image-dbs", true)
			changed.Unlock()
			changed.state.Store(computedState)

			r.rescan(changed, tc.fingerprint)
			if got := changed.state.Load(); got != pendingState || len(r.scanChan) != 1 {
				t.Errorf("state = %d with %d scans queued, want pendingState and one scan", got, len(r.scanChan))
			}

			sibling := NewSBOM("sibling", nil, "image")
			t.Cleanup(sibling.stop)
			sibling.Lock()
			found := r.acquireData(sibling, "image-dbs")
			sibling.Unlock()
			if found != tc.kept {
				t.Errorf("a sibling found the scan of the old databases = %v, want %v", found, tc.kept)
			}
		})
	}
}

// TestRescanAfterPackageChange checks that the rescan after a package change
// indexes the new packages, and that lookups find no package while it runs.
func TestRescanAfterPackageChange(t *testing.T) {
	coreutils := sbomtypes.PackageWithInstalledFiles{
		Package:        sbomtypes.Package{Name: "coreutils", Version: "9.4", Release: "3ubuntu6"},
		InstalledFiles: []string{"/usr/bin/cat"},
	}
	gzip := func(release string) sbomtypes.PackageWithInstalledFiles {
		return sbomtypes.PackageWithInstalledFiles{
			Package:        sbomtypes.Package{Name: "gzip", Version: "1.12", Release: release},
			InstalledFiles: []string{"/usr/bin/gzip"},
		}
	}

	for _, tt := range []struct {
		name      string
		rescanned []sbomtypes.PackageWithInstalledFiles
		gzip      string // release /usr/bin/gzip resolves to after the rescan, empty for none
	}{
		{
			name:      "upgrade",
			rescanned: []sbomtypes.PackageWithInstalledFiles{coreutils, gzip("1ubuntu3+e2e1")},
			gzip:      "1ubuntu3+e2e1",
		},
		{
			name:      "removal",
			rescanned: []sbomtypes.PackageWithInstalledFiles{coreutils},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newScanResolver(t)
			r.scanWorkload = func(*SBOM) ([]sbomtypes.PackageWithInstalledFiles, error) {
				return tt.rescanned, nil
			}

			sbom := r.newSBOM("container-id", nil, "image:tag")
			t.Cleanup(sbom.stop)
			r.setScan(sbom, []sbomtypes.PackageWithInstalledFiles{coreutils, gzip("1ubuntu3")}, "", true)
			sbom.state.Store(computedState)

			lookup := func(path string) *sbomtypes.Package {
				pc := &model.ProcessContext{}
				pc.ContainerContext.ContainerID = "container-id"
				file := &model.FileEvent{}
				file.SetPathnameStr(path)
				return r.LookupPackage(pc, file)
			}
			for _, path := range []string{"/usr/bin/cat", "/usr/bin/gzip"} {
				if lookup(path) == nil {
					t.Fatalf("%s resolves to no package before the change", path)
				}
			}

			r.refreshScan(sbom)
			if pkg := lookup("/usr/bin/gzip"); pkg != nil {
				t.Errorf("a lookup during the rescan resolved to %+v", pkg)
			}
			if err := r.analyzeWorkload(<-r.scanChan); err != nil {
				t.Fatalf("analyzeWorkload: %v", err)
			}

			got := ""
			if pkg := lookup("/usr/bin/gzip"); pkg != nil {
				got = pkg.Release
			}
			if got != tt.gzip {
				t.Errorf("/usr/bin/gzip resolves to release %q, want %q", got, tt.gzip)
			}
		})
	}
}

func newScanQueueResolver(t *testing.T) (*Resolver, *SBOM) {
	t.Helper()
	r := newCacheResolver(t)
	sboms, err := simplelru.NewLRU(10, r.onSBOMEvicted)
	if err != nil {
		t.Fatalf("NewLRU: %v", err)
	}
	r.sboms = sboms
	r.scanChan = make(chan *SBOM, 1)

	sbom := NewSBOM("container-id", nil, "image:tag")
	t.Cleanup(sbom.stop)
	sboms.Add(sbom.ContainerID, sbom)
	if _, ok := r.addPendingScan(sbom.ContainerID); !ok {
		t.Fatalf("addPendingScan failed")
	}
	return r, sbom
}

// TestScanFailedRetriesScan checks that a workload whose scan failed is queued
// for a scan again.
func TestScanFailedRetriesScan(t *testing.T) {
	for _, err := range []error{errors.New("scan failed"), errNoProcessForContainerID, errNoContainerRoot} {
		t.Run(err.Error(), func(t *testing.T) { testScanFailedRetriesScan(t, err) })
	}
}

func testScanFailedRetriesScan(t *testing.T, err error) {
	synctest.Test(t, func(t *testing.T) {
		r, sbom := newScanQueueResolver(t)

		r.scanFailed(sbom, err)
		time.Sleep(failedScanRetryDelay)
		synctest.Wait()

		select {
		case queued := <-r.scanChan:
			if queued != sbom {
				t.Errorf("queued unexpected SBOM for a scan")
			}
		default:
			t.Fatalf("the workload was not queued for a scan again")
		}
	})
}

// TestScanFailedSpacesOutRetries checks that the retries of a workload whose scan
// keeps failing wait twice as long each time.
func TestScanFailedSpacesOutRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, sbom := newScanQueueResolver(t)

		for _, delay := range []time.Duration{failedScanRetryDelay, 2 * failedScanRetryDelay, 4 * failedScanRetryDelay} {
			r.scanFailed(sbom, errors.New("scan failed"))
			time.Sleep(delay - time.Second)
			synctest.Wait()
			if len(r.scanChan) != 0 {
				t.Fatalf("the workload was queued again before %s", delay)
			}
			time.Sleep(time.Second)
			synctest.Wait()
			if len(r.scanChan) != 1 {
				t.Fatalf("the workload was not queued again after %s", delay)
			}
			<-r.scanChan
		}
	})
}

// TestRetryScanSkipsQueuedWorkload checks that a retry finding the workload queued
// again, as a refresh queues it, leaves it there.
func TestRetryScanSkipsQueuedWorkload(t *testing.T) {
	r, sbom := newScanQueueResolver(t)

	r.retryScan(sbom)

	if current, ok := r.sboms.Peek(sbom.ContainerID); !ok || current != sbom {
		t.Fatalf("the retry dropped the queued workload")
	}
	if len(r.pendingScan) != 1 || len(r.scanChan) != 0 {
		t.Errorf("%d pending scans, %d queued, want the one pending scan", len(r.pendingScan), len(r.scanChan))
	}
}

// TestScanFailedReleasesGoneWorkload checks that a workload whose processes are
// gone releases its scan slot and leaves the scan queue.
func TestScanFailedReleasesGoneWorkload(t *testing.T) {
	for _, err := range []error{errNoProcessForContainerID, errNoContainerRoot} {
		t.Run(err.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, sbom := newScanQueueResolver(t)

				r.scanFailed(sbom, err)
				r.Delete(sbom.ContainerID) // simulate a stopped container, see OnCGroupDeletedEvent
				time.Sleep(failedScanRetryDelay)
				synctest.Wait()

				if len(r.pendingScan) != 0 || len(r.scanChan) != 0 {
					t.Errorf("%d pending scans, %d queued, want none", len(r.pendingScan), len(r.scanChan))
				}
			})
		})
	}
}

// TestTriggerScanRetriesOnFullChan checks that a workload meeting a scan chan
// full of stopped SBOMs is queued again later, rather than dropped.
func TestTriggerScanRetriesOnFullChan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, sbom := newScanQueueResolver(t)
		r.removePendingScan(sbom.ContainerID)
		stopped := NewSBOM("stopped-container-id", nil, "image:tag")
		stopped.stop()
		r.scanChan <- stopped

		sbom.Lock()
		r.triggerScan(sbom)
		sbom.Unlock()
		if current, ok := r.sboms.Peek(sbom.ContainerID); !ok || current != sbom {
			t.Fatalf("the workload was dropped on a full scan chan")
		}

		<-r.scanChan
		time.Sleep(failedScanRetryDelay)
		synctest.Wait()
		select {
		case queued := <-r.scanChan:
			if queued != sbom {
				t.Errorf("queued unexpected SBOM for a scan")
			}
		default:
			t.Fatalf("the workload was not queued again")
		}
	})
}
