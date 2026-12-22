// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"
)

const (
	dddevDomain = "dddev.datadoghq.com"
	dddevURL    = "https://" + dddevDomain
	// dddevLogIndex keeps the logs of every staging-lite environment, by their cluster name prefix.
	dddevLogIndex = "staging-lite"
)

// setupDDDev makes the environment forward to dddev, and sets up the dddev dashboard and log index. The API
// calls run in a child process under dd-auth, which gives it a short-lived personal access token: the token
// never reaches this process.
func setupDDDev(c commonFlags) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command("dd-auth", "--domain", dddevDomain, "--", self, "dddev-setup", "--state-dir", c.stateDir)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("setting up dddev under dd-auth (sign in with `dd-auth --domain %s -- true`): %w", dddevDomain, err)
	}
	// Only once everything is in place: a marked environment forwards, and needs the key, in every command.
	if err := os.MkdirAll(c.stateDir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(c.dddevMarker(), nil, 0o600)
}

// cmdDDDevSetup runs under dd-auth, which sets DD_APP_KEY (a personal access token) and DD_SITE.
func cmdDDDevSetup(args []string) error {
	fs := newFlagSet("dddev-setup")
	stateDir := fs.String("state-dir", defaultStateDir(), "Directory of the state files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	token, site := os.Getenv("DD_APP_KEY"), os.Getenv("DD_SITE")
	if token == "" || site == "" {
		return errors.New("DD_APP_KEY and DD_SITE are unset: run it under `dd-auth --domain " + dddevDomain + "`")
	}
	api := &dddevAPI{base: "https://api." + site, token: token, client: &http.Client{Timeout: 30 * time.Second}}
	ctx := context.Background()
	if err := api.ensureDashboard(ctx, *stateDir); err != nil {
		return err
	}
	return api.ensureLogIndex(ctx)
}

type dddevAPI struct {
	base, token string
	client      *http.Client
}

// call sends body as JSON and decodes the response into out, if any. An error body never carries a secret.
func (a *dddevAPI) call(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s on %s returned %d: %.300s", method, path, dddevDomain, resp.StatusCode, raw)
	}
	if out != nil && len(raw) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// ensureDashboard creates the dashboard every staging-lite environment of this machine shares, or updates
// it in place, so that its links keep working; it recreates it when someone deleted it.
func (a *dddevAPI) ensureDashboard(ctx context.Context, stateDir string) error {
	path := filepath.Join(stateDir, "dddev-dashboard.json")
	var saved struct {
		ID string `json:"id"`
	}
	if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &saved) == nil && saved.ID != "" {
		if err := a.call(ctx, http.MethodPut, "/api/v1/dashboard/"+saved.ID, dashboardDefinition(), nil); err == nil {
			return nil
		}
	}
	var created struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if err := a.call(ctx, http.MethodPost, "/api/v1/dashboard", dashboardDefinition(), &created); err != nil {
		return err
	}
	b, err := json.Marshal(map[string]string{"id": created.ID, "url": dddevURL + created.URL})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Created the dddev dashboard %s%s\n", dddevURL, created.URL)
	return nil
}

// ensureLogIndex creates the dddev log index of the staging-lite environments, and keeps it before `main`:
// dddev's catch-all `main` index reaches its daily quota most days, and then drops what it receives until
// its reset at 14:00 UTC, while dddev stores each log in the first index whose filter matches.
func (a *dddevAPI) ensureLogIndex(ctx context.Context) error {
	var indexes struct {
		Indexes []struct {
			Name string `json:"name"`
		} `json:"indexes"`
	}
	if err := a.call(ctx, http.MethodGet, "/api/v1/logs/config/indexes", nil, &indexes); err != nil {
		return err
	}
	if !slices.ContainsFunc(indexes.Indexes, func(i struct {
		Name string `json:"name"`
	}) bool {
		return i.Name == dddevLogIndex
	}) {
		index := map[string]any{
			"name":               dddevLogIndex,
			"filter":             map[string]any{"query": "kube_cluster_name:" + clusterNamePrefix + "*"},
			"daily_limit":        20_000_000,
			"daily_limit_reset":  map[string]any{"reset_time": "14:00", "reset_utc_offset": "+00:00"},
			"num_retention_days": 15,
			"exclusion_filters":  []any{},
		}
		if err := a.call(ctx, http.MethodPost, "/api/v1/logs/config/indexes", index, nil); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Created the dddev log index %s (kube_cluster_name:%s*, 20M logs/day)\n", dddevLogIndex, clusterNamePrefix)
	}
	var order struct {
		IndexNames []string `json:"index_names"`
	}
	if err := a.call(ctx, http.MethodGet, "/api/v1/logs/config/index-order", nil, &order); err != nil {
		return err
	}
	// A just-created index can take a moment to appear in the order: place it ourselves.
	if reordered, changed := indexBeforeMain(order.IndexNames, dddevLogIndex); changed {
		if err := a.call(ctx, http.MethodPut, "/api/v1/logs/config/index-order", map[string]any{"index_names": reordered}, nil); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Moved the dddev log index %s before main\n", dddevLogIndex)
	}
	return nil
}

