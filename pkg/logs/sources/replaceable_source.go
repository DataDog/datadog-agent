// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2022-present Datadog, Inc.

package sources

import (
	"sync"

	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	status "github.com/DataDog/datadog-agent/pkg/logs/status/utils"
)

// ReplaceableSource is a thread safe wrapper for a LogSource that allows it to be replaced with a new one.
// There are some uncommon circumstances where a source needs to be replaced on an active tailer. This wrapper
// helps ensure there is not any unsafe access to the many underlying properties in a LogSource.
type ReplaceableSource struct {
	sync.RWMutex
	source        *LogSource
	nextReplaceID uint64
	onReplace     map[uint64]func()
}

// NewReplaceableSource returns a new ReplaceableSource
func NewReplaceableSource(source *LogSource) *ReplaceableSource {
	return &ReplaceableSource{
		source: source,
	}
}

// OnReplace registers a callback invoked after Replace swaps the underlying source, and returns an idempotent unsubscribe function.
func (r *ReplaceableSource) OnReplace(fn func()) func() {
	if fn == nil {
		return func() {}
	}
	r.Lock()
	if r.onReplace == nil {
		r.onReplace = make(map[uint64]func())
	}
	id := r.nextReplaceID
	r.nextReplaceID++
	r.onReplace[id] = fn
	r.Unlock()

	return func() {
		r.Lock()
		delete(r.onReplace, id)
		r.Unlock()
	}
}

// Replace replaces the source with a new one
func (r *ReplaceableSource) Replace(source *LogSource) {
	r.Lock()
	r.source = source
	var callbacks []func()
	if len(r.onReplace) > 0 {
		callbacks = make([]func(), 0, len(r.onReplace))
		for _, fn := range r.onReplace {
			callbacks = append(callbacks, fn)
		}
	}
	r.Unlock()
	for _, fn := range callbacks {
		fn()
	}
}

// Status gets the underlying status
func (r *ReplaceableSource) Status() *status.LogStatus {
	r.RLock()
	defer r.RUnlock()
	return r.source.Status()
}

// Config gets the underlying config
func (r *ReplaceableSource) Config() *config.LogsConfig {
	r.RLock()
	defer r.RUnlock()
	return r.source.Config
}

// AddInput registers an input as being handled by this source.
func (r *ReplaceableSource) AddInput(input string) {
	r.RLock()
	defer r.RUnlock()
	r.source.AddInput(input)
}

// RemoveInput removes an input from this source.
func (r *ReplaceableSource) RemoveInput(input string) {
	r.RLock()
	defer r.RUnlock()
	r.source.RemoveInput(input)
}

// RecordBytes reports bytes to the source expvars
func (r *ReplaceableSource) RecordBytes(n int64) {
	r.RLock()
	defer r.RUnlock()
	r.source.RecordBytes(n)
}

// GetSourceType gets the source type
func (r *ReplaceableSource) GetSourceType() SourceType {
	r.RLock()
	defer r.RUnlock()
	return r.source.sourceType
}

// UnderlyingSource gets the underlying log source
func (r *ReplaceableSource) UnderlyingSource() *LogSource {
	r.RLock()
	defer r.RUnlock()
	return r.source
}

// RegisterInfo registers some info to display on the status page
func (r *ReplaceableSource) RegisterInfo(i status.InfoProvider) {
	r.RLock()
	defer r.RUnlock()
	r.source.RegisterInfo(i)
}

// GetInfo gets an InfoProvider instance by the key
func (r *ReplaceableSource) GetInfo(key string) status.InfoProvider {
	r.RLock()
	defer r.RUnlock()
	return r.source.GetInfo(key)
}
