// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/infra"
)

// dddevLinks returns links to what the run sent to dddev, filtered on the environment's cluster,
// the Agent image tag under test and the run's time window, or nil when the environment doesn't
// forward to dddev (`dda inv staging-lite.up --dddev` sets the variables).
func dddevLinks(sandbox, imageTag string, from, to time.Time) map[string]string {
	base := os.Getenv("STAGING_LITE_DDDEV_URL")
	if base == "" {
		return nil
	}
	cluster := agentClusterName(infra.StackName(sandbox))
	// Forwarding adds a little delay, and a window ending a few minutes later still shows it all.
	window := func(v url.Values) url.Values {
		v.Set("from_ts", strconv.FormatInt(from.Add(-time.Minute).UnixMilli(), 10))
		v.Set("to_ts", strconv.FormatInt(to.Add(5*time.Minute).UnixMilli(), 10))
		v.Set("live", "false")
		return v
	}
	logs := func(query string) string {
		return base + "/logs?" + window(url.Values{"query": {query}}).Encode()
	}
	links := map[string]string{
		"agent_logs":    logs("kube_cluster_name:" + cluster + " kube_namespace:datadog image_tag:" + imageTag),
		"agent_errors":  logs("kube_cluster_name:" + cluster + " kube_namespace:datadog image_tag:" + imageTag + " status:(error OR warn)"),
		"workload_logs": logs("kube_cluster_name:" + cluster + " kube_namespace:environment-*"),
	}
	for k, v := range kubernetesLinks(base, cluster) {
		links[k] = v
	}
	if dashboard := os.Getenv("STAGING_LITE_DDDEV_DASHBOARD"); dashboard != "" {
		links["dashboard"] = base + "/dashboard/" + dashboard + "?" + window(url.Values{
			"tpl_var_cluster[0]": {cluster},
			"tpl_var_version[0]": {imageTag},
		}).Encode()
	}
	return links
}

const dddevOrchestratorSecret = "staging-lite-dddev"

// agentClusterName is the cluster name the environment's Agent reports, which tags everything it sends
// with kube_cluster_name. It derives from the full stack name, which carries the owner, so that two
// people's environments of the same name don't mix their data in dddev. Its prefix routes the staging-lite environments' logs to their own dddev log index, whose
// filter `dda inv staging-lite.up --dddev` sets up (tasks/libs/staging_lite_dddev.py).
func agentClusterName(sandbox string) string {
	// Lowercase letters, digits, '-' and '.' only, as the Agent requires.
	name := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '.':
			return r
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		default:
			return '-'
		}
	}, "staging-lite-"+sandbox)
	// The Agent rejects names over 40 characters. A hash of the full name keeps two long names
	// with the same prefix from sharing a cluster name, and their dddev data.
	if len(name) > 40 {
		sum := sha256.Sum256([]byte(name))
		name = strings.TrimRight(name[:31], "-.") + "-" + hex.EncodeToString(sum[:])[:8]
	}
	return strings.TrimRight(name, "-.")
}

// dddevOrchestratorValues makes the Agent and the Cluster Agent also send their Kubernetes
// resources to dddev, for its Kubernetes app. fakeintake forwards every other payload, but sends
// them all to app.datadoghq.com, which doesn't serve the orchestrator routes (/api/v2/orch: 404).
// The key goes through a Secret so that it stays out of the pod spec.
func dddevOrchestratorValues(env *sandboxEnv) (map[string]any, error) {
	if os.Getenv("STAGING_LITE_DDDEV_URL") == "" {
		return nil, nil
	}
	apiKey, err := runner.GetProfile().SecretStore().Get(parameters.APIKey)
	if err != nil {
		return nil, fmt.Errorf("resolving the dddev API key: %w", err)
	}
	endpoints, err := json.Marshal(map[string][]string{"https://orchestrator.datadoghq.com": {apiKey}})
	if err != nil {
		return nil, err
	}
	if err := ensureNamespace(env, agentNamespace); err != nil {
		return nil, err
	}
	secrets := env.KubernetesCluster.Client().CoreV1().Secrets(agentNamespace)
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: dddevOrchestratorSecret},
		StringData: map[string]string{"DD_ORCHESTRATOR_EXPLORER_ORCHESTRATOR_ADDITIONAL_ENDPOINTS": string(endpoints)},
	}
	ctx := context.Background()
	if _, err := secrets.Update(ctx, secret, metav1.UpdateOptions{}); apierrors.IsNotFound(err) {
		_, err = secrets.Create(ctx, secret, metav1.CreateOptions{})
		if err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	envFrom := []any{map[string]any{"secretRef": map[string]any{"name": dddevOrchestratorSecret}}}
	return map[string]any{
		"datadog":      map[string]any{"envFrom": envFrom},
		"clusterAgent": map[string]any{"envFrom": envFrom},
	}, nil
}

// kubernetesLinks points at dddev's Kubernetes app, filtered on the environment's cluster. It shows
// the current state of the resources, so it takes no time window.
func kubernetesLinks(base, cluster string) map[string]string {
	explorer := func(resource, query string) string {
		return base + "/orchestration/explorer/" + resource + "?" + url.Values{"query": {query}}.Encode()
	}
	scope := "kube_cluster_name:" + cluster
	return map[string]string{
		"k8s_cluster":         explorer("cluster", scope),
		"k8s_nodes":           explorer("node", scope),
		"k8s_agent_pods":      explorer("pod", scope+" kube_namespace:datadog"),
		"k8s_workload_pods":   explorer("pod", scope+" kube_namespace:environment-*"),
		"k8s_deployments":     explorer("deployment", scope),
		"k8s_agent_daemonset": explorer("daemonset", scope+" kube_namespace:datadog"),
	}
}
