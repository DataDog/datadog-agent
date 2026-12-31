// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build python

package python

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/pkg/util/executable"
)

const (
	httpTelemetrySubsystem = "integration_http"
	releaseInventoryName   = "requirements-agent-release.txt"
	maxReleaseInventory    = 1 << 20
	maxHTTPIntegrations    = 1024
)

var (
	canonicalHTTPIntegration = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	pythonHTTPTelemetry      = sync.OnceValue(func() *httpTelemetry {
		bin, _ := executable.Folder()
		return newHTTPTelemetry(telemetryimpl.GetCompatComponent(), loadShippedHTTPIntegrations(bin))
	})
)

type httpTelemetry struct {
	integrations map[string]string
	attempts     telemetry.Counter
	requests     telemetry.Counter
	optIns       telemetry.Counter
}

func newHTTPTelemetry(registry telemetry.Component, integrations map[string]string) *httpTelemetry {
	return &httpTelemetry{
		integrations: integrations,
		attempts: registry.NewCounter(httpTelemetrySubsystem, "attempts", []string{"integration", "path", "outcome"},
			"Backend attempts from Python checks enrolled in HTTP telemetry."),
		requests: registry.NewCounter(httpTelemetrySubsystem, "requests", []string{"integration", "path", "outcome"},
			"Logical HTTP requests from enrolled Python checks, classified by their final backend."),
		optIns: registry.NewCounter(httpTelemetrySubsystem, "opt_ins", []string{"integration", "outcome"},
			"Accepted or rejected native HTTP backend initialization from enrolled Python checks."),
	}
}

func (h *httpTelemetry) record(family, integration, path, outcome string) {
	label := h.integrations[integration]
	if label == "" {
		label = "other"
	}
	if family == "opt_ins" {
		if path == "" && (outcome == "accepted" || outcome == "rejected") {
			h.optIns.Inc(label, outcome)
		}
		return
	}
	switch path {
	case "requests", "httpx2", "requests_fallback":
	default:
		return
	}
	switch outcome {
	case "1xx", "2xx", "3xx", "4xx", "5xx", "other_status", "connection_error", "tls_error", "timeout", "request_error", "body_error", "abandoned":
	default:
		return
	}
	switch family {
	case "attempts":
		h.attempts.Inc(label, path, outcome)
	case "requests":
		h.requests.Inc(label, path, outcome)
	}
}

// Use the packaged release inventory, not installed wheel metadata (which includes custom installs).
// Like the integration CLI, look only in ancestors of the resolved executable location.
func loadShippedHTTPIntegrations(dir string) map[string]string {
	for filepath.IsAbs(dir) {
		path := filepath.Join(dir, releaseInventoryName)
		info, err := os.Lstat(path)
		if err == nil {
			if !info.Mode().IsRegular() || info.Size() > maxReleaseInventory {
				return nil
			}
			return readHTTPIntegrationInventory(path)
		}
		parent := filepath.Dir(dir)
		if !os.IsNotExist(err) || dir == parent {
			break
		}
		dir = parent
	}
	return nil
}

func readHTTPIntegrationInventory(path string) map[string]string {
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, maxReleaseInventory+1))
	if err != nil || len(content) > maxReleaseInventory {
		return nil
	}

	integrations := make(map[string]string)
	for line := range strings.SplitSeq(string(content), "\n") {
		name, version, pinned := strings.Cut(strings.TrimSpace(line), "==")
		if !pinned || len(version) == 0 || version[0] < '0' || version[0] > '9' || strings.HasPrefix(name, "datadog-checks-") {
			continue
		}
		if pkg, ok := strings.CutPrefix(name, "datadog-"); ok {
			label := strings.ReplaceAll(pkg, "-", "_")
			if label == "other" || !canonicalHTTPIntegration.MatchString(label) {
				continue
			}
			if previous, exists := integrations[label]; exists && previous != name {
				integrations[label] = "" // Conflicting package names must not claim the same label.
				continue
			}
			integrations[label] = name
			if len(integrations) > maxHTTPIntegrations {
				return nil
			}
		}
	}
	for label, name := range integrations {
		if name != "" {
			integrations[label] = label
		}
	}
	return integrations
}
