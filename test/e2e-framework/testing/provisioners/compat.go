// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package provisioners

import (
	"io/fs"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioner"
)

// The Pulumi-free provisioner interfaces, RawResources, the FileProvisioner
// and the snapshot helpers moved to the [provisioner] package so lightweight
// consumers (e2ectl and its worker) can use them without linking the Pulumi
// SDK. The aliases below keep every existing import of this package working:
// they are type identities, not new types, so a provisioners.Provisioner is a
// provisioner.Provisioner.

type (
	// Diagnosable defines the interface for a diagnosable provisioner.
	Diagnosable = provisioner.Diagnosable
	// Provisioner defines the interface for a provisioner.
	Provisioner = provisioner.Provisioner
	// RawResources is the common type returned by provisioners.
	RawResources = provisioner.RawResources
	// UntypedProvisioner defines the interface for a provisioner without env binding.
	UntypedProvisioner = provisioner.UntypedProvisioner
	// TypedProvisioner defines the interface for a provisioner with env binding.
	TypedProvisioner[Env any] = provisioner.TypedProvisioner[Env]
	// ProvisionerMap is a map of provisioners.
	ProvisionerMap = provisioner.ProvisionerMap
)

// NewFileProvisioner returns a new provisioner.FileProvisioner.
func NewFileProvisioner(id string, fs fs.FS) *provisioner.FileProvisioner {
	return provisioner.NewFileProvisioner(id, fs)
}

// CopyProvisioners copies a map of provisioners.
func CopyProvisioners(in ProvisionerMap) ProvisionerMap {
	return provisioner.CopyProvisioners(in)
}
