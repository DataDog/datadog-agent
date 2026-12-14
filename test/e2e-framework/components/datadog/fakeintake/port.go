// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package fakeintake

import (
	"github.com/DataDog/datadog-agent/test/e2e-framework/common/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils"
	"github.com/pulumi/pulumi-random/sdk/v4/go/random"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

const (
	// randomPortMin and randomPortMax bound the random listening port assigned
	// to each fakeintake instance. Staying below Linux's default ephemeral port
	// range (32768-60999) avoids collisions with outbound client sockets.
	randomPortMin = 10000
	randomPortMax = 32000
)

// NewRandomPort allocates a random listening port for a fakeintake instance so
// that an Agent left over from an earlier stack whose IP was reused gets
// connection refused instead of contaminating the new stack's fakeintake.
// Using random.RandomInteger keeps the port stable across pulumi up calls.
func NewRandomPort(e config.Env, name string, opts ...pulumi.ResourceOption) (pulumi.IntOutput, error) {
	port, err := random.NewRandomInteger(e.Ctx(), e.CommonNamer().ResourceName(name, "port"), &random.RandomIntegerArgs{
		Min: pulumi.Int(randomPortMin),
		Max: pulumi.Int(randomPortMax),
	}, utils.MergeOptions(opts, e.WithProviders(config.ProviderRandom))...)
	if err != nil {
		return pulumi.IntOutput{}, err
	}
	return port.Result, nil
}
