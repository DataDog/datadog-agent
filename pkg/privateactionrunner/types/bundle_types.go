// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package types

import (
	"context"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
)

type Bundle interface {
	GetAction(actionName string) Action
}

type Action interface {
	Run(
		ctx context.Context,
		task *Task,
		credential *privateconnection.PrivateCredentials,
	) (interface{}, error)
}

// WithCustomTimeout supplies a positive, constant execution timeout in seconds.
type WithCustomTimeout interface {
	CustomTimeoutSeconds() int32
}

// WithSensitiveErrors marks actions whose errors may contain sensitive data, such
// as script output. The executor keeps those errors out of the Agent log; the task
// result still carries them.
type WithSensitiveErrors interface {
	HasSensitiveErrors() bool
}
