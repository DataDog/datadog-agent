// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !windows

// Package winservice provides bounded local SCM operations for rshell.
package winservice

import (
	"context"
	"errors"
	"time"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
)

var errUnsupported = errors.New("Windows service manager is not supported on this platform")

type Client struct{}

func (Client) Status(context.Context, string) (builtins.WindowsServiceStatus, error) {
	return builtins.WindowsServiceStatus{}, errUnsupported
}
func (Client) Config(context.Context, string) (builtins.WindowsServiceConfig, error) {
	return builtins.WindowsServiceConfig{}, errUnsupported
}
func (Client) Plan(context.Context, string, builtins.WindowsServiceAction) (builtins.WindowsServicePlan, error) {
	return builtins.WindowsServicePlan{}, errUnsupported
}
func (Client) Run(context.Context, builtins.WindowsServicePlan, bool, time.Duration) error {
	return errUnsupported
}
func (Client) SetStartMode(context.Context, string, builtins.WindowsServiceStartMode) error {
	return errUnsupported
}
