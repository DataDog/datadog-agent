// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package fakeintakeconfig contains Pulumi-free fixture defaults.
package fakeintakeconfig

import "github.com/DataDog/datadog-agent/test/fakeintake/version"

// DefaultRCSigningKeySeed is the fixed ed25519 seed shared by every fakeintake
// start (Pulumi component, local Docker container or executor): a single
// well-known key lets every Remote-Config-capable agent talk to any fakeintake
// without per-instance key distribution.
const DefaultRCSigningKeySeed = "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"

// ImageURL resolves the shared pin; callers own profile lookup and lifecycle.
// The override is the same value the runner parameter store reads from
// E2E_FAKEINTAKE_IMAGE_OVERRIDE (see test/e2e-framework/AGENTS.md, "Fakeintake
// image version"): an empty override keeps the immutable tag pinned in
// test/fakeintake/version.
func ImageURL(image, override string) string {
	if override != "" {
		return override
	}
	return image + ":" + version.Tag
}
