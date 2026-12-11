// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package servicefilter

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParsePodAnnotation(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		want        ParsedIngestAnnotation
		wantFound   bool
		wantErr     bool
	}{
		{
			name:        "nil annotations",
			annotations: nil,
			wantFound:   false,
		},
		{
			name:        "missing key",
			annotations: map[string]string{"other": "value"},
			wantFound:   false,
		},
		{
			name:        "empty value",
			annotations: map[string]string{PodAnnotationKey: "   "},
			wantFound:   false,
		},
		{
			name:        "missing ingest block",
			annotations: map[string]string{PodAnnotationKey: `{"output": {"policy": "allow"}}`},
			wantFound:   false,
		},
		{
			name:        "empty ingest block",
			annotations: map[string]string{PodAnnotationKey: `{"ingest": {}}`},
			wantFound:   false,
		},
		{
			name:        "allow policy without services",
			annotations: map[string]string{PodAnnotationKey: `{"ingest": {"policy": "allow"}}`},
			want:        ParsedIngestAnnotation{HasPolicy: true, Policy: PolicyAllow},
			wantFound:   true,
		},
		{
			name:        "block policy with mixed case and unknown sibling",
			annotations: map[string]string{PodAnnotationKey: `{"ingest": {"policy": " BLOCK "}, "output": {"policy": "allow"}}`},
			want:        ParsedIngestAnnotation{HasPolicy: true, Policy: PolicyBlock},
			wantFound:   true,
		},
		{
			name:        "allow policy with trimmed deduplicated services",
			annotations: map[string]string{PodAnnotationKey: `{"ingest": {"policy": "allow", "services": [" payments ", "", "checkout", "payments"]}}`},
			want:        ParsedIngestAnnotation{HasPolicy: true, Policy: PolicyAllow, Services: []string{"checkout", "payments"}},
			wantFound:   true,
		},
		{
			name:        "invalid json",
			annotations: map[string]string{PodAnnotationKey: `{not-json`},
			wantErr:     true,
		},
		{
			name:        "invalid policy",
			annotations: map[string]string{PodAnnotationKey: `{"ingest": {"policy": "deny"}}`},
			wantErr:     true,
		},
		{
			name:        "services without policy",
			annotations: map[string]string{PodAnnotationKey: `{"ingest": {"services": ["payments"]}}`},
			wantErr:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, found, err := ParsePodAnnotation(tc.annotations)
			if tc.wantErr {
				require.Error(t, err)
				assert.False(t, found)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantFound, found)
			assert.Equal(t, tc.want, got)
		})
	}
}
