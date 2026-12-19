// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !linux

package kfilters

import (
	"github.com/DataDog/datadog-agent/pkg/security/probe/kfilters/regexdfa"
)

// mergeRegexApprovers returns no automaton: the kernel approves on regular expressions on Linux only
func mergeRegexApprovers(_ *FilterReport) (*regexdfa.DFA, error) {
	return nil, nil
}
