// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package resolvedenvimpl implements the resolvedenv component.
package resolvedenvimpl

import (
	"context"
	"slices"

	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	resolvedenv "github.com/DataDog/datadog-agent/comp/core/resolvedenv/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	"github.com/DataDog/datadog-agent/pkg/util/fargate"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clusterid"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clustername"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// Requires defines the dependencies of the resolvedenv component.
type Requires struct {
	Hostname hostnameinterface.Component
}

// Provides defines the output of the resolvedenv component.
type Provides struct {
	Comp resolvedenv.Component
}

// resolvers holds the functions that resolve each value. Tests replace them.
type resolvers struct {
	detectedFeatures func() env.FeatureMap
	isSidecar        func() bool
	clusterName      func(ctx context.Context, hostname string) string
	clusterID        func() (string, error)
	cachedClusterID  func() (string, bool)
	agentVersion     func() string
	agentFlavor      func() string
}

func defaultResolvers() resolvers {
	return resolvers{
		detectedFeatures: env.GetDetectedFeatures,
		isSidecar:        fargate.IsSidecar,
		clusterName:      clustername.GetClusterNameTagValue,
		clusterID:        clustername.GetClusterID,
		cachedClusterID:  clusterid.Cached,
		agentVersion:     func() string { return version.AgentVersion },
		agentFlavor:      flavor.GetFlavor,
	}
}

type resolvedEnv struct {
	hostname  hostnameinterface.Component
	resolvers resolvers
}

// NewComponent creates a new resolvedenv component.
func NewComponent(reqs Requires) Provides {
	return Provides{Comp: newResolvedEnv(reqs.Hostname, defaultResolvers())}
}

func newResolvedEnv(hostname hostnameinterface.Component, r resolvers) *resolvedEnv {
	return &resolvedEnv{hostname: hostname, resolvers: r}
}

// Get implements resolvedenv.Component.
func (r *resolvedEnv) Get(ctx context.Context) *pb.ResolvedEnvironment {
	features := r.resolvers.detectedFeatures()
	isSidecar := r.resolvers.isSidecar()

	host := r.host(ctx)

	var kubernetes *pb.KubernetesEnvironment
	if _, ok := features[env.Kubernetes]; ok {
		kubernetes = r.kubernetes(ctx, host.GetHostname(), isSidecar)
	}

	return &pb.ResolvedEnvironment{
		Host:       host,
		Kubernetes: kubernetes,
		Deployment: &pb.DeploymentEnvironment{
			DetectedFeatures: featureNames(features),
			IsSidecar:        &isSidecar,
		},
		Agent: &pb.AgentIdentity{
			Version: nonEmpty(r.resolvers.agentVersion()),
			Flavor:  nonEmpty(r.resolvers.agentFlavor()),
		},
	}
}

// host returns the hostname and its provider. The hostname is present and empty on sidecars, which don't report a
// hostname.
func (r *resolvedEnv) host(ctx context.Context) *pb.HostEnvironment {
	data, err := r.hostname.GetWithProvider(ctx)
	if err != nil {
		log.Debugf("Unable to resolve the hostname for the resolved environment: %v", err)
		return &pb.HostEnvironment{}
	}
	return &pb.HostEnvironment{
		Hostname:         &data.Hostname,
		HostnameProvider: nonEmpty(data.Provider),
	}
}

// kubernetes returns the cluster name and the cluster ID. It leaves a value unset when the Agent didn't resolve it.
func (r *resolvedEnv) kubernetes(ctx context.Context, hostname string, isSidecar bool) *pb.KubernetesEnvironment {
	k := &pb.KubernetesEnvironment{
		ClusterName: nonEmpty(r.resolvers.clusterName(ctx, hostname)),
	}

	// The cluster ID resolver caches only a successful lookup, so call it on each request: a later request can then
	// return a cluster ID that wasn't available before. On sidecars, read only the cache, so that a request never
	// queries the Cluster Agent.
	if isSidecar {
		if id, ok := r.resolvers.cachedClusterID(); ok {
			k.ClusterId = nonEmpty(id)
		}
	} else if id, err := r.resolvers.clusterID(); err == nil {
		k.ClusterId = nonEmpty(id)
	} else {
		log.Debugf("Unable to resolve the cluster ID for the resolved environment: %v", err)
	}

	return k
}

func featureNames(features env.FeatureMap) []string {
	names := make([]string, 0, len(features))
	for f := range features {
		names = append(names, string(f))
	}
	slices.Sort(names)
	return names
}

// nonEmpty returns a pointer to s, or nil when s is empty.
func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
