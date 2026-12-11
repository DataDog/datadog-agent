// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package module

import (
	"fmt"
	"slices"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	rcclient "github.com/DataDog/datadog-agent/comp/remote-config/rcclient/def"
	"github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/lockcontention"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

func isEBPFRequired(factories []*Factory) bool {
	for _, f := range factories {
		if f.NeedsEBPF() {
			return true
		}
	}
	return false
}

func isEBPFOptional(factories []*Factory) bool {
	for _, f := range factories {
		if f.OptionalEBPF {
			return true
		}
	}
	return false
}

// setupEBPF is replaceable by startup regression tests; production always uses ebpf.Setup.
var setupEBPF = ebpf.Setup

func preRegister(cfg *sysconfigtypes.Config, rcclient rcclient.Component, telemetry telemetry.Component, moduleFactories []*Factory) ([]*Factory, error) {
	var requiredFactories []*Factory
	for _, factory := range moduleFactories {
		if cfg.DynamicInstrumentationAutoEnabled && factory.Name == sysconfigtypes.DynamicInstrumentationModule {
			continue
		}
		requiredFactories = append(requiredFactories, factory)
	}
	needed := isEBPFRequired(requiredFactories)
	contentionWillLoad := cfg.TelemetryEnabled && lockcontention.ContentionCollector != nil
	if isEBPFRequired(moduleFactories) || isEBPFOptional(moduleFactories) || contentionWillLoad {
		err := setupEBPF(ebpf.NewConfig(), rcclient, telemetry)
		if err != nil && !needed {
			if cfg.DynamicInstrumentationAutoEnabled {
				name := sysconfigtypes.DynamicInstrumentationModule
				l.moduleError(name, fmt.Errorf("automatic DI skipped: shared eBPF setup failed: %w", err))
				moduleFactories = slices.DeleteFunc(moduleFactories, func(factory *Factory) bool { return factory.Name == name })
				log.Warnf("automatic dynamic instrumentation skipped: eBPF setup failed (%v); check BPF permissions and memlock limits, or set dynamic_instrumentation.enabled: false to opt out", err)
			} else {
				log.Warnf("ignoring eBPF setup error: %v", err)
			}
			return moduleFactories, nil
		}

		return moduleFactories, err
	}
	return moduleFactories, nil
}

func postRegister(cfg *sysconfigtypes.Config, moduleFactories []*Factory) error {
	needBTFFlush := isEBPFRequired(moduleFactories) || isEBPFOptional(moduleFactories)

	if cfg.TelemetryEnabled && lockcontention.ContentionCollector != nil {
		needBTFFlush = true
		if err := lockcontention.ContentionCollector.Initialize(lockcontention.TrackAllEBPFResources); err != nil {
			// do not prevent system-probe from starting if lock contention collector fails
			log.Errorf("failed to initialize ebpf lock contention collector: %v", err)
		}
	}

	if needBTFFlush {
		ebpf.FlushBTF()
	}
	return nil
}
