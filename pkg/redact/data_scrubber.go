// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package redact provides sensitive-data redaction for Kubernetes resources.
package redact

import "github.com/DataDog/datadog-agent/pkg/redact/scrubber"

const (
	redactedAnnotationValue = "-"
	redactedSecret          = "********"
)

// DataScrubber allows the agent to block command-line arguments that match
// predefined and custom sensitive words.
type DataScrubber = scrubber.DataScrubber

// NewDefaultDataScrubber creates an enabled scrubber using the default sensitive words.
func NewDefaultDataScrubber() *DataScrubber {
	return scrubber.NewDefaultDataScrubber()
}
