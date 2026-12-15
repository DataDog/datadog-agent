// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/workerclient"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/internal/envconfig/fixtures"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/standalone"
)

// Executor is the type-erased form of a scenario: the registry stores
// Provision/Destroy closures that captured the environment type once. New
// scenarios never touch this machinery — they use fromTyped.
type Executor struct {
	Provision func(ctx *standalone.Context, stackName, snapshotPath string) error
	Destroy   func(ctx *standalone.Context, stackName string) error
}

// Builder turns the raw driver-owned config section (YAML) into an Executor.
// This is the whole registration API: a scenario registers its base name and
// one builder that strict-decodes its params and wraps its run function.
type Builder func(params string, fixtures fixtures.Config) (Executor, error)

// snapshotMetaExtra lets a scenario add metadata to the snapshot its base
// writes (for example the resolved SSH key path for a host base). It runs
// after provisioning, with the typed env at hand, and must not mutate the
// provisioned infrastructure.
type snapshotMetaExtra[Env any] func(env *Env) (map[string]any, error)

// fromTyped adapts a typed provisioner into the type-erased Executor:
// provision writes the snapshot under canonical keys (the environment field
// names, e.g. "remoteHost", "fakeIntake" — the same keys
// provisioners.StaticStackProvisioner re-attaches from, and the core CLI
// reads), destroy tears the stack down with the same provisioner.
func fromTyped[Env any](p provisioner.TypedProvisioner[Env], extra snapshotMetaExtra[Env]) Executor {
	return Executor{
		Provision: func(ctx *standalone.Context, stackName, snapshotPath string) error {
			env, resources, err := standalone.ProvisionE[Env](ctx, stackName, p)
			if err != nil {
				return err
			}
			canonical, err := canonicalResources(env, resources)
			if err != nil {
				return fmt.Errorf("exporting the environment snapshot: %w", err)
			}
			meta := map[string]any{
				"source": "e2ectl-worker",
				"stack":  stackName,
			}
			if extra != nil {
				extraMeta, err := extra(env)
				if err != nil {
					return err
				}
				for k, v := range extraMeta {
					meta[k] = v
				}
			}
			return provisioner.WriteSnapshotFile(snapshotPath, canonical, meta)
		},
		Destroy: func(ctx *standalone.Context, stackName string) error {
			return standalone.Destroy(ctx, stackName, p)
		},
	}
}

// canonicalResources maps the provisioner's exported resources (keyed by the
// export names the Pulumi program chose, e.g. "dd-Host-aws-vm") onto the
// environment's canonical component keys (the field names, e.g. "remoteHost")
// by reading the key each component was assigned during provisioning. Nil
// components (not provisioned) are skipped; a bound component whose resource
// is missing is an error, never a silently empty snapshot.
func canonicalResources[Env any](env *Env, resources provisioner.RawResources) (provisioner.RawResources, error) {
	value := reflect.ValueOf(env)
	if value.Kind() != reflect.Pointer || value.IsNil() || value.Elem().Kind() != reflect.Struct {
		return nil, fmt.Errorf("environment must be a non-nil pointer to a struct, got %T", env)
	}
	value = value.Elem()
	importableType := reflect.TypeOf((*components.Importable)(nil)).Elem()
	out := provisioner.RawResources{}
	for _, field := range reflect.VisibleFields(value.Type()) {
		if !field.IsExported() || !field.Type.Implements(importableType) {
			continue
		}
		component := value.FieldByIndex(field.Index)
		if component.Kind() == reflect.Pointer && component.IsNil() {
			continue // intentionally not provisioned
		}
		resourceKey := component.Interface().(components.Importable).Key()
		if resourceKey == "" {
			return nil, fmt.Errorf("component %s has no resource key", field.Name)
		}
		raw, ok := resources[resourceKey]
		if !ok {
			return nil, fmt.Errorf("component %s is bound to resource %q which the provisioner did not export", field.Name, resourceKey)
		}
		out[canonicalKey(field)] = raw
	}
	return out, nil
}

// canonicalKey derives the key a component field is attached under: the
// `import` struct tag when present, else the field name in lower camel case
// (the same rule environments.BuildEnvFromResources applies).
func canonicalKey(field reflect.StructField) string {
	if key := field.Tag.Get("import"); key != "" {
		return key
	}
	name := field.Name
	return strings.ToLower(name[:1]) + name[1:]
}

// runJob is the generic, forever-static engine: lookup by base, strict-decode
// params, provision or destroy.
func runJob(j workerclient.Job) error {
	if j.ProtocolVersion != workerclient.ProtocolVersion || j.Fixtures == nil {
		return fmt.Errorf("incompatible executor job; rebuild both binaries (expected protocol %d and fixture settings)", workerclient.ProtocolVersion)
	}
	if j.Action != workerclient.ActionProvision && j.Action != workerclient.ActionDestroy {
		return fmt.Errorf("unknown action %q", j.Action)
	}
	build, ok := scenarios[j.Base]
	if !ok {
		known := make([]string, 0, len(scenarios))
		for b := range scenarios {
			known = append(known, b)
		}
		return fmt.Errorf("no scenario registered for base %q (registered: %v)", j.Base, known)
	}
	exec, err := build(j.Params, *j.Fixtures)
	if err != nil {
		return fmt.Errorf("decoding scenario %q params: %w", j.Base, err)
	}
	ctx := standalone.NewContext(j.EnvDir)
	snapshotPath := j.EnvDir + "/snapshot.json"
	switch j.Action {
	case workerclient.ActionProvision:
		return exec.Provision(ctx, j.StackName, snapshotPath)
	case workerclient.ActionDestroy:
		return exec.Destroy(ctx, j.StackName)
	default:
		return fmt.Errorf("unknown action %q (supported: %s, %s)", j.Action, workerclient.ActionProvision, workerclient.ActionDestroy)
	}
}
