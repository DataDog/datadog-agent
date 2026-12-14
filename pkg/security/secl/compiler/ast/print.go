// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package ast

import (
	"fmt"
	"strings"
)

// Sprint returns the tree as an s-expression. It is meant for debugging and
// testing, it is not a SECL expression and can't be parsed back.
//
// A subtree coming from an expanded macro is enclosed in braces, along with the
// ID of the macro: `{my_macro (== process.uid 0)}`. The root of an expanded
// macro being positioned at its reference, a macro that is a lone value isn't.
func Sprint(node Node) string {
	var sb strings.Builder
	p := printer{sb: &sb, source: node.Position().Source}
	p.sprint(node)
	return sb.String()
}

type printer struct {
	sb *strings.Builder
	// source is the source of the node being printed
	source string
}

func (p printer) sprint(node Node) {
	sb := p.sb
	switch node := node.(type) {
	case *Rule:
		p.sprint(node.Root)
	case *Macro:
		p.sprint(node.Root)
	case *LogicalExpr:
		p.sprintOp(node.Op.String(), node.Left, node.Right)
	case *ScalarCompareExpr:
		p.sprintOp(node.Op.String(), node.Left, node.Right)
	case *ArrayCompareExpr:
		p.sprintOp(node.Op.String(), node.Left, node.Right)
	case *BitExpr:
		p.sprintOp(node.Op.String(), node.Left, node.Right)
	case *ArithExpr:
		p.sprintOp(node.Op.String(), node.Left, node.Right)
	case *UnaryExpr:
		p.sprintOp(node.Op.String(), node.Operand)
	case *Ident:
		sb.WriteString(node.Name)
	case *Literal:
		sb.WriteString(node.Value.String())
	case *VariableRef:
		sb.WriteString("${")
		sb.WriteString(node.Name)
		sb.WriteString("}")
	case *Interpolation:
		p.sprintInterpolation(node)
	case *Selector:
		p.sprint(node.Base)
		sb.WriteString(".")
		sb.WriteString(node.Member)
	case *Index:
		p.sprint(node.Base)
		sb.WriteString("[")
		p.sprint(node.Subscript)
		sb.WriteString("]")
	case *FieldRef:
		p.sprintFieldRef(node)
	case *Array:
		members := make([]Node, 0, len(node.Members))
		for _, member := range node.Members {
			members = append(members, member)
		}
		p.sprintArray(members)
	case *IdentArray:
		members := make([]Node, 0, len(node.Members))
		for _, member := range node.Members {
			members = append(members, member)
		}
		p.sprintArray(members)
	default:
		fmt.Fprintf(sb, "<%T>", node)
	}
}

// sprintInterpolation prints a string with interpolations the way it is
// written, a field in its `%{}`: `"pid:%{process.pid}"`.
func (p printer) sprintInterpolation(node *Interpolation) {
	sb := p.sb
	sb.WriteString(`"`)
	for _, part := range node.Parts {
		if text, ok := part.(*Literal); ok && text.Value.Kind() == String {
			sb.WriteString(StringVal(text.Value))
			continue
		}
		if _, ok := part.(*VariableRef); ok {
			p.sprint(part)
			continue
		}
		// a name, or the constant it was resolved to
		sb.WriteString("%{")
		p.sprint(part)
		sb.WriteString("}")
	}
	sb.WriteString(`"`)
}

// sprintFieldRef prints a field reference the way it is written:
// `process.ancestors[A].file.name`.
func (p printer) sprintFieldRef(node *FieldRef) {
	sb := p.sb
	switch iter := node.Iter; {
	case iter != nil && strings.HasPrefix(node.Name, iter.Iterator):
		sb.WriteString(iter.Iterator + "[" + iter.Register + "]" + node.Name[len(iter.Iterator):])
	case iter != nil:
		// a legacy field renamed, the iterator isn't a prefix of the field
		sb.WriteString(node.Name + "[" + iter.Register + "]")
	default:
		sb.WriteString(node.Name)
	}
}

// enter prints a node whose children are in another source, the root of an
// expanded macro, in braces. It reports whether it did.
func (p printer) enter(children []Node, print func(printer)) bool {
	if len(children) == 0 || children[0].Position().Source == p.source {
		return false
	}
	source := children[0].Position().Source
	p.sb.WriteString("{" + source + " ")
	print(printer{sb: p.sb, source: source})
	p.sb.WriteString("}")
	return true
}

func (p printer) sprintOp(op string, operands ...Node) {
	if p.enter(operands, func(p printer) { p.sprintOp(op, operands...) }) {
		return
	}
	p.sb.WriteString("(")
	p.sb.WriteString(op)
	for _, operand := range operands {
		p.sb.WriteString(" ")
		p.sprint(operand)
	}
	p.sb.WriteString(")")
}

func (p printer) sprintArray(members []Node) {
	if p.enter(members, func(p printer) { p.sprintArray(members) }) {
		return
	}
	p.sb.WriteString("[")
	for i, member := range members {
		if i != 0 {
			p.sb.WriteString(" ")
		}
		p.sprint(member)
	}
	p.sb.WriteString("]")
}
