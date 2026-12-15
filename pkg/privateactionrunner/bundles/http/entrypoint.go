// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package com_datadoghq_http

import (
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/encryptioncontext"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

// Dependencies supplies the services used by this bundle.
type Dependencies interface {
	GetEncryptionStore() *encryptioncontext.Store
}

type HttpBundle struct {
	actions map[string]types.Action
}

func NewHttpBundle(cfg config.Config, deps Dependencies) types.Bundle {
	encryptionStore := deps.GetEncryptionStore()
	return &HttpBundle{
		actions: map[string]types.Action{
			"request":            NewHttpRequestAction(cfg),
			"rawRequest":         NewRawRequestAction(cfg, encryptionStore),
			"getChecksumFromURL": NewGetChecksumFromURLHandler(cfg),
			"testConnection":     NewTestConnectionHandler(cfg),
		},
	}
}

func (h *HttpBundle) GetAction(actionName string) types.Action {
	return h.actions[actionName]
}
