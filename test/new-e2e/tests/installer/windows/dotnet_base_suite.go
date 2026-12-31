// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package installer

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/semver"

	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/packages"
)

const (
	dotnetLibraryImage           = "apm-library-dotnet-package"
	dotnetReleasedTagsRepository = "install.datadoghq.com/" + dotnetLibraryImage
)

var (
	dotnetReleasedVersionRegex = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+-[0-9]+$`)
	cachedDotnetTags           []string
	cachedDotnetTagsErr        error
	cachedDotnetTagsOnce       sync.Once
)

func resolveLatestDotnetVersions(t testing.TB) (PackageVersion, PackageVersion) {
	t.Helper()
	cachedDotnetTagsOnce.Do(func() {
		var rawTags []string
		_, cachedDotnetTagsErr = backoff.Retry(t.Context(), func() (struct{}, error) {
			var err error
			rawTags, err = crane.ListTags(dotnetReleasedTagsRepository)
			return struct{}{}, err
		}, backoff.WithMaxTries(10), backoff.WithBackOff(backoff.NewConstantBackOff(1*time.Second)))
		if cachedDotnetTagsErr != nil {
			return
		}
		var versions []string
		for _, tag := range rawTags {
			if dotnetReleasedVersionRegex.MatchString(tag) {
				versions = append(versions, tag)
			}
		}
		sort.Slice(versions, func(i, j int) bool {
			return semver.Compare("v"+versions[i], "v"+versions[j]) > 0
		})
		cachedDotnetTags = versions
	})
	require.NoError(t, cachedDotnetTagsErr, "failed to list tags from %s", dotnetReleasedTagsRepository)
	require.GreaterOrEqual(t, len(cachedDotnetTags), 2, "expected at least 2 released versions in %s", dotnetReleasedTagsRepository)

	current := NewVersionFromPackageVersion(cachedDotnetTags[0])
	for _, tag := range cachedDotnetTags[1:] {
		candidate := NewVersionFromPackageVersion(tag)
		if candidate.Version() != current.Version() {
			return candidate, current
		}
	}
	t.Fatalf("expected at least 2 distinct released versions in %s", dotnetReleasedTagsRepository)
	return PackageVersion{}, PackageVersion{}
}

// dotnetLibraryVersions returns the previous and current .NET APM library package versions,
// honoring PREVIOUS_DOTNET_VERSION_PACKAGE / CURRENT_DOTNET_VERSION_PACKAGE env overrides
// and otherwise resolving the two latest distinct stable releases from the OCI registry.
func dotnetLibraryVersions(t testing.TB) (PackageVersion, PackageVersion) {
	t.Helper()
	previous := NewVersionFromPackageVersion(os.Getenv("PREVIOUS_DOTNET_VERSION_PACKAGE"))
	current := NewVersionFromPackageVersion(os.Getenv("CURRENT_DOTNET_VERSION_PACKAGE"))
	if previous.PackageVersion() == "" || current.PackageVersion() == "" {
		latestPrev, latestCurr := resolveLatestDotnetVersions(t)
		if previous.PackageVersion() == "" {
			previous = latestPrev
		}
		if current.PackageVersion() == "" {
			current = latestCurr
		}
	}
	return previous, current
}

func dotnetLibraryRegistry(v PackageVersion) string {
	lower := strings.ToLower(v.PackageVersion())
	if strings.Contains(lower, "beta") || strings.Contains(lower, "-rc.") || strings.Contains(lower, "pipeline.") {
		return packages.BetaRegistry
	}
	return packages.StableRegistry
}

type baseIISSuite struct {
	BaseSuite
	iisHelper *IISHelper
}

func (s *baseIISSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	// SetupSuite needs to defer s.CleanupOnSetupFailure() if what comes after BaseSuite.SetupSuite() can fail.
	defer s.CleanupOnSetupFailure()

	s.iisHelper = NewIISHelper(s)
	s.iisHelper.SetupIIS()
}

func (s *baseIISSuite) startIISApp(webConfigFile, aspxFile []byte) {
	s.iisHelper.StartIISApp(webConfigFile, aspxFile)
}

func (s *baseIISSuite) stopIISApp() {
	s.iisHelper.StopIISApp()
}

func (s *baseIISSuite) getLibraryPathFromInstrumentedIIS() string {
	return s.iisHelper.GetLibraryPathFromInstrumentedIIS()
}

func (s *baseIISSuite) assertSuccessfulPromoteExperiment(version string) {
	s.Require().Host(s.Env().RemoteHost).HasDatadogInstaller().Status().
		HasPackage("datadog-apm-library-dotnet").
		WithStableVersionMatchPredicate(func(actual string) {
			s.Require().Contains(actual, version)
		}).
		WithExperimentVersionEqual("")
}
