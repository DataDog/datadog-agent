// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

// Package untailedfiles reports log files the Agent matched but does not tail
// because logs_config.open_files_limit was reached. Logs written to them are not
// collected, and are lost if the files rotate away before a slot frees up.
package untailedfiles

import (
	"github.com/DataDog/agent-payload/v5/healthplatform"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/internal/logsissue"
	runnerdef "github.com/DataDog/datadog-agent/comp/healthplatform/runner/def"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

const (
	// IssueName is the human-readable issue name for log files left untailed.
	IssueName = "Log Files Not Tailed"
	// IssueType is IssueName lowercased with spaces replaced by underscores.
	IssueType = "log_files_not_tailed"
	// IssueID is the instance id prefix; the check appends a per-host digest.
	IssueID = "log-files-not-tailed"
)

// checkSource must be unique: bundle.go only warns when Schedule rejects a dupe.
const checkSource = "logs-untailed-files"

// Requires defines the dependencies for the issue module.
type Requires struct {
	compdef.In
	Config   config.Component
	Hostname hostnameinterface.Component
}

// Provides defines the issue modules contributed to the registry.
type Provides struct {
	compdef.Out
	Module issues.Module `group:"healthplatform_issue"`
}

// Module provides the issue modules to the health platform registry.
func Module() fxutil.Module {
	return fxutil.Component(fxutil.ProvideComponentConstructor(newModule))
}

type untailedFilesModule struct {
	cfg     config.Component
	checker *checker
}

func newModule(reqs Requires) Provides {
	return Provides{Module: &untailedFilesModule{cfg: reqs.Config, checker: newChecker(reqs.Hostname)}}
}

func (m *untailedFilesModule) IssueName() string {
	return IssueName
}

func (m *untailedFilesModule) IssueType() string {
	return IssueType
}

func (m *untailedFilesModule) BuildIssue(context map[string]string) (*healthplatform.Issue, error) {
	return UntailedFilesIssue{}.BuildIssue(context)
}

// BuiltInPeriodicHealthCheck omits Interval to take the scheduler's 15-minute
// default; the tracker holds a hit for 30 minutes, so an issue resolves up to 15
// minutes after that, plus up to 15 minutes until the egress tick sends the
// resolution. The logs gate is inside Fn, not here, so a logs-disabled agent still
// resolves an issue a prior run left.
func (m *untailedFilesModule) BuiltInPeriodicHealthCheck() *runnerdef.BuiltInPeriodicHealthCheck {
	return &runnerdef.BuiltInPeriodicHealthCheck{
		BuiltInHealthCheck: runnerdef.BuiltInHealthCheck{
			Source: checkSource,
			Fn: func() ([]runnerdef.IssueReport, error) {
				if !logsissue.LogsEnabled(m.cfg) {
					return nil, nil
				}
				return m.checker.Run()
			},
		},
	}
}

// BuiltInStartupHealthCheck returns nil: scans hit the limit while the agent runs.
func (m *untailedFilesModule) BuiltInStartupHealthCheck() *runnerdef.BuiltInHealthCheck {
	return nil
}
