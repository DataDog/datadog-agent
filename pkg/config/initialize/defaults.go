// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package initialize

import (
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/config/setup/generatedsettings"
)

// RegisterDefaults registers the common and full Agent schemas on config.
// It does not install the legacy process-wide override hooks or build the schema.
func RegisterDefaults(config model.Setup) {
	generatedsettings.InitCommonBase(config)
	generatedsettings.InitCoreAgentFull(config)
}
