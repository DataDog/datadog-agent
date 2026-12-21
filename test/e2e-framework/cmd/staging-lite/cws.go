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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	// cwsPoliciesConfigMap holds the --cws-policy files, in the Agent's namespace.
	cwsPoliciesConfigMap = "staging-lite-cws-policies"
	// cwsPoliciesDir is where system-probe loads its policies from, the default one of the image included.
	cwsPoliciesDir = "/etc/datadog-agent/runtime-security.d"
)

// readCWSPolicies reads the --cws-policy files, keyed by their file name.
func readCWSPolicies(paths []string) (map[string][]byte, error) {
	policies := map[string][]byte{}
	for _, path := range paths {
		name := filepath.Base(path)
		if !strings.HasSuffix(name, ".policy") {
			return nil, fmt.Errorf("--cws-policy %s: system-probe only loads files named *.policy", path)
		}
		if name == "default.policy" {
			return nil, fmt.Errorf("--cws-policy %s: default.policy would hide the default policy of the image", path)
		}
		if _, ok := policies[name]; ok {
			return nil, fmt.Errorf("--cws-policy: two files named %s", name)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		policies[name] = b
	}
	return policies, nil
}

// cwsValues are the Helm values that enable Workload Protection (CWS) on kind, as the CWS kind e2e suite
// does (test/new-e2e/tests/cws/kind_test.go): system-probe reads the processes of the VM, and not the kind
// node's, from the /proc the node mounts at /host/proc.
//
// Each policy is mounted on its own into the policies directory, next to the default policy of the image,
// which mounting the whole ConfigMap there would hide. A mounted file doesn't follow a change of its
// ConfigMap: the annotation restarts the Agent pods when the policies change.
func cwsValues(policies map[string][]byte) map[string]any {
	volumes := []any{
		map[string]any{"name": "host-root-proc", "hostPath": map[string]any{"path": "/host/proc"}},
	}
	mounts := []any{
		map[string]any{"name": "host-root-proc", "mountPath": "/host/root/proc", "readOnly": true},
	}
	agents := map[string]any{
		"containers": map[string]any{"systemProbe": map[string]any{"env": []any{
			map[string]any{"name": "HOST_PROC", "value": "/host/root/proc"},
		}}},
	}
	if len(policies) > 0 {
		volumes = append(volumes, map[string]any{"name": "cws-policies", "configMap": map[string]any{"name": cwsPoliciesConfigMap}})
		for _, name := range sortedKeys(policies) {
			mounts = append(mounts, map[string]any{
				"name": "cws-policies", "mountPath": cwsPoliciesDir + "/" + name, "subPath": name, "readOnly": true,
			})
		}
		agents["podAnnotations"] = map[string]any{"staging-lite/cws-policies": policiesHash(policies)}
	}
	agents["volumes"] = volumes
	agents["volumeMounts"] = mounts
	return map[string]any{
		"datadog": map[string]any{"securityAgent": map[string]any{"runtime": map[string]any{"enabled": true}}},
		"agents":  agents,
	}
}

// applyCWSPolicies creates or updates the ConfigMap of the --cws-policy files.
func applyCWSPolicies(ctx context.Context, env *sandboxEnv, policies map[string][]byte) error {
	if len(policies) == 0 {
		return nil
	}
	data := map[string]string{}
	for name, b := range policies {
		data[name] = string(b)
	}
	cm, err := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": cwsPoliciesConfigMap},
		"data":     data,
	})
	if err != nil {
		return err
	}
	// Before the first deploy, the Agent's namespace doesn't exist yet: Helm creates it later.
	if err := ensureNamespace(env, agentNamespace); err != nil {
		return fmt.Errorf("CWS policies: %w", err)
	}
	if _, err := applyManifests(ctx, env, agentNamespace, string(cm)); err != nil {
		return fmt.Errorf("CWS policies: %w", err)
	}
	return nil
}

func checkCWSInstaller(d deployFlags) error {
	if (d.cws || len(d.cwsPolicies) > 0) && d.installer != installerHelm {
		return errors.New("--cws and --cws-policy need --installer helm")
	}
	return nil
}

func policiesHash(policies map[string][]byte) string {
	h := sha256.New()
	for _, name := range sortedKeys(policies) {
		fmt.Fprintf(h, "%s\x00%d\x00", name, len(policies[name]))
		h.Write(policies[name])
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
