// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package fakeintake

import (
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/bazelbuild/rules_go/go/runfiles"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
)

// imageDigestRlocationpath locates the digest of the image built from the sources.
var imageDigestRlocationpath string

// imageDigest reads the digest at imageDigestRlocationpath.
var imageDigest = sync.OnceValues(func() (string, error) {
	path, err := runfiles.Rlocation(imageDigestRlocationpath)
	if err != nil {
		return "", fmt.Errorf("please either run `dda inv new-e2e-tests.run` or set E2E_FAKEINTAKE_IMAGE_OVERRIDE: %w", err)
	}
	digest, err := os.ReadFile(path)
	return strings.TrimSpace(string(digest)), err
})

// ImageURL returns the fakeintake image for the given registry-qualified image
// name: the FakeintakeImageOverride runner parameter if set, else <image>@<digest>.
func ImageURL(image string) string {
	if override, err := runner.GetProfile().ParamStore().GetWithDefault(parameters.FakeintakeImageOverride, ""); err == nil && override != "" {
		return override
	}
	digest, err := imageDigest()
	if err != nil {
		panic(err)
	}
	return image + "@" + digest
}
