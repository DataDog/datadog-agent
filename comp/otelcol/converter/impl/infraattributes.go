// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package converterimpl provides the implementation of the otel-agent converter.
package converterimpl

import "github.com/DataDog/datadog-agent/pkg/util/confmaputils"

var (
	// infraattributes
	infraAttributesName         = "infraattributes"
	infraAttributesEnhancedName = infraAttributesName + "/" + confmaputils.AutoConfiguredSuffix
	infraAttributesConfig       any

	// component
	infraAttributesProcessor = component{
		Name:         infraAttributesName,
		EnhancedName: infraAttributesEnhancedName,
		Type:         "processors",
		Config:       infraAttributesConfig,
	}
)
