// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2022-present Datadog, Inc.

package sources

import (
	"slices"
	"sync"

	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	status "github.com/DataDog/datadog-agent/pkg/logs/status/utils"
)

// ReplaceableSource is a thread safe wrapper for a LogSource that allows it to be replaced with a new one.
// There are some uncommon circumstances where a source needs to be replaced on an active tailer. This wrapper
// helps ensure there is not any unsafe access to the many underlying properties in a LogSource.
type ReplaceableSource struct {
	sync.RWMutex
	source    *LogSource
	onReplace []func(*LogSource)
}

// NewReplaceableSource returns a new ReplaceableSource
func NewReplaceableSource(source *LogSource) *ReplaceableSource {
	return &ReplaceableSource{
		source: source,
	}
}

// OnReplace registers a callback invoked when Replace swaps the underlying source.
func (r *ReplaceableSource) OnReplace(fn func(*LogSource)) {
	if fn == nil {
		return
	}
	r.Lock()
	defer r.Unlock()
	r.onReplace = append(r.onReplace, fn)
}

// Replace replaces the source with a new one
func (r *ReplaceableSource) Replace(source *LogSource) {
	r.Lock()
	r.source = source
	callbacks := slices.Clone(r.onReplace)
	r.Unlock()
	for _, fn := range callbacks {
		fn(source)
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
