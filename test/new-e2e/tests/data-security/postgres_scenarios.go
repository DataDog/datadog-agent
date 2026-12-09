// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datasecurity

import "embed"

//go:embed fixtures/datasecurity.yaml
var datasecurityYAML string

//go:embed fixtures/scenarios/*.yaml
var scenarioFS embed.FS

var postgresScanScenarios = loadPostgresScanScenarios()
