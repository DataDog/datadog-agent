// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || windows

package connections

import (
	"maps"
	"sync"

	"github.com/DataDog/datadog-agent/pkg/network/remoteservice"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/port/portlist"
)

var (
	portPollerOnce sync.Once
	portPoller     *portlist.Poller
	cachedPortMap  map[remoteservice.ListenKey]int32
)

// getListeningPortToPIDMap returns a map of listening (IP, port) -> PID using a
// long-lived portlist.Poller. The Poller is created once and reused across
// calls so that it can benefit from scratch-buffer reuse. When the port list
// has not changed since the last poll a copy of the cached map is returned.
// Callers own the returned map and may mutate it.
//
// The map is keyed by (IP, port) rather than port alone so that two processes
// listening on the same port via different interfaces (e.g. one on 127.0.0.1
// and another on a LAN IP) are recorded separately.
//
// This function is not safe for concurrent use. It is only called from
// ConnectionsCheck.Run, which is invoked sequentially by the check runner.
func getListeningPortToPIDMap() map[remoteservice.ListenKey]int32 {
	portPollerOnce.Do(func() {
		portPoller = &portlist.Poller{IncludeLocalhost: true}
	})

	ports, changed, err := portPoller.Poll()
	if err != nil {
		log.Debugf("failed to poll listening ports: %v", err)
		return maps.Clone(cachedPortMap) // return stale data if available
	}
	if !changed && cachedPortMap != nil {
		return maps.Clone(cachedPortMap)
	}

	result := make(map[remoteservice.ListenKey]int32, len(ports))
	for _, p := range ports {
		// USM supports TCP only; skip UDP ports.
		if p.Pid > 0 && p.Proto == "tcp" {
			result[remoteservice.ListenKey{IP: p.IP.String(), Port: int32(p.Port)}] = int32(p.Pid)
		}
	}
	cachedPortMap = result
	return maps.Clone(result)
}
