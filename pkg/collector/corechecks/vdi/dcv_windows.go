// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package vdi

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	"github.com/DataDog/datadog-agent/pkg/vdi/model"
)

type dcvEnrichment struct {
	collectedAt time.Time
	session     *model.Session
	connections map[string]model.DesktopConnection
	observed    map[string]bool
}

func (c *checkImpl) readDCVInventory(s sender.Sender) *dcvEnrichment {
	if c.inventoryClient == nil {
		return nil
	}
	inventory, err := c.inventoryClient.Get()
	if errors.Is(err, sysprobeclient.ErrNotStartedYet) {
		return nil
	}
	now := c.now().UTC()
	provider, found := inventory.Providers[model.ProviderAWSWorkSpaces]
	age := now.Sub(inventory.CollectedAt)
	fresh := !inventory.CollectedAt.IsZero() && age >= -5*time.Second && age <= 15*time.Second
	if err != nil || !fresh || !found || provider.Status != model.StatusOK || len(provider.Sessions) > 1 {
		status := c.unavailableInventoryStatus(now)
		message := "DCV inventory is unavailable, incomplete, or stale"
		if err == nil && fresh && provider.Error != "" {
			message = provider.Error
		}
		s.ServiceCheck("vdi.session_enrichment.health", status, "", c.baseTags(), message)
		return nil
	}

	enrichment := &dcvEnrichment{collectedAt: inventory.CollectedAt, observed: make(map[string]bool)}
	if len(provider.Sessions) == 1 {
		enrichment.session = &provider.Sessions[0]
		enrichment.connections = make(map[string]model.DesktopConnection, len(enrichment.session.Connections))
		for _, connection := range enrichment.session.Connections {
			enrichment.connections[connection.ConnectionID] = connection
		}
	}
	c.lastFreshAt = now
	return enrichment
}

func (c *checkImpl) dcvMetricTags(counter registeredCounter, instance string, inventory *dcvEnrichment) []string {
	object := counter.object.object
	if inventory != nil && object == "DCV Server Connections" {
		inventory.observeConnection(instance)
	}
	// The Agent computes counter deltas per tag set. On opted-in hosts,
	// keep ambiguous PDH names intact even when inventory is unavailable.
	if c.inventoryClient != nil && counter.def.kind == monotonicCountMetric &&
		(object == "DCV Server Channels" || object == "DCV Server Imaging") && !strings.EqualFold(instance, "_Total") {
		return deduplicate(append(c.baseTags(), "dcv_instance:"+instance))
	}
	tags := c.tagsForInstance(object, instance)
	if inventory == nil || counter.def.kind == monotonicCountMetric {
		return tags
	}
	return c.enrichedDCVTags(object, counter.def.counter, instance, tags, inventory)
}

func (e *dcvEnrichment) observeConnection(instance string) {
	match := connectionPattern.FindStringSubmatch(instance)
	if match == nil {
		return
	}
	connection := e.connections[match[2]]
	e.observed[instance] = e.session != nil && match[1] == e.session.ID && connection.AuthenticatedUser != ""
}

func (c *checkImpl) enrichedDCVTags(object, counterName, instance string, tags []string, inventory *dcvEnrichment) []string {
	session := inventory.session
	if session == nil || strings.EqualFold(instance, "_Total") {
		return tags
	}
	switch object {
	case "DCV Server Sessions":
		// The DCV session spans Windows logons: its duration isn't the user's.
		if instance == session.ID && counterName != dcvSessionDurationCounter && c.collectUserTags() && session.User != "" {
			tags = append(tags, "vdi_session_user:"+session.User)
		}
	case "DCV Server Imaging":
		encoder, hasEncoder := strings.CutPrefix(instance, session.ID+":")
		if instance == session.ID || hasEncoder {
			// The old PDH-only split cannot tell a colon in the session ID
			// from the separator before an encoder.
			tags = slices.DeleteFunc(tags, func(tag string) bool {
				return strings.HasPrefix(tag, "dcv_session_id:") || strings.HasPrefix(tag, "dcv_encoder:")
			})
			tags = append(tags, "dcv_session_id:"+session.ID)
			if hasEncoder && encoder != "" {
				tags = append(tags, "dcv_encoder:"+encoder)
			}
			if c.collectUserTags() && session.User != "" {
				tags = append(tags, "vdi_session_user:"+session.User)
			}
		}
	case "DCV Server Connections", "DCV Server Channels":
		suffix, matchingSession := strings.CutPrefix(instance, session.ID+":")
		connectionID := suffix
		if object == "DCV Server Channels" {
			var channel string
			var hasChannel bool
			connectionID, channel, hasChannel = strings.Cut(suffix, ":")
			matchingSession = matchingSession && hasChannel
			if matchingSession {
				tags = append(c.baseTags(), "dcv_session_id:"+session.ID, "dcv_connection_id:"+connectionID, "dcv_channel:"+channel)
			}
		}
		connection, found := inventory.connections[connectionID]
		if matchingSession && found {
			tags = c.appendDCVConnectionTags(tags, connection)
		}
	}
	return deduplicate(tags)
}

