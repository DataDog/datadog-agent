// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package orchestrator

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	model "github.com/DataDog/agent-payload/v5/process"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/watcher"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	orchcfg "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

func TestIsRetryDue(t *testing.T) {
	now := time.Now()
	forbidden := watcher.NewSkipped(discovery.Target{}, errForbidden, now)
	notSynced := watcher.NewSkipped(discovery.Target{}, assert.AnError, now)
	got := []bool{
		isRetryDue(&watcher.Watcher{}, now.Add(skippedRetryInterval)),
		isRetryDue(forbidden, now.Add(skippedRetryInterval-time.Second)),
		isRetryDue(forbidden, now.Add(skippedRetryInterval)),
		isRetryDue(notSynced, now.Add(skippedRetryInterval)),
	}
	assert.Equal(t, []bool{false, false, true, false}, got, "only a forbidden collector is retried, once the interval passed")
}

func testObject(kind, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{}}
	u.SetAPIVersion("example.com/v1")
	u.SetKind(kind)
	u.SetNamespace("default")
	u.SetName(name)
	u.SetUID(types.UID("uid-" + name))
	u.SetResourceVersion("1")
	return u
}

func testCRD(name string) *unstructured.Unstructured {
	u := testObject("CustomResourceDefinition", name)
	u.SetAPIVersion("apiextensions.k8s.io/v1")
	u.SetNamespace("")
	u.Object["spec"] = map[string]interface{}{"group": "example.com", "versions": []interface{}{map[string]interface{}{"name": "v1", "served": true}}}
	u.Object["status"] = map[string]interface{}{"conditions": []interface{}{map[string]interface{}{"type": "Established", "status": "True"}}}
	return u
}

// payloadSender records the manifest payloads.
type payloadSender struct {
	sender.Sender
	payloads []*model.CollectorManifest
}

func (s *payloadSender) OrchestratorManifest(msgs []model.MessageBody, _ string) {
	for _, msg := range msgs {
		s.payloads = append(s.payloads, msg.(*model.CollectorManifest))
	}
}

// TestCollectAndSend follows the collectors while the API changes, and what the check sends for them.
func TestCollectAndSend(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTaggerWithOverrides(t, map[string]interface{}{"infrastructure_mode": "cloud_cost_only"})
	fakeTagger.SetGlobalTags([]string{"env:prod"}, nil, nil, nil)
	synctest.Test(t, func(t *testing.T) {
		orchestrator.KubernetesResourceCache.Flush()
		defer orchestrator.KubernetesResourceCache.Flush()

		widgets := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"}
		gadgets := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "gadgets"}
		rollouts := schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"}
		crds := schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{widgets: "WidgetList", gadgets: "GadgetList", rollouts: "RolloutList", crds: "CustomResourceDefinitionList"},
			testObject("Widget", "w1"), testObject("Widget", "w2"), testObject("Gadget", "g1"), testCRD("gadgets.example.com"))
		forbidden := true
		client.PrependReactor("list", "gadgets", func(k8stesting.Action) (bool, runtime.Object, error) {
			if forbidden {
				return true, nil, apierrors.NewForbidden(gadgets.GroupResource(), "", nil)
			}
			return false, nil, nil
		})
		// The rollouts come with the CRDs, so the check does not warn that it may not list them.
		client.PrependReactor("list", "rollouts", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(rollouts.GroupResource(), "", nil)
		})
		served := []metav1.APIResource{{Name: "widgets", Kind: "Widget", Namespaced: true}, {Name: "gadgets", Kind: "Gadget", Namespaced: true}}
		disco := discovery.New(func() ([]*metav1.APIResourceList, error) {
			return []*metav1.APIResourceList{
				{GroupVersion: "example.com/v1", APIResources: served},
				{GroupVersion: "argoproj.io/v1alpha1", APIResources: []metav1.APIResource{{Name: "rollouts", Kind: "Rollout", Namespaced: true}}},
				{GroupVersion: "apiextensions.k8s.io/v1", APIResources: []metav1.APIResource{{Name: "customresourcedefinitions", Kind: "CustomResourceDefinition"}}},
			}, nil
		})
		instance := &OrchestratorInstance{Collectors: []string{"customresourcedefinitions"}, CRDCollectors: []string{"example.com/v1/widgets", "example.com/v1/gadgets"}}
		set := newCollectorSet(instance, &apiserver.APIClient{DynamicCl: client, DynamicInformerCl: client}, disco, "cluster-id")
		defer set.Stop()
		manifests := newManifestSender(manifest.NewTagger(fakeTagger))
		cfg := &orchcfg.OrchestratorConfig{KubeClusterName: "cluster", MaxPerMessage: 100, MaxWeightPerMessageBytes: 1 << 20}
		require.NoError(t, manifests.Configure(cfg, []string{"check:tag"}, "cluster-id"))

		// sent is a manifest that a run sends, with the tags of its payload.
		type sent struct {
			UID     string
			Deleted bool
			Tags    []string
		}
		tags := []string{"check:tag", "env:prod", "infra_mode:cloud_cost_only"}
		run := func() (got []sent, warnings []string) {
			ms := &payloadSender{}
			removed, warnings := set.Refresh()
			manifests.SendDeleted(ms, removed)
			warnings = append(warnings, manifests.Send(ms, set.Sorted())...)
			for _, payload := range ms.payloads {
				for _, m := range payload.Manifests {
					got = append(got, sent{UID: m.Uid, Deleted: m.IsTerminated, Tags: payload.Tags})
				}
			}
			return got, warnings
		}
		assertSent := func(want, got []sent) {
			t.Helper()
			require.Empty(t, cmp.Diff(want, got, cmpopts.SortSlices(func(a, b sent) bool { return a.UID < b.UID })))
		}

		set.QueueDeletions(true)
		got, warnings := run()
		assertSent([]sent{{UID: "uid-gadgets.example.com", Tags: tags}, {UID: "uid-w1", Tags: tags}, {UID: "uid-w2", Tags: tags}}, got)
		require.Equal(t, []string{"Collector example.com/v1/gadgets is skipped: the check may not list this resource"}, warnings)

		// The permission is granted, and a skipped collector is tried again after a while.
		forbidden = false
		require.NoError(t, client.Resource(widgets).Namespace("default").Delete(t.Context(), "w1", metav1.DeleteOptions{}))
		time.Sleep(skippedRetryInterval)
		synctest.Wait()
		got, warnings = run()
		require.Empty(t, warnings)
		// The cache of sent manifests expired meanwhile, so the live objects are sent again.
		assertSent([]sent{{UID: "uid-g1", Tags: tags}, {UID: "uid-gadgets.example.com", Tags: tags}, {UID: "uid-w1", Deleted: true, Tags: tags}, {UID: "uid-w2", Tags: tags}}, got)

		// The CRD of the gadgets is removed with its objects, whose deletions are still sent.
		require.NoError(t, client.Resource(gadgets).Namespace("default").Delete(t.Context(), "g1", metav1.DeleteOptions{}))
		served = served[:1]
		require.NoError(t, client.Resource(crds).Delete(t.Context(), "gadgets.example.com", metav1.DeleteOptions{}))
		synctest.Wait()
		got, warnings = run()
		require.Empty(t, warnings)
		assertSent([]sent{{UID: "uid-g1", Deleted: true, Tags: tags}, {UID: "uid-gadgets.example.com", Deleted: true, Tags: tags}}, got)
		require.Len(t, set.Sorted(), 3)

		set.QueueDeletions(false)
		require.NoError(t, client.Resource(widgets).Namespace("default").Delete(t.Context(), "w2", metav1.DeleteOptions{}))
		synctest.Wait()
		require.Empty(t, set.Sorted()[2].TakeDeleted(), "the deletions are only queued on the leader")
	})
}

