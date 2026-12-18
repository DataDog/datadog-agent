// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin || windows

package modules

import (
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/pkg/inventory/software"

	"github.com/DataDog/datadog-agent/pkg/system-probe/api/module"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/system-probe/utils"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const additionalPathsConfigKey = "software_inventory.additional_paths"

// getSoftwareInventoryWithOptions invokes software inventory collection.
// Overridden only in tests.
var getSoftwareInventoryWithOptions = software.GetSoftwareInventoryWithOptions

func init() { registerModule(SoftwareInventory) }

// SoftwareInventory Factory
var SoftwareInventory = &module.Factory{
	Name: sysconfigtypes.SoftwareInventoryModule,
	Fn: func(_ *sysconfigtypes.Config, deps module.FactoryDependencies) (module.Module, error) {
		return &softwareInventoryModule{
			coreConfig: deps.CoreConfig,
		}, nil
	},
}

var _ module.Module = &softwareInventoryModule{}

type softwareInventoryModule struct {
	coreConfig config.Component
}

func (sim *softwareInventoryModule) Register(httpMux *module.Router) error {
	httpMux.HandleFunc("/check", utils.WithConcurrencyLimit(1, func(w http.ResponseWriter, req *http.Request) {
		log.Infof("Got check request in software inventory")
		opts, cfgWarnings := sim.collectionOptions()
		for _, warning := range cfgWarnings {
			_ = log.Warnf("warning: %s", warning)
		}
		inventory, warnings, err := getSoftwareInventoryWithOptions(opts)
		if err != nil {
			log.Errorf("Error getting software inventory: %v", err)
			w.WriteHeader(500)
			return
		}
		for _, warning := range warnings {
			_ = log.Warnf("warning: %s", warning)
		}
		wireEntries := make([]software.SoftwareInventoryWireEntry, len(inventory))
		for i, entry := range inventory {
			wireEntries[i] = software.EntryToWire(entry)
		}
		utils.WriteAsJSON(req, w, wireEntries, utils.CompactOutput)
	}))

	return nil
}

func (sim *softwareInventoryModule) collectionOptions() (software.Options, []string) {
	if sim.coreConfig == nil {
		return software.Options{}, nil
	}
	paths, warnings := parseAdditionalPaths(sim.coreConfig.Get(additionalPathsConfigKey))
	return software.Options{AdditionalPaths: paths}, warnings
}

func (sim *softwareInventoryModule) GetStats() map[string]interface{} {
	return map[string]interface{}{}
}

func (sim *softwareInventoryModule) Close() {}

// parseAdditionalPaths validates the raw software_inventory.additional_paths value
// read from core configuration. Invalid entries are dropped with a warning naming
// their position and reason; valid entries are kept. If the value itself is not a
// list, the entire setting is ignored with one warning.
func parseAdditionalPaths(raw any) ([]software.PathSpec, []string) {
	if raw == nil {
		return nil, nil
	}

	rv := reflect.ValueOf(raw)
	if (rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array) || rv.Type().Elem().Kind() == reflect.Uint8 {
		return nil, []string{fmt.Sprintf("%s: expected a list, got %T; ignoring", additionalPathsConfigKey, raw)}
	}

	n := rv.Len()
	if n == 0 {
		return nil, nil
	}

	var specs []software.PathSpec
	var warnings []string

	for i := 0; i < n; i++ {
		spec, warn := parseAdditionalPathItem(i, rv.Index(i).Interface())
		if warn != "" {
			warnings = append(warnings, warn)
			continue
		}
		specs = append(specs, spec)
	}

	return specs, warnings
}

func parseAdditionalPathItem(index int, raw any) (software.PathSpec, string) {
	prefix := fmt.Sprintf("%s[%d]", additionalPathsConfigKey, index)

	obj, errMsg := toStringKeyMap(raw)
	if errMsg != "" {
		return software.PathSpec{}, fmt.Sprintf("%s: %s", prefix, errMsg)
	}

	var unknownKeys []string
	for k := range obj {
		if k != "path" && k != "max_depth" {
			unknownKeys = append(unknownKeys, k)
		}
	}
	if len(unknownKeys) > 0 {
		sort.Strings(unknownKeys)
		return software.PathSpec{}, fmt.Sprintf("%s: unknown key %q", prefix, unknownKeys[0])
	}

	rawPath, hasPath := obj["path"]
	if !hasPath {
		return software.PathSpec{}, prefix + ": missing required key \"path\""
	}
	pathStr, ok := rawPath.(string)
	if !ok {
		return software.PathSpec{}, fmt.Sprintf("%s: \"path\" must be a string, got %T", prefix, rawPath)
	}
	if pathStr == "" {
		return software.PathSpec{}, prefix + ": \"path\" must not be empty"
	}
	if !filepath.IsAbs(pathStr) {
		return software.PathSpec{}, fmt.Sprintf("%s: \"path\" %q must be an absolute path", prefix, pathStr)
	}
	if !isValidGlobPattern(pathStr) {
		return software.PathSpec{}, fmt.Sprintf("%s: \"path\" %q has malformed glob pattern", prefix, pathStr)
	}

	maxDepth := software.DefaultAdditionalPathMaxDepth
	if rawDepth, hasDepth := obj["max_depth"]; hasDepth {
		depth, depthErr := parseMaxDepth(rawDepth)
		if depthErr != "" {
			return software.PathSpec{}, fmt.Sprintf("%s: %s", prefix, depthErr)
		}
		maxDepth = depth
	}

	return software.PathSpec{
		Path:     pathStr,
		MaxDepth: maxDepth,
	}, ""
}

func toStringKeyMap(raw any) (map[string]any, string) {
	switch m := raw.(type) {
	case map[string]any:
		if m == nil {
			return nil, "expected an object, got <nil>"
		}
		return m, ""
	case map[any]any:
		if m == nil {
			return nil, "expected an object, got <nil>"
		}
		out := make(map[string]any, len(m))
		for k, v := range m {
			ks, ok := k.(string)
			if !ok {
				return nil, fmt.Sprintf("non-string key %v (%T)", k, k)
			}
			out[ks] = v
		}
		return out, ""
	default:
		return nil, fmt.Sprintf("expected an object, got %T", raw)
	}
}

func parseMaxDepth(raw any) (int, string) {
	switch v := raw.(type) {
	case int:
		return checkMaxDepthRange(int64(v))
	case int8:
		return checkMaxDepthRange(int64(v))
	case int16:
		return checkMaxDepthRange(int64(v))
	case int32:
		return checkMaxDepthRange(int64(v))
	case int64:
		return checkMaxDepthRange(v)
	case uint:
		return checkMaxDepthUintRange(uint64(v))
	case uint8:
		return checkMaxDepthUintRange(uint64(v))
	case uint16:
		return checkMaxDepthUintRange(uint64(v))
	case uint32:
		return checkMaxDepthUintRange(uint64(v))
	case uint64:
		return checkMaxDepthUintRange(v)
	case float64:
		return checkMaxDepthFloatRange(v)
	case float32:
		return checkMaxDepthFloatRange(float64(v))
	default:
		return 0, fmt.Sprintf("\"max_depth\" must be an integer, got %T", raw)
	}
}

func checkMaxDepthRange(v int64) (int, string) {
	if v < software.MinAdditionalPathMaxDepth || v > software.MaxAdditionalPathMaxDepth {
		return 0, fmt.Sprintf("\"max_depth\" %d must be between %d and %d", v, software.MinAdditionalPathMaxDepth, software.MaxAdditionalPathMaxDepth)
	}
	return int(v), ""
}

func checkMaxDepthUintRange(v uint64) (int, string) {
	if v < software.MinAdditionalPathMaxDepth || v > software.MaxAdditionalPathMaxDepth {
		return 0, fmt.Sprintf("\"max_depth\" %d must be between %d and %d", v, software.MinAdditionalPathMaxDepth, software.MaxAdditionalPathMaxDepth)
	}
	return int(v), ""
}

func checkMaxDepthFloatRange(v float64) (int, string) {
	if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
		return 0, fmt.Sprintf("\"max_depth\" %v must be an integer", v)
	}
	if v < float64(software.MinAdditionalPathMaxDepth) || v > float64(software.MaxAdditionalPathMaxDepth) {
		return 0, fmt.Sprintf("\"max_depth\" %.0f must be between %d and %d", v, software.MinAdditionalPathMaxDepth, software.MaxAdditionalPathMaxDepth)
	}
	return int(v), ""
}

func isValidGlobPattern(pattern string) bool {
	if _, err := filepath.Match(pattern, ""); err != nil {
		return false
	}
	for _, seg := range splitPathSegments(pattern) {
		if _, err := filepath.Match(seg, ""); err != nil {
			return false
		}
	}
	return true
}

func splitPathSegments(path string) []string {
	if filepath.Separator == '/' {
		return strings.Split(path, "/")
	}
	return strings.FieldsFunc(path, func(r rune) bool {
		return r == filepath.Separator || r == '/'
	})
}
