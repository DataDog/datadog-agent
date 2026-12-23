// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package rcsecretsimpl implements the Remote Config secrets component.
package rcsecretsimpl

import (
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	rcsecrets "github.com/DataDog/datadog-agent/comp/remote-config/rcsecrets/def"
)

// Requires defines the dependencies of the rcsecrets component.
type Requires struct {
	Log log.Component
}

// Provides defines the output of the rcsecrets component.
type Provides struct {
	Comp rcsecrets.Component
}

// NewComponent creates the rcsecrets component.
func NewComponent(reqs Requires) Provides {
	return Provides{Comp: newKeyStore(reqs.Log)}
}
