// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package backend resolves the package catalog and the versions the fleet tests upgrade between.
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

	"github.com/cenkalti/backoff/v7"
	"github.com/google/go-containerregistry/pkg/crane"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	goversion "github.com/hashicorp/go-version"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/semver"

	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/daemon"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/packages"
)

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

// After a final tag (for example 7.87.0), release-branch pipelines build
// versions such as 7.87.0.git.46.bead97f.pipeline.164304073-1: the git suffix
// follows X.Y.Z with a dot rather than the "-" that main (X.Y.Z-devel.git...)
// and RC (X.Y.Z-rc.N.git...) pipelines carry, and go-version rejects it.
var postTagPipelineVersion = regexp.MustCompile(`^(v?[0-9]+\.[0-9]+\.[0-9]+)\.(git\..+)$`)

// parsePackageVersion parses a package version, treating the git suffix of a
// post-tag release-branch pipeline as a prerelease, so that
// 7.87.0.git.46... parses as 7.87.0-git.46.... Only the parsed value changes:
// callers keep the original string, which is what the installer expects.
func parsePackageVersion(version string) (*goversion.Version, error) {
	if m := postTagPipelineVersion.FindStringSubmatch(version); m != nil {
		version = m[1] + "-" + m[2]
	}
	return goversion.NewVersion(version)
}

func validPackageVersion(version string) bool {
	_, err := parsePackageVersion(version)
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
	current, err := parsePackageVersion(currentVersion)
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
		packageVersion, err := parsePackageVersion(entry.Version)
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
		return goversion.Must(parsePackageVersion(versions[i])).GreaterThan(goversion.Must(parsePackageVersion(versions[j])))
	})
	return versions, nil
}

// DaemonCatalog returns the catalog in the form `datadog-installer daemon set-catalog` takes.
func (c *Catalog) DaemonCatalog() daemon.Catalog {
	var entries []daemon.PackageEntry
	for _, entry := range c.packages {
		entries = append(entries, entry.PackageEntry)
	}
	return daemon.Catalog{Packages: entries}
}

var cachedCatalog *Catalog
var cachedCatalogOnce sync.Once

// LoadCatalog resolves the shared package catalog without requiring a provisioned
// host, allowing upgrade tests to enumerate their source versions before setup.
func LoadCatalog(t *testing.T) *Catalog {
	t.Helper()
	cachedCatalogOnce.Do(func() {
		catalog, err := getCatalog(t, false)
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
	catalog, err := getCatalog(t, true)
	require.NoError(t, err, "loading upgrade history catalog")
	return catalog
}

// releasedTagsRepository lists the released Agent tags. The catalog downloads them from
// packages.StableRegistry instead.
const releasedTagsRepository = "install.datadoghq.com/" + packages.AgentImage

type catalogSource struct {
	ref    string
	pkg    packages.Package
	branch Branch
}

func getCatalog(t *testing.T, upgradeHistory bool) (*Catalog, error) {
	var catalog Catalog

	pipeline := packages.PipelinePackage(packages.AgentImage, packages.PipelineID())
	sources := []catalogSource{{ref: strings.TrimPrefix(pipeline.URL(), "oci://"), pkg: pipeline, branch: BranchTesting}}
	var prodTags []string
	err := retry(t, func() error {
		var err error
		if upgradeHistory {
			prodTags, err = getReleasedImageTags(releasedTagsRepository)
		} else {
			prodTags, err = crane.ListTags(releasedTagsRepository)
		}
		return err
	}, backoff.WithMaxTries(10), backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)))
	if err != nil {
		return nil, err
	}
	for _, tag := range prodTags {
		sources = append(sources, catalogSource{ref: releasedTagsRepository + ":" + tag, pkg: packages.ReleasedPackage(packages.AgentImage, tag), branch: BranchStable})
	}
	for _, source := range sources {
		var version string
		err := retry(t, func() error {
			var err error
			version, err = getImageVersion(source.ref)
			if err == nil && upgradeHistory && !validPackageVersion(version) {
				return fmt.Errorf("image %s has missing or invalid package version annotation %q", source.ref, version)
			}
			return err
		}, backoff.WithMaxTries(10), backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)))
		if err != nil {
			return nil, err
		}
		catalog.packages = append(catalog.packages, catalogEntry{
			PackageEntry: daemon.PackageEntry{
				Package: "datadog-agent",
				Version: version,
				URL:     source.pkg.URL(),
			},
			branch: source.branch,
		})
	}
	sort.Slice(catalog.packages, func(i, j int) bool {
		return semver.Compare("v"+catalog.packages[i].Version, "v"+catalog.packages[j].Version) > 0
	})
	return &catalog, nil
}

func retry(t *testing.T, fn func() error, opts ...backoff.RetryOption) error {
	_, err := backoff.Retry(t.Context(), func() (struct{}, error) {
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
