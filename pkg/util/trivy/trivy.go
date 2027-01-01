// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy

// Package trivy holds the scan components
package trivy

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aquasecurity/trivy-db/pkg/db"
	trivycache "github.com/aquasecurity/trivy/pkg/cache"
	"github.com/aquasecurity/trivy/pkg/fanal/applier"
	"github.com/aquasecurity/trivy/pkg/fanal/artifact"
	ftypes "github.com/aquasecurity/trivy/pkg/fanal/types"
	"github.com/aquasecurity/trivy/pkg/sbom/cyclonedx"
	"github.com/aquasecurity/trivy/pkg/scan"
	"github.com/aquasecurity/trivy/pkg/scan/langpkg"
	"github.com/aquasecurity/trivy/pkg/scan/local"
	"github.com/aquasecurity/trivy/pkg/scan/ospkg"
	"github.com/aquasecurity/trivy/pkg/types"
	"github.com/aquasecurity/trivy/pkg/vulnerability"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/ddtrivy"
)

const (
	OSAnalyzers        = "os"        // OSAnalyzers defines an OS analyzer
	LanguagesAnalyzers = "languages" // LanguagesAnalyzers defines a language analyzer
)

// collectorConfig allows to pass configuration
type collectorConfig struct {
	computeDependencies bool
	simplifyBomRefs     bool
	usageIndex          bool // build the usage index of each SBOM, and list the files of third-party dpkg and rpm packages and wheels
	maxSize             int  // of a report, 0 for any
}

// Collector uses trivy to generate a SBOM
type Collector struct {
	config collectorConfig

	marshaler cyclonedx.Marshaler

	osScanner   ospkg.Scanner
	langScanner langpkg.Scanner
	vulnClient  vulnerability.Client

	// warnDockerExport logs, once, that the direct scan exports the Docker
	// images whose layers the Agent cannot read.
	warnDockerExport sync.Once

	// warnOpaqueDirs logs, once, that the direct scan cannot read the
	// directories that the layers of an image mark opaque.
	warnOpaqueDirs sync.Once

	// warnOpaqueSysAdmin logs, once, that the direct scan of containerd
	// images lacks the capability to read their opaque directories.
	warnOpaqueSysAdmin sync.Once
}

var globalCollector *Collector

func getDefaultArtifactOption(scanOptions sbom.ScanOptions) artifact.Option {
	parallel := 1
	if scanOptions.Fast {
		parallel = runtime.NumCPU()
	}

	var artifactOption artifact.Option
	if scanOptions.OSOnly() {
		artifactOption = ddtrivy.TrivyOptionsOS(parallel)
	} else {
		artifactOption = ddtrivy.TrivyOptionsAll(parallel)
		if scanOptions.Products {
			artifactOption = ddtrivy.WithProductAnalyzers(artifactOption)
		}
	}

	// agent specific config, needed so that we don't download the Java DB at runtime
	artifactOption.OfflineJar = true

	return artifactOption
}

// scanWithOSFallback runs scan with the artifact options for scanOptions and
// reports why the report lists the OS packages alone in place of the
// application scan, if it does. The options ask for the package files when c
// builds the usage index. Without a deadline, ddtrivy's walk and analyzer
// timeouts bound the scan. With one, the deadline alone does. A scan with
// application analyzers then leaves the last sbom.OSFallbackTimeout before the
// deadline in reserve. When it fails or runs out of its own time,
// scanWithOSFallback runs scan again with the OS analyzers alone until the
// deadline, so target still gets its OS packages. With the reserve or less
// left, the application scan and the OS scan get half of that time each. With
// scanOptions.AfterTimeout, it scans the OS packages alone and reports them as
// the fallback of a timeout.
func (c *Collector) scanWithOSFallback(ctx context.Context, target string, scanOptions sbom.ScanOptions, scan func(context.Context, artifact.Option) (*types.Report, error)) (report *types.Report, fb fallback, err error) {
	if scanOptions.AfterTimeout && !scanOptions.OSOnly() {
		osOptions := scanOptions
		osOptions.Analyzers = []string{OSAnalyzers}
		osOptions.AfterTimeout = false
		report, _, err = c.scanWithOSFallback(ctx, target, osOptions, scan)
		if err != nil {
			return report, noFallback, err
		}
		return report, timeoutFallback, nil
	}

	option := func(o sbom.ScanOptions) artifact.Option {
		artifactOption := getDefaultArtifactOption(o)
		artifactOption.PackageFiles = c.config.usageIndex
		return artifactOption
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		report, err = scan(ctx, option(scanOptions))
		return report, noFallback, err
	}

	deadlineOption := func(o sbom.ScanOptions) artifact.Option {
		artifactOption := option(o)
		artifactOption.AnalyzerTimeout = 0
		artifactOption.PostAnalyzerTimeout = 0
		return artifactOption
	}
	if scanOptions.OSOnly() {
		report, err = scan(ctx, deadlineOption(scanOptions))
		return report, noFallback, err
	}

	reserve := sbom.OSFallbackTimeout
	if left := time.Until(deadline); left <= reserve {
		reserve = left / 2
	}
	appCtx, cancel := context.WithDeadline(ctx, deadline.Add(-reserve))
	defer cancel()
	report, err = scan(appCtx, deadlineOption(scanOptions))
	if err == nil || ctx.Err() != nil {
		return report, noFallback, err
	}

	// Key on the deadline: a scan cut short can fail with an error that
	// wraps no deadline error.
	fb, failure := errorFallback, "failed"
	if appCtx.Err() == context.DeadlineExceeded {
		fb, failure = timeoutFallback, "ran out of time"
	}
	log.Warnf("SBOM scan of %s with analyzers %v %s, scanning OS packages only: %v", target, scanOptions.Analyzers, failure, err)
	appErr := err
	osOptions := scanOptions
	osOptions.Analyzers = []string{OSAnalyzers}
	report, err = scan(ctx, deadlineOption(osOptions))
	if err != nil {
		return report, noFallback, err
	}
	// A target without an OS, such as an image built from scratch, holds
	// application packages alone, which the error lost.
	if fb == errorFallback && report.Metadata.OS == nil {
		return nil, noFallback, appErr
	}
	return report, fb, nil
}

