// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package loader

import (
	"errors"
	"fmt"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// varSetter sets the load-time constant name of the program to value, a
// uint32 or a uint64.
type varSetter func(name string, value any) error

func setCommonConstants(set varSetter, serialized *serializedProgram) error {
	if err := set("VARIABLE_runtime_dot_firstmoduledata",
		serialized.goModuledataInfo.FirstModuledataAddr,
	); err != nil {
		return err
	}
	if err := set("OFFSET_runtime_dot_moduledata__types",
		serialized.goModuledataInfo.TypesOffset,
	); err != nil {
		return err
	}
	if err := set("OFFSET_runtime_dot_moduledata__etypes",
		serialized.goModuledataInfo.ETypesOffset,
	); err != nil {
		return err
	}
	g := serialized.commonTypes.G
	m := serialized.commonTypes.M
	stack, ok := g.FieldByName("stack")
	if !ok {
		return errors.New("stack field not found in runtime.g")
	}
	stackStruct, ok := stack.Type.(*ir.StructureType)
	if !ok {
		return fmt.Errorf("stack field of runtime.g is not a structure type, got %T", stack.Type)
	}
	for _, f := range []struct {
		s            *ir.StructureType
		fieldName    string
		variableName string
	}{
		{m, "curg", "OFFSET_runtime_dot_m__curg"},
		{g, "goid", "OFFSET_runtime_dot_g__goid"},
		{g, "m", "OFFSET_runtime_dot_g__m"},
		{g, "stack", "OFFSET_runtime_dot_g__stack"},
		{stackStruct, "hi", "OFFSET_runtime_dot_stack__hi"},
	} {
		offset, err := f.s.FieldOffsetByName(f.fieldName)
		if err != nil {
			var fields []string
			for field := range f.s.Fields() {
				fields = append(fields, field.Name)
			}
			err = fmt.Errorf(
				"failed to get field offset for %s in %s: %w (fields: %s)",
				f.fieldName, f.s.Name, err, strings.Join(fields, ", "),
			)
			panic(err)
		}

		if err := set(f.variableName, offset); err != nil {
			return fmt.Errorf(
				"failed to set %s for %s in %s: %w",
				f.variableName, f.fieldName, f.s.Name, err,
			)
		}
	}

	// runtime._panic offsets. Optional: if the binary's DWARF lacks the
	// type or a field, leave the corresponding OFFSET_ at 0 — the
	// recovery probe attach path treats a missing g._panic offset as a
	// signal to skip the probe and the rest of dyninst continues working.
	panicStruct := serialized.commonTypes.Panic
	if panicStruct == nil {
		log.Warnf(
			"dyninst: runtime._panic not present in target DWARF; " +
				"recovery probe will no-op and panic-recover leaks will " +
				"not be cleaned up for this binary",
		)
		return nil
	}
	gPanicOff, err := g.FieldOffsetByName("_panic")
	if err != nil {
		log.Warnf(
			"dyninst: runtime.g has no _panic field (%v); recovery "+
				"probe will no-op", err,
		)
		return nil
	}
	if err := set("OFFSET_runtime_dot_g___panic", gPanicOff); err != nil {
		return fmt.Errorf("failed to set OFFSET_runtime_dot_g___panic: %w", err)
	}
	var missing []string
	for _, f := range []struct {
		fieldName    string
		variableName string
	}{
		{"arg", "OFFSET_runtime_dot__panic__arg"},
		{"startSP", "OFFSET_runtime_dot__panic__startSP"},
		{"sp", "OFFSET_runtime_dot__panic__sp"},
		{"recovered", "OFFSET_runtime_dot__panic__recovered"},
		{"goexit", "OFFSET_runtime_dot__panic__goexit"},
	} {
		off, err := panicStruct.FieldOffsetByName(f.fieldName)
		if err != nil {
			missing = append(missing, f.fieldName)
			continue
		}
		if err := set(f.variableName, off); err != nil {
			return fmt.Errorf(
				"failed to set %s for %s in runtime._panic: %w",
				f.variableName, f.fieldName, err,
			)
		}
	}
	if len(missing) > 0 {
		log.Warnf(
			"dyninst: runtime._panic missing fields %v; recovery probe "+
				"may behave incorrectly (panic-unwound frames could leak)",
			missing,
		)
	}
	return nil
}

func setMapHashConstants(set varSetter, serialized *serializedProgram) error {
	info := serialized.goMapHashInfo
	// These are optional — only set if the addresses were found in DWARF.
	// If not found (zero), the BPF code will not be able to compute hashes
	// and map index expressions will fail gracefully at runtime.
	if info.UseAeshashAddr != 0 {
		if err := set("VARIABLE_runtime_dot_useAeshash", info.UseAeshashAddr); err != nil {
			return err
		}
	}
	if info.AeskeyschedAddr != 0 {
		if err := set("VARIABLE_runtime_dot_aeskeysched", info.AeskeyschedAddr); err != nil {
			return err
		}
	}
	return nil
}
