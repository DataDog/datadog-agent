// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !linux

package procnetroute

import "context"

func readLinkInfos(_ context.Context) (map[int]string, map[int]string, error) {
	return nil, nil, ErrNetlinkNotSupported
}

func readNetlinkRoutes(_ context.Context) ([]NetlinkRoute, error) {
	return nil, ErrNetlinkNotSupported
}

func getNetlinkRoute(_ context.Context, _ [4]byte) (*NetlinkRoute, error) {
	return nil, ErrNetlinkNotSupported
}
