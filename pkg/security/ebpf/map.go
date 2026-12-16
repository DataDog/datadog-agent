// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

//go:generate go run github.com/DataDog/datadog-agent/pkg/security/secl/model/bpf_maps_generator -runtime-path ../../security/ebpf/c/include/maps.h -output ../../security/secl/model/consts_map_names_linux.go -pkg-name model

// Package ebpf holds ebpf related files
package ebpf

import (
	"bytes"
	"encoding"
	"encoding/binary"
)

// BytesMapItem describes a raw table key or value
type BytesMapItem []byte

// MarshalBinary returns the binary representation of a BytesMapItem
func (i BytesMapItem) MarshalBinary() ([]byte, error) {
	return []byte(i), nil
}

// Uint8MapItem describes an uint8 table key or value
type Uint8MapItem uint8

// MarshalBinary returns the binary representation of a Uint8MapItem
func (i Uint8MapItem) MarshalBinary() ([]byte, error) {
	return []byte{uint8(i)}, nil
}

// Uint16MapItem describes an uint16 table key or value
type Uint16MapItem uint16

// MarshalBinary returns the binary representation of a Uint16MapItem
func (i Uint16MapItem) MarshalBinary() ([]byte, error) {
	b := make([]byte, 2)
	binary.NativeEndian.PutUint16(b, uint16(i))
	return b, nil
}

// Uint32MapItem describes an uint32 table key or value
type Uint32MapItem uint32

// MarshalBinary returns the binary representation of a Uint32MapItem
func (i Uint32MapItem) MarshalBinary() ([]byte, error) {
	b := make([]byte, 4)
	binary.NativeEndian.PutUint32(b, uint32(i))
	return b, nil
}

// Uint64MapItem describes an uint64 table key or value
type Uint64MapItem uint64

// MarshalBinary returns the binary representation of a Uint64MapItem
func (i Uint64MapItem) MarshalBinary() ([]byte, error) {
	b := make([]byte, 8)
	binary.NativeEndian.PutUint64(b, uint64(i))
	return b, nil
}

// StringMapItem describes an string table key or value
type StringMapItem struct {
	str  string
	size int
}

// MarshalBinary returns the binary representation of a StringMapItem
func (i *StringMapItem) MarshalBinary() ([]byte, error) {
	rep := make([]byte, i.size)
	n := i.size - 1 // leave room for trailing \0
	if len(i.str) < n {
		n = len(i.str)
	}
	copy(rep, i.str[:n])
	return rep, nil
}

// NewStringMapItem returns a new StringMapItem
func NewStringMapItem(str string, size int) *StringMapItem {
	return &StringMapItem{str: str, size: size}
}

// Uint32FlagsZeroMapItem value used to reset the map entry
var Uint32FlagsZeroMapItem = make([]byte, 8)

// Uint32FlagsMapItem describes an flags table key or value
type Uint32FlagsMapItem uint32

// MarshalBinary returns the binary representation of a Uint32FlagsMapItem
func (i *Uint32FlagsMapItem) MarshalBinary() ([]byte, error) {
	b := make([]byte, 8)
	binary.NativeEndian.PutUint32(b, uint32(*i))
	b[4] = 1
	return b, nil
}

// NewUint32FlagsMapItem returns a new Uint32FlagsMapItem
func NewUint32FlagsMapItem(i uint32) *Uint32FlagsMapItem {
	item := Uint32FlagsMapItem(i)
	return &item
}

// Uint64FlagsZeroMapItem value used to reset the map entry
var Uint64FlagsZeroMapItem = make([]byte, 16)

// Uint64FlagsMapItem describes an flags table key or value
type Uint64FlagsMapItem uint64

// MarshalBinary returns the binary representation of a Uint64FlagsMapItem
func (i *Uint64FlagsMapItem) MarshalBinary() ([]byte, error) {
	b := make([]byte, 16)
	binary.NativeEndian.PutUint64(b, uint64(*i))
	b[8] = 1
	return b, nil
}

// NewUint64FlagsMapItem returns a new Uint64FlagsMapItem
func NewUint64FlagsMapItem(i uint64) *Uint64FlagsMapItem {
	item := Uint64FlagsMapItem(i)
	return &item
}

// UInt32RangeMapItem defines a uint32 range map item
type UInt32RangeMapItem struct {
	Min uint32
	Max uint32
}

// MarshalBinary returns the binary representation of a UInt32RangeMapItem
func (i *UInt32RangeMapItem) MarshalBinary() ([]byte, error) {
	b := make([]byte, 8)
	binary.NativeEndian.PutUint32(b, i.Min)
	binary.NativeEndian.PutUint32(b[4:], i.Max)
	return b, nil
}

// NewUInt32RangeMapItem returns a new UInt32RangeMapItem
func NewUInt32RangeMapItem(min, max uint32) *UInt32RangeMapItem {
	return &UInt32RangeMapItem{Min: min, Max: max}
}

// Zero table items
var (
	ZeroUint8MapItem  = BytesMapItem([]byte{0})
	ZeroUint32MapItem = BytesMapItem([]byte{0, 0, 0, 0})
	ZeroUint64MapItem = BytesMapItem([]byte{0, 0, 0, 0, 0, 0, 0, 0})
)

var (
	// BufferSelectorSyscallMonitorKey is the key used to select the active syscall monitor buffer key
	BufferSelectorSyscallMonitorKey = ZeroUint32MapItem
	// BufferSelectorERPCMonitorKey is the key used to select the active eRPC monitor buffer key
	BufferSelectorERPCMonitorKey = Uint32MapItem(1)
	// BufferSelectorDiscarderMonitorKey is the key used to select the active discarder monitor buffer key
	BufferSelectorDiscarderMonitorKey = Uint32MapItem(2)
	// BufferSelectorApproverMonitorKey is the key used to select the active approver monitor buffer key
	BufferSelectorApproverMonitorKey = Uint32MapItem(3)
	// BufferSelectorDNSResponseFilteredMonitorKey is the key used to select the filtered DNS responses
	BufferSelectorDNSResponseFilteredMonitorKey = Uint32MapItem(4)
	// BufferSelectorSampleMonitorKey is the key used to select the active event sample monitor buffer key
	BufferSelectorSampleMonitorKey = Uint32MapItem(5)
	// BufferSelectorRegexApproverKey is the key used to select the active automaton of the regex approvers
	BufferSelectorRegexApproverKey = Uint32MapItem(6)
	// BoolFalseMapItem is the value used to set the map entry to false
	BoolFalseMapItem = Uint8MapItem(0)
	// BoolTrueMapItem is the value used to set the map entry to true
	BoolTrueMapItem = Uint8MapItem(1)
)

// Map is the interface for all eBPF maps
type Map interface {
	LookupBytes(interface{}) ([]byte, error)
	Put(interface{}, interface{}) error
	Delete(interface{}) error
}

// SliceBinaryMarshaller implements encoding.BinaryMarshaler for a slice of encoding.BinaryMarshaler items
type SliceBinaryMarshaller[T encoding.BinaryMarshaler] []T

// MarshalBinary returns the binary representation of a SliceBinaryMarshaller
func (s SliceBinaryMarshaller[T]) MarshalBinary() ([]byte, error) {
	buf := new(bytes.Buffer)
	for _, item := range s {
		b, err := item.MarshalBinary()
		if err != nil {
			return nil, err
		}
		if _, err := buf.Write(b); err != nil {
			return nil, err
		}
	}
	return buf.Bytes(), nil
}
