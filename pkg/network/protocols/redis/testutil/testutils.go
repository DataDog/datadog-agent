// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux && bpf && test

package testutil

import (
	"github.com/DataDog/datadog-agent/pkg/network/protocols/redis"
	"github.com/DataDog/datadog-agent/pkg/network/types"
	"github.com/DataDog/datadog-agent/pkg/process/util"
)

// NewKey creates a new redis key
func NewKey(saddr, daddr util.Address, sport, dport uint16, command redis.CommandType, keyName string, truncated bool) redis.Key {
	return redis.Key{
		ConnectionKey: types.NewConnectionKey(saddr, daddr, sport, dport),
		Command:       command,
		KeyName:       redis.Interner.GetString(keyName),
		Truncated:     truncated,
	}
}
