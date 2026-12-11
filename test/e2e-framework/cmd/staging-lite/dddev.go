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
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

// dddevKeyParameter is the SSM parameter of the agent-sandbox account that holds the dddev API key
// shared by every staging-lite environment: no file holds it, and nothing creates or deletes it.
const dddevKeyParameter = "/datadog-agent-sandbox/staging-lite/dd-api-key-dddev"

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
	cfg, err := awsConfig(ctx, agentSandboxProfile)
	if err != nil {
		return err
	}
	out, err := ssm.NewFromConfig(cfg).GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(dddevKeyParameter), WithDecryption: aws.Bool(true)})
	if err != nil {
		return fmt.Errorf("reading the dddev API key from the SSM parameter %s of agent-sandbox (see doc/how-to/test/e2e/staging-lite.md): %w", dddevKeyParameter, err)
	}
	// Without it, `up` would put the placeholder key back in fakeintake.
	return os.Setenv("E2E_API_KEY", aws.ToString(out.Parameter.Value))
}
