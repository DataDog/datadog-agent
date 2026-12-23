// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && test

package inuse

import "time"

// NewTestRecorder returns a Recorder of a host at /, which holds its reports
// as New does.
func NewTestRecorder() *Recorder {
	r := newRecorder(DefaultConfig(), nil, nil, "/", 0, 0, false)
	r.held.Store(true)
	return r
}

// Mounts returns the mount resolver of the recorder.
func (r *Recorder) Mounts() MountResolver {
	return r.mounts
}

// HoldEnd returns the end of the hold that Release set, or nil before Release.
func (r *Recorder) HoldEnd() *time.Time {
	return r.releaseAt.Load()
}
