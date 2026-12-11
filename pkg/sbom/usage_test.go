// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sbom

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// TestUsageStream checks when the runtime usage of packages stops being
// awaited, and what brings it back.
func TestUsageStream(t *testing.T) {
	const wait = 2 * time.Minute
	start := time.Unix(1700000000, 0)

	t.Run("usage can come before the stream tells", func(t *testing.T) {
		var s UsageStream
		assert.True(t, s.Available(start, wait))
	})

	t.Run("a loss stops usage after wait", func(t *testing.T) {
		var s UsageStream
		s.Lost(start)
		s.Lost(start.Add(time.Minute))
		assert.True(t, s.Available(start.Add(wait-time.Second), wait), "the losses count from the first")
		assert.False(t, s.Available(start.Add(wait), wait))

		s.Reported()
		assert.True(t, s.Available(start.Add(wait), wait), "a report ends the loss")

		s.Lost(start.Add(wait))
		assert.True(t, s.Available(start.Add(2*wait-time.Second), wait), "a new loss counts from its start")
	})

	t.Run("the time out of reach adds up between streams", func(t *testing.T) {
		var s UsageStream
		s.Lost(start)
		s.Opened(start.Add(wait / 2))
		assert.True(t, s.Available(start.Add(3*wait), wait), "a stream waiting for its first report keeps usage coming")

		s.Lost(start.Add(3 * wait))
		assert.True(t, s.Available(start.Add(3*wait+wait/2-time.Second), wait), "the time of the stream stays out of the count")
		assert.False(t, s.Available(start.Add(3*wait+wait/2), wait), "the times out of reach add up")

		s.Opened(start.Add(4 * wait))
		s.Reported()
		s.Lost(start.Add(5 * wait))
		assert.True(t, s.Available(start.Add(6*wait-time.Second), wait), "a report clears the time out of reach")
		assert.False(t, s.Available(start.Add(6*wait), wait))
	})

	t.Run("an answer without the service stops usage", func(t *testing.T) {
		var s UsageStream
		assert.True(t, s.Unserved(), "the first answer is news")
		assert.False(t, s.Unserved(), "the next ones are not")
		assert.False(t, s.Available(start, wait))

		s.Opened(start)
		assert.False(t, s.Available(start, wait), "an open stream has yet to show the service")
	})

	t.Run("a report brings usage back", func(t *testing.T) {
		var s UsageStream
		s.Unserved()
		s.Lost(start)
		s.Reported()
		assert.True(t, s.Available(start.Add(wait), wait))
		assert.True(t, s.Unserved(), "an answer without the service is news again")
	})
}
