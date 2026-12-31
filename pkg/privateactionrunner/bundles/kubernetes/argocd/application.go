// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_kubernetes_argocd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	typesv1 "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	support "github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundle-support/kubernetes"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/redact"
)

// applicationResource is the only resource this bundle reads or writes. Because it is fixed,
// the bundle does not consult private_action_runner.kubernetes_allowed_custom_resources,
// which gates the arbitrary-resource customresources bundle.
var applicationResource = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}

const (
	defaultNamespace = "argocd"
	initiatedBy      = "datadog-private-action-runner"

	refreshAnnotation  = "argocd.argoproj.io/refresh"
	trackingAnnotation = "argocd.argoproj.io/tracking-id"
	instanceLabel      = "app.kubernetes.io/instance"
	legacyArgoLabel    = "argocd.argoproj.io/instance"

	maxHistoryEntries = 10
)

var (
	errOperationInProgress = errors.New("another operation is already in progress on this application; wait for it to finish or terminate it first")
	errAutoSyncEnabled     = errors.New("auto-sync is enabled on this application, so Argo CD would sync it back to its target revision")
)

type clientProvider struct {
	client dynamic.Interface
}

func (c clientProvider) applications(credential *privateconnection.PrivateCredentials, namespace string) (dynamic.ResourceInterface, error) {
	client := c.client
	if client == nil {
		var err error
		client, err = support.DynamicKubeClient(credential)
		if err != nil {
			return nil, err
		}
	}
	return client.Resource(applicationResource).Namespace(namespace), nil
}

// ApplicationRef names one Argo CD Application. Namespace defaults to "argocd".
type ApplicationRef struct {
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
}

func (r ApplicationRef) normalize() (ApplicationRef, error) {
	if r.Name == "" {
		return r, errors.New("name is required")
	}
	if r.Namespace == "" {
		r.Namespace = defaultNamespace
	}
	return r, nil
}

// AutoSync is the application's automated sync policy.
type AutoSync struct {
	Enabled       bool  `json:"enabled"`
	Prune         bool  `json:"prune"`
	SelfHeal      bool  `json:"selfHeal"`
	RollbackAware *bool `json:"rollbackAware,omitempty"`
}

// HistoryEntry is one past deployment, which rollback takes by ID.
type HistoryEntry struct {
	ID         int64    `json:"id"`
	Revision   string   `json:"revision,omitempty"`
	Revisions  []string `json:"revisions,omitempty"`
	DeployedAt string   `json:"deployedAt,omitempty"`
}

// ManagedBy says what owns the Application object itself, so a caller can tell that a
// change to it (turning auto-sync off, for instance) is undone by a parent app-of-apps.
// Its fields follow the ManagedBy shape proposed for all mutating actions.
type ManagedBy struct {
	Tool       string   `json:"tool"`
	Ref        string   `json:"ref"`
	Confidence string   `json:"confidence"`
	Evidence   []string `json:"evidence"`
}

// ApplicationSummary is what callers need to decide on and verify a GitOps action.
type ApplicationSummary struct {
	Name                string            `json:"name"`
	Namespace           string            `json:"namespace"`
	Project             string            `json:"project,omitempty"`
	RepoURLs            []string          `json:"repoURLs,omitempty"`
	Paths               []string          `json:"paths,omitempty"`
	Charts              []string          `json:"charts,omitempty"`
	TargetRevisions     []string          `json:"targetRevisions,omitempty"`
	SyncStatus          string            `json:"syncStatus,omitempty"`
	SyncedRevision      string            `json:"syncedRevision,omitempty"`
	HealthStatus        string            `json:"healthStatus,omitempty"`
	AutoSync            AutoSync          `json:"autoSync"`
	OperationInProgress bool              `json:"operationInProgress"`
	OperationPhase      string            `json:"operationPhase,omitempty"`
	OperationMessage    string            `json:"operationMessage,omitempty"`
	History             []HistoryEntry    `json:"history,omitempty"`
	ManagedBy           *ManagedBy        `json:"managedBy,omitempty"`
	Labels              map[string]string `json:"labels,omitempty"`
	Annotations         map[string]string `json:"annotations,omitempty"`
	ResourceVersion     string            `json:"resourceVersion,omitempty"`
}

// MutationOutputs is returned by every action that changes an Application.
type MutationOutputs struct {
	Application          ApplicationSummary `json:"application"`
	Message              string             `json:"message"`
	RevertedByController bool               `json:"revertedByController"`
	RevertReason         string             `json:"revertReason,omitempty"`
}

func getApplication(ctx context.Context, apps dynamic.ResourceInterface, name string) (*unstructured.Unstructured, error) {
	app, err := apps.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("Argo CD application %q not found: %w", name, err)
		}
		return nil, err
	}
	return app, nil
}

