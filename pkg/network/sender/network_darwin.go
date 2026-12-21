// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sender

import (
	"context"
	"errors"
)

func retryGetNetworkID(_ context.Context) (string, error) {
	return "", errors.New("unsupported on this platform")
}
