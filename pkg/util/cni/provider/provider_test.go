// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package provider

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPolicyRef(t *testing.T) {
	assert.Equal(t, "CiliumNetworkPolicy/demo/deny", Policy{Kind: "CiliumNetworkPolicy", Namespace: "demo", Name: "deny"}.Ref())
	assert.Equal(t, "CiliumClusterwideNetworkPolicy/deny-all", Policy{Kind: "CiliumClusterwideNetworkPolicy", Name: "deny-all"}.Ref(),
		"a cluster-wide policy has no namespace")
	assert.Empty(t, Policy{Kind: "CiliumNetworkPolicy", Namespace: "demo"}.Ref(), "a policy without a name identifies nothing")
}

func TestDropLocal(t *testing.T) {
	d := Drop{Source: Endpoint{PodName: "a"}, Destination: Endpoint{PodName: "b"}}

	d.Direction = DirectionEgress
	assert.Equal(t, "a", d.Local().PodName, "an egress drop is attributed to its source")

	d.Direction = DirectionIngress
	assert.Equal(t, "b", d.Local().PodName, "an ingress drop is attributed to its destination")
}

func TestEndpointIsPod(t *testing.T) {
	assert.True(t, Endpoint{Namespace: "demo", PodName: "a"}.IsPod())
	assert.False(t, Endpoint{PodName: "a"}.IsPod())
	assert.False(t, Endpoint{Entity: "world"}.IsPod())
}

func TestRegistry(t *testing.T) {
	registryMu.Lock()
	saved := registry
	registry = map[string]Factory{}
	registryMu.Unlock()
	t.Cleanup(func() {
		registryMu.Lock()
		registry = saved
		registryMu.Unlock()
	})

	Register(Factory{Name: "zeta", DisplayName: "Zeta"})
	Register(Factory{Name: "alpha", DisplayName: "Alpha"})
	Register(Factory{Name: "alpha", DisplayName: "Alpha 2"})

	factories := Factories()
	names := make([]string, 0, len(factories))
	for _, f := range factories {
		names = append(names, f.DisplayName)
	}
	assert.Equal(t, []string{"Alpha 2", "Zeta"}, names, "sorted by name, the last registration of a name wins")
}
