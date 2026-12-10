// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package pinger

import "context"

// MockPinger is a pinger used for testing
type MockPinger struct {
	res *Result
	err error
}

// NewMockPinger returns a pinger that
func NewMockPinger(res *Result, err error) *MockPinger {
	return &MockPinger{
		res: res,
		err: err,
	}
}

// Ping ignores the host and returns the constructor's result and error, or the context error when ctx is done.
func (m *MockPinger) Ping(ctx context.Context, _ string) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return m.res, m.err
}
