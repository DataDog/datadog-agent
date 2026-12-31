// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package hosttags provides access to host tags
package hosttags

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/config/helper"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	configUtils "github.com/DataDog/datadog-agent/pkg/config/utils"
	gpu "github.com/DataDog/datadog-agent/pkg/gpu/tags"
	"github.com/DataDog/datadog-agent/pkg/util/cache"
	"github.com/DataDog/datadog-agent/pkg/util/cloudproviders"
	"github.com/DataDog/datadog-agent/pkg/util/cloudproviders/gce"
	"github.com/DataDog/datadog-agent/pkg/util/docker"
	"github.com/DataDog/datadog-agent/pkg/util/ec2"
	ec2tags "github.com/DataDog/datadog-agent/pkg/util/ec2/tags"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/cloudprovider"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clusterinfo"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clustername"
	k8s "github.com/DataDog/datadog-agent/pkg/util/kubernetes/hostinfo"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/sort"
)

var (
	retrySleepTime              = 1 * time.Second
	getProvidersDefinitionsFunc = getProvidersDefinitions

	tagsCacheKey = cache.BuildAgentKey("host", "utils", "hostTags")
)

// Tags contains the detected host tags
type Tags struct {
	System              []string `json:"system"`
	GoogleCloudPlatform []string `json:"google cloud platform,omitempty"`
}

type providerDef struct {
	retries int
	getTags func(context.Context) ([]string, error)
}

func getProvidersDefinitions(ctx context.Context, conf model.Reader) map[string]*providerDef {
	providers := make(map[string]*providerDef)

	// We should not try to fetch host tags for a cloud we know we are not
	// running on
	// We should only attempt to resolve the cloud provider if we need to retrieve cloud provider info
	var cloudProvider string
	if conf.GetBool("collect_gce_tags") || conf.GetBool("collect_ec2_tags") || conf.GetBool("collect_ec2_instance_info") {
		cloudProvider, _ = cloudproviders.DetectCloudProvider(ctx, false)
	}
	// shouldCollect returns whether the given setting is enabled and the host is not
	// running on a cloud provider other than the one the setting targets. When the
	// setting was explicitly configured by the user but is bypassed, a warning is
	// logged to make it visible (settings enabled by default are bypassed silently).
	shouldCollect := func(setting string, provider string) bool {
		if !conf.GetBool(setting) {
			return false
		}
		if cloudProvider == "" || cloudProvider == provider {
			return true
		}
		if conf.IsConfigured(setting) {
			log.Warnf("'%s' is enabled but the host is running on %s, not %s: skipping collection", setting, cloudProvider, provider)
		}
		return false
	}

	if shouldCollect("collect_gce_tags", gce.CloudProviderName) {
		providers["gce"] = &providerDef{1, gce.GetTags}
	}

	if shouldCollect("collect_ec2_tags", ec2.CloudProviderName) {
		// WARNING: if this config is enabled on a non-ec2 host, then its
		// retries may time out, causing a 3s delay
		providers["ec2"] = &providerDef{10, ec2tags.GetTags}
	}

	if shouldCollect("collect_ec2_instance_info", ec2.CloudProviderName) {
		providers["ec2_instance_info"] = &providerDef{3, ec2tags.GetInstanceInfo}
	}

	if env.IsFeaturePresent(env.Kubernetes) {
		// Cluster Checks Runners have no reachable local Kubelet, so node-label-based
		// tags can never be retrieved and would otherwise retry (and log WARNs) forever.
		if !helper.IsCLCRunner(conf) {
			providers["kubernetes"] = &providerDef{10, k8s.NewKubeNodeTagsProvider(conf).GetTags}
		}
		providers["kubernetes_cluster_agent_tags"] = &providerDef{10, clusterinfo.GetClusterAgentStaticTags}
		// Authoritative EKS identity (cluster ARN) resolved once by the Cluster Agent. It is
		// only reachable through the DCA, so register it only when the DCA is enabled;
		// otherwise it is a provider that can never succeed. A single attempt is enough. A
		// node without local EKS evidence makes no identity call, and a final answer (a 404 for
		// not EKS, a 403 from a DCA too old to serve identity, a 503 without the retry mark)
		// is an empty success, so most Kubernetes installs see no latency or log noise.
		if conf.GetBool("cluster_agent.enabled") {
			providers["kubernetes_cluster_agent_eks_identity"] = &providerDef{1, clusterinfo.GetClusterAgentEKSIdentityHostTags}
		}
	}

	if env.IsFeaturePresent(env.Docker) {
		providers["docker"] = &providerDef{1, docker.GetTags}
	}
	return providers
}

// getInfraTags returns the host tags specific to the configured infrastructure_mode,
// or nil if the active mode does not contribute any host tags.
func getInfraTags(conf model.Reader) []string {
	mode := configUtils.ResolveInfrastructureMode(conf)
	if mode == configUtils.InfraModeEndUserDevice {
		return getEUDMTags()
	}
	if mode == configUtils.InfraModeFull {
		return nil
	}
	return []string{configUtils.InfraModeTagKey + ":" + mode}
}

