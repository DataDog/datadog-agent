// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package provisioners

import (
	"context"
	"io"
)

// JSONStackProvisioner populates a typed environment from an in-memory JSON
// descriptor. It uses the resource mapping documented by StaticStackProvisioner.
// Unlike the file-backed provisioner, it never reads a descriptor from disk.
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
