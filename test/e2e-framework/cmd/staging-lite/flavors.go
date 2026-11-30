// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// flavor is a named environment shape. Scenarios declare the one they need, so that "reproduced on
// big-cpu" means the same machine for everyone, and the settings that must change together do.
type flavor struct {
	description  string
	instanceType string
	// autoDown destroys the environment at the end of a `repro`, unless --keep: for flavors too
	// costly to leave running.
	autoDown bool
}

const defaultFlavor = "small"

var flavors = map[string]flavor{
	"small": {
		description:  "1 kind node on a t3.xlarge (4 vCPU, 16 GB): regressions that depend on conditions, not size",
		instanceType: "t3.xlarge",
	},
	"big-cpu": {
		description:  "1 kind node on an m6i.24xlarge (96 vCPU, 384 GB): bugs that scale with the CPU count, about 30x the cost of small",
		instanceType: "m6i.24xlarge",
		autoDown:     true,
	},
	// arm64 needs a kind AMI for arm64, which resources/aws/platforms.json doesn't have yet.
}

func flavorNames() []string {
	names := make([]string, 0, len(flavors))
	for n := range flavors {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func lookupFlavor(name string) (flavor, error) {
	f, ok := flavors[name]
	if !ok {
		return flavor{}, fmt.Errorf("unknown flavor %q, expected one of: %s", name, strings.Join(flavorNames(), ", "))
	}
	return f, nil
}

// sandboxNameFor is the default environment name of a flavor, so that staging-lite environments of different
// flavors can live side by side.
func sandboxNameFor(flavorName string) string {
	if flavorName == defaultFlavor {
		return "staging-lite"
	}
	return "staging-lite-" + flavorName
}

// stateFlavor returns the flavor an environment was created with; staging-lite environments from before flavors are small.
func stateFlavor(c commonFlags) string {
	b, err := os.ReadFile(c.statePath())
	if err != nil {
		return defaultFlavor
	}
	var state struct {
		Flavor string `json:"_flavor"`
	}
	if json.Unmarshal(b, &state) != nil || state.Flavor == "" {
		return defaultFlavor
	}
	return state.Flavor
}

// loadDDDevEnv exposes the environment's dddev setup, created by `dda inv staging-lite.up --dddev`,
// to the rest of the program: the API key fakeintake forwards with, and what the links need.
// It must run before anything reads the runner profile.
func loadDDDevEnv(c commonFlags) {
	type keyFile struct {
		Key string `json:"key"`
	}
	b, err := os.ReadFile(filepath.Join(c.stateDir, c.name+".dddev-key.json"))
	if err != nil {
		return
	}
	var key keyFile
	if json.Unmarshal(b, &key) != nil || key.Key == "" {
		return
	}
	// Always set once the key exists: `up` without it would put the placeholder back in fakeintake.
	os.Setenv("E2E_API_KEY", key.Key)
	os.Setenv("STAGING_LITE_DDDEV_URL", "https://dddev.datadoghq.com")
	if b, err := os.ReadFile(filepath.Join(c.stateDir, "dddev-dashboard.json")); err == nil {
		var dashboard struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(b, &dashboard) == nil && dashboard.ID != "" {
			os.Setenv("STAGING_LITE_DDDEV_DASHBOARD", dashboard.ID)
		}
	}
}
