// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package module

import (
	"fmt"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	rcclient "github.com/DataDog/datadog-agent/comp/remote-config/rcclient/def"
	"github.com/DataDog/datadog-agent/pkg/network/driver"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

func preRegister(_ *sysconfigtypes.Config, _ rcclient.Component, _ telemetry.Component, factories []*Factory) ([]*Factory, error) {
	if err := driver.Init(); err != nil {
		return factories, fmt.Errorf("failed to load driver subsystem: %v", err)
	}
	return factories, nil
}

func postRegister(_ *sysconfigtypes.Config, _ []*Factory) error {
	if !driver.IsNeeded() {
		// if running, shut it down
		log.Debug("Shutting down the driver.  Upon successful initialization, it was not needed by the current configuration.")

		// shut the driver down and  disable it
		if err := driver.ForceStop(); err != nil {
			log.Warnf("error stopping driver: %s", err)
		}
	}
	return nil
}
