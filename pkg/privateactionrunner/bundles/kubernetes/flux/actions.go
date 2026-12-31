// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_kubernetes_flux

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

type GetResourceHandler struct{ c clientProvider }

type GetResourceInputs struct {
	ObjectRef
}

type GetResourceOutputs struct {
	Summary Summary                `json:"summary"`
	Object  map[string]interface{} `json:"object"`
}

func (h *GetResourceHandler) Run(ctx context.Context, task *types.Task, credential *privateconnection.PrivateCredentials) (interface{}, error) {
	inputs, err := types.ExtractInputs[GetResourceInputs](task)
	if err != nil {
		return nil, err
	}
	ref, err := inputs.ObjectRef.normalize()
	if err != nil {
		return nil, err
	}
	res, err := h.c.resource(credential, ref.Kind, ref.Namespace)
	if err != nil {
		return nil, err
	}
	obj, err := get(ctx, res, ref)
	if err != nil {
		return nil, err
	}
	summary := summarize(ref.Kind, obj)
	return &GetResourceOutputs{Summary: summary, Object: obj.Object}, nil
}

type ListResourcesHandler struct{ c clientProvider }

type ListResourcesInputs struct {
	Kind          string `json:"kind,omitempty"`
	Namespace     string `json:"namespace,omitempty"`
	LabelSelector string `json:"labelSelector,omitempty"`
	Limit         int64  `json:"limit,omitempty"`
	Continue      string `json:"continue,omitempty"`
}

type ListResourcesOutputs struct {
	Items    []Summary `json:"items"`
	Continue string    `json:"continue,omitempty"`
}

func (h *ListResourcesHandler) Run(ctx context.Context, task *types.Task, credential *privateconnection.PrivateCredentials) (interface{}, error) {
	inputs, err := types.ExtractInputs[ListResourcesInputs](task)
	if err != nil {
		return nil, err
	}
	if inputs.Kind == "" {
		return nil, errors.New("kind is required; supported kinds are " + kindNames())
	}
	if inputs.Namespace == "" {
		inputs.Namespace = defaultNamespace
	}
	res, err := h.c.resource(credential, inputs.Kind, inputs.Namespace)
	if err != nil {
		return nil, err
	}
	list, err := res.List(ctx, metav1.ListOptions{LabelSelector: inputs.LabelSelector, Limit: inputs.Limit, Continue: inputs.Continue})
	if err != nil {
		return nil, err
	}
	outputs := &ListResourcesOutputs{Items: make([]Summary, 0, len(list.Items)), Continue: list.GetContinue()}
	for i := range list.Items {
		outputs.Items = append(outputs.Items, summarize(inputs.Kind, &list.Items[i]))
	}
	return outputs, nil
}

type ReconcileHandler struct{ c clientProvider }

type ReconcileInputs struct {
	ObjectRef
	// WithSource also asks the object's source (GitRepository, OCIRepository...) to fetch first.
	WithSource bool `json:"withSource,omitempty"`
	// Force and Reset apply to a HelmRelease: force a one-off install or upgrade, or reset its retry counters.
	Force bool `json:"force,omitempty"`
	Reset bool `json:"reset,omitempty"`
}

func (h *ReconcileHandler) Run(ctx context.Context, task *types.Task, credential *privateconnection.PrivateCredentials) (interface{}, error) {
	inputs, err := types.ExtractInputs[ReconcileInputs](task)
	if err != nil {
		return nil, err
	}
	ref, err := inputs.ObjectRef.normalize()
	if err != nil {
		return nil, err
	}
	if (inputs.Force || inputs.Reset) && ref.Kind != "HelmRelease" {
		return nil, errors.New("force and reset apply to a HelmRelease only")
	}
	res, err := h.c.resource(credential, ref.Kind, ref.Namespace)
	if err != nil {
		return nil, err
	}
	obj, err := get(ctx, res, ref)
	if err != nil {
		return nil, err
	}
	if isSuspended(obj) {
		return nil, fmt.Errorf("%s %s/%s is suspended; resume it to reconcile", ref.Kind, ref.Namespace, ref.Name)
	}

	token := h.c.timestamp()
	message := "reconciliation requested"
	if inputs.WithSource {
		source := sourceRefOf(obj)
		if source == nil {
			return nil, fmt.Errorf("%s %s/%s has no source to reconcile", ref.Kind, ref.Namespace, ref.Name)
		}
		sourceRes, err := h.c.resource(credential, source.Kind, source.Namespace)
		if err != nil {
			return nil, fmt.Errorf("cannot reconcile the source: %w", err)
		}
		if _, err := patch(ctx, sourceRes, source.Name, annotationsPatch(map[string]interface{}{requestedAtAnnotation: token})); err != nil {
			return nil, fmt.Errorf("cannot reconcile source %s %s/%s: %w", source.Kind, source.Namespace, source.Name, err)
		}
		message = fmt.Sprintf("reconciliation requested for %s %s/%s and then this object", source.Kind, source.Namespace, source.Name)
	}

	annotations := map[string]interface{}{requestedAtAnnotation: token}
	if inputs.Force {
		annotations[forceAtAnnotation] = token
	}
	if inputs.Reset {
		annotations[resetAtAnnotation] = token
	}
	updated, err := patch(ctx, res, ref.Name, annotationsPatch(annotations))
	if err != nil {
		return nil, err
	}
	return &MutationOutputs{Object: summarize(ref.Kind, updated), Message: message}, nil
}

