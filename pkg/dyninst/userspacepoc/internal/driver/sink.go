// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package driver

import (
	"fmt"
	"log"
	"slices"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/dyninst/decode"
	"github.com/DataDog/datadog-agent/pkg/dyninst/eventbuf"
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

// Sink decodes events with dyninst's decoder. It pairs the entry and return
// events of a call, and assembles the fragments of an event, with dyninst's
// event buffer, as system-probe does. It is not safe for concurrent use.
type Sink struct {
	irp     *ir.Program
	dec     *decode.Decoder
	sym     *symbol.CachingSymbolicator
	buf     *eventbuf.Buffer
	service string
	// DecodeMax is how many events to decode; the rest are only counted
	// (negative: decode all).
	DecodeMax int
	// DecodeUntil, if not zero, is when to stop decoding: the events after
	// it are only counted.
	DecodeUntil time.Time
	// Out, if set, receives each decoded snapshot: the probe's ID, the raw
	// event (the first fragment of the entry or line event) and the
	// snapshot as dyninst's decoder renders it for the intake. The slices
	// are only valid during the call.
	Out func(probeID string, event, snapshot []byte)

	Missing                   MissingTypes
	PerProbe                  map[string]int
	Events, DecodeErrs, Bytes int
	// Calls is the number of invocations decoded, Returns those with a
	// return event, and PanicUnwound those that a recovered panic unwound.
	Calls, Returns, PanicUnwound int
	// Orphans is the number of invocations the buffer gave up holding
	// with a return event but no entry event, and Evictions those it
	// decoded early to stay within its budget.
	Orphans, Evictions int
	// Drops counts the drop notifications, by reason.
	Drops map[output.DropReason]int
	// Pairing counts the events by what they expect of the other side of
	// their call.
	Pairing map[output.EventPairingExpectation]int
	// Largest is the size of the largest snapshot decoded, and LargestOf
	// names its probe and the size of its events.
	Largest   int
	LargestOf string

	// decoding names the event being decoded, for Decoding.
	decoding atomic.Pointer[string]
}

// Decoding names the probe whose events the sink is decoding, if any, and
// the size of the events. Unlike the rest of the sink, it is safe to call
// from another goroutine.
func (k *Sink) Decoding() string {
	if s := k.decoding.Load(); s != nil {
		return *s
	}
	return "nothing"
}

// describe names the probe of an invocation's events, by the type of the
// entry's root data item, and the events' size.
func (k *Sink) describe(r eventbuf.Ready) string {
	n, root := 0, "?"
	for f := range r.Entry.Fragments() {
		n += len(f)
		if root != "?" {
			continue
		}
		for item, err := range output.Event(f).DataItems() {
			if err == nil {
				if t, ok := k.irp.Types[ir.TypeID(item.Type())]; ok {
					root = t.GetName()
				}
			}
			break
		}
	}
	if r.Return != nil {
		for f := range r.Return.Fragments() {
			n += len(f)
		}
	}
	return fmt.Sprintf("%s (%d bytes of events)", root, n)
}

// bufferBytes bounds the events the sink holds while it waits for the rest
// of an invocation.
const bufferBytes = 16 << 20

// message is an event the sink holds a copy of.
type message []byte

func (m message) Event() output.Event { return output.Event(m) }
func (m message) Release()            {}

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
		irp:       irp,
		dec:       dec,
		sym:       sym,
		buf:       eventbuf.NewBuffer(eventbuf.NewBudget(bufferBytes)),
		service:   service,
		DecodeMax: -1,
		Missing:   MissingTypes{},
		PerProbe:  map[string]int{},
		Drops:     map[output.DropReason]int{},
		Pairing:   map[output.EventPairingExpectation]int{},
	}, nil
}

func keyOf(h *output.EventHeader) eventbuf.Key {
	return eventbuf.Key{
		Goid:           h.Goid,
		StackByteDepth: h.Stack_byte_depth,
		ProbeID:        h.Probe_id,
		EntryKtime:     h.Entry_ktime_ns,
	}
}

// Handle takes one record of the output ring, and decodes the invocations
// it completes.
func (k *Sink) Handle(rec []byte) {
	k.Events++
	k.Bytes += len(rec)
	ev := message(append([]byte(nil), rec...))
	h, err := ev.Event().Header()
	if err != nil {
		k.DecodeErrs++
		return
	}
	key := keyOf(h)
	side, expectReturn := eventbuf.Entry, false
	k.Pairing[output.EventPairingExpectation(h.Event_pairing_expectation)]++
	switch output.EventPairingExpectation(h.Event_pairing_expectation) {
	case output.EventPairingExpectationConditionFailed:
		// The return's condition is false: the call is not reported.
		k.buf.Discard(key)
		k.evicted()
		return
	case output.EventPairingExpectationReturnPanicUnwound:
		// The runtime.recovery probe's event stands for the return of every
		// probed call on the goroutine that the recovered panic unwound.
		shared := eventbuf.NewSharedMessage(ev)
		readys := k.buf.NotePanicUnwoundRange(
			h.Goid, h.Panic_lo_depth, h.Panic_hi_depth, shared)
		shared.ReleaseBase()
		for _, r := range readys {
			k.emit(r)
		}
		k.evicted()
		return
	case output.EventPairingExpectationReturnPairingExpected:
		expectReturn = true
	case output.EventPairingExpectationEntryPairingExpected:
		side = eventbuf.Return
	}
	if side == eventbuf.Entry && expectReturn && h.Continuation_seq == 0 {
		// The return's decoding uses the entry's stack.
		if pcs, err := ev.Event().StackPCs(); err == nil {
			k.dec.ReportStackPCs(h.Stack_hash, slices.Clone(pcs))
		}
	}
	if r, done := k.buf.AddFragment(key, ev, side, h.Continuation_seq,
		!h.HasMoreFragments(), expectReturn); done {
		k.emit(r)
	}
	k.evicted()
}

