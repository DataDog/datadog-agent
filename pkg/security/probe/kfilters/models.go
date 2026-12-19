// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package kfilters

import (
	"github.com/DataDog/datadog-agent/pkg/security/probe/config"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

var (
	// models holds the approver models of the event types the kernel approves
	models = make(map[eval.EventType]rules.ApproverModel)
	// regexModels holds the same models, approving the regular expressions of
	// the file names too. It is empty where the kernel can't approve on them.
	regexModels = make(map[eval.EventType]rules.ApproverModel)
)

// modelsFor returns the approver models of a configuration
func modelsFor(cfg *config.Config) map[eval.EventType]rules.ApproverModel {
	if cfg.EnableRegexApprovers && len(regexModels) > 0 {
		return regexModels
	}
	return models
}

// Models returns the approver models of the event types the kernel approves
func Models() map[eval.EventType]rules.ApproverModel {
	return models
}
