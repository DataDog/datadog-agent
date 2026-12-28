// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"github.com/bazel-contrib/bazel-gazelle/v2/compat"
	"github.com/bazel-contrib/bazel-gazelle/v2/language"
	"github.com/bazelbuild/bazel-gazelle/language/defaults"
	"github.com/bazelbuild/bazel-gazelle/language/proto"

	"github.com/DataDog/datadog-agent/bazel/rules/cws_codegen"
	"github.com/DataDog/datadog-agent/bazel/rules/go"
	"github.com/DataDog/datadog-agent/bazel/rules/go_msgp"
	"github.com/DataDog/datadog-agent/bazel/rules/go_stringer"
	"github.com/DataDog/datadog-agent/bazel/rules/write_pb_go"
)

func init() {
	languages = []language.Language{
		defaults.NewV2(),
		proto.NewV2(),
		compat.LanguageV2(cws_codegen.NewLanguage()),
		// Our extension wraps the built-in Go extension; don't register both.
		dd_agent_go_test.NewV2(),
		compat.LanguageV2(go_msgp.NewLanguage()),
		compat.LanguageV2(go_stringer.NewLanguage()),
		compat.LanguageV2(write_pb_go.NewLanguage()),
	}
}