// HandleDrop takes one record of the drop notification ring: an event, or
// part of one, that did not fit in the output ring.
func (k *Sink) HandleDrop(rec []byte) {
	if len(rec) < int(unsafe.Sizeof(output.DropNotification{})) {
		return
	}
	n := *(*output.DropNotification)(unsafe.Pointer(&rec[0]))
	reason := output.DropReason(n.Drop_reason)
	k.Drops[reason]++
	if reason == output.DropReasonPanicUnwoundLost {
		for _, r := range k.buf.NotePanicUnwoundRangeLost(
			n.Goid, n.Panic_lo_depth, n.Panic_hi_depth) {
			k.emit(r)
		}
		return
	}
	key := eventbuf.Key{
		Goid:           n.Goid,
		StackByteDepth: n.Stack_byte_depth,
		ProbeID:        n.Probe_id,
		EntryKtime:     n.Entry_ktime_ns,
	}
	var r eventbuf.Ready
	var done bool
	switch reason {
	case output.DropReasonReturnLost:
		r, done = k.buf.NoteReturnLost(key)
	case output.DropReasonPartialEntry:
		r, done = k.buf.NotePartial(key, eventbuf.Entry, n.Last_seq)
	case output.DropReasonPartialReturn:
		r, done = k.buf.NotePartial(key, eventbuf.Return, n.Last_seq)
	default:
		return
	}
	if done {
		k.emit(r)
	}
}

// Flush decodes the invocations still waiting for the rest of their events,
// as they are.
func (k *Sink) Flush() {
	for _, r := range k.buf.Close() {
		k.emit(r)
	}
	k.buf = eventbuf.NewBuffer(eventbuf.NewBudget(bufferBytes))
}

// evicted decodes the invocations the buffer gave up on to stay within its
// budget.
func (k *Sink) evicted() {
	for _, r := range k.buf.TakePendingBudgetEvictions() {
		k.Evictions++
		k.emit(r)
	}
}

func (k *Sink) emit(r eventbuf.Ready) {
	defer func() {
		if r.Entry != nil {
			r.Entry.Release()
		}
		if r.Return != nil {
			r.Return.Release()
		}
	}()
	if r.Entry == nil {
		k.Orphans++
		if k.Orphans <= 3 {
			log.Printf("orphan: a return without an entry: %+v (panic "+
				"unwound %v, return lost %v)", r.Key, r.PanicUnwound, r.ReturnLost)
		}
		return
	}
	k.Calls++
	if k.DecodeMax >= 0 && k.Calls > k.DecodeMax ||
		!k.DecodeUntil.IsZero() && time.Now().After(k.DecodeUntil) {
		return
	}
	ev := decode.Event{
		EntryOrLine:  r.Entry,
		ServiceName:  k.service,
		Truncated:    r.EntryTruncated || r.ReturnTruncated,
		PanicUnwound: r.PanicUnwound,
	}
	if r.Return != nil {
		ev.Return = r.Return
		k.Returns++
	}
	if r.PanicUnwound {
		k.PanicUnwound++
	}
	desc := k.describe(r)
	k.decoding.Store(&desc)
	out, probe, err := k.dec.Decode(ev, k.sym, k.Missing, nil)
	k.decoding.Store(nil)
	if err != nil {
		k.DecodeErrs++
		if k.DecodeErrs <= 5 {
			log.Printf("decode error: %v", err)
			k.describeDecodeError(r)
		}
		return
	}
	if len(out) > k.Largest {
		k.Largest, k.LargestOf = len(out), desc
	}
	id := probe.GetID()
	k.PerProbe[id]++
	if k.Out != nil {
		var first []byte
		for f := range r.Entry.Fragments() {
			first = f
			break
		}
		k.Out(id, first, out)
	}
}

// describeDecodeError logs what an invocation that failed to decode held:
// its key, the type of each fragment's root, and every data item whose data
// is shorter than its type, which a decoder reading the type's whole size
// would run past.
func (k *Sink) describeDecodeError(r eventbuf.Ready) {
	typeName := func(id uint32) (string, uint32) {
		t, ok := k.irp.Types[ir.TypeID(id)]
		if !ok {
			return fmt.Sprintf("unknown type %d", id), 0
		}
		return t.GetName(), t.GetByteSize()
	}
	log.Printf("  key %+v, panic unwound %v", r.Key, r.PanicUnwound)
	for _, side := range []struct {
		name string
		list *eventbuf.MessageList
	}{{"entry", r.Entry}, {"return", r.Return}} {
		if side.list == nil {
			continue
		}
		for frag := range side.list.Fragments() {
			first := true
			for item, err := range output.Event(frag).DataItems() {
				if err != nil {
					log.Printf("  %s: bad data item: %v", side.name, err)
					break
				}
				h := item.Header()
				name, size := typeName(item.Type())
				data, ok := item.Data()
				short := ok && uint32(len(data)) < size
				if first || short || !ok {
					log.Printf("  %s: %s (size %d) at %#x: header length %d, "+
						"data %d bytes, failed read %v, root %v",
						side.name, name, size, h.Address, h.Length, len(data),
						item.IsFailedRead(), first)
				}
				first = false
			}
		}
	}
}

func bootTime() time.Time {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts)
	return time.Now().Add(-time.Duration(ts.Nano()))
}
