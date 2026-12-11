// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package status contains the gNMI status provider.
package status

import (
	"embed"
	"io"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/status"
	gnmidef "github.com/DataDog/datadog-agent/comp/networkdevices/gnmi/def"
)

//go:embed status_templates
var templatesFS embed.FS

type provider struct {
	listDevices func() []gnmidef.DeviceStatus
}

// NewProvider returns a status provider rendering the devices returned by
// listDevices, which the component derives from its clients.
func NewProvider(listDevices func() []gnmidef.DeviceStatus) status.Provider {
	return provider{listDevices: listDevices}
}

// Name returns the name.
func (provider) Name() string {
	return "GNMI"
}

// Section returns the section.
func (provider) Section() string {
	return "GNMI"
}

func (p provider) getStatusInfo() map[string]interface{} {
	stats := make(map[string]interface{})

	p.populateStatus(stats)

	return stats
}

func (p provider) populateStatus(stats map[string]interface{}) {
	stats["devices"] = listDevicesForDisplay(p.listDevices(), time.Now())
}

// JSON populates the status map.
func (p provider) JSON(_ bool, stats map[string]interface{}) error {
	p.populateStatus(stats)

	return nil
}

// Text renders the text output.
func (p provider) Text(verbose bool, buffer io.Writer) error {
	templateName := "gnmiSummary.tmpl"
	if verbose {
		templateName = "gnmi.tmpl"
	}
	return status.RenderText(templatesFS, templateName, buffer, p.getStatusInfo())
}

// HTML renders the html output.
func (p provider) HTML(verbose bool, buffer io.Writer) error {
	templateName := "gnmiSummaryHTML.tmpl"
	if verbose {
		templateName = "gnmiHTML.tmpl"
	}
	return status.RenderHTML(templatesFS, templateName, buffer, p.getStatusInfo())
}
