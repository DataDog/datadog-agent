// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package com_datadoghq_kubernetes_argocd drives Argo CD Applications through their
// custom resource, the way `argocd --core` does, so no Argo CD API token is needed.
package com_datadoghq_kubernetes_argocd

import (
	"k8s.io/client-go/dynamic"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

type KubernetesArgoCD struct {
	actions map[string]types.Action
}

func NewKubernetesArgoCD() *KubernetesArgoCD {
	return newKubernetesArgoCD(nil)
}

func newKubernetesArgoCD(client dynamic.Interface) *KubernetesArgoCD {
	c := clientProvider{client: client}
	return &KubernetesArgoCD{
		actions: map[string]types.Action{
			"getApplication":     &GetApplicationHandler{c},
			"listApplications":   &ListApplicationsHandler{c},
			"sync":               &SyncHandler{c},
			"refresh":            &RefreshHandler{c},
			"terminateOperation": &TerminateOperationHandler{c},
			"setAutoSync":        &SetAutoSyncHandler{c},
			"rollback":           &RollbackHandler{c},
		},
	}
}

func (h *KubernetesArgoCD) GetAction(actionName string) types.Action {
	return h.actions[actionName]
}
