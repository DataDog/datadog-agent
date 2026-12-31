// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package zlibimpl

import (
	"bytes"
	"math/rand/v2"
	"testing"
)

// Asserts that b == decompress(compress(b)) for all b.
func FuzzZlibIdentity(f *testing.F) {
	f.Add([]byte("hello world"))
	f.Add([]byte(""))
	f.Add([]byte("a"))
	f.Add([]byte(string(make([]byte, 1000))))
	f.Add([]byte("The quick brown fox jumps over the lazy dog"))
	f.Add(bytes.Repeat([]byte("abcd"), 250))

	c := New()
	f.Fuzz(func(t *testing.T, data []byte) {
		compressed, err := c.Compress(data)
		if err != nil {
			t.Fatalf("Compress failed: %v", err)
		}

		decompressed, err := c.Decompress(compressed)
		if err != nil {
			t.Fatalf("Decompress failed: %v", err)
		}

		if !bytes.Equal(data, decompressed) {
			t.Errorf("Identity property violated: decompress(compress(b)) != b")
		}
	})
}

// Asserts that len(compress(b)) <= CompressBound(len(b)) for all b.
func FuzzZlibCompressBound(f *testing.F) {
	f.Add([]byte("hello world"))
	f.Add([]byte(""))
	f.Add([]byte("a"))
	f.Add([]byte(string(make([]byte, 1000))))
	f.Add([]byte("The quick brown fox jumps over the lazy dog"))
	f.Add(bytes.Repeat([]byte("abcd"), 250))

	c := New()
	f.Fuzz(func(t *testing.T, data []byte) {
		compressed, err := c.Compress(data)
		if err != nil {
			t.Fatalf("Compress failed: %v", err)
		}

		bound := c.CompressBound(len(data))
		if len(compressed) > bound {
			t.Errorf("CompressBound violated: len(compress(b))=%d > CompressBound(len(b))=%d", len(compressed), bound)
		}
	})
}

// Asserts the bound holds for small inputs written with Write, Flush and Close.
func TestZlibCompressBoundSmallInputsWithFlush(t *testing.T) {
	data := make([]byte, 64)
	rng := rand.NewChaCha8([32]byte{})
	c := New()
	for n := 0; n <= 64; n++ {
		rng.Read(data[:n])
		var out bytes.Buffer
		w := c.NewStreamCompressor(&out)
		if _, err := w.Write(data[:n]); err != nil {
			t.Fatalf("Write failed: %v", err)
		}
		if err := w.Flush(); err != nil {
			t.Fatalf("Flush failed: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
		if bound := c.CompressBound(n); out.Len() > bound {
			t.Errorf("CompressBound violated: stream output %d > CompressBound(%d)=%d", out.Len(), n, bound)
		}
	}
}
