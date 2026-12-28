// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_kubernetes_argocd

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

type GetApplicationHandler struct{ c clientProvider }

type GetApplicationInputs struct {
	ApplicationRef
}

type GetApplicationOutputs struct {
	Application ApplicationSummary     `json:"application"`
	Object      map[string]interface{} `json:"object"`
}

func (h *GetApplicationHandler) Run(ctx context.Context, task *types.Task, credential *privateconnection.PrivateCredentials) (interface{}, error) {
	inputs, err := types.ExtractInputs[GetApplicationInputs](task)
	if err != nil {
		return nil, err
	}
	ref, err := inputs.ApplicationRef.normalize()
	if err != nil {
		return nil, err
	}
	apps, err := h.c.applications(credential, ref.Namespace)
	if err != nil {
		return nil, err
	}
	app, err := getApplication(ctx, apps, ref.Name)
	if err != nil {
		return nil, err
	}
	summary := summarize(app)
	return &GetApplicationOutputs{Application: summary, Object: app.Object}, nil
}

type ListApplicationsHandler struct{ c clientProvider }

type ListApplicationsInputs struct {
	Namespace     string `json:"namespace,omitempty"`
	LabelSelector string `json:"labelSelector,omitempty"`
	Limit         int64  `json:"limit,omitempty"`
	Continue      string `json:"continue,omitempty"`
}

type ListApplicationsOutputs struct {
	Applications []ApplicationSummary `json:"applications"`
	Continue     string               `json:"continue,omitempty"`
}

func (h *ListApplicationsHandler) Run(ctx context.Context, task *types.Task, credential *privateconnection.PrivateCredentials) (interface{}, error) {
	inputs, err := types.ExtractInputs[ListApplicationsInputs](task)
	if err != nil {
		return nil, err
	}
	if inputs.Namespace == "" {
		inputs.Namespace = defaultNamespace
	}
	apps, err := h.c.applications(credential, inputs.Namespace)
	if err != nil {
		return nil, err
	}
	list, err := apps.List(ctx, metav1.ListOptions{LabelSelector: inputs.LabelSelector, Limit: inputs.Limit, Continue: inputs.Continue})
	if err != nil {
		return nil, err
	}
	outputs := &ListApplicationsOutputs{Applications: make([]ApplicationSummary, 0, len(list.Items)), Continue: list.GetContinue()}
	for i := range list.Items {
		outputs.Applications = append(outputs.Applications, summarize(&list.Items[i]))
	}
	return outputs, nil
}
