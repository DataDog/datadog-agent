// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package stream

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"

	zlib "github.com/DataDog/datadog-agent/pkg/util/compression/impl-zlib"
)

func TestColumn(t *testing.T) {
	cs := zlib.New()
	cc := NewColumnCompressor(cs, 10, 500, 600)

	txn := cc.NewTransaction()

	for range 10 {
		txn.Uint64(1, 0xffff)
		txn.Uint64(2, 0xffff)
		txn.Uint64(3, 0xffff)
	}

	expectedCol := slices.Repeat([]byte{255, 255, 3}, 10)
	assert.Equal(t, expectedCol, txn.inputs[1])
	assert.Equal(t, expectedCol, txn.inputs[2])
	assert.Equal(t, expectedCol, txn.inputs[3])
	assert.Equal(t, 90, txn.length)

	err := cc.AddItem(txn)
	assert.NoError(t, err)

	assert.Equal(t, 90, cc.inputLength)
	assert.Equal(t, 90, cc.totalLength)
	assert.Equal(t, 0, cc.outputLength)

	err = cc.AddItem(txn)
	assert.NoError(t, err)

	assert.Equal(t, 180, cc.inputLength)
	assert.Equal(t, 180, cc.totalLength)
	assert.Equal(t, 0, cc.outputLength)

	err = cc.AddItem(txn)
	assert.NoError(t, err)

	assert.Equal(t, 270, cc.inputLength)
	assert.Equal(t, 270, cc.totalLength)
	assert.Equal(t, 0, cc.outputLength)

	err = cc.AddItem(txn)
	assert.NoError(t, err)

	assert.Equal(t, 360, cc.inputLength)
	assert.Equal(t, 360, cc.totalLength)
	assert.Equal(t, 0, cc.outputLength)

	err = cc.AddItem(txn)
	assert.NoError(t, err)

	assert.Equal(t, 450, cc.inputLength)
	assert.Equal(t, 450, cc.totalLength)
	assert.Equal(t, 0, cc.outputLength)

	err = cc.AddItem(txn)
	assert.NoError(t, err)

	assert.Equal(t, 90, cc.inputLength)
	assert.Equal(t, 540, cc.totalLength)
	assert.Positive(t, cc.outputLength)
	assert.Less(t, cc.outputLength, 100)

	txn.Reset()
	for i := 0; i < 10; i++ {
		txn.Uint64(i, ^uint64(0))
	}

	err = cc.AddItem(txn)
	assert.Equal(t, ErrPayloadFull, err)

	err = cc.Close()
	assert.NoError(t, err)

	var combined []byte
	for i := 0; i < len(cc.columns); i++ {
		if cc.UncompressedLen(i) > 0 {
			col, err := cs.Decompress(cc.CompressedBytes(i))
			assert.NoError(t, err)
			combined = append(combined, col...)
		}

		if i > 0 && i <= 3 {
			assert.Equal(t, 180, cc.UncompressedLen(i))
		} else {
			assert.Equal(t, 0, cc.UncompressedLen(i))
		}
	}

	assert.Equal(t, slices.Repeat([]byte{255, 255, 3}, 6*10*3), combined)

	cc.Reset()
	txn.Reset()
	txn.Uint64(1, 1)

	assert.Equal(t, 0, cc.totalLength)

	err = cc.AddItem(txn)
	assert.NoError(t, err)

	cc.Close()

	for i := 0; i < len(cc.columns); i++ {
		if i == 1 {
			assert.Equal(t, cc.UncompressedLen(i), 1)
		} else {
			assert.Equal(t, cc.UncompressedLen(i), 0)
		}
	}
}