var dcvUserAgentPattern = regexp.MustCompile(`(?i)^DCV Client \(([0-9.]{1,40})\),\s*System:\s*([[:alnum:]_.-]{1,32}).*\b(arm64|aarch64|x86_64|amd64)\b`)

func (c *checkImpl) appendDCVConnectionTags(tags []string, connection model.DesktopConnection) []string {
	if c.collectUserTags() && connection.AuthenticatedUser != "" {
		tags = append(tags, "vdi_user:"+connection.AuthenticatedUser)
	}
	if connection.Transport == "tcp" || connection.Transport == "quic" {
		tags = append(tags, "dcv_transport:"+connection.Transport)
	}
	if connection.ClientMode == "classic" || connection.ClientMode == "web" {
		tags = append(tags, "dcv_client_mode:"+connection.ClientMode)
	}
	if match := dcvUserAgentPattern.FindStringSubmatch(connection.UserAgent); match != nil {
		tags = append(tags, "dcv_client_version:"+match[1], "dcv_client_os:"+strings.ToLower(match[2]), "dcv_client_arch:"+strings.ToLower(match[3]))
	}
	return tags
}

func (c *checkImpl) submitDCVCoverage(s sender.Sender, enrichment *dcvEnrichment) {
	tags := c.baseTags()
	status, message := servicecheck.ServiceCheckOK, ""
	discovered, enriched := len(enrichment.observed), 0
	for _, matched := range enrichment.observed {
		if matched {
			enriched++
		}
	}
	if discovered > 0 {
		s.Gauge("vdi.connection.discovered", float64(discovered), "", tags)
		s.Gauge("vdi.connection.enriched", float64(enriched), "", tags)
		s.Gauge("vdi.connection.enrichment_coverage", 100*float64(enriched)/float64(discovered), "", tags)
		if enriched < discovered {
			status, message = servicecheck.ServiceCheckWarning, "Some DCV counter instances could not be matched to an authenticated connection"
		}
	}
	s.ServiceCheck("vdi.session_enrichment.health", status, "", tags, message)

	// The DCV session is the protocol session; only a Windows logon counts
	// as a session. Without one, any DCV connection is at the Windows sign-in
	// screen.
	sessionCount := 0
	if enrichment.session != nil {
		if enrichment.session.WindowsSessionID != nil {
			sessionCount = 1
		}
		if c.collectSessionTags() {
			c.submitDCVConnectionMetrics(s, enrichment)
		}
	}
	s.Gauge("vdi.session.count", float64(sessionCount), "", tags)
}

func (c *checkImpl) submitDCVConnectionMetrics(s sender.Sender, enrichment *dcvEnrichment) {
	for _, connection := range enrichment.session.Connections {
		tags := append(c.baseTags(), "dcv_session_id:"+enrichment.session.ID, "dcv_connection_id:"+connection.ConnectionID)
		tags = deduplicate(c.appendDCVConnectionTags(tags, connection))
		s.Gauge("vdi.connection.connected", 1, "", tags)
		if lastInput := connection.LastInteractionAt; lastInput != nil && !lastInput.After(enrichment.collectedAt) {
			s.Gauge("vdi.connection.idle_time", enrichment.collectedAt.Sub(*lastInput).Seconds(), "", tags)
		}
		if firstFrame, connected := connection.FirstFrameAt, connection.ConnectedAt; firstFrame != nil && connected != nil &&
			!firstFrame.Before(*connected) && !firstFrame.After(enrichment.collectedAt) {
			s.Gauge("vdi.connection.time_to_first_frame", firstFrame.Sub(*connected).Seconds(), "", tags)
		}
	}
}
