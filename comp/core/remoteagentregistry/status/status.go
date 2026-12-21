// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package status fetch information needed to render the 'remote agents' section of the status page
package status

import (
	"embed"
	"io"

	remoteagentregistry "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/def"
	"github.com/DataDog/datadog-agent/comp/core/status"
)

//go:embed status_templates
var templatesFS embed.FS

// Provider provides the functionality to populate the status output
type Provider struct {
	getRegisteredAgents        func() []remoteagentregistry.RegisteredAgent
	getRegisteredAgentStatuses func() []remoteagentregistry.StatusData
}

// GetProvider returns status.Provider.
//
// getRegisteredAgents returns the currently registered remote agents, and getRegisteredAgentStatuses queries those
// agents for their status details. Taking functions rather than the registry component lets the registry keep status
// querying internal instead of exposing it on its component interface.
func GetProvider(
	getRegisteredAgents func() []remoteagentregistry.RegisteredAgent,
	getRegisteredAgentStatuses func() []remoteagentregistry.StatusData,
) status.Provider {
	return Provider{
		getRegisteredAgents:        getRegisteredAgents,
		getRegisteredAgentStatuses: getRegisteredAgentStatuses,
	}
}

// populateStatus populates the status stats
func (p Provider) populateStatus(stats map[string]interface{}) {
	stats["registeredAgents"] = p.getRegisteredAgents()
	stats["registeredAgentStatuses"] = p.getRegisteredAgentStatuses()
}

func (p Provider) getStatusInfo() map[string]interface{} {
	stats := make(map[string]interface{})

	p.populateStatus(stats)

	return stats
}

// Name returns the name
func (p Provider) Name() string {
	return "Remote Agents"
}

// Section return the section
func (p Provider) Section() string {
	return "Remote Agents"
}

// JSON populates the status map
func (p Provider) JSON(_ bool, stats map[string]interface{}) error {
	p.populateStatus(stats)

	return nil
}

// Text renders the text output
func (p Provider) Text(_ bool, buffer io.Writer) error {
	return status.RenderText(templatesFS, "remote_agents.tmpl", buffer, p.getStatusInfo())
}

// HTML renders the html output
func (p Provider) HTML(_ bool, buffer io.Writer) error {
	return status.RenderHTML(templatesFS, "remote_agents_html.tmpl", buffer, p.getStatusInfo())
}
