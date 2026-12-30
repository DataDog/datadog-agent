// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package regions

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGetRegionFromDDSite(t *testing.T) {
	tests := []struct {
		name   string
		ddSite string
		want   string
	}{
		{name: "US1-FED", ddSite: "ddog-gov.com", want: "us1"},
		{name: "US2-FED", ddSite: "us2.ddog-gov.com", want: "us2"},
		{name: "empty gov subdomain", ddSite: ".ddog-gov.com", want: "us1"},
		{name: "US1", ddSite: "datadoghq.com", want: "us1"},
		{name: "EU1", ddSite: "datadoghq.eu", want: "eu1"},
		{name: "commercial subdomain", ddSite: "us3.datadoghq.com", want: "us3"},
		{name: "staging falls back to us1", ddSite: "datad0g.com", want: "us1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, GetRegionFromDDSite(tt.ddSite))
		})
	}
}
