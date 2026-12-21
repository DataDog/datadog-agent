// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package watcher

// QueuedDeletions returns the number of queued deleted objects. The informer updates its store before it calls the
// deletion handler, so a test waits for the queue rather than the store.
func (w *Watcher) QueuedDeletions() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.deleted)
}
