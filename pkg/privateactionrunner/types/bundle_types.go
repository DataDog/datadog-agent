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

// ActionWithCustomTimeout optionally supplies an action-specific execution
// timeout instead of default_action_timeout_seconds. Implementations must return
// a positive constant, independent of task inputs. The executor still applies
// the operator's task_timeout_seconds ceiling and the parent context deadline.
type ActionWithCustomTimeout interface {
	Action
	CustomTimeoutSeconds() int32
}
