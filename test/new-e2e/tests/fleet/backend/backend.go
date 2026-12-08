// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package backend contains a fake fleet backend for use in tests.
package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/packages"
	"github.com/cenkalti/backoff/v7"
	"github.com/google/go-containerregistry/pkg/crane"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	goversion "github.com/hashicorp/go-version"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/semver"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/daemon"
)

// Backend is the fake fleet backend.
type Backend struct {
	t      func() *testing.T
	daemon *daemon.Client
}

// New creates a new Backend.
func New(t func() *testing.T, host *environments.Host) *Backend {
	return &Backend{t: t, daemon: daemon.NewClient(t, host.RemoteHost)}
}

// FileOperationType is the type of operation to perform on the config.
type FileOperationType = daemon.FileOperationType

const (
	// FileOperationPatch patches the config at the given path with the given JSON patch (RFC 6902).
	FileOperationPatch = daemon.FileOperationPatch
	// FileOperationMergePatch merges the config at the given path with the given JSON merge patch (RFC 7396).
	FileOperationMergePatch = daemon.FileOperationMergePatch
	// FileOperationJQ transforms the config at the given path by running a jq transform over it.
	FileOperationJQ = daemon.FileOperationJQ
	// FileOperationDelete deletes the config at the given path.
	FileOperationDelete = daemon.FileOperationDelete
)

// ConfigOperations is the list of operations to perform on the config.
type ConfigOperations = daemon.ConfigOperations

// FileOperation is the operation to perform on a config.
type FileOperation = daemon.FileOperation

const agentPackage = "datadog-agent"

// StartConfigExperiment starts a config experiment for the given package.
func (b *Backend) StartConfigExperiment(operations ConfigOperations, secrets map[string]string) error {
	b.t().Logf("Starting config experiment")
	output, err := b.daemon.StartConfigExperiment(agentPackage, operations, secrets, daemon.WithRestartWait())
	if err != nil {
		return fmt.Errorf("%w, output: %s", err, output)
	}
	b.t().Logf("Config experiment started")
	return nil
}

// PromoteConfigExperiment promotes a config experiment for the given package.
func (b *Backend) PromoteConfigExperiment() error {
	b.t().Logf("Promoting config experiment")
	output, err := b.daemon.PromoteConfigExperiment(agentPackage, daemon.WithRestartWait())
	if err != nil {
		return fmt.Errorf("%w, output: %s", err, output)
	}
	b.t().Logf("Config experiment promoted")
	return nil
}

// StopConfigExperiment stops a config experiment for the given package.
func (b *Backend) StopConfigExperiment() error {
	b.t().Logf("Stopping config experiment")
	output, err := b.daemon.StopConfigExperiment(agentPackage, daemon.WithRestartWait())
	if err != nil {
		return fmt.Errorf("%w, output: %s", err, output)
	}
	b.t().Logf("Config experiment stopped")
	return nil
}

// StartExperiment starts an update experiment for the given package.
func (b *Backend) StartExperiment(pkg string, version string) error {
	b.t().Logf("Starting update experiment for package %s version %s", pkg, version)
	err := b.setCatalog()
	if err != nil {
		return fmt.Errorf("error setting catalog: %w", err)
	}
	output, err := b.daemon.StartExperiment(pkg, version, daemon.WithRestartWait())
	if err != nil {
		return fmt.Errorf("%w, output: %s", err, output)
	}
	b.t().Logf("Experiment started")
	return nil
}

// PromoteExperiment promotes an update experiment for the given package.
func (b *Backend) PromoteExperiment(pkg string) error {
	b.t().Logf("Promoting update experiment for package %s", pkg)
	output, err := b.daemon.PromoteExperiment(pkg)
	if err != nil {
		return fmt.Errorf("%w, output: %s", err, output)
	}
	b.t().Logf("Experiment promoted")
	return nil
}

// StopExperiment stops an update experiment for the given package.
func (b *Backend) StopExperiment(pkg string) error {
	b.t().Logf("Stopping update experiment for package %s", pkg)
	output, err := b.daemon.StopExperiment(pkg, daemon.WithRestartWait())
	if err != nil {
		return fmt.Errorf("%w, output: %s", err, output)
	}
	b.t().Logf("Experiment stopped")
	return nil
}

// RemoteConfigStatusPackage returns the status of the remote config for a given package.
func (b *Backend) RemoteConfigStatusPackage(packageName string) (daemon.RemoteConfigStatePackage, error) {
	return b.daemon.RemoteConfigStatusPackage(packageName)
}

// RemoteConfigStatus returns the status of the remote config.
func (b *Backend) RemoteConfigStatus() (daemon.RemoteConfigState, error) {
	return b.daemon.RemoteConfigStatus()
}

