// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package com_datadoghq_helm

import (
	helmactions "github.com/DataDog/datadog-agent/comp/kubeactions/helmactions/def"
	kubeactions "github.com/DataDog/datadog-agent/comp/kubeactions/kubeactions/def"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

// Dependencies supplies the services used by this bundle.
type Dependencies interface {
	GetHelmActions() helmactions.Component
	GetKubeActions() kubeactions.Component
}

type KubernetesHelmActions struct {
	actions map[string]types.Action
}

func NewKubernetesHelmActions(deps Dependencies) *KubernetesHelmActions {
	ha := deps.GetHelmActions()
	ka := deps.GetKubeActions()
	return &KubernetesHelmActions{
		actions: map[string]types.Action{
			// Manual actions
			"rollbackRelease": NewRollbackHandler(ha, ka),
		},
	}
}

func (h *KubernetesHelmActions) GetAction(actionName string) types.Action {
	return h.actions[actionName]
}
