// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package sbom holds sbom related files
package sbom

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/cenkalti/backoff/v7"
	"github.com/hashicorp/golang-lru/v2/simplelru"
	"github.com/samber/lo"
	"github.com/skydive-project/go-debouncer"
	"go.uber.org/atomic"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/sbom/collectorv2"
	sbomtypes "github.com/DataDog/datadog-agent/pkg/security/resolvers/sbom/types"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/tags"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

const (
	// state of the sboms
	pendingState int64 = iota + 1
	computedState
	stoppedState

	maxSBOMGenerationRetries = 3
	maxSBOMEntries           = 1024
	// scanQueueSize lets every SBOM entry wait for its scan.
	scanQueueSize = maxSBOMEntries
	// failedScanRetryDelay delays the next scan of a workload whose scan failed,
	// doubling at each failure in a row up to maxFailedScanRetryDelay.
	failedScanRetryDelay    = time.Minute
	maxFailedScanRetryDelay = time.Hour
	// scanCheckInterval is the period at which the refresh of a container checks
	// whether the scan of the container is over.
	scanCheckInterval = 100 * time.Millisecond
	// hostRescanInterval is the longest time between two scans of the host
	// packages, the default period of the host scans of the core agent.
	hostRescanInterval = time.Hour
	// hostCheckInterval is the period of the checks of the host package
	// databases, which scan the host packages again once the databases changed.
	hostCheckInterval = time.Minute
)

var (
	errNoProcessForContainerID = errors.New("found no running process matching the given container ID")
	errNoContainerRoot         = errors.New("found no running process on the root of the container")
)

// Data keeps the result of the scan of a workload, which the SBOMs of the
// containers that run the same image share through the dataCache. It stays as
// newData builds it.
type Data struct {
	files    fileQuerier
	packages []sbomtypes.Package // per-package metadata, without the plain-text installed-file lists
}

// newData builds the cached scan Data from a freshly generated report. It keeps
// only the compact representation: per-package metadata in packages (dropping the
// plain-text InstalledFiles) and murmur3 hashes of the file paths in the file
// querier. Runtime file->package lookups use the hashes, so retaining the paths
// would waste megabytes per workload for the lifetime of the data cache.
func newData(report []sbomtypes.PackageWithInstalledFiles, usrMerged bool) *Data {
	packages := make([]sbomtypes.Package, len(report))
	for i := range report {
		packages[i] = report[i].Package
	}

	return &Data{
		files:    newFileQuerier(report, packages, usrMerged),
		packages: packages,
	}
}

// SBOM defines an SBOM
type SBOM struct {
	sync.RWMutex

	ContainerID containerutils.ContainerID

	data        *Data
	partial     bool   // data comes from a scan cut by its deadline
	cached      bool   // data counts as a use of its key in the data cache
	fingerprint string // fingerprint of the package databases data was scanned from

	workloadKey workloadKey

	cgroup      *cgroupModel.CacheEntry
	state       *atomic.Int64
	failedScans int // scans failed in a row, which space out the retries

	refresher *debouncer.Debouncer

	usrMerged bool
}

type workloadKey string

// dataKey returns the data cache key of the scan of a workload of key, from a
// root whose package databases have fingerprint.
func dataKey(key workloadKey, fingerprint string) workloadKey {
	if fingerprint == "" {
		return key
	}
	return key + "@" + workloadKey(fingerprint)
}

// IsComputed returns true if SBOM was successfully generated
func (s *SBOM) IsComputed() bool {
	return s.state.Load() == computedState
}

// SetReport sets the SBOM report
func (s *SBOM) setReport(pkgs []sbomtypes.PackageWithInstalledFiles) {
	// build the compact file cache and package metadata, dropping installed-file lists
	s.data = newData(pkgs, s.usrMerged)
}

// keeps reports whether s keeps its packages over those that a scan cut by its
// deadline listed: s has those of a whole scan, or more packages and files.
func (s *SBOM) keeps(report []sbomtypes.PackageWithInstalledFiles) bool {
	if len(s.data.packages) == 0 {
		return false
	}
	if !s.partial {
		return true
	}
	listed := len(report)
	for _, pkg := range report {
		listed += len(pkg.InstalledFiles)
	}
	return len(s.data.packages)+s.data.files.len() > listed
}

func (s *SBOM) stop() {
	// mark the SBOM stopped, so that a queued scan skips it and the callback
	// of its refresher returns at once
	s.state.Store(stoppedState)

	// Stopping a debouncer waits for its running callback, and the callback
	// takes the locks the callers of stop hold, so the refresher is left to
	// stop once these are released.
	if s.refresher != nil {
		go s.refresher.Stop()

		// don't forget to set the refresher to nil otherwise it generates a memleak
		s.refresher = nil
	}
}