// Branch is the branch of the package.
type Branch string

const (
	// BranchStable is the stable branch of the package.
	BranchStable Branch = "stable"
	// BranchTesting is the testing branch of the package.
	BranchTesting Branch = "testing"
)

type catalogEntry struct {
	daemon.PackageEntry

	branch Branch
}

// Catalog is the catalog of available packages.
type Catalog struct {
	packages []catalogEntry
}

// Latest returns the latest version for a given package and branch.
func (c *Catalog) Latest(branch Branch, pkg string) string {
	return c.LatestMinus(branch, pkg, 0)
}

// LatestMinus returns the version that is N versions behind the latest, for a given package and branch.
func (c *Catalog) LatestMinus(branch Branch, pkg string, minus int) string {
	var currentMinor string
	for _, entry := range c.packages {
		if entry.Package != pkg || entry.branch != branch {
			continue
		}
		if currentMinor == "" {
			currentMinor = semver.MajorMinor(entry.Version)
		}
		if semver.MajorMinor(entry.Version) != currentMinor {
			minus--
		}
		if minus == 0 {
			return entry.Version
		}
	}
	panic(fmt.Errorf("package %s %s %d not found", pkg, branch, minus))
}

// A numeric suffix is the package revision, not a prerelease (for example,
// 7.86.1-2). RC and development builds must not become upgrade baselines.
var releasedPackageVersion = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9]+)?$`)

func validPackageVersion(version string) bool {
	_, err := goversion.NewVersion(version)
	return err == nil
}

// ErrNoReleasedVersions means the requested minor has no stable packages in the
// otherwise valid release catalog, for example while main is ahead of a minor
// awaiting its first release. Invalid or empty catalogs return other errors.
var ErrNoReleasedVersions = errors.New("no released package versions")

// PreviousMinorVersions returns every released patch and package revision from
// the exact minor release minus versions before currentVersion, within its major
// release. It deduplicates catalog aliases and returns descending versions while
// preserving their original spelling. A missing minor is an error, not a reason
// to substitute another release or silently omit upgrade coverage.
func (c *Catalog) PreviousMinorVersions(branch Branch, pkg, currentVersion string, minus int) ([]string, error) {
	current, err := goversion.NewVersion(currentVersion)
	if err != nil {
		return nil, fmt.Errorf("invalid current package version %q", currentVersion)
	}
	if minus <= 0 {
		return nil, fmt.Errorf("minor release offset must be positive, got %d", minus)
	}
	major, minor := current.Segments()[0], current.Segments()[1]
	if minus > minor {
		return nil, fmt.Errorf("minor release offset %d precedes major release %d for %s", minus, major, currentVersion)
	}
	wantedMinor := fmt.Sprintf("%d.%d", major, minor-minus)
	unique := make(map[string]string)
	hasReleasedVersion := false
	for _, entry := range c.packages {
		if entry.Package != pkg || entry.branch != branch {
			continue
		}
		packageVersion, err := goversion.NewVersion(entry.Version)
		if err != nil {
			return nil, fmt.Errorf("invalid catalog package version %q for package %s on branch %s", entry.Version, pkg, branch)
		}
		if !releasedPackageVersion.MatchString(entry.Version) {
			continue
		}
		hasReleasedVersion = true
		normalized := "v" + strings.TrimPrefix(entry.Version, "v")
		if packageVersion.Segments()[0] != major || packageVersion.Segments()[1] != minor-minus {
			continue
		}
		// Prefer the unprefixed spelling if aliases expose both forms, so the
		// result is independent of registry listing order.
		if previous, exists := unique[normalized]; !exists || entry.Version < previous {
			unique[normalized] = entry.Version
		}
	}
	if !hasReleasedVersion {
		return nil, fmt.Errorf("catalog contains no released versions of package %s on branch %s", pkg, branch)
	}
	if len(unique) == 0 {
		return nil, fmt.Errorf("%w: package %s on branch %s for minor %s (current %s, offset %d)", ErrNoReleasedVersions, pkg, branch, strings.TrimPrefix(wantedMinor, "v"), currentVersion, minus)
	}
	versions := make([]string, 0, len(unique))
	for _, version := range unique {
		versions = append(versions, version)
	}
	sort.Slice(versions, func(i, j int) bool {
		return goversion.Must(goversion.NewVersion(versions[i])).GreaterThan(goversion.Must(goversion.NewVersion(versions[j])))
	})
	return versions, nil
}

func (b *Backend) setCatalog() error {
	b.t().Logf("Setting catalog")
	catalog := b.Catalog()
	var entries []daemon.PackageEntry
	for _, entry := range catalog.packages {
		entries = append(entries, entry.PackageEntry)
	}
	output, err := b.daemon.SetCatalog(daemon.Catalog{Packages: entries})
	if err != nil {
		return fmt.Errorf("%w, output: %s", err, output)
	}
	return nil
}

var cachedCatalog *Catalog
var cachedCatalogOnce sync.Once

// Catalog returns the catalog.
func (b *Backend) Catalog() *Catalog {
	return LoadCatalog(b.t())
}

// LoadCatalog resolves the shared package catalog without requiring a provisioned
// host, allowing upgrade tests to enumerate their source versions before setup.
func LoadCatalog(t *testing.T) *Catalog {
	t.Helper()
	cachedCatalogOnce.Do(func() {
		b := &Backend{t: func() *testing.T { return t }}
		catalog, err := b.getCatalog(false)
		if err != nil {
			t.Fatalf("error getting catalog: %v", err)
			return
		}
		cachedCatalog = catalog
	})
	if cachedCatalog == nil {
		t.Fatalf("catalog is nil")
	}
	return cachedCatalog
}

// LoadUpgradeHistoryCatalog validates released source packages and the CI candidate.
// Existing Fleet scenarios continue to use the unfiltered shared catalog.
func LoadUpgradeHistoryCatalog(t *testing.T) *Catalog {
	t.Helper()
	b := &Backend{t: func() *testing.T { return t }}
	catalog, err := b.getCatalog(true)
	require.NoError(t, err, "loading upgrade history catalog")
	return catalog
}

func (b *Backend) getCatalog(upgradeHistory bool) (*Catalog, error) {
	var catalog Catalog

	urls := []string{"installtesting.datad0g.com/agent-package:pipeline-" + packages.PipelineID()}
	var prodTags []string
	err := b.retry(func() error {
		var err error
		if upgradeHistory {
			prodTags, err = getReleasedImageTags("install.datadoghq.com/agent-package")
		} else {
			prodTags, err = crane.ListTags("install.datadoghq.com/agent-package")
		}
		return err
	}, backoff.WithMaxTries(10), backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)))
	if err != nil {
		return nil, err
	}
	for _, tag := range prodTags {
		urls = append(urls, "install.datadoghq.com/agent-package:"+tag)
	}
	for _, url := range urls {
		var version string
		err := b.retry(func() error {
			var err error
			version, err = getImageVersion(url)
			if err == nil && upgradeHistory && !validPackageVersion(version) {
				return fmt.Errorf("image %s has missing or invalid package version annotation %q", url, version)
			}
			return err
		}, backoff.WithMaxTries(10), backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)))
		if err != nil {
			return nil, err
		}
		var branch Branch
		switch {
		case strings.HasPrefix(url, "installtesting.datad0g.com"):
			branch = BranchTesting
		case strings.HasPrefix(url, "install.datadoghq.com"):
			branch = BranchStable
		default:
			return nil, fmt.Errorf("unsupported URL: %s", url)
		}
		catalog.packages = append(catalog.packages, catalogEntry{
			PackageEntry: daemon.PackageEntry{
				Package: "datadog-agent",
				Version: version,
				URL:     "oci://" + url,
			},
			branch: branch,
		})
	}
	sort.Slice(catalog.packages, func(i, j int) bool {
		return semver.Compare("v"+catalog.packages[i].Version, "v"+catalog.packages[j].Version) > 0
	})
	return &catalog, nil
}

// retry retries fn until it succeeds or opts exhaust it.
func (b *Backend) retry(fn func() error, opts ...backoff.RetryOption) error {
	b.t().Helper()
	_, err := backoff.Retry(b.t().Context(), func() (struct{}, error) {
		return struct{}{}, fn()
	}, opts...)
	return err
}

func getImageVersion(ref string) (string, error) {
	p := v1.Platform{
		OS:           "linux",
		Architecture: "amd64",
	}
	raw, err := crane.Manifest(ref, crane.WithPlatform(&p))
	if err != nil {
		return "", err
	}
	var m v1.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", err
	}
	version, ok := m.Annotations["com.datadoghq.package.version"]
	if !ok {
		return "unknown", nil
	}
	return version, nil
}

func getReleasedImageTags(src string) ([]string, error) {
	tags, err := crane.ListTags(src)
	if err != nil {
		return nil, err
	}
	var releases []string
	for _, tag := range tags {
		// Production also contains aliases and non-release test images.
		if releasedPackageVersion.MatchString(tag) {
			releases = append(releases, tag)
		}
	}
	return releases, nil
}
