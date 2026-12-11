// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

// ModuleIsLoaded queries the live module registry exposed by system-probe's
// stats endpoint. It does not wait for startup or infer status from configured
// modules. The caller should bound the request with a context deadline.
func ModuleIsLoaded(ctx context.Context, client *http.Client, module types.ModuleName) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, DebugURL("stats"), nil)
	if err != nil {
		return false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, &StatusCodeError{URL: req.URL.String(), StatusCode: resp.StatusCode}
	}
	var stats struct {
		LoadedModules []types.ModuleName `json:"loaded_modules"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		return false, err
	}
	if stats.LoadedModules == nil {
		// Older system-probe versions do not expose the live registry. A
		// per-module stats entry cannot substitute: it may describe a failure.
		return false, errors.New("system-probe stats do not include loaded_modules")
	}
	return slices.Contains(stats.LoadedModules, module), nil
}
