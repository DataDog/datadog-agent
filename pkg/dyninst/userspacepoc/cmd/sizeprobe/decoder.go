//go:build linux && bpf && (part_decoder || part_all)

package main

import (
	"time"

	"github.com/DataDog/datadog-agent/pkg/dyninst/decode"
	"github.com/DataDog/datadog-agent/pkg/dyninst/gotype"
	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/dyninst/object"
	"github.com/DataDog/datadog-agent/pkg/dyninst/output"
	"github.com/DataDog/datadog-agent/pkg/dyninst/symbol"
)

type noMissing struct{}

func (noMissing) RecordMissingType(string) {}

func init() {
	parts = append(parts, func() {
		mm, _ := object.OpenMMappingElfFile("x")
		table, _ := gotype.NewTable(mm)
		dec, _ := decode.NewDecoder(&ir.Program{}, (*decode.GoTypeNameResolver)(table), time.Now())
		symtab, _ := object.OpenGoSymbolTable("x")
		sym, _ := symbol.NewCachingSymbolicator(symbol.NewGoSymbolicator(&symtab.GoSymbolTable), 1)
		_, _, _ = dec.Decode(decode.Event{EntryOrLine: output.SingleEvent(nil)}, sym, noMissing{}, nil)
	})
}