// NewCollector returns a new collector
func NewCollector(cfg config.Component) (*Collector, error) {
	return &Collector{
		config: collectorConfig{
			computeDependencies: cfg.GetBool("sbom.compute_dependencies"),
			simplifyBomRefs:     cfg.GetBool("sbom.simplify_bom_refs"),
			usageIndex:          sbom.UsageEnrichmentEnabled(cfg),
			maxSize:             maxSBOMSize,
		},
		marshaler: cyclonedx.NewMarshaler(""),

		osScanner:   ospkg.NewScanner(),
		langScanner: langpkg.NewScanner(),
		vulnClient:  vulnerability.NewClient(db.Config{}),
	}, nil
}

// NewCollectorForCLI returns a new collector, should be used only for sbomgen CLI
func NewCollectorForCLI() *Collector {
	return &Collector{
		config: collectorConfig{
			computeDependencies: true,
		},
		marshaler: cyclonedx.NewMarshaler(""),

		osScanner:   ospkg.NewScanner(),
		langScanner: langpkg.NewScanner(),
		vulnClient:  vulnerability.NewClient(db.Config{}),
	}
}

// EnableUsageIndex makes c build the usage index of each SBOM and list the
// files of third-party dpkg and rpm packages and Python wheels for the index.
func (c *Collector) EnableUsageIndex() {
	c.config.usageIndex = true
}

// GetGlobalCollector gets the global collector
func GetGlobalCollector(cfg config.Component) (*Collector, error) {
	if globalCollector != nil {
		return globalCollector, nil
	}

	collector, err := NewCollector(cfg)
	if err != nil {
		return nil, err
	}

	globalCollector = collector
	return globalCollector, nil
}

// scanFSTrivyReport scans path and reports why the report lists the OS
// packages alone, if it does.
func (c *Collector) scanFSTrivyReport(ctx context.Context, path string, scanOptions sbom.ScanOptions, removeLayers bool) (*types.Report, fallback, error) {
	artifactType := ftypes.TypeContainerImage
	if removeLayers {
		artifactType = ftypes.TypeFilesystem
	}
	var unreadable unreadablePaths
	report, fb, err := c.scanWithOSFallback(ctx, path, scanOptions, func(ctx context.Context, artifactOption artifact.Option) (*types.Report, error) {
		unreadable.watch(&artifactOption)
		return ddtrivy.ScanRootFS(ctx, artifactOption, trivycache.NewMemoryCache(), path, artifactType)
	})
	if msg := unreadable.summary(path); msg != "" {
		log.Infof("SBOM scan of %s could not read %s", path, msg)
	}
	if err != nil {
		return nil, noFallback, fmt.Errorf("unable to scan rootfs, err: %w", err)
	}

	return report, fb, nil
}

// Bounds of the unreadable paths of a scan: the paths it counts, and the
// paths its log names.
const (
	maxUnreadableKept  = 1000
	maxUnreadableNamed = 20
)

// unreadablePaths records the paths that the walker of a scan could not
// read for lack of permission, which it gives to its error callback.
type unreadablePaths struct {
	mu    sync.Mutex
	seen  map[string]struct{} // at most maxUnreadableKept paths
	full  bool                // a path came past maxUnreadableKept paths
	first []string            // the first paths in the order of before, at most maxUnreadableNamed
}

