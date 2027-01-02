// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && (functionaltests || test)

package netns

import "time"

// FlushNamespaces runs the periodic flush of the network namespaces now. With TCX links, the host snapshot it requests
// runs asynchronously, on the TC classifier loop.
func (nr *Resolver) FlushNamespaces() {
	nr.manualFlushNamespaces()
}

// ExpireLonelyTimeout makes the next flush snapshot a namespace, and returns false if it isn't tracked or lonely
func (nr *Resolver) ExpireLonelyTimeout(nsID uint32) bool {
	nr.Lock()
	defer nr.Unlock()

	netns, found := nr.networkNamespaces.Peek(nsID)
	if !found {
		return false
	}

	netns.Lock()
	defer netns.Unlock()

	if netns.lonelyTimeout.IsZero() {
		return false
	}
	netns.lonelyTimeout = time.Now().Add(-time.Second)
	return true
}
