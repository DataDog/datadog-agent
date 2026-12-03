// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package kfilters holds kfilters related files
package kfilters

import (
	"encoding"
	"encoding/hex"

	"github.com/DataDog/datadog-agent/pkg/security/probe/managerhelper"
	manager "github.com/DataDog/ebpf-manager"
)

type kFilter interface {
	Remove(*manager.Manager) error
	Apply(*manager.Manager) error
	Key() interface{}
	GetTableName() string
	GetApproverType() string
}

// KFilters defines kfilter map
type KFilters map[any]kFilter

func newKFilters(kfilters ...kFilter) KFilters {
	ak := make(KFilters)
	for _, kfilter := range kfilters {
		if kfilter != nil {
			ak.Add(kfilter)
		}
	}
	return ak
}

// HasKey returns if a filter exists
func (ak KFilters) HasKey(key any) bool {
	_, found := ak[key]
	return found
}

// Sub remove filters of the given filters
func (ak KFilters) Sub(ak2 KFilters) {
	for key := range ak {
		if _, found := ak2[key]; found {
			delete(ak, key)
		}
	}
}

// Add a filter
func (ak KFilters) Add(a kFilter) {
	ak[a.Key()] = a
}

// Remove a filter
func (ak KFilters) Remove(a kFilter) {
	delete(ak, a.Key())
}

type kFilterKey struct {
	tableName string
	key       any
}

func makeKFilterKey(tableName string, tableKey any) kFilterKey {
	mb, ok := tableKey.(encoding.BinaryMarshaler)
	if !ok {
		return kFilterKey{
			tableName: tableName,
			key:       tableKey,
		}
	}

	data, _ := mb.MarshalBinary()

	return kFilterKey{
		tableName: tableName,
		key:       hex.EncodeToString(data),
	}
}

type arrayKFilter struct {
	approverType string
	tableName    string
	index        any
	value        any
	zeroValue    any
}

func (e *arrayKFilter) Key() any {
	return makeKFilterKey(e.tableName, e.index)
}

func (e *arrayKFilter) GetTableName() string {
	return e.tableName
}

func (e *arrayKFilter) GetApproverType() string {
	return e.approverType
}

func (e *arrayKFilter) Remove(manager *manager.Manager) error {
	table, err := managerhelper.Map(manager, e.tableName)
	if err != nil {
		return err
	}
	return table.Put(e.index, e.zeroValue)
}

func (e *arrayKFilter) Apply(manager *manager.Manager) error {
	table, err := managerhelper.Map(manager, e.tableName)
	if err != nil {
		return err
	}
	return table.Put(e.index, e.value)
}

type eventMaskKFilter struct {
	approverType string
	tableName    string
	tableKey     any
	eventMask    uint64
	isArrayMap   bool
}

func (e *eventMaskKFilter) Key() any {
	return makeKFilterKey(e.tableName, e.tableKey)
}

func (e *eventMaskKFilter) GetTableName() string {
	return e.tableName
}

func (e *eventMaskKFilter) GetApproverType() string {
	return e.approverType
}

func (e *eventMaskKFilter) Remove(manager *manager.Manager) error {
	table, err := managerhelper.Map(manager, e.tableName)
	if err != nil {
		return err
	}
	var eventMask uint64
	if err := table.Lookup(e.tableKey, &eventMask); err != nil {
		return err
	}

	eventMask &^= e.eventMask

	// if the eBPF map is an array map, we cannot delete the entry, so we just clear the event mask
	if !e.isArrayMap && eventMask == 0 {
		return table.Delete(e.tableKey)
	}
	return table.Put(e.tableKey, eventMask)
}

func (e *eventMaskKFilter) Apply(manager *manager.Manager) error {
	table, err := managerhelper.Map(manager, e.tableName)
	if err != nil {
		return err
	}
	var eventMask uint64
	_ = table.Lookup(e.tableKey, &eventMask)
	if eventMask |= e.eventMask; eventMask == 0 {
		return table.Delete(e.tableKey)
	}
	return table.Put(e.tableKey, eventMask)
}

type hashKFilter struct {
	approverType string
	tableName    string
	tableKey     any
	value        any
}

func (e *hashKFilter) Key() any {
	return makeKFilterKey(e.tableName, e.tableKey)
}

func (e *hashKFilter) GetTableName() string {
	return e.tableName
}

