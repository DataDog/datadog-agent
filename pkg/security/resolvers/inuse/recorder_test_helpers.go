// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && test

package inuse

import "time"

// NewTestRecorder returns a Recorder of the containers and of a host at /, which
// holds its reports as New does.
func NewTestRecorder() *Recorder {
	cfg := DefaultConfig()
	cfg.Host = true
	r := newRecorder(cfg, nil, nil, "/", 0, 0, false)
	r.held.Store(true)
	return r
}

// WaitingScripts returns the paths of the scripts whose runs wait for their
// stats, by process.
func (r *Recorder) WaitingScripts() map[uint32]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	paths := make(map[uint32]string)
	for _, run := range r.scripts {
		paths[run.pc.Pid] = run.path
	}
	return paths
}

// Mounts returns the mount resolver of the recorder.
func (r *Recorder) Mounts() MountResolver {
	return r.mounts
}

// HoldEnd returns the end of the hold that Release set, or nil before Release.
func (r *Recorder) HoldEnd() *time.Time {
	return r.releaseAt.Load()
}
