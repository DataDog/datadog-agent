// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sysprobeconfigimpl

import sysprobeconfigdef "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"

// Params defines the parameters for the sysprobeconfig component.
type Params = sysprobeconfigdef.Params

// NewParams creates a new instance of Params.
var NewParams = sysprobeconfigdef.NewParams

// WithSysProbeConfFilePath specifies the path to the system probe config.
var WithSysProbeConfFilePath = sysprobeconfigdef.WithSysProbeConfFilePath

// WithFleetPoliciesDirPath specifies the path to the remote config directory.
var WithFleetPoliciesDirPath = sysprobeconfigdef.WithFleetPoliciesDirPath
