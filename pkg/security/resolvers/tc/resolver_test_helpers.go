// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && test

package tc

import (
	"os"

	manager "github.com/DataDog/ebpf-manager"

	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

// AddTestProgram registers a program as SetupNewTCClassifierWithNetNSHandle does after a successful clone
func (tcr *Resolver) AddTestProgram(key ProgramKey, programID uint32) {
	tcr.Lock()
	defer tcr.Unlock()

	tcr.programs[key] = programEntry{
		programID: programID,
		probe: &manager.Probe{
			ProbeIdentificationPair: manager.ProbeIdentificationPair{UID: key.Key(), EBPFFuncName: key.FuncName},
		},
	}
	ddebpf.AddProgramNameMapping(programID, key.FuncName, "cws")
}

// SetTestL3DeviceLookup replaces how the link type of a device is resolved, for tests whose network namespace handles
// can't be used with netlink. It must be called before the resolver is used.
func (tcr *Resolver) SetTestL3DeviceLookup(lookup func(device model.NetDevice, netnsHandle *os.File) (bool, error)) {
	tcr.resolveLinkLayout = func(device model.NetDevice, netnsHandle *os.File) (linkLayout, error) {
		l3Device, err := lookup(device, netnsHandle)
		return linkLayout{l3Ingress: l3Device, l3Egress: l3Device}, err
	}
}
