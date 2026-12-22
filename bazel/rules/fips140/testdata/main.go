// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package main checks that a FIPS-platform binary (fips140 Go SDK) runs in
// FIPS 140 mode by default.
package main

import (
	"crypto/fips140"
	"fmt"
	"os"
)

func main() {
	fmt.Printf("fips enabled: %v\n", fips140.Enabled())
	fmt.Printf("module version: %v\n", fips140.Version())
	if !fips140.Enabled() {
		os.Exit(1)
	}
}