// patchApplication applies a JSON merge patch guarded by the resourceVersion that was read,
// as Argo CD's own API does with Update, so a decision made on a stale read is never written.
func patchApplication(ctx context.Context, apps dynamic.ResourceInterface, app *unstructured.Unstructured, patch map[string]interface{}) (*unstructured.Unstructured, error) {
	metadata, _ := patch["metadata"].(map[string]interface{})
	if metadata == nil {
		metadata = map[string]interface{}{}
	}
	metadata["resourceVersion"] = app.GetResourceVersion()
	patch["metadata"] = metadata
	body, err := json.Marshal(patch)
	if err != nil {
		return nil, err
	}
	updated, err := apps.Patch(ctx, app.GetName(), typesv1.MergePatchType, body, metav1.PatchOptions{})
	if err != nil {
		if apierrors.IsConflict(err) {
			return nil, fmt.Errorf("the application changed while this action ran, so nothing was written; re-run the action: %w", err)
		}
		return nil, err
	}
	return updated, nil
}

func operationInProgress(app *unstructured.Unstructured) bool {
	op, found, _ := unstructured.NestedMap(app.Object, "operation")
	return found && op != nil
}

func autoSyncOf(app *unstructured.Unstructured) AutoSync {
	automated, found, _ := unstructured.NestedMap(app.Object, "spec", "syncPolicy", "automated")
	if !found || automated == nil {
		return AutoSync{}
	}
	enabled := true
	if v, ok := automated["enabled"].(bool); ok {
		enabled = v
	}
	prune, _ := automated["prune"].(bool)
	selfHeal, _ := automated["selfHeal"].(bool)
	result := AutoSync{Enabled: enabled, Prune: prune, SelfHeal: selfHeal}
	if v, ok := automated["rollbackAware"].(bool); ok {
		result.RollbackAware = &v
	}
	return result
}

// sources returns spec.sources, or spec.source as a one-element list.
func sources(app *unstructured.Unstructured) []map[string]interface{} {
	if list, found, _ := unstructured.NestedSlice(app.Object, "spec", "sources"); found && len(list) > 0 {
		result := make([]map[string]interface{}, 0, len(list))
		for _, s := range list {
			if m, ok := s.(map[string]interface{}); ok {
				result = append(result, m)
			}
		}
		return result
	}
	if source, found, _ := unstructured.NestedMap(app.Object, "spec", "source"); found {
		return []map[string]interface{}{source}
	}
	return nil
}

func isMultiSource(app *unstructured.Unstructured) bool {
	list, found, _ := unstructured.NestedSlice(app.Object, "spec", "sources")
	return found && len(list) > 0
}

func targetRevision(source map[string]interface{}) string {
	if rev, _ := source["targetRevision"].(string); rev != "" {
		return rev
	}
	return "HEAD"
}

func historyOf(app *unstructured.Unstructured) []map[string]interface{} {
	list, _, _ := unstructured.NestedSlice(app.Object, "status", "history")
	result := make([]map[string]interface{}, 0, len(list))
	for _, h := range list {
		if m, ok := h.(map[string]interface{}); ok {
			result = append(result, m)
		}
	}
	return result
}

func historyID(entry map[string]interface{}) (int64, bool) {
	switch v := entry["id"].(type) {
	case int64:
		return v, true
	case float64:
		return int64(v), true
	case int:
		return int64(v), true
	}
	return 0, false
}

func stringSlice(v interface{}) []string {
	list, _ := v.([]interface{})
	result := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			result = append(result, s)
		}
	}
	return result
}

// managedByOf finds the parent Application that deploys this one (app-of-apps).
// Annotation tracking is exact; the instance labels are also set by Helm and others, so they are a guess
// unless they name an Application that exists.
func managedByOf(app *unstructured.Unstructured) *ManagedBy {
	if value := app.GetAnnotations()[trackingAnnotation]; value != "" {
		if ref, ok := parentFromTrackingID(value, app.GetNamespace()); ok {
			return &ManagedBy{
				Tool:       "argocd",
				Ref:        ref.Namespace + "/" + ref.Name,
				Confidence: "certain",
				Evidence:   []string{"annotation " + trackingAnnotation + "=" + value},
			}
		}
	}
	for _, label := range []string{legacyArgoLabel, instanceLabel} {
		if value := app.GetLabels()[label]; value != "" && value != app.GetName() {
			ref := parentFromInstanceName(value, app.GetNamespace())
			return &ManagedBy{
				Tool:       "argocd",
				Ref:        ref.Namespace + "/" + ref.Name,
				Confidence: "likely",
				Evidence:   []string{"label " + label + "=" + value},
			}
		}
	}
	return nil
}