// NewSBOM returns a new empty instance of SBOM
func NewSBOM(id containerutils.ContainerID, cgroup *cgroupModel.CacheEntry, workloadKey workloadKey) *SBOM {
	return &SBOM{
		ContainerID: id,
		workloadKey: workloadKey,
		state:       atomic.NewInt64(pendingState),
		cgroup:      cgroup,
		data:        &Data{},
	}
}

// Resolver is the Software Bill-Of-material resolver
type Resolver struct {
	cfg *config.RuntimeSecurityConfig

	sbomsLock sync.RWMutex
	sboms     *simplelru.LRU[containerutils.ContainerID, *SBOM]

	// cache
	dataCache *dataCache // scan data per workload key

	// queue
	scanChan        chan *SBOM
	pendingScanLock sync.Mutex
	pendingScan     []containerutils.ContainerID

	statsdClient   statsd.ClientInterface
	sbomCollector  sbomCollector
	hostRootDevice uint64
	hostRootInode  uint64
	hostSBOM       *SBOM
	// hostScanLock serializes the scans of the host packages. A scan reads the
	// databases before it swaps the index, so the scan that read them last
	// swaps last. It guards hostFingerprint, the fingerprint of the databases
	// the last scan read, and hostScanned, the time of that scan.
	hostScanLock    sync.Mutex
	hostFingerprint string
	hostScanned     time.Time
	// findCGroup returns the container and the cgroup of a process.
	findCGroup func(tgid, pid uint32) (containerutils.ContainerID, utils.CGroupContext, string, error)

	// scanWorkload reads the packages installed in the root of a workload.
	scanWorkload func(*SBOM) ([]sbomtypes.PackageWithInstalledFiles, error)

	sbomGenerations       *atomic.Uint64
	failedSBOMGenerations *atomic.Uint64
	sbomsCacheHit         *atomic.Uint64
	sbomsCacheMiss        *atomic.Uint64

	wmeta workloadmeta.Component

	// Callback for when SBOM policies should be generated
	policyGeneratorCb func(workloadKey string, containerID containerutils.ContainerID, policyDef *rules.PolicyDef)
	policyGenLock     sync.RWMutex
}

type sbomCollector interface {
	ScanInstalledPackages(ctx context.Context, root string) ([]sbomtypes.PackageWithInstalledFiles, error)
	Fingerprint(root string) string
}

// NewSBOMResolver returns a new instance of Resolver
func NewSBOMResolver(c *config.RuntimeSecurityConfig, statsdClient statsd.ClientInterface, wmeta workloadmeta.Component) (*Resolver, error) {
	sbomCollector := collectorv2.NewOSScanner()
	dataCache, err := newDataCache(c.SBOMResolverWorkloadsCacheSize)
	if err != nil {
		return nil, fmt.Errorf("couldn't create new SBOMResolver: %w", err)
	}

	hostProcRootPath := utils.ProcRootPath(1)
	stat, err := utils.UnixStat(hostProcRootPath)
	if err != nil {
		return nil, fmt.Errorf("stat failed for `%s`: couldn't stat host proc root path: %w", hostProcRootPath, err)
	}

	resolver := &Resolver{
		cfg:                   c,
		statsdClient:          statsdClient,
		dataCache:             dataCache,
		scanChan:              make(chan *SBOM, scanQueueSize),
		sbomCollector:         sbomCollector,
		hostRootDevice:        stat.Dev,
		hostRootInode:         stat.Ino,
		sbomGenerations:       atomic.NewUint64(0),
		sbomsCacheHit:         atomic.NewUint64(0),
		sbomsCacheMiss:        atomic.NewUint64(0),
		failedSBOMGenerations: atomic.NewUint64(0),
		wmeta:                 wmeta,
	}

	sboms, err := simplelru.NewLRU(maxSBOMEntries, resolver.onSBOMEvicted)
	if err != nil {
		return nil, fmt.Errorf("couldn't create new SBOM resolver: %w", err)
	}
	resolver.sboms = sboms
	resolver.findCGroup = utils.DefaultCGroupFS().FindCGroupContext
	resolver.scanWorkload = resolver.doScan

	if !c.SBOMResolverEnabled {
		return resolver, nil
	}

	return resolver, nil
}

// Start starts the goroutine of the SBOM resolver
func (r *Resolver) Start(ctx context.Context) error {
	if r.cfg.SBOMResolverHostEnabled {
		r.hostSBOM = NewSBOM("", nil, "")
		if err := r.scanHost(); err != nil {
			return err
		}

		check := time.NewTicker(hostCheckInterval)
		go func() {
			defer check.Stop()
			r.rescanHost(ctx, check.C)
		}()
	}

	go func() {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		for {
			select {
			case <-ctx.Done():
				return
			case sbom := <-r.scanChan:
				if _, err := backoff.Retry(ctx, func() (struct{}, error) {
					return struct{}{}, r.analyzeWorkload(sbom)
				}, backoff.WithMaxTries(maxSBOMGenerationRetries), backoff.WithBackOff(backoff.NewConstantBackOff(200*time.Millisecond))); err != nil && ctx.Err() == nil {
					r.scanFailed(sbom, err)
				}
			}
		}
	}()

	return nil
}

