// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package com_datadoghq_kubernetes_flux reconciles, suspends and resumes Flux objects
// through their custom resources, as the flux CLI does.
package com_datadoghq_kubernetes_flux

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	typesv1 "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	support "github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundle-support/kubernetes"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
	"github.com/DataDog/datadog-agent/pkg/redact"
)

const (
	defaultNamespace = "flux-system"

	requestedAtAnnotation = "reconcile.fluxcd.io/requestedAt"
	forceAtAnnotation     = "reconcile.fluxcd.io/forceAt"
	resetAtAnnotation     = "reconcile.fluxcd.io/resetAt"

	kustomizationNameLabel      = "kustomize.toolkit.fluxcd.io/name"
	kustomizationNamespaceLabel = "kustomize.toolkit.fluxcd.io/namespace"
	helmReleaseNameLabel        = "helm.toolkit.fluxcd.io/name"
	helmReleaseNamespaceLabel   = "helm.toolkit.fluxcd.io/namespace"
)

// kinds are the only resources this bundle touches. Because the set is fixed, it does not
// consult private_action_runner.kubernetes_allowed_custom_resources.
var kinds = map[string]schema.GroupVersionResource{
	"Kustomization":  {Group: "kustomize.toolkit.fluxcd.io", Version: "v1", Resource: "kustomizations"},
	"HelmRelease":    {Group: "helm.toolkit.fluxcd.io", Version: "v2", Resource: "helmreleases"},
	"GitRepository":  {Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "gitrepositories"},
	"HelmRepository": {Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "helmrepositories"},
	"HelmChart":      {Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "helmcharts"},
	"OCIRepository":  {Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "ocirepositories"},
	"Bucket":         {Group: "source.toolkit.fluxcd.io", Version: "v1", Resource: "buckets"},
}