// watch records the permission errors that reach the error callback of opt
// before the callback handles them.
func (u *unreadablePaths) watch(opt *artifact.Option) {
	next := opt.WalkerOption.ErrorCallback
	if next == nil {
		return
	}
	opt.WalkerOption.ErrorCallback = func(pathname string, err error) error {
		if errors.Is(err, fs.ErrPermission) {
			u.add(filepath.ToSlash(pathname))
		}
		return next(pathname, err)
	}
}

func (u *unreadablePaths) add(pathname string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, ok := u.seen[pathname]; !ok {
		if len(u.seen) < maxUnreadableKept {
			if u.seen == nil {
				u.seen = make(map[string]struct{})
			}
			u.seen[pathname] = struct{}{}
		} else {
			u.full = true
		}
	}
	i, found := slices.BinarySearchFunc(u.first, pathname, before)
	if found || i >= maxUnreadableNamed {
		return
	}
	u.first = slices.Insert(u.first, i, pathname)
	u.first = u.first[:min(len(u.first), maxUnreadableNamed)]
}

// before orders paths for the log: those in a tree of add-on software first,
// where applications live, then by depth and by name.
func before(a, b string) int {
	if addOnA, addOnB := addOn(a), addOn(b); addOnA != addOnB {
		if addOnA {
			return -1
		}
		return 1
	}
	return cmp.Or(cmp.Compare(strings.Count(a, "/"), strings.Count(b, "/")), strings.Compare(a, b))
}

// addOn reports whether pathname, relative to the scan root, lies in a tree
// of add-on software: opt, srv, usr/local, or a top-level directory of the
// site, such as u01 in Oracle's layout.
func addOn(pathname string) bool {
	top, rest, _ := strings.Cut(pathname, "/")
	if top == "usr" {
		return rest == "local" || strings.HasPrefix(rest, "local/")
	}
	return !systemDirs[top]
}

// systemDirs are the top-level directories that hold the files of the system
// and of its users: those of the Filesystem Hierarchy Standard but opt and
// srv, with lost+found and snap.
var systemDirs = map[string]bool{
	"bin": true, "boot": true, "dev": true, "etc": true, "home": true, "lib": true,
	"lib32": true, "lib64": true, "libx32": true, "lost+found": true, "media": true,
	"mnt": true, "proc": true, "root": true, "run": true, "sbin": true, "snap": true,
	"sys": true, "tmp": true, "usr": true, "var": true,
}

// summary returns the number of unreadable paths and the first of them in
// the order of before, joined to root and quoted, such as
// `2 paths: "/opt/oracle", "/root"`. It returns "" when the walk reported no
// unreadable path.
func (u *unreadablePaths) summary(root string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := len(u.seen)
	if n == 0 {
		return ""
	}
	named := make([]string, len(u.first))
	for i, p := range u.first {
		named[i] = strconv.Quote(filepath.Join(root, p))
	}
	if u.full {
		return fmt.Sprintf("more than %d paths: %s and others", n, strings.Join(named, ", "))
	}
	noun := "paths"
	if n == 1 {
		noun = "path"
	}
	msg := fmt.Sprintf("%d %s: %s", n, noun, strings.Join(named, ", "))
	if n > len(named) {
		msg += fmt.Sprintf(" and %d more", n-len(named))
	}
	return msg
}

// ErrRootUnreadable reports that the Agent cannot list the root of a
// filesystem scan, which would scan as an empty filesystem. A retry finds the
// same root, so the error wraps sbom.ErrScanNotSupported.
var ErrRootUnreadable = fmt.Errorf("%w: cannot read scan root", sbom.ErrScanNotSupported)

// openScanRoot opens the root of a filesystem scan. Tests replace it.
var openScanRoot = os.Open

// checkRoot returns an error when root is not a directory the Agent can open,
// list and search. The error wraps ErrRootUnreadable when root is missing or
// closed.
func checkRoot(root string) error {
	err := listDir(openScanRoot, root)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("%w: %w", ErrRootUnreadable, err)
	}
	if err != nil {
		return fmt.Errorf("unable to read scan root: %w", err)
	}
	return nil
}

// listDir opens dir with open, lists its first entry and reaches it, as a scan
// of dir needs both to list and to search dir.
func listDir(open func(string) (*os.File, error), dir string) error {
	f, err := open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	entries, err := f.ReadDir(1)
	if err != nil && err != io.EOF {
		return err
	}
	if len(entries) > 0 {
		if _, err := os.Lstat(filepath.Join(dir, entries[0].Name())); errors.Is(err, fs.ErrPermission) {
			return err
		}
	}
	return nil
}