// this is a "low-tech" version of tagger/utils/taglist.go but host tags are handled separately here for now
func appendAndSplitTags(target []string, tags []string, splits map[string]string) []string {
	if len(splits) == 0 {
		return append(target, tags...)
	}

	for _, tag := range tags {
		tagParts := strings.SplitN(tag, ":", 2)
		if len(tagParts) != 2 {
			target = append(target, tag)
			continue
		}
		name := tagParts[0]
		value := tagParts[1]

		sep, ok := splits[name]
		if !ok {
			target = append(target, tag)
			continue
		}

		for elt := range strings.SplitSeq(value, sep) {
			target = append(target, fmt.Sprintf("%s:%s", name, elt))
		}
	}
	return target
}

// Get the host tags, optionally looking in the cache.
//
// includeInfraMode controls whether System includes infra_mode:* tags. The
// cache always stores the full tag set; when includeInfraMode is false the
// returned System slice is a copy with infra_mode:* removed. Callers that copy
// host tags onto metrics or logs must pass false. Other tags (including EUDM
// hardware tags) are unchanged.
//
// There are two levels of caching:
// - First one controlled by `cached` boolean, used for performances (cache all tags)
// - Second one per provider, to avoid missing host tags for 30 minutes when a component fails (for instance, Cluster Agent).
// This second layer is always on.
func Get(ctx context.Context, cached bool, conf model.Reader, includeInfraMode bool) *Tags {
	if cached {
		if x, found := cache.Cache.Get(tagsCacheKey); found {
			return applyInfraModeFilter(x.(*Tags), includeInfraMode)
		}
	}

	splits := conf.GetStringMapString("tag_value_split_separator")
	appendToHostTags := func(old, new []string) []string {
		return appendAndSplitTags(old, new, splits)
	}

	configTags := configUtils.GetConfiguredTags(conf, false)
	hostTags := make([]string, 0, len(configTags))
	hostTags = appendToHostTags(hostTags, configTags)
	if conf.GetBool("private_action_runner.enabled") {
		hostTags = appendToHostTags(hostTags, []string{"private_action_runner_enabled:true"})
	}

	env := conf.GetString("env")
	if env != "" {
		hostTags = appendToHostTags(hostTags, []string{"env:" + env})
	}

	gpuTags := conf.GetBool("collect_gpu_tags")
	if gpuTags {
		hostTags = appendToHostTags(hostTags, gpu.GetTags())
	}

	hname, _ := hostname.Get(ctx)
	clusterName := clustername.GetClusterNameTagValue(ctx, hname)
	if clusterName != "" {
		clusterNameTags := []string{tags.KubeClusterName + ":" + clusterName}
		if !conf.GetBool("disable_cluster_name_tag_key") {
			clusterNameTags = append(clusterNameTags, tags.ClusterName+":"+clusterName)
			log.Info("Adding both tags cluster_name and kube_cluster_name. You can use 'disable_cluster_name_tag_key' in the Agent config to keep the kube_cluster_name tag only")
		}
		hostTags = appendToHostTags(hostTags, clusterNameTags)
	}

	if kubeDistro, err := cloudprovider.GetName(ctx); err == nil && kubeDistro != "" {
		hostTags = appendToHostTags(hostTags, []string{tags.KubeDistribution + ":" + kubeDistro})
	}

	hostTags = appendToHostTags(hostTags, getInfraTags(conf))

	gceTags := []string{}
	providers := getProvidersDefinitionsFunc(ctx, conf)
	for {
		for name, provider := range providers {
			provider.retries--
			providerCacheKey := cache.BuildAgentKey("provider-" + name)
			tags, err := provider.getTags(ctx)
			if err == nil {
				cache.Cache.Set(providerCacheKey, tags, cache.NoExpiration)

				// We store GCE tags separately
				if name == "gce" {
					gceTags = appendToHostTags(gceTags, tags)
				} else {
					hostTags = appendToHostTags(hostTags, tags)
				}

				delete(providers, name)
				log.Debugf("Host tags from %s retrieved successfully", name)
				continue
			}

			log.Debugf("No %s host tags, remaining attempts: %d, err: %v", name, provider.retries, err)
			if provider.retries <= 0 {
				log.Infof("Unable to get host tags from source: %s - using cached host tags", name)
				if cachedTags, found := cache.Cache.Get(providerCacheKey); found {
					// We store GCE tags separately
					if name == "gce" {
						gceTags = appendToHostTags(gceTags, cachedTags.([]string))
					} else {
						hostTags = appendToHostTags(hostTags, cachedTags.([]string))
					}
				}

				delete(providers, name)
			}
		}

		if len(providers) == 0 {
			break
		}

		time.Sleep(retrySleepTime)
	}

	t := &Tags{
		System:              sort.UniqInPlace(hostTags),
		GoogleCloudPlatform: gceTags,
	}

	cache.Cache.Set(tagsCacheKey, t, cache.NoExpiration)
	return applyInfraModeFilter(t, includeInfraMode)
}

// GetCached returns the host tags stored by the last Get, or false if Get has not run. It never collects tags.
func GetCached(includeInfraMode bool) (*Tags, bool) {
	x, found := cache.Cache.Get(tagsCacheKey)
	if !found {
		return nil, false
	}
	return applyInfraModeFilter(x.(*Tags), includeInfraMode), true
}

// applyInfraModeFilter returns tags unchanged when includeInfraMode is true.
// Otherwise it returns a shallow copy whose System list omits infra_mode:*.
func applyInfraModeFilter(tags *Tags, includeInfraMode bool) *Tags {
	if includeInfraMode {
		return tags
	}
	return &Tags{
		System:              configUtils.WithoutInfraModeTags(tags.System),
		GoogleCloudPlatform: tags.GoogleCloudPlatform,
	}
}
