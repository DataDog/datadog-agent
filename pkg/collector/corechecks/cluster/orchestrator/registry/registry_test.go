// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package registry

import (
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"

	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
)

// TestResourceEntries fails when an entry breaks an assumption of the collectors or of the collector bundle, which
// would otherwise skip or misread the entry without an error.
func TestResourceEntries(t *testing.T) {
	// addedWith maps each built-in collector to the collector that brings it, if any.
	addedWith := make(map[string]string)
	for _, r := range Resources() {
		if !r.IsCustomResource() {
			addedWith[r.Resource] = r.AddedWith
		}
	}

	var errs []string
	for _, r := range Resources() {
		name := r.Group + "/" + r.Resource
		if r.AddedWith != "" {
			// The collector bundle only adds the collectors that come with a selected one, not with another companion.
			if base, found := addedWith[r.AddedWith]; !found {
				errs = append(errs, fmt.Sprintf("%s comes with %s, which is not a built-in collector", name, r.AddedWith))
			} else if base != "" {
				errs = append(errs, fmt.Sprintf("%s comes with %s, which itself comes with %s", name, r.AddedWith, base))
			}
		}
		// GVR returns the watched resource whatever the version.
		if r.Watch.GVR != nil && len(r.Versions) > 1 {
			errs = append(errs, fmt.Sprintf("%s watches %s for each of its versions %v", name, r.Watch.GVR, r.Versions))
		}
		// The collector ignores the informer of an entry that has an event source.
		if r.Watch.Informer != nil && r.Watch.EventSource != nil {
			errs = append(errs, name+" has both an informer and an event source")
		}
	}
	if diff := cmp.Diff([]string(nil), errs); diff != "" {
		t.Errorf("invalid entries (-want +got):\n%s", diff)
	}
}

// TestManifestComparisons maps each built-in kind to the test that compares its manifests in both pipelines, so a kind
// added to the registry fails here until a row in that test and here compares it.
func TestManifestComparisons(t *testing.T) {
	const (
		typed   = "processors/k8s TestModelHandlersWiring"
		plain   = "processors/k8s TestPlainHandlersManifests"
		pods    = "processors/k8s TestPodManifests"
		cluster = "watcher TestClusterManifests"
		generic = "manifest TestBuilderUnstructured"
	)
	want := map[string]string{
		utilTypes.ClusterName: cluster,
		"clusterrolebindings": typed, "clusterroles": typed, "cronjobs": typed, "daemonsets": typed,
		"deployments": typed, "horizontalpodautoscalers": typed, "ingresses": typed, "jobs": typed,
		"limitranges": typed, "namespaces": typed, "networkpolicies": typed, "nodes": typed,
		"persistentvolumeclaims": typed, "persistentvolumes": typed, "poddisruptionbudgets": typed,
		"replicasets": typed, "rolebindings": typed, "roles": typed, "serviceaccounts": typed, "services": typed,
		"statefulsets": typed, "storageclasses": typed, "verticalpodautoscalers": typed,
		utilTypes.CrdName: plain, "configmaps": plain, "secrets": plain, utilTypes.HelmReleaseConfigMapName: plain,
		"pods": pods, utilTypes.TerminatedPodName: pods,
		// Without a typed processor, the existing pipeline sends these kinds as generic unstructured resources.
		"endpointslices": generic, utilTypes.MutatingWebhookConfigurationName: generic,
		utilTypes.ValidatingWebhookConfigurationName: generic,
	}

	got := map[string]string{}
	for _, r := range Resources() {
		if r.IsCustomResource() {
			continue
		}
		got[r.Resource] = want[r.Resource]
		// A kind without a typed processor can only be compared by the generic test.
		if r.NewProcessor == nil && got[r.Resource] != generic {
			got[r.Resource] = "not compared as a generic resource"
		}
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("manifest comparisons mismatch (-want +got):\n%s", diff)
	}
}
