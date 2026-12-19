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
	"fmt"

	manager "github.com/DataDog/ebpf-manager"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf"
	"github.com/DataDog/datadog-agent/pkg/security/probe/kfilters/regexdfa"
	"github.com/DataDog/datadog-agent/pkg/security/probe/managerhelper"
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

// regexKFilter is a regular expression approver of an event type. The regular
// expressions of all the event types are merged into one automaton, written by
// ApplyRegexDFA: applying or removing one of them does nothing.
type regexKFilter struct {
	pattern   string
	eventMask uint64
}

func (e *regexKFilter) Key() any {
	return makeKFilterKey(regexApproversFrontBuffer, e.pattern)
}

func (e *regexKFilter) GetTableName() string {
	return regexApproversFrontBuffer
}

func (e *regexKFilter) GetApproverType() string {
	return RegexApproverType
}

func (e *regexKFilter) Remove(_ *manager.Manager) error {
	return nil
}

func (e *regexKFilter) Apply(_ *manager.Manager) error {
	return nil
}

const (
	regexApproversFrontBuffer = "fb_regex_approvers"
	regexApproversBackBuffer  = "bb_regex_approvers"
)

// ApplyRegexDFA writes the automaton of the regular expression approvers to the
// inactive buffer, then makes it the active one, so that the kernel never walks
// an automaton being written. A nil automaton approves nothing.
func ApplyRegexDFA(m *manager.Manager, dfa *regexdfa.DFA) error {
	if dfa == nil {
		dfa = &regexdfa.DFA{Accept: make([]uint64, 1), Next: make([][256]uint16, 1)}
	}
	data, err := dfa.MarshalBinary(RegexDFAMaxStates)
	if err != nil {
		return err
	}

	selector, err := managerhelper.Map(m, "buffer_selector")
	if err != nil {
		return err
	}
	var active uint32
	if err := selector.Lookup(ebpf.BufferSelectorRegexApproverKey, &active); err != nil {
		return fmt.Errorf("couldn't read the active regex approvers buffer: %w", err)
	}

	next, name := uint32(1), regexApproversBackBuffer
	if active != 0 {
		next, name = 0, regexApproversFrontBuffer
	}

	table, err := managerhelper.Map(m, name)
	if err != nil {
		return err
	}
	if size := int(table.ValueSize()); size != len(data) {
		return fmt.Errorf("the regex approvers automaton has %d bytes, %s expects %d", len(data), name, size)
	}
	if err := table.Put(ebpf.ZeroUint32MapItem, data); err != nil {
		return fmt.Errorf("couldn't write the regex approvers automaton: %w", err)
	}
	return selector.Put(ebpf.BufferSelectorRegexApproverKey, next)
}
