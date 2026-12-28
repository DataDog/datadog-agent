// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hubble

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBackoff(t *testing.T) {
	var b Backoff
	assert.Equal(t, ReconnectInitialDelay, b.Next(false), "the first retry waits the initial delay")
	assert.Equal(t, 2*ReconnectInitialDelay, b.Next(false), "consecutive failures double the delay")
	assert.Equal(t, 4*ReconnectInitialDelay, b.Next(false))

	for range 10 {
		b.Next(false)
	}
	assert.Equal(t, ReconnectMaxDelay, b.Next(false), "the delay is capped")

	// A stream that delivered data was healthy: the blip that ended it is
	// retried promptly instead of after the escalated delay.
	assert.Equal(t, ReconnectInitialDelay, b.Next(true))
	assert.Equal(t, 2*ReconnectInitialDelay, b.Next(false), "escalation starts over after a healthy stream")
}
