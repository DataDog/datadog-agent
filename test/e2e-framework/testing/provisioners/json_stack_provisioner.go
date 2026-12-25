// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package provisioners

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components"
)

// JSONStackProvisioner populates a typed environment from an in-memory JSON
// descriptor. It uses the resource mapping documented by StaticStackProvisioner.
type JSONStackProvisioner[Env any] struct {
	id   string
	data []byte
}

var _ TypedProvisioner[any] = &JSONStackProvisioner[any]{}

// NewStaticStackProvisionerFromJSON returns an in-memory provisioner. It copies
// data so callers can discard or reuse their buffer, keeping decrypted
// credentials in memory. Pass an empty id to use the default ("static-stack").
func NewStaticStackProvisionerFromJSON[Env any](id string, data []byte) *JSONStackProvisioner[Env] {
	if id == "" {
		id = staticStackProvisionerDefaultID
	}
	return &JSONStackProvisioner[Env]{id: id, data: append([]byte(nil), data...)}
}

// ID returns the provisioner's identifier.
func (p *JSONStackProvisioner[Env]) ID() string {
	return p.id
}

// ProvisionEnv decodes the descriptor and wires matching fields in env.
func (p *JSONStackProvisioner[Env]) ProvisionEnv(_ context.Context, _ string, _ io.Writer, env *Env) (RawResources, error) {
	resources, err := parseStaticResources(p.data, "in-memory descriptor")
	if err != nil {
		return nil, err
	}
	if err := wireStaticEnv(env, resources); err != nil {
		return nil, err
	}
	return resources, nil
}

// Destroy is a no-op because the provisioner does not own the resources.
func (p *JSONStackProvisioner[Env]) Destroy(context.Context, string, io.Writer) error {
	return nil
}

// parseStaticResources expands a JSON descriptor into resource entries, ignoring metadata.
func parseStaticResources(data []byte, source string) (RawResources, error) {
	var topLevel map[string]json.RawMessage
	if err := json.Unmarshal(data, &topLevel); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", source, err)
	}

	resources := make(RawResources, len(topLevel))
	for key, value := range topLevel {
		if strings.HasPrefix(key, "_") {
			continue // skip metadata fields (e.g. _source)
		}
		resources[key] = []byte(value)
	}
	return resources, nil
}

// wireStaticEnv iterates over the exported fields of *Env.  For each field that
// implements [components.Importable] it resolves a resource key (see the
// [StaticStackProvisioner] type-level doc for the full naming rules) and then:
//   - match found: calls SetKey so that BuildEnvFromResources can locate and
//     unmarshal the payload.
//   - no match: sets the field to nil so that BuildEnvFromResources skips it
//     without error.
func wireStaticEnv[Env any](env *Env, resources RawResources) error {
	importableType := reflect.TypeOf((*components.Importable)(nil)).Elem()

	envValue := reflect.ValueOf(env).Elem()
	envType := envValue.Type()

	for i := range envType.NumField() {
		field := envType.Field(i)
		if !field.IsExported() {
			continue
		}

		fieldValue := envValue.Field(i)

		// Only handle pointer-to-struct fields (all component types are pointers).
		if fieldValue.Kind() != reflect.Ptr {
			continue
		}

		if !field.Type.Implements(importableType) {
			continue
		}

		// Derive the canonical resource key: prefer the `import` tag, fall back
		// to the field name with its first letter lowercased.
		key := field.Tag.Get("import")
		if key == "" {
			name := field.Name
			key = strings.ToLower(name[:1]) + name[1:]
		}

		if _, found := resources[key]; found {
			if fieldValue.IsNil() {
				fieldValue.Set(reflect.New(field.Type.Elem()))
			}
			fieldValue.Interface().(components.Importable).SetKey(key)
		} else {
			// Mark the component as not provisioned so BuildEnvFromResources skips it.
			fieldValue.Set(reflect.Zero(field.Type))
		}
	}
	return nil
}
