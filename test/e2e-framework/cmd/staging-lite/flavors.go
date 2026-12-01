// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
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

// dddevKeyParameter is the SSM parameter of the agent-sandbox account that holds the dddev API key
// shared by every staging-lite environment: no file holds it, and nothing creates or deletes it.
const dddevKeyParameter = "/datadog-agent-sandbox/staging-lite/dd-api-key-dddev"

// dddevAWSProfile is the framework's profile for the agent-sandbox account, which Pulumi uses too,
// unless AWS_PROFILE or AWS keys say otherwise (see Profile in resources/aws/environment.go).
const dddevAWSProfile = "exec-sso-agent-sandbox-account-admin-8h"

// dddevMarker is the file `dda inv staging-lite.up --dddev` creates to make the environment forward to dddev.
func (c commonFlags) dddevMarker() string { return filepath.Join(c.stateDir, c.name+".dddev") }

// loadDDDevEnv exposes the environment's dddev setup, created by `dda inv staging-lite.up --dddev`,
// to the rest of the program: whether fakeintake forwards to dddev, and what the links need.
// The API key is loaded separately, by loadDDDevKey, as only some commands need it.
func loadDDDevEnv(c commonFlags) {
	if _, err := os.Stat(c.dddevMarker()); err != nil {
		return
	}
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

// loadDDDevKey makes the shared dddev API key, read from SSM, the runner profile's API key: fakeintake
// forwards with it and the Agent's orchestrator endpoint uses it. It must run before anything reads
// the runner profile's API key, and only holds the key in memory.
func loadDDDevKey() error {
	if os.Getenv("STAGING_LITE_DDDEV_URL") == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var opts []func(*awsconfig.LoadOptions) error
	if os.Getenv("AWS_PROFILE") == "" && os.Getenv("AWS_ACCESS_KEY_ID") == "" {
		opts = append(opts, awsconfig.WithSharedConfigProfile(dddevAWSProfile))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, append(opts, awsconfig.WithRegion("us-east-1"))...)
	if err != nil {
		return fmt.Errorf("loading the agent-sandbox AWS credentials to read the dddev API key: %w", err)
	}
	out, err := ssm.NewFromConfig(cfg).GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(dddevKeyParameter), WithDecryption: aws.Bool(true)})
	if err != nil {
		return fmt.Errorf("reading the dddev API key from the SSM parameter %s of agent-sandbox (see doc/how-to/test/e2e/staging-lite.md): %w", dddevKeyParameter, err)
	}
	// Without it, `up` would put the placeholder key back in fakeintake.
	return os.Setenv("E2E_API_KEY", aws.ToString(out.Parameter.Value))
}
