// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_kubernetes_argocd

import (
	"context"
	"errors"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

type SyncHandler struct{ c clientProvider }

// SyncResource limits a sync to some of the application's resources.
type SyncResource struct {
	Group     string `json:"group,omitempty"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
}

type SyncInputs struct {
	ApplicationRef
	// Revision overrides the target revision for a single-source application.
	Revision    string         `json:"revision,omitempty"`
	Prune       bool           `json:"prune,omitempty"`
	DryRun      bool           `json:"dryRun,omitempty"`
	Resources   []SyncResource `json:"resources,omitempty"`
	SyncOptions []string       `json:"syncOptions,omitempty"`
}

func (h *SyncHandler) Run(ctx context.Context, task *types.Task, credential *privateconnection.PrivateCredentials) (interface{}, error) {
	inputs, err := types.ExtractInputs[SyncInputs](task)
	if err != nil {
		return nil, err
	}
	ref, err := inputs.ApplicationRef.normalize()
	if err != nil {
		return nil, err
	}
	for _, r := range inputs.Resources {
		if r.Kind == "" || r.Name == "" {
			return nil, errors.New("each resource needs a kind and a name")
		}
	}
	apps, err := h.c.applications(credential, ref.Namespace)
	if err != nil {
		return nil, err
	}
	app, err := getApplication(ctx, apps, ref.Name)
	if err != nil {
		return nil, err
	}
	if app.GetDeletionTimestamp() != nil {
		return nil, errors.New("the application is being deleted")
	}
	if operationInProgress(app) {
		return nil, errOperationInProgress
	}

	syncOp := map[string]interface{}{
		"prune":  inputs.Prune,
		"dryRun": inputs.DryRun,
	}
	if isMultiSource(app) {
		if inputs.Revision != "" {
			return nil, errors.New("revision applies to single-source applications only; this application has several sources")
		}
		syncOp["sources"] = toInterfaceSlice(sources(app))
	} else {
		srcs := sources(app)
		if len(srcs) == 0 {
			return nil, errors.New("the application has no source")
		}
		source := srcs[0]
		if inputs.Revision != "" && inputs.Revision != targetRevision(source) && autoSyncOf(app).Enabled && !inputs.DryRun {
			return nil, fmt.Errorf("cannot sync to %s: auto-sync is set to %s and would sync the application back; turn off auto-sync first or change targetRevision at its source: %w", inputs.Revision, targetRevision(source), errAutoSyncEnabled)
		}
		syncOp["source"] = source
		if inputs.Revision != "" {
			syncOp["revision"] = inputs.Revision
		}
	}
	syncOptions := inputs.SyncOptions
	if syncOptions == nil {
		syncOptions, _, _ = unstructured.NestedStringSlice(app.Object, "spec", "syncPolicy", "syncOptions")
	}
	if len(syncOptions) > 0 {
		syncOp["syncOptions"] = toStringInterfaces(syncOptions)
	}
	if len(inputs.Resources) > 0 {
		resources := make([]interface{}, 0, len(inputs.Resources))
		for _, r := range inputs.Resources {
			resources = append(resources, map[string]interface{}{"group": r.Group, "kind": r.Kind, "name": r.Name, "namespace": r.Namespace})
		}
		syncOp["resources"] = resources
	}
	operation := map[string]interface{}{
		"sync":        syncOp,
		"initiatedBy": map[string]interface{}{"username": initiatedBy},
	}
	if retry, found, _ := unstructured.NestedMap(app.Object, "spec", "syncPolicy", "retry"); found {
		operation["retry"] = retry
	}

	updated, err := patchApplication(ctx, apps, app, map[string]interface{}{
		"operation": operation,
		"status":    map[string]interface{}{"operationState": nil},
	})
	if err != nil {
		return nil, err
	}
	message := "sync started"
	if inputs.Revision != "" {
		message = "sync to " + inputs.Revision + " started"
	}
	if inputs.DryRun {
		message = "dry-run " + message
	}
	return &MutationOutputs{Application: summarize(updated), Message: message}, nil
}

func toInterfaceSlice(list []map[string]interface{}) []interface{} {
	result := make([]interface{}, 0, len(list))
	for _, m := range list {
		result = append(result, m)
	}
	return result
}

func toStringInterfaces(list []string) []interface{} {
	result := make([]interface{}, 0, len(list))
	for _, s := range list {
		result = append(result, s)
	}
	return result
}
