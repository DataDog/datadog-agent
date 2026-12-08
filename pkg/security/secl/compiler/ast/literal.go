// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package ast

// Literal is a literal value: `true`, `123`, `10s`, `"/etc/passwd"`,
// `~"/etc/*"`, `r"/etc/.*"`, `127.0.0.1`, `192.168.0.0/24`.
type Literal struct {
	Meta

	Value Value
}

// Interpolation is a string with values interpolated in it:
// `"pid:%{process.pid}"`, `"${my_var}/x"`.
type Interpolation struct {
	Meta

	// Parts are the parts of the string, in order: a string Literal for its
	// text, a VariableRef for a `${my_var}`, a name for a `%{process.pid}`.
	Parts []Node
}

// Array is an array literal: `[1, 2]`, `["/etc/passwd", ~"/etc/*"]`,
// `[127.0.0.1, 192.168.0.0/24]`.
//
// Its members are of the same family of kinds: booleans; integers and durations;
// strings, patterns, globs and regexps; IPs and CIDRs.
type Array struct {
	Meta

	Members []*Literal
}

// IdentArray is an array literal of identifiers: `[O_RDONLY, O_WRONLY]`.
//
// Only constants are supported, and all of them must be of the same type.
type IdentArray struct {
	Meta

	Members []*Ident
}
