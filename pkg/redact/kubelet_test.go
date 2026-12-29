// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package redact

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScrubKubeletConfig(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want map[string]interface{}
	}{
		{
			name: "url and headers",
			raw:  `{"kubeletconfig":{"kind":"KubeletConfiguration","staticPodPath":"/etc/kubernetes/manifests","staticPodURL":"https://user:url-secret@example.com/pods","staticPodURLHeader":{"Authorization":["Bearer header-secret"],"X-Token":["first-secret","second-secret"]}}}`,
			want: map[string]interface{}{
				"kind":          "KubeletConfiguration",
				"staticPodPath": "/etc/kubernetes/manifests",
				"staticPodURL":  "********",
				"staticPodURLHeader": map[string]interface{}{
					"Authorization": []interface{}{"********"},
					"X-Token":       []interface{}{"********"},
				},
			},
		},
		{
			name: "other documents",
			raw:  `{"kubeletconfig":{"staticPodURL":"https://example.com/pods?sig=url-secret"},"kubeproxy.config.k8s.io":{"bindAddress":"0.0.0.0"}}`,
			want: map[string]interface{}{"staticPodURL": "********"},
		},
		{
			name: "url",
			raw:  `{"kubeletconfig":{"staticPodURL":"https://example.com/pods?sig=url-secret"}}`,
			want: map[string]interface{}{"staticPodURL": "********"},
		},
		{
			name: "headers",
			raw:  `{"kubeletconfig":{"staticPodURLHeader":{"X-Api-Key":["header-secret"]}}}`,
			want: map[string]interface{}{"staticPodURLHeader": map[string]interface{}{"X-Api-Key": []interface{}{"********"}}},
		},
		{
			name: "malformed headers",
			raw:  `{"kubeletconfig":{"staticPodURLHeader":"Authorization: Bearer header-secret"}}`,
			want: map[string]interface{}{"staticPodURLHeader": "********"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scrubbed := ScrubKubeletConfig([]byte(tt.raw))
			assert.NotContains(t, string(scrubbed), "secret")
			var doc struct {
				KubeletConfig map[string]interface{} `json:"kubeletconfig"`
			}
			require.NoError(t, json.Unmarshal(scrubbed, &doc))
			assert.Equal(t, tt.want, doc.KubeletConfig)
			var in, out map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(tt.raw), &in))
			require.NoError(t, json.Unmarshal(scrubbed, &out))
			for k, v := range in {
				if k != "kubeletconfig" {
					assert.JSONEq(t, string(v), string(out[k]), k)
				}
			}
			assert.Len(t, out, len(in))
		})
	}
}

// ScrubKubeletConfig returns any other document as it is.
func TestScrubKubeletConfigUnchanged(t *testing.T) {
	for _, raw := range []string{
		`{"kubeletconfig":{"staticPodPath":"/etc/kubernetes/manifests","kind":"KubeletConfiguration"}}`,
		`{"sample-key":"sample-value"}`,
		`not json`,
		``,
	} {
		assert.Equal(t, raw, string(ScrubKubeletConfig([]byte(raw))), "ScrubKubeletConfig(%q)", raw)
	}
}