// scanFailed releases the scan slot of sbom and, even with no process of it on
// its own root yet, queues it again after a delay that doubles at each failure.
func (r *Resolver) scanFailed(sbom *SBOM, err error) {
	r.removePendingScan(sbom.ContainerID)
	sbom.Lock()
	delay := min(failedScanRetryDelay<<min(sbom.failedScans, 6), maxFailedScanRetryDelay)
	sbom.failedScans++
	sbom.Unlock()

	if errors.Is(err, errNoProcessForContainerID) || errors.Is(err, errNoContainerRoot) {
		seclog.Debugf("Couldn't generate SBOM for '%s', next try in %s: %v", sbom.ContainerID, delay, err)
	} else {
		seclog.Warnf("Failed to generate SBOM for '%s', next try in %s: %v", sbom.ContainerID, delay, err)
	}
	time.AfterFunc(delay, func() { r.retryScan(sbom) })
}

// retryScan queues sbom for a scan again, if it is still waiting for one and
// the queue does not hold it already.
func (r *Resolver) retryScan(sbom *SBOM) {
	r.sbomsLock.Lock()
	defer r.sbomsLock.Unlock()

	if current, ok := r.sboms.Peek(sbom.ContainerID); !ok || current != sbom {
		return
	}
	// a queued workload may be scanning, holding its lock for long
	r.pendingScanLock.Lock()
	queued := slices.Contains(r.pendingScan, sbom.ContainerID)
	r.pendingScanLock.Unlock()
	if queued {
		return
	}

	sbom.Lock()
	defer sbom.Unlock()

	if sbom.state.Load() == pendingState {
		r.triggerScan(sbom)
	}
}

// RefreshSBOM regenerates the SBOM of a container, or the SBOM of the host for
// the empty container ID.
func (r *Resolver) RefreshSBOM(containerID containerutils.ContainerID) error {
	if sbom := r.getSBOM(containerID); sbom != nil {
		seclog.Debugf("Refreshing SBOM for container %s", containerID)

		var refresher *debouncer.Debouncer

		// create a refresher debouncer on demand
		sbom.Lock()
		if sbom.state.Load() == stoppedState {
			sbom.Unlock()
			return nil
		}
		refresher = sbom.refresher
		if refresher == nil {
			refresher = debouncer.New(
				r.cfg.SBOMResolverRefreshInterval, func() {
					r.refreshScan(sbom)
				},
			)
			refresher.Start()
			sbom.refresher = refresher
		}
		sbom.Unlock()

		refresher.Call()

		return nil
	}
	return fmt.Errorf("container %s not found", containerID)
}

// refreshScan scans a workload again, its state reset to pending as analyzeWorkload
// scans pending SBOMs alone. The host SBOM is scanned again in place.
func (r *Resolver) refreshScan(sbom *SBOM) {
	if sbom.ContainerID == "" {
		if err := r.scanHost(); err != nil {
			seclog.Warnf("Failed to refresh the host SBOM: %v", err)
		}
		return
	}

	r.rescan(sbom, r.rootFingerprint(sbom))
}

// rescan queues sbom for a scan of its root, whose databases have fingerprint. The old
// scan stays cached for the image's other containers when the databases changed.
func (r *Resolver) rescan(sbom *SBOM, fingerprint string) {
	r.sbomsLock.Lock()
	// A scan holds the lock of its SBOM for long. sbomsLock stays free for the
	// other containers meanwhile.
	for !sbom.TryLock() {
		r.sbomsLock.Unlock()
		time.Sleep(scanCheckInterval)
		r.sbomsLock.Lock()
	}
	defer r.sbomsLock.Unlock()
	defer sbom.Unlock()

	// onSBOMEvicted stops a deleted SBOM later, once it has the lock.
	if current, ok := r.sboms.Peek(sbom.ContainerID); !ok || current != sbom {
		return
	}

	if fingerprint == "" || fingerprint == sbom.fingerprint {
		r.removeSBOMData(dataKey(sbom.workloadKey, sbom.fingerprint))
	}
	sbom.state.Store(pendingState)
	r.triggerScan(sbom)
}

// rescanHost checks the host package databases on every tick until ctx is
// done, and scans the host packages again when they changed, so the host index
// follows the packages installed after it was built. A write to the package
// databases rescans the host at once as well, through the refresh rules.
func (r *Resolver) rescanHost(ctx context.Context, tick <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick:
			if !r.hostChanged(now) {
				continue
			}
			if err := r.scanHost(); err != nil {
				seclog.Warnf("Failed to rescan the host packages: %v", err)
			}
		}
	}
}

