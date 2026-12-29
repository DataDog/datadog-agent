// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package guiimpl

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"
)

const loopbackLookupTimeout = 2 * time.Second

type listenTarget struct {
	network string
	ip      string
}

type listenFunc func(network, address string) (net.Listener, error)
type lookupIPFunc func(ctx context.Context, host string) ([]net.IP, error)

// listenGUI opens the TCP listener(s) for the GUI server.
//
// When host is "localhost", Go's net.Listen("tcp", "localhost:<port>") binds
// only a single resolved address (typically IPv4), even though clients
// connecting to "localhost" may resolve and try IPv6 (::1) first. To serve
// both IPv4 and IPv6 loopback clients reliably, "localhost" binds every
// available loopback address on the host. Explicit IP literals keep a single
// listener.
func listenGUI(ctx context.Context, host, port string) ([]net.Listener, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	lookupIP := func(ctx context.Context, name string) ([]net.IP, error) {
		lookupCtx, cancel := context.WithTimeout(ctx, loopbackLookupTimeout)
		defer cancel()
		return net.DefaultResolver.LookupIP(lookupCtx, "ip", name)
	}
	return listenLoopback(ctx, host, port, net.Listen, lookupIP)
}

func listenLoopback(ctx context.Context, host, port string, listen listenFunc, lookupIP lookupIPFunc) ([]net.Listener, error) {
	if host != "localhost" {
		ln, err := listen("tcp", net.JoinHostPort(host, port))
		if err != nil {
			return nil, err
		}
		return []net.Listener{ln}, nil
	}

	targets := localhostTargets(ctx, lookupIP)
	listeners := make([]net.Listener, 0, len(targets))
	var unavailableErrs []error
	bindPort := port

	for _, target := range targets {
		ln, err := listen(target.network, net.JoinHostPort(target.ip, bindPort))
		if err != nil {
			if isAddrFamilyUnavailable(err) {
				unavailableErrs = append(unavailableErrs, err)
				continue
			}
			closeListeners(listeners)
			return nil, err
		}
		listeners = append(listeners, ln)
		if bindPort == "0" {
			if _, assignedPort, splitErr := net.SplitHostPort(ln.Addr().String()); splitErr == nil {
				bindPort = assignedPort
			}
		}
	}

	if len(listeners) == 0 {
		return nil, fmt.Errorf("failed to bind any loopback address for %s: %w", net.JoinHostPort(host, port), errors.Join(unavailableErrs...))
	}

	return listeners, nil
}

// localhostTargets returns the loopback addresses to bind when GUI_host is "localhost".
// It always includes 127.0.0.1 and ::1 (per RFC 6761) plus any additional loopback
// addresses returned by the OS resolver for "localhost".
func localhostTargets(ctx context.Context, lookupIP lookupIPFunc) []listenTarget {
	targets := []listenTarget{
		{network: "tcp4", ip: "127.0.0.1"},
		{network: "tcp6", ip: "::1"},
	}
	seen := map[string]struct{}{
		"127.0.0.1": {},
		"::1":       {},
	}

	if lookupIP == nil {
		return targets
	}
	ips, err := lookupIP(ctx, "localhost")
	if err != nil {
		return targets
	}
	for _, ip := range ips {
		if !ip.IsLoopback() {
			continue
		}
		network := "tcp6"
		if ip4 := ip.To4(); ip4 != nil {
			ip = ip4
			network = "tcp4"
		}
		ipStr := ip.String()
		if _, exists := seen[ipStr]; exists {
			continue
		}
		seen[ipStr] = struct{}{}
		targets = append(targets, listenTarget{network: network, ip: ipStr})
	}
	return targets
}

func closeListeners(listeners []net.Listener) {
	for _, ln := range listeners {
		_ = ln.Close()
	}
}
