// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package servicefilter

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// PodAnnotationKey is the Kubernetes pod annotation key for anomaly detection configuration.
const PodAnnotationKey = "ad.datadoghq.com/anomaly_detection"

// PodAnnotation represents the JSON payload stored in PodAnnotationKey.
type PodAnnotation struct {
	Ingest *IngestAnnotation `json:"ingest"`
}

// IngestAnnotation configures service ingest filtering for a pod.
type IngestAnnotation struct {
	Policy   string   `json:"policy"`
	Services []string `json:"services"`
}

// ParsedIngestAnnotation holds the validated ingest directives from a pod annotation.
type ParsedIngestAnnotation struct {
	HasPolicy bool
	Policy    Policy
	Services  []string
}

// ParsePodAnnotation parses PodAnnotationKey from pod annotations.
// It returns (zero, false, nil) when the annotation or its ingest section is absent.
func ParsePodAnnotation(annotations map[string]string) (ParsedIngestAnnotation, bool, error) {
	raw, ok := annotations[PodAnnotationKey]
	if !ok {
		return ParsedIngestAnnotation{}, false, nil
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ParsedIngestAnnotation{}, false, nil
	}

	var decoded PodAnnotation
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		return ParsedIngestAnnotation{}, false, fmt.Errorf("invalid %s JSON: %w", PodAnnotationKey, err)
	}
	if decoded.Ingest == nil {
		return ParsedIngestAnnotation{}, false, nil
	}

	services := normalizeServices(decoded.Ingest.Services)

	rawPolicy := strings.ToLower(strings.TrimSpace(decoded.Ingest.Policy))
	var parsed ParsedIngestAnnotation
	switch rawPolicy {
	case "":
		if len(services) > 0 {
			return ParsedIngestAnnotation{}, false, errors.New("ingest.services requires ingest.policy to be set")
		}
		return ParsedIngestAnnotation{}, false, nil
	case "allow":
		parsed = ParsedIngestAnnotation{HasPolicy: true, Policy: PolicyAllow, Services: services}
	case "block":
		parsed = ParsedIngestAnnotation{HasPolicy: true, Policy: PolicyBlock, Services: services}
	default:
		return ParsedIngestAnnotation{}, false, fmt.Errorf("invalid ingest.policy %q (expected \"allow\" or \"block\")", decoded.Ingest.Policy)
	}

	return parsed, true, nil
}
