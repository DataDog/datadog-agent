// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build cgo

package aggregator

import (
	"io"

	"github.com/DataDog/zstd"
)

// cgoEnabled is false in the pure-Go build (see zstd_reader_nocgo.go).
const cgoEnabled = true

// newZstdReader returns a ReadCloser decompressing src, using the cgo
// DataDog/zstd bindings. See zstd_reader_nocgo.go for the pure-Go build.
func newZstdReader(src io.Reader) (io.ReadCloser, error) {
	return zstd.NewReader(src), nil
}

// compressZstd compresses src with the cgo DataDog/zstd bindings.
func compressZstd(src []byte, level int) ([]byte, error) {
	return zstd.CompressLevel(nil, src, level)
}