// TestCollectsLateSyncedCollector checks that a collector whose informer syncs after the timeout is skipped with a
// warning, then collected from the first run after the sync.
func TestCollectsLateSyncedCollector(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	synctest.Test(t, func(t *testing.T) {
		orchestrator.KubernetesResourceCache.Flush()
		defer orchestrator.KubernetesResourceCache.Flush()

		widgets := schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"}
		client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{widgets: "WidgetList"}, testObject("Widget", "w1"))
		// The permission check lists first and does not wait. The list of the informer waits until loaded closes.
		loaded := make(chan struct{})
		lists := 0
		client.PrependReactor("list", "widgets", func(k8stesting.Action) (bool, runtime.Object, error) {
			if lists++; lists > 1 {
				<-loaded
			}
			return false, nil, nil
		})
		disco := discovery.New(func() ([]*metav1.APIResourceList, error) {
			return []*metav1.APIResourceList{{GroupVersion: "example.com/v1", APIResources: []metav1.APIResource{{Name: "widgets", Kind: "Widget", Namespaced: true}}}}, nil
		})
		instance := &OrchestratorInstance{CRDCollectors: []string{"example.com/v1/widgets"}}
		set := newCollectorSet(instance, &apiserver.APIClient{DynamicCl: client, DynamicInformerCl: client}, disco, "cluster-id")
		defer set.Stop()
		manifests := newManifestSender(manifest.NewTagger(fakeTagger))
		cfg := &orchcfg.OrchestratorConfig{KubeClusterName: "cluster", MaxPerMessage: 100, MaxWeightPerMessageBytes: 1 << 20}
		require.NoError(t, manifests.Configure(cfg, nil, "cluster-id"))

		run := func() (uids []string, warnings []string) {
			ms := &payloadSender{}
			_, warnings = set.Refresh()
			warnings = append(warnings, manifests.Send(ms, set.Sorted())...)
			for _, payload := range ms.payloads {
				for _, m := range payload.Manifests {
					uids = append(uids, m.Uid)
				}
			}
			return uids, warnings
		}

		uids, warnings := run()
		require.Empty(t, uids)
		require.Len(t, warnings, 1)
		require.Contains(t, warnings[0], "Collector example.com/v1/widgets is skipped")

		close(loaded)
		synctest.Wait()
		uids, warnings = run()
		require.Empty(t, warnings)
		require.Equal(t, []string{"uid-w1"}, uids)
	})
}
