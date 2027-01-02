// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package gzipimpl provides a set of functions for compressing with zlib / zstd / gzip
package gzipimpl

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"

	"github.com/DataDog/datadog-agent/pkg/util/compression"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// maxDecompressedSize is the maximum output size of Decompress.
const maxDecompressedSize = 64 << 20

// ErrDecompressedSizeExceeded is returned when Decompress output exceeds maxDecompressedSize.
var ErrDecompressedSizeExceeded = fmt.Errorf("gzip: decompressed size exceeds %d bytes", maxDecompressedSize)

// Requires contains the compression level for gzip compression
type Requires struct {
	Level int
}

// GzipStrategy is the strategy for when serializer_compression_kind is gzip
type GzipStrategy struct {
	level int
}

// New returns a new GzipStrategy
func New(req Requires) compression.Compressor {
	level := req.Level
	if level < gzip.NoCompression {
		log.Warnf("Gzip log level set to %d, minimum is %d.", level, gzip.NoCompression)
		level = gzip.NoCompression
	} else if level > gzip.BestCompression {
		log.Warnf("Gzip log level set to %d, maximum is %d.", level, gzip.BestCompression)
		level = gzip.BestCompression
	}

	return &GzipStrategy{
		level: level,
	}
}

// Compress will compress the data with gzip
func (s *GzipStrategy) Compress(src []byte) (result []byte, err error) {
	var compressedPayload bytes.Buffer
	gzipWriter, err := gzip.NewWriterLevel(&compressedPayload, s.level)

	if err != nil {
		return nil, err
	}
	_, err = gzipWriter.Write(src)
	if err != nil {
		return nil, err
	}
	// Close writes the remaining data and the final block. Calling Flush
	// before Close only adds a 5-byte sync block.
	//
	// Should Go's internals change FuzzGzipCompressBound will fail.
	err = gzipWriter.Close()
	if err != nil {
		return nil, err
	}

	return compressedPayload.Bytes(), nil
}

// Decompress will decompress the data with gzip
func (s *GzipStrategy) Decompress(src []byte) ([]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(src))
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	// Read all decompressed data, up to maxDecompressedSize
	var result bytes.Buffer
	n, err := io.Copy(&result, io.LimitReader(reader, maxDecompressedSize+1))
	if err != nil {
		return nil, err
	}
	if n > maxDecompressedSize {
		return nil, ErrDecompressedSizeExceeded
	}

	return result.Bytes(), nil
}

// CompressBound returns the worst case size needed for a destination buffer
// when using gzip. Return value will be > `sourceLen`.
func (s *GzipStrategy) CompressBound(sourceLen int) int {
	// Inputs of 64 bytes or less are never larger than stored, as n+5 bytes is never above Go's 70-byte table guess: 10+5+5 (Flush)+5+8 bytes of overhead.
	// The final block is 5 bytes on Go 1.26 and 2 on Go 1.27. TODO: use n+30 when otel-used modules (modules.yml) require Go 1.27 (currently they require 1.26).
	// REF https://github.com/golang/go/blob/go1.27.5/src/compress/flate/huffman_bit_writer.go#L1012-L1018
	if sourceLen <= 64 {
		return sourceLen + 33
	}

	// The formula is: sourceLen + ceil(sourceLen/32768)*5 + 260
	//
	// Stored block overhead (ceil(sourceLen/32768)*5):
	//
	//   - 32768 bytes: smallest full block (32768 tokens at levels 7 to 9)
	//   - 5 bytes per block: header (3 bits type + 5 bits padding + 16 bits LEN + 16 bits NLEN)
	//
	// When deflate cannot compress data, it falls back to stored blocks. We
	// compute ceil(sourceLen/32768) via (sourceLen+32767)/32768, minimum 1 block.
	//
	// Constant 260 breakdown:
	//
	//   - 10 bytes: gzip header (magic, method, flags, mtime, xfl, os)
	//   - 8 bytes: gzip trailer (CRC32 + ISIZE)
	//   - 5 bytes: empty stored block written by Flush()
	//   - 2 bytes: Go's compress/flate empty final block on Close() (10 bits)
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
	// REF https://www.ietf.org/rfc/rfc1952.txt
	// REF https://www.rfc-editor.org/rfc/rfc1951#section-3.2.7
	// REF https://stackoverflow.com/a/25454430
	// REF https://github.com/golang/go/blob/go1.27.5/src/compress/flate/huffman_bit_writer.go#L529
	// REF https://github.com/golang/go/blob/go1.27.5/src/compress/flate/deflate.go#L709
	// REF https://github.com/golang/go/blob/go1.27.5/src/compress/flate/huffman_bit_writer.go#L979
	// REF https://github.com/golang/go/blob/go1.27.5/src/compress/flate/huffman_bit_writer.go#L1008-L1018
	// REF https://github.com/golang/go/blob/go1.27.5/src/compress/flate/deflate.go#L45
	storedBlocks := (sourceLen + 32767) / 32768
	if storedBlocks == 0 {
		storedBlocks = 1
	}
	return sourceLen + storedBlocks*5 + 260
}

// ContentEncoding returns the content encoding value for gzip
func (s *GzipStrategy) ContentEncoding() string {
	return compression.GzipEncoding
}

// NewStreamCompressor returns a new gzip Writer
func (s *GzipStrategy) NewStreamCompressor(output *bytes.Buffer) compression.StreamCompressor {
	// Ensure level is within a range that doesn't cause NewWriterLevel to error.
	level := s.level
	if level < gzip.HuffmanOnly {
		log.Warnf("Gzip streaming log level set to %d, minimum is %d. Setting to minimum.", level, gzip.HuffmanOnly)
		level = gzip.HuffmanOnly
	}

	if level > gzip.BestCompression {
		log.Warnf("Gzip streaming log level set to %d, maximum is %d. Setting to maximum.", level, gzip.BestCompression)
		level = gzip.BestCompression
	}

	writer, err := gzip.NewWriterLevel(output, level)
	if err != nil {
		log.Warnf("Error creating gzip writer with level %d. Using default.", level)
		writer = gzip.NewWriter(output)
	}

	return writer
}
