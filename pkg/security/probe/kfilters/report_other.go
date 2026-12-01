// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !linux

package kfilters

import (
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

// reportKFilters returns no kernel filters, the kernel filters being of Linux
func reportKFilters(_ eval.EventType, _ rules.Approvers, _ []ruleApprovers) ([]KFilterReport, error) {
	return nil, nil
}
