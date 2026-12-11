// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package main is a minimal Go binary used to verify Linux FIPS requirefips enforcement.
package main

import "crypto/sha256"

func main() {
	_ = sha256.Sum256(nil)
}