// indexBeforeMain returns order with index right before `main`, and whether it moved.
func indexBeforeMain(order []string, index string) ([]string, bool) {
	mainAt := slices.Index(order, "main")
	at := slices.Index(order, index)
	if mainAt < 0 || (at >= 0 && at < mainAt) {
		return order, false
	}
	moved := slices.DeleteFunc(slices.Clone(order), func(n string) bool { return n == index })
	mainAt = slices.Index(moved, "main")
	return slices.Insert(moved, mainAt, index), true
}

// dashboardDefinition is the dddev dashboard of the Agent under test in staging-lite environments.
func dashboardDefinition() map[string]any {
	agent := "$cluster,$version,kube_namespace:datadog"
	timeseries := func(title, query, display string) map[string]any {
		return map[string]any{"definition": map[string]any{
			"type": "timeseries", "title": title,
			"requests": []any{map[string]any{"q": query, "display_type": display}},
		}}
	}
	logTimeseries := func(title, query string) map[string]any {
		return map[string]any{"definition": map[string]any{
			"type": "timeseries", "title": title,
			"requests": []any{map[string]any{
				"response_format": "timeseries",
				"display_type":    "bars",
				"queries": []any{map[string]any{
					"data_source": "logs", "name": "q",
					"search":   map[string]any{"query": query},
					"indexes":  []any{"*"},
					"compute":  map[string]any{"aggregation": "count"},
					"group_by": []any{map[string]any{"facet": "status", "limit": 10, "sort": map[string]any{"aggregation": "count", "order": "desc"}}},
				}},
				"formulas": []any{map[string]any{"formula": "q"}},
			}},
		}}
	}
	return map[string]any{
		"title": "Staging lite",
		"description": "Agent under test in staging-lite environments, forwarded by their fakeintake. " +
			"Pick an environment with `cluster` and an Agent image tag with `version`; the command reports link here pre-filtered.",
		"layout_type": "ordered",
		"template_variables": []any{
			map[string]any{"name": "cluster", "prefix": "kube_cluster_name", "default": "*"},
			map[string]any{"name": "version", "prefix": "image_tag", "default": "*"},
		},
		"widgets": []any{
			timeseries("Agent containers: CPU (cores)", "sum:container.cpu.usage{"+agent+"} by {kube_container_name}/1e9", "line"),
			timeseries("Agent containers: memory", "sum:container.memory.usage{"+agent+"} by {kube_container_name}", "line"),
			timeseries("Agent container restarts", "sum:kubernetes.containers.restarts{"+agent+"} by {kube_container_name}", "bars"),
			logTimeseries("Agent logs by status", "$cluster $version kube_namespace:datadog"),
			map[string]any{"definition": map[string]any{
				"type":            "log_stream",
				"title":           "Agent errors and warnings",
				"query":           "$cluster $version kube_namespace:datadog status:(error OR warn)",
				"columns":         []any{"kube_container_name", "message"},
				"indexes":         []any{},
				"message_display": "expanded-md",
			}},
			logTimeseries("Workload logs (environment-* namespaces)", "$cluster kube_namespace:environment-*"),
		},
	}
}
