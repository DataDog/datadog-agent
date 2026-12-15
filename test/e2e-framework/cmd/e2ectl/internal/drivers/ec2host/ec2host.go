// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package ec2host drives Pulumi VM/fakeintake provisioning through the
// e2ectl-worker. Its typed config is shared with the executor: the CLI
// validates the section here, and the worker strict-decodes the same bytes
// again before building the Pulumi provisioner.
package ec2host

import (
	ec2config "github.com/DataDog/datadog-agent/test/e2e-framework/cmd/internal/envconfig/ec2host"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/drivers/pulumiworker"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/envstore"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/workerclient"
)

// Driver is the ec2-host driver: a plain Pulumi-executor lifecycle.
type Driver struct {
	pulumiworker.Lifecycle
}

// New returns the registered ec2-host driver.
func New() *Driver {
	return &Driver{Lifecycle: *pulumiworker.New(
		workerclient.BaseEC2Host,
		"EC2 host",
		"AWS EC2 VM and optional ECS Fargate fakeintake (Pulumi)",
	)}
}

// ID identifies the base (the workerclient base — one spelling everywhere).
func (d *Driver) ID() string { return workerclient.BaseEC2Host }

// Description describes the environment without inspecting cloud state.
func (d *Driver) Description() string {
	return "AWS EC2 VM and optional ECS Fargate fakeintake (Pulumi)"
}

// Decode strict-decodes and validates the ec2-host section with the schema
// shared with the executor.
func (d *Driver) Decode(section []byte, path string) (ec2config.Config, error) {
	return ec2config.Decode(section, path)
}

// Start provisions through the executor.
func (d *Driver) Start(_ ec2config.Config, cfg *config.File, entry envstore.Entry, store *envstore.Store) error {
	return d.Lifecycle.Start(cfg, entry, store)
}

// Stop destroys the stack through the executor and removes the entry. It
// receives the stored config without re-running Decode: teardown must stay
// possible after a prerequisite or schema changed.
func (d *Driver) Stop(cfg *config.File, entry envstore.Entry, store *envstore.Store) error {
	return d.Lifecycle.Stop(cfg, entry, store)
}
