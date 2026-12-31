// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package zlibimpl provides a set of functions for compressing with zlib
package zlibimpl

import (
	"bytes"
	"compress/zlib"
	"io"

	"github.com/DataDog/datadog-agent/pkg/util/compression"
)

// ZlibStrategy is the strategy for when serializer_compressor_kind is zlib
type ZlibStrategy struct{}

// New returns a new ZlibStrategy
func New() compression.Compressor {
	return &ZlibStrategy{}
}

// Compress will compress the data with zlib
func (s *ZlibStrategy) Compress(src []byte) ([]byte, error) {
	var b bytes.Buffer
	w := zlib.NewWriter(&b)
	_, err := w.Write(src)
	if err != nil {
		return nil, err
	}
	err = w.Close()
	if err != nil {
		return nil, err
	}
	dst := b.Bytes()
	return dst, nil
}

// Decompress will decompress the data with zlib
func (s *ZlibStrategy) Decompress(src []byte) ([]byte, error) {
	r, err := zlib.NewReader(bytes.NewReader(src))
	if err != nil {
		return nil, err
	}
	defer r.Close()

	dst, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	return dst, nil
}

// CompressBound returns the worst case size needed for a destination buffer.
// Return value will be > `sourceLen`.
func (s *ZlibStrategy) CompressBound(sourceLen int) int {
	// Inputs of 64 bytes or less are stored, as n+5 bytes is never above Go's 70-byte table guess: 2+5+5 (Flush)+5+4 bytes of overhead.
	// The final block is 5 bytes on Go 1.26 and 2 on Go 1.27. TODO: use n+18 when otel-used modules (modules.yml) require Go 1.27 (currently they require 1.26).
	// REF https://github.com/golang/go/blob/go1.27.5/src/compress/flate/huffman_bit_writer.go#L1012-L1018
	if sourceLen <= 64 {
		return sourceLen + 21
	}

	// The formula is: sourceLen + (sourceLen >> 12) + (sourceLen >> 14) + (sourceLen >> 25) + 253
	//
	// Bit shifts (approximate stored block overhead for incompressible
	// data):
	//
	//   - sourceLen >> 12: divides by 4096, ~0.024% overhead
	//   - sourceLen >> 14: divides by 16384, ~0.006% overhead
	//   - sourceLen >> 25: divides by 33554432, negligible but covers edge cases
	//
	// These approximate the 5-byte-per-block overhead when deflate falls
	// back to stored (uncompressed) blocks. Each stored block holds up to
	// 65535 bytes and has a 5-byte header (3 bits type + 5 bits padding +
	// 16 bits LEN + 16 bits NLEN).
	//
	// Constant 253 breakdown:
	//
	//   - 2 bytes: zlib header (CMF + FLG)
	//   - 5 bytes: header of the first stored block
	//   - 5 bytes: empty stored block written by Flush()
	//   - 2 bytes: Go's compress/flate empty final block on Close() (10 bits)
	//   - 4 bytes: Adler-32 checksum trailer
	//   - 235 bytes: largest literal-only Huffman header (17 + 19*3 + 258*7 bits)
	//
	// Go 1.27 chooses between stored and Huffman for each block. The stored size
	// is exact (data + 5 bytes). For Huffman, Go does not compute the table size:
	// it guesses 70 bytes, or the size of the previous table, which can be smaller.
	// If the real table is larger than the guessed size, Go can choose Huffman
	// when stored was smaller. The block is then larger than stored by at most
	// (real table - guessed size), which is less than one full table.
	// Go guesses only for blocks that encode bytes without repeats. Their table
	// is at most 235 bytes.
	//
	// REF github.com/madler/zlib/blob/75133f8599b7b4509db50e673c66a42c1da1be03/compress.c#L87
	// REF https://www.rfc-editor.org/rfc/rfc1950
	// REF https://www.rfc-editor.org/rfc/rfc1951#section-3.2.7
	// REF https://stackoverflow.com/a/25454430
	// REF https://github.com/golang/go/blob/go1.27.5/src/compress/flate/huffman_bit_writer.go#L529
	// REF https://github.com/golang/go/blob/go1.27.5/src/compress/flate/deflate.go#L709
	// REF https://github.com/golang/go/blob/go1.27.5/src/compress/flate/huffman_bit_writer.go#L979
	// REF https://github.com/golang/go/blob/go1.27.5/src/compress/flate/huffman_bit_writer.go#L1008-L1018
	return sourceLen + (sourceLen >> 12) + (sourceLen >> 14) + (sourceLen >> 25) + 253
}

// ContentEncoding returns the content encoding value for zlib
func (s *ZlibStrategy) ContentEncoding() string {
	return compression.ZlibEncoding
}

// NewStreamCompressor returns a new zlib writer
func (s *ZlibStrategy) NewStreamCompressor(output *bytes.Buffer) compression.StreamCompressor {
	return zlib.NewWriter(output)
}
