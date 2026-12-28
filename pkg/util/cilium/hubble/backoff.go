// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hubble

import "time"

// Reconnect backoff bounds for a Hubble stream.
const (
	ReconnectInitialDelay = 1 * time.Second
	ReconnectMaxDelay     = 30 * time.Second
)

// Backoff computes the delay before each reconnection to Hubble. It doubles
// after every consecutive failed attempt, up to ReconnectMaxDelay, and starts
// over from ReconnectInitialDelay once a stream has been healthy, so a blip
// after a long healthy stream is retried promptly. The zero value is ready to
// use.
type Backoff struct {
	delay time.Duration
}

// Next returns the delay to wait before the next attempt. healthy reports
// whether the stream that just ended delivered anything.
func (b *Backoff) Next(healthy bool) time.Duration {
	if healthy || b.delay == 0 {
		b.delay = ReconnectInitialDelay
	} else {
		b.delay = min(2*b.delay, ReconnectMaxDelay)
	}
	return b.delay
}
