// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//nolint:revive // TODO(APL) Fix revive linter
package api

import (
	"encoding/json"
	"fmt"
	"time"
)

//nolint:revive // TODO(APL) Fix revive linter
type Payload struct {
	Timestamp   time.Time `json:"timestamp"`
	APIKey      string    `json:"api_key"`
	Data        []byte    `json:"data"`
	Encoding    string    `json:"encoding"`
	ContentType string    `json:"content_type"`
}

//nolint:revive // TODO(APL) Fix revive linter
type ParsedPayload struct {
	Timestamp time.Time   `json:"timestamp"`
	APIKey    string      `json:"api_key"`
	Data      interface{} `json:"data"`
	Encoding  string      `json:"encoding"`
}

//nolint:revive // TODO(APL) Fix revive linter
type APIFakeIntakePayloadsRawGETResponse struct {
	Payloads []Payload `json:"payloads"`
}

//nolint:revive // TODO(APL) Fix revive linter
type APIFakeIntakePayloadsJsonGETResponse struct {
	Payloads []ParsedPayload `json:"payloads"`
}

//nolint:revive // TODO(APL) Fix revive linter
type RouteStat struct {
	ID    string `json:"id"`
	Count int    `json:"count"`
}

//nolint:revive // TODO(APL) Fix revive linter
type APIFakeIntakeRouteStatsGETResponse struct {
	Routes map[string]RouteStat `json:"routes"`
}

// PARTaskResult captures what the Private Action Runner published for a completed task.
type PARTaskResult struct {
	TaskID       string                 `json:"task_id"`
	Success      bool                   `json:"success"`
	Outputs      map[string]interface{} `json:"outputs,omitempty"`
	ErrorCode    int                    `json:"error_code,omitempty"`
	ErrorDetails string                 `json:"error_details,omitempty"`
}

// ResponseOverride is a hardcoded response for requests to the given endpoint
type ResponseOverride struct {
	Endpoint    string `json:"endpoint"`
	StatusCode  int    `json:"status_code"`
	ContentType string `json:"content_type"`
	Method      string `json:"method"`
	Body        []byte `json:"body"`
	// Headers are added to the response.
	Headers map[string]string `json:"headers,omitempty"`
}

// MetadataLimitHeader is the response header the intake advertises its metadata payload size
// limits in.
const MetadataLimitHeader = "DD-Max-Metadata-Payload-Size"

// Metadata limit modes, see MetadataLimit.Mode.
const (
	MetadataLimitModeEnforce = "enforce"
	MetadataLimitModeReport  = "report"
)

// MetadataLimit configures the size limits the fakeintake advertises and applies on a metadata
// endpoint, as the intake does. Every response to a POST on the endpoint carries the
// MetadataLimitHeader header. In enforce mode, a payload over a limit is rejected with HTTP 413 and is not stored. In
// report mode, it is stored and accepted, and counted as over the limit.
type MetadataLimit struct {
	Endpoint string `json:"endpoint"`
	// Uncompressed is the limit of the decompressed body, in bytes. A limit with neither
	// Uncompressed nor Header removes the limit of the endpoint.
	Uncompressed int `json:"uncompressed"`
	// Compressed is the limit of the body as sent, in bytes. Zero means no compressed limit.
	Compressed int    `json:"compressed,omitempty"`
	Mode       string `json:"mode,omitempty"`
	// Header, when set, is sent verbatim in place of the value built from the fields above, for
	// example to test malformed values. The fields above are still applied.
	Header string `json:"header,omitempty"`
}

// HeaderValue returns the MetadataLimitHeader value advertised for the limit.
func (l MetadataLimit) HeaderValue() string {
	if l.Header != "" {
		return l.Header
	}
	v := fmt.Sprintf("uncompressed=%d", l.Uncompressed)
	if l.Compressed > 0 {
		v += fmt.Sprintf(",compressed=%d", l.Compressed)
	}
	if l.Mode != "" {
		v += ",mode=" + l.Mode
	}
	return v
}

// MetadataLimitStats counts the payloads received on an endpoint since its limit was configured.
type MetadataLimitStats struct {
	Endpoint string `json:"endpoint"`
	// Accepted counts the payloads stored, over the limit in report mode or not.
	Accepted int `json:"accepted"`
	// Rejected counts the payloads rejected with HTTP 413.
	Rejected int `json:"rejected"`
	// OverLimit counts the payloads over a limit, rejected or not.
	OverLimit int `json:"over_limit"`
	// MaxUncompressed and MaxCompressed are the largest sizes received, in bytes.
	MaxUncompressed int `json:"max_uncompressed"`
	MaxCompressed   int `json:"max_compressed"`
}

// RCConfig is a single Remote Config entry exposed via the fakeintake control API.
type RCConfig struct {
	OrgID      string `json:"org_id"`
	Product    string `json:"product"`
	ConfigID   string `json:"config_id"`
	ConfigName string `json:"config_name"`
	Data       []byte `json:"data"`
}

// RCAddConfigRequest is the body accepted by POST /fakeintake/rc/config.
// Data may be raw JSON bytes (preferred) or any JSON value; the server
// re-marshals it for stable storage.
type RCAddConfigRequest struct {
	OrgID      string          `json:"org_id"`
	Product    string          `json:"product"`
	ConfigID   string          `json:"config_id"`
	ConfigName string          `json:"config_name"`
	Data       json.RawMessage `json:"data"`
}

// RCSetExpirationRequest controls the expiry of generated non-root TUF metadata.
type RCSetExpirationRequest struct {
	ExpiresAt time.Time `json:"expires_at"`
}

// RCStats is returned by GET /fakeintake/rc/stats.
type RCStats struct {
	Polls        uint64    `json:"polls"`
	LastPoll     time.Time `json:"last_poll"`
	Version      uint64    `json:"version"`
	ConfigsCount int       `json:"configs_count"`
	KeyID        string    `json:"key_id"`
	PublicKey    string    `json:"public_key"`
	RootJSON     string    `json:"root_json"`
}