// hostChanged reports whether the host packages may have changed at now since
// the last scan: the fingerprint of their databases changed, or the scan is
// hostRescanInterval old.
func (r *Resolver) hostChanged(now time.Time) bool {
	r.hostScanLock.Lock()
	defer r.hostScanLock.Unlock()

	return now.Sub(r.hostScanned) >= hostRescanInterval ||
		r.sbomCollector.Fingerprint(utils.ProcRootPath(1)) != r.hostFingerprint
}

// scanHost indexes the packages installed on the host into the host SBOM. The
// host resolves against the previous index until the scan is over.
func (r *Resolver) scanHost() error {
	r.hostScanLock.Lock()
	defer r.hostScanLock.Unlock()

	// The host packages are read through the root of init, as those of a
	// container are read through the root of one of its processes.
	hostRoot := utils.ProcRootPath(1)

	// The databases are fingerprinted before the scan reads them, so that a
	// write while it reads them makes the next check scan again. A scan that
	// fails waits for the next write, or for hostRescanInterval.
	r.hostFingerprint, r.hostScanned = r.sbomCollector.Fingerprint(hostRoot), time.Now()
	report, err := r.generateSBOM(hostRoot)
	cut := errors.Is(err, context.DeadlineExceeded)
	if err != nil && !cut {
		return err
	}

	r.hostSBOM.Lock()
	defer r.hostSBOM.Unlock()
	// A package scanner that fails finds no package, and one cut by the
	// deadline finds a part of them. The index then keeps its packages, except
	// those of a cut scan that listed as much or less.
	switch {
	case cut && r.hostSBOM.keeps(report):
		return err
	case cut:
		seclog.Warnf("the sbom of the host holds what its cut scan listed: %v", err)
	case len(report) == 0 && len(r.hostSBOM.data.packages) > 0:
		return errors.New("no package found on the host")
	}
	r.hostSBOM.partial = cut
	r.hostSBOM.usrMerged = isUsrMerged(hostRoot)
	r.hostSBOM.setReport(report)
	r.hostSBOM.state.Store(computedState)
	return nil
}

// generateSBOM returns the packages installed in root. A scan cut by its
// deadline returns those it listed, with context.DeadlineExceeded.
func (r *Resolver) generateSBOM(root string) ([]sbomtypes.PackageWithInstalledFiles, error) {
	seclog.Infof("Generating SBOM for %s", root)
	r.sbomGenerations.Inc()

	report, err := r.sbomCollector.ScanInstalledPackages(context.Background(), root)
	if err != nil {
		r.failedSBOMGenerations.Inc()
		return report, fmt.Errorf("failed to generate SBOM for %s: %w", root, err)
	}

	seclog.Infof("SBOM successfully generated from %s with %d packages", root, len(report))

	return report, nil
}

// isUsrMerged reports whether root uses the merged-/usr layout, where /bin is a
// symlink into /usr/bin. There the package database and a resolved exec path may
// disagree on the /bin vs /usr/bin prefix for the same file.
func isUsrMerged(root string) bool {
	fi, err := os.Lstat(root + "/bin")
	return err == nil && fi.Mode()&fs.ModeSymlink != 0
}

