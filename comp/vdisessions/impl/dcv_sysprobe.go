// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package vdisessionsimpl collects Windows session and optional Amazon DCV connection events.
package vdisessionsimpl

import (
	"context"
	"errors"
	"net/http"

	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	"github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/vdi/workspaces"
)

type sysprobeDCVLog struct {
	ctx    context.Context
	client *sysprobeclient.CheckClient
}

func (l sysprobeDCVLog) ReadFrom(offset, limit int64, skipLine bool) (workspaces.DCVLogChunk, error) {
	ctx, cancel := context.WithTimeout(l.ctx, dcvPollInterval)
	defer cancel()
	request := workspaces.DCVReadRequest{Offset: offset, Limit: limit, SkipLine: skipLine}
	chunk, err := sysprobeclient.PostWithContext[workspaces.DCVLogChunk](ctx, l.client, "/dcv/read", request, types.VDISessionsModule)
	if err != nil {
		var status *sysprobeclient.StatusCodeError
		if errors.As(err, &status) && status.StatusCode == http.StatusServiceUnavailable {
			return workspaces.DCVLogChunk{}, workspaces.ErrDCVRead
		}
		return workspaces.DCVLogChunk{}, workspaces.ErrDCVUnavailable
	}
	return chunk, nil
}
