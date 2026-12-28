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

type RefreshHandler struct{ c clientProvider }

type RefreshInputs struct {
	ApplicationRef
	// Hard also drops Argo CD's manifest cache.
	Hard bool `json:"hard,omitempty"`
}

func (h *RefreshHandler) Run(ctx context.Context, task *types.Task, credential *privateconnection.PrivateCredentials) (interface{}, error) {
	inputs, err := types.ExtractInputs[RefreshInputs](task)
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
	refreshType := "normal"
	if inputs.Hard {
		refreshType = "hard"
	}
	updated, err := patchApplication(ctx, apps, app, map[string]interface{}{
		"metadata": map[string]interface{}{"annotations": map[string]interface{}{refreshAnnotation: refreshType}},
	})
	if err != nil {
		return nil, err
	}
	return &MutationOutputs{Application: summarize(updated), Message: refreshType + " refresh requested"}, nil
}

type TerminateOperationHandler struct{ c clientProvider }

type TerminateOperationInputs struct {
	ApplicationRef
}

func (h *TerminateOperationHandler) Run(ctx context.Context, task *types.Task, credential *privateconnection.PrivateCredentials) (interface{}, error) {
	inputs, err := types.ExtractInputs[TerminateOperationInputs](task)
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
	if _, found, _ := unstructured.NestedMap(app.Object, "status", "operationState"); !operationInProgress(app) || !found {
		return nil, errors.New("no operation is in progress on this application")
	}
	updated, err := patchApplication(ctx, apps, app, map[string]interface{}{
		"status": map[string]interface{}{"operationState": map[string]interface{}{"phase": "Terminating"}},
	})
	if err != nil {
		return nil, err
	}
	return &MutationOutputs{Application: summarize(updated), Message: "termination of the running operation requested"}, nil
}

type SetAutoSyncHandler struct{ c clientProvider }

type SetAutoSyncInputs struct {
	ApplicationRef
	Enabled bool `json:"enabled"`
	// Prune and SelfHeal apply when enabling; unset keeps the current value.
	Prune    *bool `json:"prune,omitempty"`
	SelfHeal *bool `json:"selfHeal,omitempty"`
	// FailIfReverted refuses the change when a parent application would undo it.
	FailIfReverted bool `json:"failIfReverted,omitempty"`
}

func (h *SetAutoSyncHandler) Run(ctx context.Context, task *types.Task, credential *privateconnection.PrivateCredentials) (interface{}, error) {
	inputs, err := types.ExtractInputs[SetAutoSyncInputs](task)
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

	reverted, reason := parentRevert(ctx, h.c, credential, app)
	if reverted && inputs.FailIfReverted {
		return nil, fmt.Errorf("auto-sync was not changed: %s", reason)
	}

	var automated interface{}
	message := "auto-sync turned off"
	if inputs.Enabled {
		current, _, _ := unstructured.NestedMap(app.Object, "spec", "syncPolicy", "automated")
		patch := map[string]interface{}{}
		if v, ok := current["enabled"].(bool); ok && !v {
			patch["enabled"] = true
		}
		if inputs.Prune != nil {
			patch["prune"] = *inputs.Prune
		}
		if inputs.SelfHeal != nil {
			patch["selfHeal"] = *inputs.SelfHeal
		}
		automated = patch
		message = "auto-sync turned on"
	}
	updated, err := patchApplication(ctx, apps, app, map[string]interface{}{
		"spec": map[string]interface{}{"syncPolicy": map[string]interface{}{"automated": automated}},
	})
	if err != nil {
		return nil, err
	}
	return &MutationOutputs{Application: summarize(updated), Message: message, RevertedByController: reverted, RevertReason: reason}, nil
}

type RollbackHandler struct{ c clientProvider }

type RollbackInputs struct {
	ApplicationRef
	// ID is the status.history entry to roll back to.
	ID     *int64 `json:"id"`
	Prune  bool   `json:"prune,omitempty"`
	DryRun bool   `json:"dryRun,omitempty"`
	// DisableAutoSync turns auto-sync off in the same write, so Argo CD does not sync the rollback away.
	DisableAutoSync bool `json:"disableAutoSync,omitempty"`
	// FailIfReverted refuses the rollback when a controller would undo it.
	FailIfReverted bool `json:"failIfReverted,omitempty"`
}

