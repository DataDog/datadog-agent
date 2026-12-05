// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package utils

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGetContainerFilterTags(t *testing.T) {
	tests := []struct {
		name          string
		tags          []string
		wantName      string
		wantImage     string
		wantNamespace string
	}{
		{
			name:          "container_name present",
			tags:          []string{"container_name:api-server", "kube_container_name:other", "image_name:app", "kube_namespace:default"},
			wantName:      "api-server",
			wantImage:     "app",
			wantNamespace: "default",
		},
		{
			// orchestrator cardinality tags, as resolved by the CWS tags resolver
			name:          "falls back to kube_container_name",
			tags:          []string{"kube_container_name:api-server", "image_name:app", "kube_namespace:default"},
			wantName:      "api-server",
			wantImage:     "app",
			wantNamespace: "default",
		},
		{
			name: "no container tags",
			tags: []string{"host:foo"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, image, namespace := GetContainerFilterTags(tt.tags)
			assert.Equal(t, tt.wantName, name)
			assert.Equal(t, tt.wantImage, image)
			assert.Equal(t, tt.wantNamespace, namespace)
		})
	}
}
