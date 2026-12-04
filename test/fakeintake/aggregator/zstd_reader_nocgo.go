// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !cgo

package aggregator

import (
	"io"

	"github.com/klauspost/compress/zstd"
)

// cgoEnabled is false in the pure-Go build.
const cgoEnabled = false

// newZstdReader returns a ReadCloser decompressing src, using the pure-Go
// klauspost zstd decoder. It is selected when cgo is disabled, which makes the
// fakeintake server cross-compilable to any GOOS/GOARCH with plain `go build`
// (e.g. to aix/ppc64, where no cgo cross toolchain is available on the runner).
func newZstdReader(src io.Reader) (io.ReadCloser, error) {
	decoder, err := zstd.NewReader(src)
	if err != nil {
		return nil, err
	}
	return &zstdReadCloser{decoder}, nil
}

type zstdReadCloser struct {
	decoder *zstd.Decoder
}

func (z *zstdReadCloser) Read(p []byte) (int, error) {
	return z.decoder.Read(p)
}

func (z *zstdReadCloser) Close() error {
	z.decoder.Close()
	return nil
}

// compressZstd compresses src with the pure-Go klauspost zstd encoder.
func compressZstd(src []byte, level int) ([]byte, error) {
	encoder, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(level)),
		zstd.WithEncoderConcurrency(1),
	)
	if err != nil {
		return nil, err
	}
	defer encoder.Close()
	return encoder.EncodeAll(src, nil), nil
}
