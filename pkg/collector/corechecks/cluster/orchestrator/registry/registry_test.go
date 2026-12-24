// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package registry

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
)

func TestResources(t *testing.T) {
	names := map[string]struct{}{}
	for _, r := range Resources() {
		name := r.Group + "/" + r.CollectorName()
		_, duplicate := names[name]
		assert.False(t, duplicate, "%s is listed twice", name)
		names[name] = struct{}{}

		assert.NotEmpty(t, r.Versions, name)
		if r.AddedWith != "" {
			found := slices.ContainsFunc(Resources(), func(other Resource) bool { return other.CollectorName() == r.AddedWith })
			assert.True(t, found, "%s is added with an unknown collector %s", name, r.AddedWith)
		}
		if r.DerivedFrom != nil {
			assert.NotEmpty(t, r.Kind, name)
			_, found := Lookup(r.DerivedFrom.Group, r.DerivedFrom.Resource)
			assert.True(t, found, "%s derives from an unknown resource", name)
		}
	}
}

func TestLookup(t *testing.T) {
	pods, found := Lookup("", "pods")
	require.True(t, found)
	assert.Equal(t, Watch{FieldSelector: "spec.nodeName=", WatchDeletions: true}, pods.Watch)
	assert.NotNil(t, pods.Hook.NodeName)

	helm, found := Lookup("", "helm-releases-configmaps")
	require.True(t, found)
	assert.Equal(t, "configmaps", helm.Resource)
	assert.Equal(t, Watch{LabelSelector: HelmReleaseLabelSelector}, helm.Watch)

	_, found = Lookup("apps", "pods")
	assert.False(t, found, "the group is part of the key")
}

func TestUnlisted(t *testing.T) {
	r := Unlisted("example.com", "widgets", "v1")
	assert.Equal(t, "widgets", r.CollectorName())
	assert.Equal(t, []string{"v1"}, r.Versions)
	assert.False(t, r.IsEnabled(), "an unlisted resource is collected only when the check configuration lists it")
}

// TestCustomResourcesComeWithCRDs keeps several check configurations from collecting the same custom resources.
func TestCustomResourcesComeWithCRDs(t *testing.T) {
	for _, r := range Resources() {
		builtin := r.DerivedFrom != nil || r.Group == "apiextensions.k8s.io" || r.Group == "autoscaling.k8s.io" ||
			(r.Group != DRAAPIGroup && scheme.Scheme.IsVersionRegistered(schema.GroupVersion{Group: r.Group, Version: r.Versions[0]}))
		if !builtin {
			assert.Equal(t, CRDCollector, r.AddedWith, "%s/%s must use withCRDs", r.Group, r.Resource)
		}
	}
}
