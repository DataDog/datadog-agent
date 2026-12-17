// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package npcollectorimpl

import (
	"context"
	"net/netip"
	"sync"
	"time"

	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/pkg/util/cloudproviders/network"
)

var getVPCSubnetsForHost = network.GetVPCSubnetsForHost

// vpcSubnetCache holds the VPC subnets to exclude as intra-VPC. It is refreshed off the
// connection path so evaluating a connection never waits on cloud metadata.
type vpcSubnetCache struct {
	mu         sync.RWMutex
	subnets    []netip.Prefix
	loaded     bool
	refreshing atomic.Bool
}

// get returns the cached subnets. ok is false until the first lookup has succeeded.
func (c *vpcSubnetCache) get() ([]netip.Prefix, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.subnets, c.loaded
}

// refresh reloads the subnets. The lookup is itself cached for 15 minutes by
// network.GetVPCSubnetsForHost. A failed refresh keeps the last good value and is
// retried at the next call. Only one refresh runs at a time.
func (c *vpcSubnetCache) refresh() error {
	if !c.refreshing.CompareAndSwap(false, true) {
		return nil
	}
	defer c.refreshing.Store(false)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	subnets, err := getVPCSubnetsForHost(ctx)
	if err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.subnets = subnets
	c.loaded = true
	return nil
}
