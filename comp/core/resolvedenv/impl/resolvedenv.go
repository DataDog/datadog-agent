// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package resolvedenvimpl implements the resolvedenv component.
package resolvedenvimpl

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	resolvedenv "github.com/DataDog/datadog-agent/comp/core/resolvedenv/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	"github.com/DataDog/datadog-agent/pkg/util/fargate"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/installinfo"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clusterid"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clustername"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	tagutil "github.com/DataDog/datadog-agent/pkg/util/tags"
	"github.com/DataDog/datadog-agent/pkg/version"

	"google.golang.org/protobuf/proto"
)

// Requires defines the dependencies of the resolvedenv component.
type Requires struct {
	Lc       compdef.Lifecycle
	Config   config.Component
	Hostname hostnameinterface.Component
}

// Provides defines the output of the resolvedenv component.
type Provides struct {
	Comp resolvedenv.Component
}

// resolvers holds the functions that resolve each value. Tests replace them.
type resolvers struct {
	detectedFeatures  func() env.FeatureMap
	isSidecar         func() bool
	clusterName       func(ctx context.Context, hostname string) string
	clusterID         func() (string, error)
	cachedClusterID   func() (string, bool)
	agentVersion      func() string
	agentFlavor       func() string
	staticTags        func(ctx context.Context) []string
	configuredInstall func() *pb.InstallInfo
	installSignature  func() (installinfo.InstallSignature, error)
}

func defaultResolvers(cfg config.Component) resolvers {
	return resolvers{
		detectedFeatures: env.GetDetectedFeatures,
		isSidecar:        fargate.IsSidecar,
		clusterName:      clustername.GetClusterNameTagValue,
		clusterID:        clustername.GetClusterID,
		cachedClusterID:  clusterid.Cached,
		agentVersion:     func() string { return version.AgentVersion },
		agentFlavor:      flavor.GetFlavor,
		staticTags: func(ctx context.Context) []string {
			return tagutil.GetStaticTagsSlice(ctx, cfg)
		},
		configuredInstall: func() *pb.InstallInfo {
			return configuredInstall(cfg)
		},
		installSignature: func() (installinfo.InstallSignature, error) {
			return installinfo.ReadOrCreateInstallSignature(configDir(cfg), installType())
		},
	}
}

// configDir returns the directory of the Agent configuration file, or an empty string when the Agent didn't load a
// configuration file.
func configDir(cfg config.Component) string {
	if cfg.ConfigFileUsed() == "" {
		return ""
	}
	return filepath.Dir(cfg.ConfigFileUsed())
}

// configuredInstall returns the install signature set in the configuration, or nil when none is set. The
// Kubernetes deployments set it through the DD_INSTRUMENTATION_INSTALL_* environment variables. It contains only the
// values that are set, as in the trace-agent.
func configuredInstall(cfg config.Component) *pb.InstallInfo {
	var info *pb.InstallInfo
	if cfg.IsConfigured("apm_config.install_id") {
		info = &pb.InstallInfo{}
		info.InstallId = proto.String(cfg.GetString("apm_config.install_id"))
	}
	if cfg.IsConfigured("apm_config.install_time") {
		if info == nil {
			info = &pb.InstallInfo{}
		}
		info.InstallTime = proto.Int64(cfg.GetInt64("apm_config.install_time"))
	}
	if cfg.IsConfigured("apm_config.install_type") {
		if info == nil {
			info = &pb.InstallInfo{}
		}
		info.InstallType = proto.String(cfg.GetString("apm_config.install_type"))
	}
	return info
}

// installType returns the install type of a new install signature. It uses the same rules as the trace-agent, which
// also creates the install signature file.
func installType() string {
	if env.IsContainerized() {
		if os.Getenv("DD_APM_ENABLED") != "" {
			return "docker_single_step"
		}
		return "docker_manual"
	}
	return "manual"
}

type resolvedEnv struct {
	hostname  hostnameinterface.Component
	resolvers resolvers

	// The static tags are resolved once, when the Agent starts, as DogStatsD and the tagger resolve the static tags
	// that they attach. staticTagsReady is closed when staticTags is set.
	staticTagsOnce  sync.Once
	staticTagsReady chan struct{}
	staticTags      []string

	// The install signature is cached after it is read or created. A failure is retried on the next request.
	installMu  sync.Mutex
	installSig *installinfo.InstallSignature
}

// NewComponent creates a new resolvedenv component.
func NewComponent(reqs Requires) Provides {
	r := newResolvedEnv(reqs.Hostname, defaultResolvers(reqs.Config))
	reqs.Lc.Append(compdef.Hook{
		OnStart: func(_ context.Context) error {
			r.startStaticTags()
			return nil
		},
	})
	return Provides{Comp: r}
}

func newResolvedEnv(hostname hostnameinterface.Component, r resolvers) *resolvedEnv {
	return &resolvedEnv{hostname: hostname, resolvers: r, staticTagsReady: make(chan struct{})}
}

// startStaticTags starts to resolve the static tags in the background, if it hasn't started yet. Resolving them can
// take several seconds, because it can query the Cluster Agent with retries.
func (r *resolvedEnv) startStaticTags() {
	r.staticTagsOnce.Do(func() {
		go func() {
			r.staticTags = slices.Clone(r.resolvers.staticTags(context.Background()))
			close(r.staticTagsReady)
		}()
	})
}

// Get implements resolvedenv.Component.
func (r *resolvedEnv) Get(ctx context.Context) (*pb.ResolvedEnvironment, error) {
	staticTags, err := r.getStaticTags(ctx)
	if err != nil {
		return nil, err
	}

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
		Install:    r.install(),
		StaticTags: staticTags,
	}, nil
}

// getStaticTags returns the static tags of the Agent. It waits until they are resolved, or until ctx is done.
//
// Like the static tags that DogStatsD and the tagger attach, they are never resolved again, even when the Cluster
// Agent wasn't ready when the Agent started. This keeps them the same as the tags that the Agent attaches.
func (r *resolvedEnv) getStaticTags(ctx context.Context) ([]string, error) {
	r.startStaticTags()
	select {
	case <-r.staticTagsReady:
		return slices.Clone(r.staticTags), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// install returns the install signature of the Agent, or nil when the Agent can't read or create it. As in the
// trace-agent, an install signature set in the configuration takes precedence over the install signature file, and
// the Agent then doesn't read or create the file.
func (r *resolvedEnv) install() *pb.InstallInfo {
	if info := r.resolvers.configuredInstall(); info != nil {
		return info
	}

	r.installMu.Lock()
	defer r.installMu.Unlock()

	if r.installSig == nil {
		sig, err := r.resolvers.installSignature()
		if err != nil {
			log.Debugf("Unable to read or create the install signature for the resolved environment: %v", err)
			return nil
		}
		r.installSig = &sig
	}

	installTime := r.installSig.InstallTime
	return &pb.InstallInfo{
		InstallId:   nonEmpty(r.installSig.InstallID),
		InstallType: nonEmpty(r.installSig.InstallType),
		InstallTime: &installTime,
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
