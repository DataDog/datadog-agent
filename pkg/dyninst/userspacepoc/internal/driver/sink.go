// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package driver

import (
	"log"
	"time"

	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/dyninst/decode"
	"github.com/DataDog/datadog-agent/pkg/dyninst/gotype"
	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/dyninst/object"
	"github.com/DataDog/datadog-agent/pkg/dyninst/output"
	"github.com/DataDog/datadog-agent/pkg/dyninst/symbol"
)

// MissingTypes records the types the decoder could not resolve.
type MissingTypes map[string]struct{}

// RecordMissingType implements the decoder's missing type collector.
func (m MissingTypes) RecordMissingType(t string) { m[t] = struct{}{} }

// Sink decodes events with dyninst's decoder. It is not safe for concurrent
// use.
type Sink struct {
	dec     *decode.Decoder
	sym     *symbol.CachingSymbolicator
	service string
	// DecodeMax is how many events to decode; the rest are only counted
	// (negative: decode all).
	DecodeMax int
	// Out, if set, receives each decoded snapshot: the probe's ID, the raw
	// event and the snapshot as dyninst's decoder renders it for the
	// intake. The slices are only valid during the call.
	Out func(probeID string, event, snapshot []byte)

	Missing                   MissingTypes
	PerProbe                  map[string]int
	Events, DecodeErrs, Bytes int
}

// NewSink makes a sink for the events of irp, a program compiled for the
// executable exe. It reads the executable's type and symbol tables, which
// it keeps mapped.
func NewSink(irp *ir.Program, exe, service string) (*Sink, error) {
	mm, err := object.OpenMMappingElfFile(exe)
	if err != nil {
		return nil, err
	}
	table, err := gotype.NewTable(mm)
	if err != nil {
		return nil, err
	}
	symtab, err := object.OpenGoSymbolTable(exe)
	if err != nil {
		return nil, err
	}
	return newSink(irp, table, symtab, service)
}

// NewSink makes a sink for the events of irp, a program compiled for the
// target, with the target's type and symbol tables.
func (t *Target) NewSink(irp *ir.Program, service string) (*Sink, error) {
	return newSink(irp, t.types, t.symtab, service)
}

func newSink(
	irp *ir.Program, table *gotype.Table, symtab *object.GoSymbolTable, service string,
) (*Sink, error) {
	dec, err := decode.NewDecoder(irp, (*decode.GoTypeNameResolver)(table), bootTime())
	if err != nil {
		return nil, err
	}
	sym, err := symbol.NewCachingSymbolicator(symbol.NewGoSymbolicator(&symtab.GoSymbolTable), 1000)
	if err != nil {
		return nil, err
	}
	return &Sink{
		dec:       dec,
		sym:       sym,
		service:   service,
		DecodeMax: -1,
		Missing:   MissingTypes{},
		PerProbe:  map[string]int{},
	}, nil
}

// Handle decodes one record of the output ring.
func (k *Sink) Handle(rec []byte) {
	k.Events++
	k.Bytes += len(rec)
	if k.DecodeMax >= 0 && k.Events > k.DecodeMax {
		return
	}
	ev := append([]byte(nil), rec...)
	out, probe, err := k.dec.Decode(decode.Event{
		EntryOrLine: output.SingleEvent(ev),
		ServiceName: k.service,
	}, k.sym, k.Missing, nil)
	if err != nil {
		k.DecodeErrs++
		if k.DecodeErrs <= 5 {
			log.Printf("decode error: %v", err)
		}
		return
	}
	id := probe.GetID()
	k.PerProbe[id]++
	if k.Out != nil {
		k.Out(id, ev, out)
	}
}

func bootTime() time.Time {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return time.Now().Add(-time.Duration(ts.Nano()))
}
