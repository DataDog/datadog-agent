// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sbom

import (
	"context"
	"encoding/json"
	"path"
	"strings"

	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
)

// ProvideUsageFlare adds to the flare the latest usage report of each
// workload, as sbom-usage/<kind>-<id>.json: the keys that the sbom check joins
// to the usage index of each SBOM.
func ProvideUsageFlare(_ context.Context, fb flaretypes.FlareBuilder) error {
	for key, report := range Usage().Reports() {
		content, err := usageFlareContent(report)
		if err != nil {
			return err
		}
		if err := fb.AddFileWithoutScrubbing(usageFlareFile(key), content); err != nil {
			return err
		}
	}
	return nil
}

// usageFlareReport is a usage report as the flare writes it, with its flags as
// numbers, which encoding/json would write of a []uint8 as base64.
type usageFlareReport struct {
	*usage.Report
	Flags []uint16
}

// usageFlareContent returns the content of the flare file of report.
func usageFlareContent(report *usage.Report) ([]byte, error) {
	flags := make([]uint16, len(report.Flags))
	for i, f := range report.Flags {
		flags[i] = uint16(f)
	}
	return json.Marshal(usageFlareReport{Report: report, Flags: flags})
}

// usageFlareFile returns the name of the flare file of the report of key.
func usageFlareFile(key UsageKey) string {
	kind := "host"
	switch key.Kind {
	case usage.KeyImage:
		kind = "image"
	case usage.KeyContainer:
		kind = "container"
	}
	name := kind
	if key.ID != "" {
		name += "-" + strings.Map(func(r rune) rune {
			if 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || r == '-' || r == '.' {
				return r
			}
			return '_'
		}, key.ID)
	}
	return path.Join("sbom-usage", name+".json")
}