func kindNames() string {
	names := make([]string, 0, len(kinds))
	for k := range kinds {
		names = append(names, k)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

type clientProvider struct {
	client dynamic.Interface
	now    func() time.Time
}

func (c clientProvider) resource(credential *privateconnection.PrivateCredentials, kind, namespace string) (dynamic.ResourceInterface, error) {
	gvr, ok := kinds[kind]
	if !ok {
		return nil, fmt.Errorf("unsupported Flux kind %q; supported kinds are %s", kind, kindNames())
	}
	client := c.client
	if client == nil {
		var err error
		client, err = support.DynamicKubeClient(credential)
		if err != nil {
			return nil, err
		}
	}
	return client.Resource(gvr).Namespace(namespace), nil
}

func (c clientProvider) timestamp() string {
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	return now().UTC().Format(time.RFC3339Nano)
}

// ObjectRef names one Flux object. Namespace defaults to flux-system.
type ObjectRef struct {
	Kind      string `json:"kind,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
}

func (r ObjectRef) normalize() (ObjectRef, error) {
	if r.Kind == "" {
		return r, errors.New("kind is required; supported kinds are " + kindNames())
	}
	if _, ok := kinds[r.Kind]; !ok {
		return r, fmt.Errorf("unsupported Flux kind %q; supported kinds are %s", r.Kind, kindNames())
	}
	if r.Name == "" {
		return r, errors.New("name is required")
	}
	if r.Namespace == "" {
		r.Namespace = defaultNamespace
	}
	return r, nil
}

// ManagedBy names the Flux object that applies this one, following the ManagedBy shape
// proposed for all mutating actions.
type ManagedBy struct {
	Tool       string   `json:"tool"`
	Ref        string   `json:"ref"`
	Confidence string   `json:"confidence"`
	Evidence   []string `json:"evidence"`
}

// SourceRef is the source a Kustomization, HelmRelease or HelmChart reads from.
type SourceRef struct {
	Kind      string `json:"kind,omitempty"`
	Name      string `json:"name,omitempty"`
	Namespace string `json:"namespace,omitempty"`
}

// Summary is what callers need to decide on and verify a Flux action.
type Summary struct {
	Kind                   string            `json:"kind"`
	Name                   string            `json:"name"`
	Namespace              string            `json:"namespace"`
	Suspended              bool              `json:"suspended"`
	Ready                  string            `json:"ready,omitempty"`
	ReadyReason            string            `json:"readyReason,omitempty"`
	ReadyMessage           string            `json:"readyMessage,omitempty"`
	LastAppliedRevision    string            `json:"lastAppliedRevision,omitempty"`
	LastAttemptedRevision  string            `json:"lastAttemptedRevision,omitempty"`
	ArtifactRevision       string            `json:"artifactRevision,omitempty"`
	LastHandledReconcileAt string            `json:"lastHandledReconcileAt,omitempty"`
	SourceRef              *SourceRef        `json:"sourceRef,omitempty"`
	Path                   string            `json:"path,omitempty"`
	Chart                  string            `json:"chart,omitempty"`
	ManagedBy              *ManagedBy        `json:"managedBy,omitempty"`
	Labels                 map[string]string `json:"labels,omitempty"`
	Annotations            map[string]string `json:"annotations,omitempty"`
}

// MutationOutputs is returned by every action that changes a Flux object.
type MutationOutputs struct {
	Object               Summary `json:"object"`
	Message              string  `json:"message"`
	RevertedByController bool    `json:"revertedByController"`
	RevertReason         string  `json:"revertReason,omitempty"`
}

func get(ctx context.Context, res dynamic.ResourceInterface, ref ObjectRef) (*unstructured.Unstructured, error) {
	obj, err := res.Get(ctx, ref.Name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("Flux %s %s/%s not found: %w", ref.Kind, ref.Namespace, ref.Name, err)
		}
		return nil, err
	}
	return obj, nil
}

func patch(ctx context.Context, res dynamic.ResourceInterface, name string, body map[string]interface{}) (*unstructured.Unstructured, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return res.Patch(ctx, name, typesv1.MergePatchType, data, metav1.PatchOptions{})
}

func isSuspended(obj *unstructured.Unstructured) bool {
	suspended, _, _ := unstructured.NestedBool(obj.Object, "spec", "suspend")
	return suspended
}

func managedByOf(obj *unstructured.Unstructured) *ManagedBy {
	labels := obj.GetLabels()
	for _, owner := range []struct{ tool, nameLabel, nsLabel string }{
		{"flux-kustomization", kustomizationNameLabel, kustomizationNamespaceLabel},
		{"flux-helmrelease", helmReleaseNameLabel, helmReleaseNamespaceLabel},
	} {
		name := labels[owner.nameLabel]
		if name == "" {
			continue
		}
		ns := labels[owner.nsLabel]
		if ns == "" {
			ns = obj.GetNamespace()
		}
		return &ManagedBy{
			Tool:       owner.tool,
			Ref:        ns + "/" + name,
			Confidence: "certain",
			Evidence:   []string{"label " + owner.nameLabel + "=" + name},
		}
	}
	return nil
}

func summarize(kind string, obj *unstructured.Unstructured) Summary {
	redact.ScrubUnstructured(obj, redact.NewDefaultDataScrubber())
	s := Summary{
		Kind:        kind,
		Name:        obj.GetName(),
		Namespace:   obj.GetNamespace(),
		Suspended:   isSuspended(obj),
		ManagedBy:   managedByOf(obj),
		Labels:      obj.GetLabels(),
		Annotations: obj.GetAnnotations(),
	}
	conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conditions {
		cond, ok := c.(map[string]interface{})
		if !ok || cond["type"] != "Ready" {
			continue
		}
		s.Ready, _ = cond["status"].(string)
		s.ReadyReason, _ = cond["reason"].(string)
		s.ReadyMessage, _ = cond["message"].(string)
	}
	s.LastAppliedRevision, _, _ = unstructured.NestedString(obj.Object, "status", "lastAppliedRevision")
	s.LastAttemptedRevision, _, _ = unstructured.NestedString(obj.Object, "status", "lastAttemptedRevision")
	s.ArtifactRevision, _, _ = unstructured.NestedString(obj.Object, "status", "artifact", "revision")
	s.LastHandledReconcileAt, _, _ = unstructured.NestedString(obj.Object, "status", "lastHandledReconcileAt")
	s.Path, _, _ = unstructured.NestedString(obj.Object, "spec", "path")
	s.SourceRef = sourceRefOf(obj)
	if kind == "HelmRelease" {
		s.Chart, _, _ = unstructured.NestedString(obj.Object, "spec", "chart", "spec", "chart")
	} else {
		s.Chart, _, _ = unstructured.NestedString(obj.Object, "spec", "chart")
	}
	return s
}

// sourceRefOf reads spec.sourceRef (Kustomization, HelmChart) or spec.chart.spec.sourceRef
// (HelmRelease); the namespace defaults to the object's own.
func sourceRefOf(obj *unstructured.Unstructured) *SourceRef {
	ref, found, _ := unstructured.NestedMap(obj.Object, "spec", "sourceRef")
	if !found {
		ref, found, _ = unstructured.NestedMap(obj.Object, "spec", "chart", "spec", "sourceRef")
	}
	if !found {
		return nil
	}
	s := &SourceRef{}
	s.Kind, _ = ref["kind"].(string)
	s.Name, _ = ref["name"].(string)
	s.Namespace, _ = ref["namespace"].(string)
	if s.Namespace == "" {
		s.Namespace = obj.GetNamespace()
	}
	return s
}

type KubernetesFlux struct {
	actions map[string]types.Action
}

func NewKubernetesFlux() *KubernetesFlux {
	return newKubernetesFlux(clientProvider{})
}

func newKubernetesFlux(c clientProvider) *KubernetesFlux {
	return &KubernetesFlux{
		actions: map[string]types.Action{
			"getResource":   &GetResourceHandler{c},
			"listResources": &ListResourcesHandler{c},
			"reconcile":     &ReconcileHandler{c},
			"suspend":       &SuspendHandler{c},
			"resume":        &ResumeHandler{c},
		},
	}
}

func (h *KubernetesFlux) GetAction(actionName string) types.Action {
	return h.actions[actionName]
}
