// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package gce

// offlineMetadataURL is an unroutable scheme: requests fail before any proxy
// lookup or dial, instantly and identically on every machine.
const offlineMetadataURL = "offlinetest://169.254.169.254/computeMetadata/v1"

// Keep the metadata endpoint offline in test binaries: an answered dial parks
// connections that hang synctest bubbles, a hanging one costs ~1s per hostname
// resolution. gce's own tests override metadataURL with local fixtures.
func init() {
	metadataURL = offlineMetadataURL
	metadataURLDefault = offlineMetadataURL
}
