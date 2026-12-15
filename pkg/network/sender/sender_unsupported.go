// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build !linux && !(windows && npm) && !darwin

package sender

import (
	"context"
	"errors"
)

// New creates a direct sender
func New(
	_ context.Context,
	_ ConnectionsSource,
	_ Dependencies,
) (Sender, error) {
	return nil, errors.New("unsupported platform")
}