func annotationsPatch(annotations map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{"metadata": map[string]interface{}{"annotations": annotations}}
}

type SuspendHandler struct{ c clientProvider }

type SuspendInputs struct {
	ObjectRef
	// FailIfReverted refuses the change when the object's parent sets spec.suspend from Git.
	FailIfReverted bool `json:"failIfReverted,omitempty"`
}

func (h *SuspendHandler) Run(ctx context.Context, task *types.Task, credential *privateconnection.PrivateCredentials) (interface{}, error) {
	inputs, err := types.ExtractInputs[SuspendInputs](task)
	if err != nil {
		return nil, err
	}
	return setSuspend(ctx, h.c, credential, inputs.ObjectRef, true, inputs.FailIfReverted)
}

type ResumeHandler struct{ c clientProvider }

type ResumeInputs struct {
	ObjectRef
	FailIfReverted bool `json:"failIfReverted,omitempty"`
}

func (h *ResumeHandler) Run(ctx context.Context, task *types.Task, credential *privateconnection.PrivateCredentials) (interface{}, error) {
	inputs, err := types.ExtractInputs[ResumeInputs](task)
	if err != nil {
		return nil, err
	}
	return setSuspend(ctx, h.c, credential, inputs.ObjectRef, false, inputs.FailIfReverted)
}

func setSuspend(ctx context.Context, c clientProvider, credential *privateconnection.PrivateCredentials, ref ObjectRef, suspend, failIfReverted bool) (interface{}, error) {
	ref, err := ref.normalize()
	if err != nil {
		return nil, err
	}
	res, err := c.resource(credential, ref.Kind, ref.Namespace)
	if err != nil {
		return nil, err
	}
	obj, err := get(ctx, res, ref)
	if err != nil {
		return nil, err
	}

	reverted, reason := suspendRevert(obj)
	if reverted && failIfReverted {
		return nil, fmt.Errorf("%s was not changed: %s", ref.Kind, reason)
	}

	body := map[string]interface{}{"spec": map[string]interface{}{"suspend": suspend}}
	message := "suspended: Flux stops reconciling it until it is resumed"
	if !suspend {
		// As `flux resume` does, ask for a reconciliation straight away.
		body["metadata"] = map[string]interface{}{"annotations": map[string]interface{}{requestedAtAnnotation: c.timestamp()}}
		message = "resumed and reconciliation requested"
	}
	updated, err := patch(ctx, res, ref.Name, body)
	if err != nil {
		return nil, err
	}
	return &MutationOutputs{Object: summarize(ref.Kind, updated), Message: message, RevertedByController: reverted, RevertReason: reason}, nil
}

// suspendRevert tells whether the Kustomization that applies this object sets spec.suspend from Git.
// Flux applies with server-side apply, so it restores only the fields its manifests set: the field's
// owner in managedFields says whether the next apply undoes the change.
func suspendRevert(obj *unstructured.Unstructured) (bool, string) {
	managedBy := managedByOf(obj)
	if managedBy == nil || managedBy.Tool != "flux-kustomization" {
		return false, ""
	}
	for _, entry := range obj.GetManagedFields() {
		if !strings.HasPrefix(entry.Manager, "kustomize-controller") || entry.Operation != metav1.ManagedFieldsOperationApply || entry.FieldsV1 == nil {
			continue
		}
		var fields map[string]interface{}
		if err := json.Unmarshal(entry.FieldsV1.Raw, &fields); err != nil {
			continue
		}
		spec, _ := fields["f:spec"].(map[string]interface{})
		if _, owned := spec["f:suspend"]; owned {
			return true, fmt.Sprintf("Flux Kustomization %s sets spec.suspend on this object from Git, so its next apply will restore it; change it in that Kustomization's source or suspend %s instead", managedBy.Ref, managedBy.Ref)
		}
	}
	return false, ""
}