// escapeFilePathForRule escapes special characters in file paths for use in rule expressions
// This prevents filenames with quotes, backslashes, or other special characters from breaking the syntax
func escapeFilePathForRule(path string) string {
	// Escape backslashes first (must be done before escaping quotes)
	path = strings.ReplaceAll(path, `\`, `\\`)
	// Escape double quotes
	path = strings.ReplaceAll(path, `"`, `\"`)
	return path
}

// generateSBOMPolicyDef generates a policy definition from SBOM packages
func (r *Resolver) generateSBOMPolicyDef(containerID containerutils.ContainerID, packages []sbomtypes.PackageWithInstalledFiles) *rules.PolicyDef {
	var sbomMacros []*rules.MacroDefinition
	var sbomRules []*rules.RuleDefinition
	fileCount := 0

	for _, pkg := range packages {
		if len(pkg.InstalledFiles) == 0 {
			continue
		}

		fileCount += len(pkg.InstalledFiles)
		pkgName := strings.ReplaceAll(pkg.Package.Name, "-", "_")
		pkgName = strings.ReplaceAll(pkgName, ".", "_")
		macroName := "sbom_pkg_files_" + strings.ToLower(pkgName)

		// Build the macro expression with the list of files
		// Escape filenames to prevent special characters (e.g., ", \) from breaking the expression
		macroExpression := "[ " + strings.Join(lo.Map(pkg.InstalledFiles, func(file string, _ int) string {
			return `"` + escapeFilePathForRule(file) + `"`
		}), ", ") + " ]"

		sbomMacros = append(sbomMacros, &rules.MacroDefinition{
			ID:         macroName,
			Expression: macroExpression,
		})

		// Create a rule that detects when files from this package are opened
		ruleName := "sbom_detect_file_in_pkg_" + strings.ToLower(pkgName)
		sbomRules = append(sbomRules, &rules.RuleDefinition{
			ID:         ruleName,
			Expression: "open.file.path in " + macroName,
			Silent:     true, // These are internal tracking rules
			Tags: map[string]string{
				"sbom_container":       string(containerID),
				"sbom_package_name":    pkg.Package.Name,
				"sbom_package_version": pkg.Package.Version,
			},
		})

		seclog.Debugf("Generated SBOM macro: %s with %d files", macroName, len(pkg.InstalledFiles))
	}

	if len(sbomMacros) == 0 {
		return nil
	}

	seclog.Infof("Generated %d SBOM macros and %d rules for container %s (%d total files)",
		len(sbomMacros), len(sbomRules), containerID, fileCount)

	policyDef := &rules.PolicyDef{
		Macros: sbomMacros,
		Rules:  sbomRules,
	}

	return policyDef
}

// isProcRootGone reports whether err is the expected outcome of reaching for the proc root of a
// process that is exiting: the entry is already reaped (ENOENT) or the task has dropped its
// address space and the kernel no longer resolves it (ESRCH).
func isProcRootGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// sortedPIDs returns the PIDs of cgroup in increasing order, so that the scan and
// the fingerprint of a container read the root of the same process.
func sortedPIDs(cgroup *cgroupModel.CacheEntry) []uint32 {
	pids := cgroup.GetPIDs()
	slices.Sort(pids)
	return pids
}

// onHostRoot reports whether the root of the process pid is the root of the
// host. A process of a system container or a snap runs on a root of its own
// with an empty container ID. A process whose root cannot be read, most often
// one already gone, counts as a host process.
func (r *Resolver) onHostRoot(pid uint32) bool {
	stat, err := utils.UnixStat(utils.ProcRootPath(pid))
	if err != nil {
		return true
	}
	return stat.Dev == r.hostRootDevice && stat.Ino == r.hostRootInode
}

// doScan returns the packages installed in the root of the workload of sbom. A
// scan cut by its deadline returns those it listed, with context.DeadlineExceeded.
func (r *Resolver) doScan(sbom *SBOM) ([]sbomtypes.PackageWithInstalledFiles, error) {
	var lastErr error

	onHostRoot := false
	for _, rootCandidatePID := range sortedPIDs(sbom.cgroup) {
		// check if this pid still exists and is in the expected container ID (if we loose an exit and need to wait for
		// the flush to remove a pid, there might be a significant delay before a PID is removed from this list. Checking
		// the container ID reduces drastically the likelihood of this race)
		computedID, _, _, err := r.findCGroup(rootCandidatePID, rootCandidatePID)
		if err != nil {
			continue
		}
		if computedID != sbom.ContainerID {
			continue
		}

		containerProcRootPath := utils.ProcRootPath(rootCandidatePID)
		if sbom.ContainerID != "" {
			stat, err := utils.UnixStat(containerProcRootPath)
			if err != nil {
				if isProcRootGone(err) {
					continue
				}
				return nil, fmt.Errorf("stat failed for `%s`: couldn't stat container proc root path: %w", containerProcRootPath, err)
			}
			// a process of the container may have entered the mount namespace of
			// the host, as nsenter does
			if stat.Dev == r.hostRootDevice && stat.Ino == r.hostRootInode {
				onHostRoot = true
				continue
			}
		}

		report, err := r.generateSBOM(containerProcRootPath)
		if err == nil || errors.Is(err, context.DeadlineExceeded) {
			sbom.usrMerged = isUsrMerged(containerProcRootPath)
			return report, err
		}
		// a process gone meanwhile leaves the error of an earlier one standing
		if !isProcRootGone(err) {
			seclog.Errorf("couldn't generate SBOM: %v", err)
			lastErr = err
		}
	}
	switch {
	case lastErr != nil:
		return nil, lastErr
	case onHostRoot:
		return nil, errNoContainerRoot
	default:
		return nil, errNoProcessForContainerID
	}
}

func (r *Resolver) removeSBOMData(key workloadKey) {
	r.dataCache.remove(key)
}

// addPendingScan records that the workload of containerID waits for a scan. It
// reports whether the workload waited already, and false for ok on a full queue.
func (r *Resolver) addPendingScan(containerID containerutils.ContainerID) (waiting, ok bool) {
	r.pendingScanLock.Lock()
	defer r.pendingScanLock.Unlock()

	if slices.Contains(r.pendingScan, containerID) {
		return true, true
	}
	if len(r.pendingScan) >= scanQueueSize {
		return false, false
	}
	r.pendingScan = append(r.pendingScan, containerID)

	return false, true
}

func (r *Resolver) removePendingScan(containerID containerutils.ContainerID) {
	r.pendingScanLock.Lock()
	defer r.pendingScanLock.Unlock()

	r.pendingScan = slices.DeleteFunc(r.pendingScan, func(v containerutils.ContainerID) bool {
		return v == containerID
	})
}

// analyzeWorkload generates the SBOM of the provided sbom and send it to the security agent
func (r *Resolver) analyzeWorkload(sb *SBOM) error {
	sb.Lock()
	defer sb.Unlock()

	seclog.Infof("analyzing sbom '%s'", sb.ContainerID)

	if currentState := sb.state.Load(); currentState != pendingState {
		r.removePendingScan(sb.ContainerID)

		if currentState != stoppedState {
			// should not append, ignore
			seclog.Warnf("trying to analyze a sbom not in pending state for '%s': %d", sb.ContainerID, currentState)
		}

		// a stopped workload is unreachable from the resolver, so not returning here would pin
		// cached data that nothing releases
		return nil
	}

	// bail out if the workload has been analyzed while queued up
	fingerprint := r.rootFingerprint(sb)
	if r.acquireData(sb, fingerprint) {
		sb.state.Store(computedState)
		sb.failedScans = 0

		r.sbomsCacheHit.Inc()

		r.removePendingScan(sb.ContainerID)

		return nil
	}

	// Only count a cache miss when we actually do the scan
	r.sbomsCacheMiss.Inc()

	report, scanErr := r.scanWorkload(sb)
	cut := errors.Is(scanErr, context.DeadlineExceeded)
	switch {
	case scanErr != nil && !cut:
		return scanErr
	case cut && sb.keeps(report):
		seclog.Warnf("the sbom of '%s' keeps the packages of its last scan: %v", sb.ContainerID, scanErr)
	case cut:
		seclog.Warnf("the sbom of '%s' holds what its cut scan listed: %v", sb.ContainerID, scanErr)
		r.setScan(sb, report, fingerprint, false)
	default:
		r.setScan(sb, report, fingerprint, true)
	}

	// mark the SBOM as successful
	sb.state.Store(computedState)
	sb.failedScans = 0

	r.removePendingScan(sb.ContainerID)

	if cut {
		return nil
	}
	seclog.Infof("new sbom generated for '%s': %d files added", sb.ContainerID, sb.data.files.len())

	// Notify policy generator if callback is set
	r.policyGenLock.RLock()
	cb := r.policyGeneratorCb
	r.policyGenLock.RUnlock()

	if cb != nil {
		// Generate policy definition from SBOM packages
		policyDef := r.generateSBOMPolicyDef(sb.ContainerID, report)
		if policyDef != nil {
			cb(string(sb.workloadKey), sb.ContainerID, policyDef)
		}
	}

	return nil
}

func (r *Resolver) getSBOM(containerID containerutils.ContainerID) *SBOM {
	r.sbomsLock.RLock()
	defer r.sbomsLock.RUnlock()

	sbom := r.hostSBOM
	if containerID != "" {
		sbom, _ = r.sboms.Peek(containerID)
	}
	return sbom
}

// LookupPackage returns the package that owns file. The package fields of CWS
// events read it, for the files a process runs or opens as well as for the
// target of a chmod or an unlink. A match in the host SBOM needs the process of
// pc on the host root.
func (r *Resolver) LookupPackage(pc *model.ProcessContext, file *model.FileEvent) *sbomtypes.Package {
	if !file.IsPathnameStrResolved || file.PathResolutionError != nil {
		return nil
	}

	sbom := r.getSBOM(pc.ContainerContext.ContainerID)
	if sbom == nil {
		return nil
	}

	sbom.RLock()
	defer sbom.RUnlock()

	if !sbom.IsComputed() {
		return nil
	}
	pkg := sbom.data.files.queryFile(file.PathnameStr)
	if pkg != nil && sbom.ContainerID == "" && !r.onHostRoot(pc.Pid) {
		return nil
	}
	return pkg
}

// HostPackageVersion returns the version of the host package that owns path,
// and the empty string for a path outside the host packages.
func (r *Resolver) HostPackageVersion(path string) string {
	sbom := r.getSBOM("")
	if sbom == nil {
		return ""
	}

	sbom.RLock()
	defer sbom.RUnlock()

	if !sbom.IsComputed() {
		return ""
	}
	if pkg := sbom.data.files.queryFile(path); pkg != nil {
		return pkg.Version
	}
	return ""
}

// newSBOM (thread unsafe) creates a new SBOM entry for the sbom designated by the provided process cache
// entry
func (r *Resolver) newSBOM(id containerutils.ContainerID, cgroup *cgroupModel.CacheEntry, workloadKey workloadKey) *SBOM {
	sbom := NewSBOM(id, cgroup, workloadKey)
	r.sboms.Add(id, sbom)
	return sbom
}

// queueWorkload inserts the provided sbom in a SBOM resolver chan, it will be inserted in the scanChan or the
// delayerChan depending on the tags that have been resolved
func (r *Resolver) queueWorkload(sbom *SBOM) {
	sbom.Lock()
	defer sbom.Unlock()

	if sbom.state.Load() != pendingState {
		// this sbom was deleted before we could scan it, ignore it
		return
	}

	// check if this sbom has been scanned before
	if r.acquireData(sbom, r.rootFingerprint(sbom)) {
		sbom.state.Store(computedState)

		r.sbomsCacheHit.Inc()

		return
	}
	// Do not increment sbomsCacheMiss here since the SBOM can still hit
	// the cache after it has been dequeued.

	r.triggerScan(sbom)
}

func (r *Resolver) triggerScan(sbom *SBOM) {
	waiting, ok := r.addPendingScan(sbom.ContainerID)
	if !ok {
		r.deleteSBOM(sbom)
		return
	}
	// the scan of a waiting workload reads its package databases when it runs
	if waiting {
		return
	}

	// push sbom to the scanner chan. The chan also holds stopped SBOMs until the
	// scan loop skips them, so a full chan queues the workload again later.
	select {
	case r.scanChan <- sbom:
	default:
		r.removePendingScan(sbom.ContainerID)
		time.AfterFunc(failedScanRetryDelay, func() { r.retryScan(sbom) })
	}
}

// OnWorkloadSelectorResolvedEvent is used to handle the creation of a new cgroup with its resolved tags
func (r *Resolver) OnWorkloadSelectorResolvedEvent(workload *tags.Workload) {
	r.sbomsLock.Lock()
	defer r.sbomsLock.Unlock()

	if workload == nil {
		return
	}

	id := workload.GCroupCacheEntry.GetContainerID()
	// The host SBOM comes from scanHost.
	if len(id) == 0 {
		return
	}

	_, ok := r.sboms.Get(id)
	if !ok {
		sbom := r.newSBOM(id, workload.GCroupCacheEntry, r.workloadKeyOf(id, workload))
		r.queueWorkload(sbom)
	}
}

// workloadKeyOf returns the key under which containers share a scan: the image
// ID from the tags or from workloadmeta, or else the container ID.
func (r *Resolver) workloadKeyOf(id containerutils.ContainerID, workload *tags.Workload) workloadKey {
	if imageID := utils.GetTagValue("image_id", workload.Tags); imageID != "" {
		return workloadKey(imageID)
	}
	if r.wmeta == nil {
		return workloadKey(id)
	}
	if container, err := r.wmeta.GetContainer(string(id)); err == nil && container.Image.ID != "" {
		return workloadKey(container.Image.ID)
	}
	return workloadKey(id)
}

// GetWorkload returns the sbom of a provided ID
func (r *Resolver) GetWorkload(id containerutils.ContainerID) *SBOM {
	r.sbomsLock.RLock()
	defer r.sbomsLock.RUnlock()

	if id == "" {
		return r.hostSBOM
	}

	sbom, _ := r.sboms.Peek(id)
	return sbom
}

// OnCGroupDeletedEvent is used to handle a CGroupDeleted event
func (r *Resolver) OnCGroupDeletedEvent(cgroup *cgroupModel.CacheEntry) {
	if !cgroup.IsContainerContextNull() {
		r.Delete(cgroup.GetContainerContext().ContainerID)
	}
}

// Delete removes the SBOM of the provided cgroup id
func (r *Resolver) Delete(id containerutils.ContainerID) {
	r.sbomsLock.Lock()
	defer r.sbomsLock.Unlock()

	sbom, ok := r.sboms.Peek(id)
	if !ok {
		return
	}
	// A scan holds the lock of its SBOM for long. onSBOMEvicted stops the SBOM
	// once the scan is over, and sbomsLock stays free for the other containers.
	if !sbom.TryLock() {
		r.sboms.Remove(id)
		return
	}
	defer sbom.Unlock()

	// Remove this SBOM
	r.deleteSBOM(sbom)
}

// deleteSBOM delete all data indexed by the provided container ID
// must be called with sbomsLock held
func (r *Resolver) deleteSBOM(sbom *SBOM) {
	seclog.Infof("deleting SBOM entry for '%s'", sbom.ContainerID)

	// should be called under sbom.Lock and sbomsLock.Lock
	// the eviction callback releases everything else indexed by the container ID
	r.stopSBOM(sbom)
	r.sboms.Remove(sbom.ContainerID)
}

// stopSBOM stops sbom and releases its data.
// Must be called with sbom.Lock() already held.
func (r *Resolver) stopSBOM(sbom *SBOM) {
	sbom.stop()
	r.setData(sbom, nil, false, "")
}

// acquireData gives sbom the cached scan of its workload on databases of fingerprint,
// if any, and reports whether it did. Must be called with sbom.Lock() already held.
func (r *Resolver) acquireData(sbom *SBOM, fingerprint string) bool {
	data, ok := r.dataCache.acquire(dataKey(sbom.workloadKey, fingerprint))
	if ok {
		r.setData(sbom, data, true, fingerprint)
		sbom.partial = false
	}
	return ok
}

// setScan gives sbom the data of its fresh scan report, cached when the scan is
// whole and report holds packages, as a failing scanner returns none. Must be
// called with sbom.Lock() already held.
func (r *Resolver) setScan(sbom *SBOM, report []sbomtypes.PackageWithInstalledFiles, fingerprint string, whole bool) {
	data := newData(report, sbom.usrMerged)
	cached := whole && len(report) > 0
	if cached {
		r.dataCache.add(dataKey(sbom.workloadKey, fingerprint), data)
	}
	r.setData(sbom, data, cached, fingerprint)
	sbom.partial = !whole
}

// setData gives sbom data scanned from databases of fingerprint, a cache use when cached
// is set, and releases the data it held. Must be called with sbom.Lock() already held.
func (r *Resolver) setData(sbom *SBOM, data *Data, cached bool, fingerprint string) {
	if sbom.cached {
		r.dataCache.release(dataKey(sbom.workloadKey, sbom.fingerprint))
	}
	sbom.data = data
	sbom.cached = cached
	sbom.fingerprint = fingerprint
}

// rootFingerprint returns the fingerprint of the package databases in the root
// of the container of sbom, read through the process doScan scans, if any.
func (r *Resolver) rootFingerprint(sbom *SBOM) string {
	if sbom.ContainerID == "" || sbom.cgroup == nil {
		return ""
	}
	for _, pid := range sortedPIDs(sbom.cgroup) {
		if id, _, _, err := r.findCGroup(pid, pid); err != nil || id != sbom.ContainerID || r.onHostRoot(pid) {
			continue
		}
		if fingerprint := r.sbomCollector.Fingerprint(utils.ProcRootPath(pid)); fingerprint != "" {
			return fingerprint
		}
	}
	return ""
}

// onSBOMEvicted releases everything indexed by the container ID of an SBOM leaving
// the cache, removed by Delete or deleteSBOM or evicted as the least recently used.
func (r *Resolver) onSBOMEvicted(_ containerutils.ContainerID, sbom *SBOM) {
	r.removePendingScan(sbom.ContainerID)

	// Add evicts an SBOM without its lock, and Delete removes one that a scan
	// holds, so it is stopped once that lock is free.
	if sbom.state.Load() != stoppedState {
		go func() {
			sbom.Lock()
			r.stopSBOM(sbom)
			sbom.Unlock()
		}()
	}
}

// SetPolicyGeneratorCallback sets a callback to be called when an SBOM is computed
// This callback can be used to generate policies based on the SBOM data
func (r *Resolver) SetPolicyGeneratorCallback(cb func(workloadKey string, containerID containerutils.ContainerID, policyDef *rules.PolicyDef)) {
	r.policyGenLock.Lock()
	defer r.policyGenLock.Unlock()
	r.policyGeneratorCb = cb
}

// SendStats sends stats
func (r *Resolver) SendStats() error {
	r.sbomsLock.RLock()
	defer r.sbomsLock.RUnlock()
	if val := float64(r.sboms.Len()); val > 0 {
		if err := r.statsdClient.Gauge(metrics.MetricSBOMResolverActiveSBOMs, val, []string{}, 1.0); err != nil {
			return fmt.Errorf("couldn't send MetricSBOMResolverActiveSBOMs: %w", err)
		}
	}

	if val := r.sbomGenerations.Swap(0); val > 0 {
		if err := r.statsdClient.Count(metrics.MetricSBOMResolverSBOMGenerations, int64(val), []string{}, 1.0); err != nil {
			return fmt.Errorf("couldn't send MetricSBOMResolverSBOMGenerations: %w", err)
		}
	}

	used, unused := r.dataCache.lens()
	for _, l := range []struct {
		state string
		len   int
	}{{"used", used}, {"unused", unused}} {
		if l.len > 0 {
			if err := r.statsdClient.Gauge(metrics.MetricSBOMResolverSBOMCacheLen, float64(l.len), []string{"state:" + l.state}, 1.0); err != nil {
				return fmt.Errorf("couldn't send MetricSBOMResolverSBOMCacheLen: %w", err)
			}
		}
	}

	if val := int64(r.sbomsCacheHit.Swap(0)); val > 0 {
		if err := r.statsdClient.Count(metrics.MetricSBOMResolverSBOMCacheHit, val, []string{}, 1.0); err != nil {
			return fmt.Errorf("couldn't send MetricSBOMResolverSBOMCacheHit: %w", err)
		}
	}

	if val := int64(r.sbomsCacheMiss.Swap(0)); val > 0 {
		if err := r.statsdClient.Count(metrics.MetricSBOMResolverSBOMCacheMiss, val, []string{}, 1.0); err != nil {
			return fmt.Errorf("couldn't send MetricSBOMResolverSBOMCacheMiss: %w", err)
		}
	}

	if val := int64(r.failedSBOMGenerations.Swap(0)); val > 0 {
		if err := r.statsdClient.Count(metrics.MetricSBOMResolverFailedSBOMGenerations, val, []string{}, 1.0); err != nil {
			return fmt.Errorf("couldn't send MetricSBOMResolverFailedSBOMGenerations: %w", err)
		}
	}

	return nil
}
