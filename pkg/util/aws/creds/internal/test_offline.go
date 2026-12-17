// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package ec2internal

// offlineMetadataURL uses an unsupported scheme: requests fail before any
// proxy lookup or dial, instantly and identically on every machine.
const offlineMetadataURL = "offlinetest://169.254.169.254"

// Keep the IMDS endpoints offline in test binaries: an answered dial parks
// connections that hang synctest bubbles, a hanging one costs the metadata
// timeout per request. Tests that need IMDS set these URLs to local fixtures.
func init() {
	MetadataURL = offlineMetadataURL + "/latest/meta-data"
	TokenURL = offlineMetadataURL + "/latest/api/token"
	InstanceIdentityURL = offlineMetadataURL + "/latest/dynamic/instance-identity/document/"
}