// parentFromTrackingID parses "<app>:<group>/<kind>:<namespace>/<name>".
func parentFromTrackingID(value, defaultNs string) (ApplicationRef, bool) {
	instance, _, found := strings.Cut(value, ":")
	if !found || instance == "" {
		return ApplicationRef{}, false
	}
	return parentFromInstanceName(instance, defaultNs), true
}

// parentFromInstanceName undoes Argo CD's InstanceName: "<namespace>_<name>" for an
// Application outside the control plane namespace, otherwise just "<name>".
func parentFromInstanceName(instance, defaultNs string) ApplicationRef {
	if ns, name, found := strings.Cut(instance, "_"); found && ns != "" && name != "" {
		return ApplicationRef{Namespace: ns, Name: name}
	}
	return ApplicationRef{Namespace: defaultNs, Name: instance}
}

// parentRevert reports whether the parent Application would restore this Application's spec,
// undoing a change to its sync policy. It returns an empty reason when it cannot tell or it would not.
func parentRevert(ctx context.Context, c clientProvider, credential *privateconnection.PrivateCredentials, app *unstructured.Unstructured) (bool, string) {
	managedBy := managedByOf(app)
	if managedBy == nil {
		return false, ""
	}
	ns, name, _ := strings.Cut(managedBy.Ref, "/")
	apps, err := c.applications(credential, ns)
	if err != nil {
		return false, ""
	}
	parent, err := apps.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, ""
		}
		return true, fmt.Sprintf("this application is deployed by Argo CD application %s (%s), which could not be read to check its sync policy: %v; change the application's definition in that app's source instead", managedBy.Ref, managedBy.Evidence[0], err)
	}
	parentSync := autoSyncOf(parent)
	if parentSync.Enabled && parentSync.SelfHeal {
		return true, fmt.Sprintf("this application is deployed by Argo CD application %s, which has auto-sync with self-heal on, so it will restore this application's spec; change it in %s's source or turn off auto-sync on %s first", managedBy.Ref, managedBy.Ref, managedBy.Ref)
	}
	if parentSync.Enabled {
		return true, fmt.Sprintf("this application is deployed by Argo CD application %s, which has auto-sync on, so its next sync will restore this application's spec; change it in %s's source or turn off auto-sync on %s first", managedBy.Ref, managedBy.Ref, managedBy.Ref)
	}
	return false, ""
}

func summarize(app *unstructured.Unstructured) ApplicationSummary {
	redact.ScrubUnstructured(app, redact.NewDefaultDataScrubber())
	summary := ApplicationSummary{
		Name:                app.GetName(),
		Namespace:           app.GetNamespace(),
		AutoSync:            autoSyncOf(app),
		OperationInProgress: operationInProgress(app),
		ManagedBy:           managedByOf(app),
		Labels:              app.GetLabels(),
		Annotations:         app.GetAnnotations(),
		ResourceVersion:     app.GetResourceVersion(),
	}
	summary.Project, _, _ = unstructured.NestedString(app.Object, "spec", "project")
	for _, source := range sources(app) {
		if v, _ := source["repoURL"].(string); v != "" {
			summary.RepoURLs = append(summary.RepoURLs, v)
		}
		if v, _ := source["path"].(string); v != "" {
			summary.Paths = append(summary.Paths, v)
		}
		if v, _ := source["chart"].(string); v != "" {
			summary.Charts = append(summary.Charts, v)
		}
		summary.TargetRevisions = append(summary.TargetRevisions, targetRevision(source))
	}
	summary.SyncStatus, _, _ = unstructured.NestedString(app.Object, "status", "sync", "status")
	summary.SyncedRevision, _, _ = unstructured.NestedString(app.Object, "status", "sync", "revision")
	summary.HealthStatus, _, _ = unstructured.NestedString(app.Object, "status", "health", "status")
	summary.OperationPhase, _, _ = unstructured.NestedString(app.Object, "status", "operationState", "phase")
	summary.OperationMessage, _, _ = unstructured.NestedString(app.Object, "status", "operationState", "message")

	history := historyOf(app)
	if len(history) > maxHistoryEntries {
		history = history[len(history)-maxHistoryEntries:]
	}
	for _, h := range history {
		id, _ := historyID(h)
		entry := HistoryEntry{ID: id, Revisions: stringSlice(h["revisions"])}
		entry.Revision, _ = h["revision"].(string)
		entry.DeployedAt, _ = h["deployedAt"].(string)
		summary.History = append(summary.History, entry)
	}
	return summary
}
