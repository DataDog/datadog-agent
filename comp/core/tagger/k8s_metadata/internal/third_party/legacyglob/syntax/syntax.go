// This file is licensed under the MIT License.
// Copyright (c) 2016 Sergey Kamardin
// SPDX-License-Identifier: MIT

package syntax

import (
	"github.com/DataDog/datadog-agent/comp/core/tagger/k8s_metadata/internal/third_party/legacyglob/syntax/ast"
	"github.com/DataDog/datadog-agent/comp/core/tagger/k8s_metadata/internal/third_party/legacyglob/syntax/lexer"
)

func Parse(s string) (*ast.Node, error) {
	return ast.Parse(lexer.NewLexer(s))
}

func Special(b byte) bool {
	return lexer.Special(b)
}
