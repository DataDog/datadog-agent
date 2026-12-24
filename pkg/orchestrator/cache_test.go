// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package orchestrator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/types"
)

// TestManifestSent checks that only recorded versions count as sent, and that the entries are per resource, because the
// cluster and the kube-system namespace share a UID.
func TestManifestSent(t *testing.T) {
	KubernetesResourceCache.Flush()
	uid := types.UID("kube-system-uid")

	got := []bool{IsManifestSent("namespaces", uid, "1")}
	SetManifestSent("namespaces", uid, "1")
	got = append(got,
		IsManifestSent("namespaces", uid, "1"),
		IsManifestSent("clusters.virtual.datadoghq.com", uid, "1"),
		IsManifestSent("namespaces", uid, "2"),
	)
	assert.Equal(t, []bool{false, true, false, false}, got)
}

func TestSkipKubernetesResource(t *testing.T) {
	KubernetesResourceCache.Flush()
	uid := types.UID("123-456-789")

	got := []bool{
		SkipKubernetesResource(uid, "123", ECSTask),
		SkipKubernetesResource(uid, "123", ECSTask),
		SkipKubernetesResource(uid, "321", ECSTask),
	}
	assert.Equal(t, []bool{false, true, false}, got)
}
