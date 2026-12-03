// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package stream

import (
	"encoding/binary"
	"math"
	"unsafe"
)

// decoder reads values from the front of a byte slice. A read past the end or
// of a malformed varint sets bad and returns a zero value.
type decoder struct {
	b   []byte
	bad bool
}

func (d *decoder) empty() bool {
	return len(d.b) == 0
}

func (d *decoder) uvarint() uint64 {
	v, n := binary.Uvarint(d.b)
	if n <= 0 {
		d.bad = true
		return 0
	}
	d.b = d.b[n:]
	return v
}

func (d *decoder) varint() int64 {
	v, n := binary.Varint(d.b)
	if n <= 0 {
		d.bad = true
		return 0
	}
	d.b = d.b[n:]
	return v
}

func (d *decoder) float32() float32 {
	if len(d.b) < 4 {
		d.bad = true
		return 0
	}
	v := math.Float32frombits(binary.LittleEndian.Uint32(d.b))
	d.b = d.b[4:]
	return v
}

func (d *decoder) float64() float64 {
	if len(d.b) < 8 {
		d.bad = true
		return 0
	}
	v := math.Float64frombits(binary.LittleEndian.Uint64(d.b))
	d.b = d.b[8:]
	return v
}

func (d *decoder) bytes(n uint64) []byte {
	if n > uint64(len(d.b)) {
		d.bad = true
		return nil
	}
	v := d.b[:n]
	d.b = d.b[n:]
	return v
}

// string returns a string that shares memory with the decoded bytes.
func (d *decoder) string(n uint64) string {
	b := d.bytes(n)
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(&b[0], len(b))
}

// skipVarints skips n varints, returning the number of bytes skipped. Like
// uvarint, it sets bad on a varint that is truncated or overflows 64 bits.
func (d *decoder) skipVarints(n uint64) int {
	i, k := 0, 0 // k is the index of the byte in the current varint
	for ; n > 0; i++ {
		if i >= len(d.b) {
			d.bad = true
			return 0
		}
		b := d.b[i]
		if k == binary.MaxVarintLen64-1 && b > 1 {
			d.bad = true
			return 0
		}
		if b < 0x80 {
			n--
			k = 0
		} else {
			k++
		}
	}
	d.b = d.b[i:]
	return i
}