func (e *hashKFilter) GetApproverType() string {
	return e.approverType
}

func (e *hashKFilter) Remove(manager *manager.Manager) error {
	table, err := managerhelper.Map(manager, e.tableName)
	if err != nil {
		return err
	}
	return table.Delete(e.tableKey)
}

func (e *hashKFilter) Apply(manager *manager.Manager) error {
	table, err := managerhelper.Map(manager, e.tableName)
	if err != nil {
		return err
	}
	return table.Put(e.tableKey, e.value)
}

// basenameFilter mirrors struct basename_filter_t, the value of the basename
// approvers. It has no implicit padding, the kernel struct having the same size.
type basenameFilter struct {
	// EventMask holds the event types approved on the basename alone
	EventMask uint64
	// OpenFlags holds the flags one of which approves an open on the basename
	OpenFlags uint32
	// OpenRdOnly is whether a read-only open is approved on the basename
	OpenRdOnly uint8
	_          [3]uint8
}

func (f *basenameFilter) isZero() bool {
	return f.EventMask == 0 && f.OpenFlags == 0 && f.OpenRdOnly == 0
}

// updateBasenameFilter updates the value of a basename approver, deleting it
// once nothing is approved on the basename.
func updateBasenameFilter(manager *manager.Manager, tableKey *basenameApprover, update func(*basenameFilter)) error {
	table, err := managerhelper.Map(manager, BasenameApproverKernelMapName)
	if err != nil {
		return err
	}

	var filter basenameFilter
	_ = table.Lookup(tableKey, &filter)
	if update(&filter); filter.isZero() {
		return table.Delete(tableKey)
	}
	return table.Put(tableKey, &filter)
}

// basenameKFilter approves the events of some event types on a basename.
type basenameKFilter struct {
	tableKey  basenameApprover
	eventMask uint64
}

func (e *basenameKFilter) Key() any {
	return makeKFilterKey(BasenameApproverKernelMapName, &e.tableKey)
}

func (e *basenameKFilter) GetTableName() string {
	return BasenameApproverKernelMapName
}

func (e *basenameKFilter) GetApproverType() string {
	if e.tableKey.isAncestor() {
		return AncestorApproverType
	}
	return BasenameApproverType
}

func (e *basenameKFilter) Remove(manager *manager.Manager) error {
	return updateBasenameFilter(manager, &e.tableKey, func(filter *basenameFilter) {
		filter.EventMask &^= e.eventMask
	})
}

func (e *basenameKFilter) Apply(manager *manager.Manager) error {
	return updateBasenameFilter(manager, &e.tableKey, func(filter *basenameFilter) {
		filter.EventMask |= e.eventMask
	})
}

// basenameFlagsKey is the key of a basenameFlagsKFilter, apart from the key of
// the basenameKFilter of its basename: the two write different parts of the
// value of the basename.
type basenameFlagsKey struct {
	key kFilterKey
}

// basenameFlagsKFilter approves the opens on a basename when their flags have
// one of some bits set, or when they are read-only. It holds the flags of all
// the rules approving opens on the basename on their flags, and overwrites the
// previous ones.
type basenameFlagsKFilter struct {
	tableKey basenameApprover
	flags    uint32
	rdonly   bool
}

func (e *basenameFlagsKFilter) Key() any {
	return basenameFlagsKey{key: makeKFilterKey(BasenameApproverKernelMapName, &e.tableKey)}
}

func (e *basenameFlagsKFilter) GetTableName() string {
	return BasenameApproverKernelMapName
}

func (e *basenameFlagsKFilter) GetApproverType() string {
	if e.tableKey.isAncestor() {
		return AncestorFlagsApproverType
	}
	return BasenameFlagsApproverType
}

func (e *basenameFlagsKFilter) Remove(manager *manager.Manager) error {
	return updateBasenameFilter(manager, &e.tableKey, func(filter *basenameFilter) {
		filter.OpenFlags, filter.OpenRdOnly = 0, 0
	})
}

func (e *basenameFlagsKFilter) Apply(manager *manager.Manager) error {
	return updateBasenameFilter(manager, &e.tableKey, func(filter *basenameFilter) {
		filter.OpenFlags, filter.OpenRdOnly = e.flags, 0
		if e.rdonly {
			filter.OpenRdOnly = 1
		}
	})
}
