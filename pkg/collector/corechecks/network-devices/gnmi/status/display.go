// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package status

import (
	"maps"
	"sort"
	"strconv"
	"strings"
	"time"

	gnmidef "github.com/DataDog/datadog-agent/comp/networkdevices/gnmi/def"
)

const (
	statusLevelOK      = "ok"
	statusLevelWarning = "warning"
	statusLevelError   = "error"
)

// DeviceDisplay is a device row enriched for status rendering.
type DeviceDisplay struct {
	Address               string
	Port                  int
	Profile               string
	DeviceName            string
	StreamState           string
	StatusLevel           string
	StatusLabel           string
	Started               bool
	Transport             string
	ReconnectCount        int
	ReceivedSamples       int
	CachedPaths           int
	MetricsCollected      int
	CollectTopology       bool
	EverConnected         bool
	LastConnectedAt       int64
	LastError             string
	LastErrorAt           int64
	NextReconnectAt       int64
	NextReconnectDue      bool
	StatusUpdatedAt       int64
	SubscriptionPaths     []string
	RejectedSubscriptions map[string]string
	SearchText            string
}

func buildDeviceDisplay(device gnmidef.DeviceStatus, now time.Time) DeviceDisplay {
	streamState := device.StreamState.String()
	rejected := rejectedPaths(device)
	lastError := ""
	if device.LastError != nil {
		lastError = device.LastError.Error()
	}
	statusLevel, statusLabel := deviceStatusLevel(streamState, lastError, len(rejected) > 0)
	deviceName := device.DeviceName
	if deviceName == "" {
		deviceName = device.ProfileName
	}
	if deviceName == "" {
		deviceName = device.Address
	}

	nextReconnectAt := timeToUnixNano(device.NextReconnectAt)
	display := DeviceDisplay{
		Address:               device.Address,
		Port:                  device.Port,
		Profile:               device.ProfileName,
		DeviceName:            deviceName,
		StreamState:           streamState,
		StatusLevel:           statusLevel,
		StatusLabel:           statusLabel,
		Started:               device.Started,
		Transport:             device.Transport,
		ReconnectCount:        device.ReconnectCount,
		ReceivedSamples:       device.ReceivedSamples,
		CachedPaths:           device.CachedPaths,
		MetricsCollected:      device.MetricsCollected,
		CollectTopology:       device.CollectTopology,
		EverConnected:         device.EverConnected,
		LastConnectedAt:       timeToUnixNano(device.LastConnectedAt),
		LastError:             lastError,
		LastErrorAt:           timeToUnixNano(device.LastErrorAt),
		NextReconnectAt:       nextReconnectAt,
		NextReconnectDue:      nextReconnectAt > 0 && !time.Unix(0, nextReconnectAt).After(now),
		StatusUpdatedAt:       now.UnixNano(),
		SubscriptionPaths:     append([]string(nil), device.SubscriptionPaths...),
		RejectedSubscriptions: rejected,
	}
	display.SearchText = buildDeviceSearchText(display)
	return display
}

// rejectedPaths returns the rejected paths and their errors, or nil.
func rejectedPaths(device gnmidef.DeviceStatus) map[string]string {
	var rejected map[string]string
	for _, path := range device.Paths {
		if path.State != gnmidef.PathRejected {
			continue
		}
		if rejected == nil {
			rejected = make(map[string]string)
		}
		rejected[path.Path] = path.Error
	}
	return maps.Clone(rejected)
}

func timeToUnixNano(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.UnixNano()
}

func listDevicesForDisplay(devices []gnmidef.DeviceStatus, now time.Time) []DeviceDisplay {
	sorted := append([]gnmidef.DeviceStatus(nil), devices...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Address == sorted[j].Address {
			return sorted[i].Port < sorted[j].Port
		}
		return sorted[i].Address < sorted[j].Address
	})
	out := make([]DeviceDisplay, 0, len(sorted))
	for _, device := range sorted {
		out = append(out, buildDeviceDisplay(device, now))
	}
	return out
}

func buildDeviceSearchText(device DeviceDisplay) string {
	parts := []string{
		device.DeviceName,
		device.Profile,
		device.Address,
		strconv.Itoa(device.Port),
		device.Address + ":" + strconv.Itoa(device.Port),
		device.StreamState,
		device.StatusLabel,
		device.LastError,
	}
	for path, err := range device.RejectedSubscriptions {
		parts = append(parts, path, err)
	}
	return strings.ToLower(strings.Join(parts, " "))
}

func deviceStatusLevel(streamState, lastError string, partial bool) (string, string) {
	switch streamState {
	case "connected":
		if partial {
			return statusLevelWarning, "Connected (partial)"
		}
		return statusLevelOK, "Connected"
	case "reconnecting":
		if lastError != "" {
			return statusLevelError, "Reconnecting"
		}
		return statusLevelWarning, "Reconnecting"
	case "not_ready":
		if lastError != "" {
			return statusLevelError, "Not ready"
		}
		return statusLevelWarning, "Not ready"
	default:
		if lastError != "" {
			return statusLevelError, streamState
		}
		return statusLevelWarning, streamState
	}
}
