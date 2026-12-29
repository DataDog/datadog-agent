// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package remoteagentregistryimpl

import (
	"embed"
	"io"

	"github.com/DataDog/datadog-agent/comp/core/status"
)

//go:embed status_templates
var templatesFS embed.FS

// statusProvider renders the 'Remote Agents' section of the status page
type statusProvider struct {
	registry *remoteAgentRegistry
}

// populateStatus populates the status stats
func (p statusProvider) populateStatus(stats map[string]interface{}) {
	stats["registeredAgents"] = p.registry.GetRegisteredAgents()
	stats["registeredAgentStatuses"] = p.registry.getRegisteredAgentStatuses()
}

func (p statusProvider) getStatusInfo() map[string]interface{} {
	stats := make(map[string]interface{})

	p.populateStatus(stats)

	return stats
}

// Name returns the name
func (p statusProvider) Name() string {
	return "Remote Agents"
}

// Section return the section
func (p statusProvider) Section() string {
	return "Remote Agents"
}

// JSON populates the status map
func (p statusProvider) JSON(_ bool, stats map[string]interface{}) error {
	p.populateStatus(stats)

	return nil
}

// Text renders the text output
func (p statusProvider) Text(_ bool, buffer io.Writer) error {
	return status.RenderText(templatesFS, "remote_agents.tmpl", buffer, p.getStatusInfo())
}

// HTML renders the html output
func (p statusProvider) HTML(_ bool, buffer io.Writer) error {
	return status.RenderHTML(templatesFS, "remote_agents_html.tmpl", buffer, p.getStatusInfo())
}