func (h *RollbackHandler) Run(ctx context.Context, task *types.Task, credential *privateconnection.PrivateCredentials) (interface{}, error) {
	inputs, err := types.ExtractInputs[RollbackInputs](task)
	if err != nil {
		return nil, err
	}
	ref, err := inputs.ApplicationRef.normalize()
	if err != nil {
		return nil, err
	}
	if inputs.ID == nil {
		return nil, errors.New("id is required: the status.history entry to roll back to, as getApplication lists it")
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

	history := historyOf(app)
	var target map[string]interface{}
	for _, entry := range history {
		if id, ok := historyID(entry); ok && id == *inputs.ID {
			target = entry
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("application %s/%s has no deployment with id %d", ref.Namespace, ref.Name, *inputs.ID)
	}
	source, _ := target["source"].(map[string]interface{})
	targetSources, _ := target["sources"].([]interface{})
	if len(source) == 0 && len(targetSources) == 0 {
		return nil, errors.New("this deployment has no recorded source, so it cannot be rolled back to; sync to its revision instead")
	}

	autoSync := autoSyncOf(app)
	// Argo CD lets a rollback stand under auto-sync only when rollbackAware is on. Its instance-wide default
	// lives in the argocd-cm ConfigMap, which this bundle does not read, so only an explicit true counts.
	rollbackAware := autoSync.RollbackAware != nil && *autoSync.RollbackAware
	disablingAutoSync := false
	if autoSync.Enabled && !rollbackAware && !inputs.DryRun {
		if !inputs.DisableAutoSync {
			return nil, fmt.Errorf("rollback was not started: %w; set disableAutoSync to turn it off in the same change, or roll back at the source", errAutoSyncEnabled)
		}
		disablingAutoSync = true
	}

	reverted, reason := false, ""
	if !inputs.DryRun && (disablingAutoSync || rollbackAware) {
		reverted, reason = parentRevert(ctx, h.c, credential, app)
	}
	if reverted && inputs.FailIfReverted {
		return nil, fmt.Errorf("rollback was not started: %s", reason)
	}

	syncOp := map[string]interface{}{
		"prune":        inputs.Prune,
		"dryRun":       inputs.DryRun,
		"syncStrategy": map[string]interface{}{"apply": map[string]interface{}{}},
	}
	if rev, _ := target["revision"].(string); rev != "" {
		syncOp["revision"] = rev
	}
	if revs, ok := target["revisions"].([]interface{}); ok && len(revs) > 0 {
		syncOp["revisions"] = revs
	}
	if len(source) > 0 {
		syncOp["source"] = source
	}
	if len(targetSources) > 0 {
		syncOp["sources"] = targetSources
	}
	if syncOptions, found, _ := unstructured.NestedStringSlice(app.Object, "spec", "syncPolicy", "syncOptions"); found && len(syncOptions) > 0 {
		syncOp["syncOptions"] = toStringInterfaces(syncOptions)
	}
	if rollbackAware && autoSync.Enabled {
		setRolledBackFrom(syncOp, history, target, app)
	}

	patch := map[string]interface{}{
		"operation": map[string]interface{}{
			"sync":        syncOp,
			"initiatedBy": map[string]interface{}{"username": initiatedBy},
		},
		"status": map[string]interface{}{"operationState": nil},
	}
	if disablingAutoSync {
		patch["spec"] = map[string]interface{}{"syncPolicy": map[string]interface{}{"automated": nil}}
	}
	updated, err := patchApplication(ctx, apps, app, patch)
	if err != nil {
		return nil, err
	}
	message := fmt.Sprintf("rollback to deployment %d started", *inputs.ID)
	if disablingAutoSync {
		message += "; auto-sync was turned off so it is not synced away, and stays off until someone turns it back on"
	}
	if inputs.DryRun {
		message = "dry-run " + message
	}
	return &MutationOutputs{Application: summarize(updated), Message: message, RevertedByController: reverted, RevertReason: reason}, nil
}

// setRolledBackFrom records the revision being rolled back from, as Argo CD's rollback does for
// rollback-aware auto-sync, so the automated sync skips it until a commit resumes it.
func setRolledBackFrom(syncOp map[string]interface{}, history []map[string]interface{}, target map[string]interface{}, app *unstructured.Unstructured) {
	if len(history) == 0 {
		return
	}
	deployed := history[len(history)-1]
	if revs := stringSlice(deployed["revisions"]); len(revs) > 0 {
		if !equalStrings(revs, stringSlice(target["revisions"])) {
			syncOp["rolledBackFromRevisions"] = toStringInterfaces(revs)
		} else if prev, _, _ := unstructured.NestedStringSlice(app.Object, "status", "rolledBackRevisions"); len(prev) > 0 {
			syncOp["rolledBackFromRevisions"] = toStringInterfaces(prev)
		}
		return
	}
	deployedRev, _ := deployed["revision"].(string)
	targetRev, _ := target["revision"].(string)
	if deployedRev != "" && deployedRev != targetRev {
		syncOp["rolledBackFromRevision"] = deployedRev
	} else if prev, _, _ := unstructured.NestedString(app.Object, "status", "rolledBackRevision"); prev != "" {
		syncOp["rolledBackFromRevision"] = prev
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