// ScanFilesystem scans the directory path. It fails with an error wrapping
// ErrRootUnreadable when the Agent cannot list path, before the scan or once
// it ends: the scan passes over what it cannot read, so a root that closed
// during it, as before the OS scan that follows a timeout, leaves packages out.
func (c *Collector) ScanFilesystem(ctx context.Context, path string, scanOptions sbom.ScanOptions, removeLayers bool) (*Report, error) {
	start := time.Now()
	if err := checkRoot(path); err != nil {
		return nil, err
	}
	trivyReport, fb, err := c.scanFSTrivyReport(ctx, path, scanOptions, removeLayers)
	if err != nil {
		return nil, err
	}
	if err := checkRoot(path); err != nil {
		return nil, fmt.Errorf("scan root closed during the scan: %w", err)
	}

	hash, err := reportHash(trivyReport.Results, fb != noFallback)
	if err != nil {
		return nil, err
	}
	return c.buildReport(trivyReport, hash, fb, start, mergesSbin(path))
}

// reportHash returns the ID of a filesystem report listing results. The sbom
// check sends a heartbeat in place of a host SBOM with the ID it sent last. A
// fallback and a full scan of a host whose packages all come from the OS list
// the same results, so osFallback goes into the ID for the full scan to
// replace the fallback.
func reportHash(results types.Results, osFallback bool) (string, error) {
	hasher := sha256.New()
	if err := encodeResults(hasher, results); err != nil {
		return "", fmt.Errorf("unable to compute hash for report: err: %w", err)
	}
	if osFallback {
		hasher.Write([]byte(sbom.OSFallbackProperty))
	}
	return "sha256:" + base64.StdEncoding.EncodeToString(hasher.Sum(nil)), nil
}

// encodeResults writes results to w as JSON, each result without its
// packages, then each package without its installed files, which the SBOM
// leaves out, so the heap holds the JSON of one package at a time.
func encodeResults(w io.Writer, results types.Results) error {
	enc := json.NewEncoder(w)
	for _, r := range results {
		packages := r.Packages
		r.Packages = nil
		if err := enc.Encode(&r); err != nil {
			return err
		}
		for _, pkg := range packages {
			pkg.InstalledFiles = nil
			if err := enc.Encode(&pkg); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Collector) scan(ctx context.Context, artifact artifact.Artifact, applier applier.Applier) (*types.Report, error) {
	localScanner := local.NewService(applier, c.osScanner, c.langScanner, c.vulnClient)
	s := scan.NewService(localScanner, artifact)

	trivyReport, err := s.ScanArtifact(ctx, types.ScanOptions{
		ScanRemovedPackages: false,
		PkgTypes:            types.PkgTypes,
		PkgRelationships:    ftypes.Relationships,
		Scanners:            types.Scanners{types.SBOMScanner},
	})
	if err != nil {
		return nil, err
	}

	return &trivyReport, nil
}

// buildReport turns trivyReport into a Report with id, from a scan that
// started at scanStart, of a root that links usr/sbin to bin when mergedSbin
// is set. fb tells why the report lists the OS packages alone, if it does. A
// report whose SBOM passes the size limit of c lists them alone too. When it
// holds none, or their SBOM passes the limit as well, buildReport returns the
// report with an error wrapping sbom.ErrScanNotSupported.
func (c *Collector) buildReport(trivyReport *types.Report, id string, fb fallback, scanStart time.Time, mergedSbin bool) (*Report, error) {
	log.Debugf("Found OS: %+v", trivyReport.Metadata.OS)
	pkgCount := 0
	for _, results := range trivyReport.Results {
		pkgCount += len(results.Packages)
	}
	log.Debugf("Found %d packages", pkgCount)

	opts := reportOptions{
		dependencies:    c.config.computeDependencies,
		simplifyBomRefs: c.config.simplifyBomRefs,
		fallback:        fb,
		usageIndex:      c.config.usageIndex,
		scanStart:       scanStart,
		mergedSbin:      mergedSbin,
	}
	report, err := newReport(id, trivyReport, c.marshaler, opts)
	if err != nil {
		return nil, err
	}
	size, limit := report.size(), c.config.maxSize
	if limit == 0 || size <= limit {
		return report, nil
	}

	osReport := *trivyReport
	osReport.Results = nil
	for _, r := range trivyReport.Results {
		if r.Class == types.ClassOSPkg && len(r.Packages) > 0 {
			osReport.Results = append(osReport.Results, r)
		}
	}
	if fb == noFallback && len(osReport.Results) > 0 {
		log.Warnf("The SBOM of %.256q takes up to %d bytes, over the limit of %d: it lists the OS packages alone", trivyReport.ArtifactName, size, limit)
		opts.fallback = sizeFallback
		if report, err = newReport(id, &osReport, c.marshaler, opts); err != nil {
			return nil, err
		}
		if size = report.size(); size <= limit {
			return report, nil
		}
	}
	return report, fmt.Errorf("%w: the SBOM of %.256q takes up to %d bytes, over the limit of %d", sbom.ErrScanNotSupported, trivyReport.ArtifactName, size, limit)
}
