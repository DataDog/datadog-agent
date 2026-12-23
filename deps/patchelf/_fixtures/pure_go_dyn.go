// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

// Minimal pure-Go dynamically linked ET_EXEC binary (matching msgo/purego
// binaries with PT_DYNAMIC, PT_TLS at vaddr=0/filesz=0, PT_GNU_STACK at
// vaddr=0/filesz=0, and .go.buildinfo).
package main

import (
	"fmt"
	_ "unsafe"
)

//go:cgo_import_dynamic _ _ "libc.so.6"

func main() {
	fmt.Println("ok")
}
