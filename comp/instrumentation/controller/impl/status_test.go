// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package controllerimpl

import (
	"sync/atomic"
	"testing"

	datadoghq "github.com/DataDog/datadog-operator/api/datadoghq/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/DataDog/datadog-agent/pkg/clusteragent/instrumentation"
)

func TestConditionFromHandlerStatus(t *testing.T) {
	tests := []struct {
		name       string
		status     instrumentation.HandlerStatus
		generation int64
		want       metav1.Condition
	}{
		{
			name: "true condition",
			status: instrumentation.HandlerStatus{
				Type:    "ChecksReady",
				Status:  metav1.ConditionTrue,
				Reason:  "Configured",
				Message: "all checks configured",
			},
			generation: 3,
			want: metav1.Condition{
				Type:               "ChecksReady",
				Status:             metav1.ConditionTrue,
				Reason:             "Configured",
				Message:            "all checks configured",
				ObservedGeneration: 3,
			},
		},
		{
			name: "false condition",
			status: instrumentation.HandlerStatus{
				Type:    "APMReady",
				Status:  metav1.ConditionFalse,
				Reason:  "ValidationFailed",
				Message: "invalid config",
			},
			generation: 1,
			want: metav1.Condition{
				Type:               "APMReady",
				Status:             metav1.ConditionFalse,
				Reason:             "ValidationFailed",
				Message:            "invalid config",
				ObservedGeneration: 1,
			},
		},
		{
			name: "unknown condition",
			status: instrumentation.HandlerStatus{
				Type:    "ChecksReady",
				Status:  metav1.ConditionUnknown,
				Reason:  "NotImplemented",
				Message: "handler not yet implemented",
			},
			generation: 0,
			want: metav1.Condition{
				Type:               "ChecksReady",
				Status:             metav1.ConditionUnknown,
				Reason:             "NotImplemented",
				Message:            "handler not yet implemented",
				ObservedGeneration: 0,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := conditionFromHandlerStatus(tt.status, tt.generation)
			assert.Equal(t, tt.want.Type, got.Type)
			assert.Equal(t, tt.want.Status, got.Status)
			assert.Equal(t, tt.want.Reason, got.Reason)
			assert.Equal(t, tt.want.Message, got.Message)
			assert.Equal(t, tt.want.ObservedGeneration, got.ObservedGeneration)
		})
	}
}

func TestUpdateStatusConditions(t *testing.T) {
	scheme := fakeScheme()
	tests := []struct {
		name           string
		client         dynamic.Interface
		cr             *datadoghq.DatadogInstrumentation
		statuses       []instrumentation.HandlerStatus
		wantConditions []metav1.Condition
	}{
		{
			name:   "sets a single condition on the CR",
			client: dynamicfake.NewSimpleDynamicClient(scheme, newTestCR("ddi-1", "default", 1, nil)),
			cr:     newTestCR("ddi-1", "default", 1, nil),
			statuses: []instrumentation.HandlerStatus{
				{Type: "ChecksReady", Status: metav1.ConditionTrue, Reason: "OK", Message: "done"},
			},
			wantConditions: []metav1.Condition{
				{Type: "ChecksReady", Status: metav1.ConditionTrue, Reason: "OK", Message: "done", ObservedGeneration: 1},
			},
		},
		{
			name:   "sets multiple conditions",
			client: dynamicfake.NewSimpleDynamicClient(scheme, newTestCR("ddi-2", "default", 2, nil)),
			cr:     newTestCR("ddi-2", "default", 2, nil),
			statuses: []instrumentation.HandlerStatus{
				{Type: "ChecksReady", Status: metav1.ConditionTrue, Reason: "OK", Message: "checks ok"},
				{Type: "APMReady", Status: metav1.ConditionFalse, Reason: "Err", Message: "apm failed"},
			},
			wantConditions: []metav1.Condition{
				{Type: "ChecksReady", Status: metav1.ConditionTrue, Reason: "OK", Message: "checks ok", ObservedGeneration: 2},
				{Type: "APMReady", Status: metav1.ConditionFalse, Reason: "Err", Message: "apm failed", ObservedGeneration: 2},
			},
		},
		{
			name:   "skips statuses with empty type",
			client: dynamicfake.NewSimpleDynamicClient(scheme, newTestCR("ddi-3", "default", 1, nil)),
			cr:     newTestCR("ddi-3", "default", 1, nil),
			statuses: []instrumentation.HandlerStatus{
				{Type: "", Status: metav1.ConditionTrue, Reason: "OK", Message: "skip"},
				{Type: "ChecksReady", Status: metav1.ConditionTrue, Reason: "OK", Message: "keep"},
			},
			wantConditions: []metav1.Condition{
				{Type: "ChecksReady", Status: metav1.ConditionTrue, Reason: "OK", Message: "keep", ObservedGeneration: 1},
			},
		},
		{
			name:     "nil CR returns nil",
			client:   dynamicfake.NewSimpleDynamicClient(scheme),
			cr:       nil,
			statuses: []instrumentation.HandlerStatus{{Type: "ChecksReady", Status: metav1.ConditionTrue, Reason: "OK", Message: "ok"}},
		},
		{
			name:   "empty statuses returns no error",
			client: dynamicfake.NewSimpleDynamicClient(scheme, newTestCR("ddi-5", "default", 1, nil)),
			cr:     newTestCR("ddi-5", "default", 1, nil),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := updateStatusConditions(t.Context(), tt.client, tt.cr, tt.statuses)
			require.NoError(t, err)

			if tt.wantConditions == nil {
				return
			}

			got, err := tt.client.Resource(instrumentation.DatadogInstrumentationGVR).Namespace(tt.cr.Namespace).Get(t.Context(), tt.cr.Name, metav1.GetOptions{})
			require.NoError(t, err)

			latest := &datadoghq.DatadogInstrumentation{}
			require.NoError(t, instrumentation.UnstructuredIntoDatadogInstrumentation(got, latest))

			require.Len(t, latest.Status.Conditions, len(tt.wantConditions))
			for i, wantCond := range tt.wantConditions {
				gotCond := latest.Status.Conditions[i]
				assert.Equal(t, wantCond.Type, gotCond.Type)
				assert.Equal(t, wantCond.Status, gotCond.Status)
				assert.Equal(t, wantCond.Reason, gotCond.Reason)
				assert.Equal(t, wantCond.Message, gotCond.Message)
				assert.Equal(t, wantCond.ObservedGeneration, gotCond.ObservedGeneration)
			}
		})
	}
}

func TestUpdateStatusConditionsUpdatesExistingCondition(t *testing.T) {
	scheme := fakeScheme()
	cr := newTestCR("ddi-update", "default", 2, nil)
	cr.Status.Conditions = []metav1.Condition{
		{Type: "ChecksReady", Status: metav1.ConditionFalse, Reason: "Pending", Message: "not ready", ObservedGeneration: 1},
	}

	// Seed the fake client with the CR (including its existing conditions via unstructured)
	unstrObj := &unstructured.Unstructured{}
	require.NoError(t, instrumentation.UnstructuredFromDatadogInstrumentation(cr, unstrObj))
	// Ensure GVK is set for the fake client
	unstrObj.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   datadoghq.GroupVersion.Group,
		Version: datadoghq.GroupVersion.Version,
		Kind:    "DatadogInstrumentation",
	})

	client := dynamicfake.NewSimpleDynamicClient(scheme, unstrObj)

	statuses := []instrumentation.HandlerStatus{
		{Type: "ChecksReady", Status: metav1.ConditionTrue, Reason: "Configured", Message: "all good"},
	}

	err := updateStatusConditions(t.Context(), client, cr, statuses)
	require.NoError(t, err)

	got, err := client.Resource(instrumentation.DatadogInstrumentationGVR).Namespace("default").Get(t.Context(), "ddi-update", metav1.GetOptions{})
	require.NoError(t, err)

	latest := &datadoghq.DatadogInstrumentation{}
	require.NoError(t, instrumentation.UnstructuredIntoDatadogInstrumentation(got, latest))

	require.Len(t, latest.Status.Conditions, 1)
	cond := latest.Status.Conditions[0]
	assert.Equal(t, "ChecksReady", cond.Type)
	assert.Equal(t, metav1.ConditionTrue, cond.Status)
	assert.Equal(t, "Configured", cond.Reason)
	assert.Equal(t, "all good", cond.Message)
	assert.Equal(t, int64(2), cond.ObservedGeneration)
}

// unstructuredCR converts cr, status included, into an object the fake dynamic client can store.
func unstructuredCR(t *testing.T, cr *datadoghq.DatadogInstrumentation) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{}
	require.NoError(t, instrumentation.UnstructuredFromDatadogInstrumentation(cr, obj))
	obj.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   datadoghq.GroupVersion.Group,
		Version: datadoghq.GroupVersion.Version,
		Kind:    "DatadogInstrumentation",
	})
	return obj
}

func statusUpdates(client *dynamicfake.FakeDynamicClient) int {
	n := 0
	for _, action := range client.Actions() {
		if action.GetVerb() == "update" && action.GetSubresource() == "status" {
			n++
		}
	}
	return n
}

func liveConditions(t *testing.T, client dynamic.Interface, cr *datadoghq.DatadogInstrumentation) []metav1.Condition {
	t.Helper()
	got, err := client.Resource(instrumentation.DatadogInstrumentationGVR).Namespace(cr.Namespace).Get(t.Context(), cr.Name, metav1.GetOptions{})
	require.NoError(t, err)
	latest := &datadoghq.DatadogInstrumentation{}
	require.NoError(t, instrumentation.UnstructuredIntoDatadogInstrumentation(got, latest))
	return latest.Status.Conditions
}

func TestUpdateStatusConditionsSkipsWhenAlreadyWritten(t *testing.T) {
	statuses := []instrumentation.HandlerStatus{
		{Type: "ChecksReady", Status: metav1.ConditionTrue, Reason: "Configured", Message: "from this replica"},
	}
	written := []metav1.Condition{
		{Type: "ChecksReady", Status: metav1.ConditionTrue, Reason: "Configured", Message: "from another replica", ObservedGeneration: 2},
	}

	t.Run("cached CR already has the conditions", func(t *testing.T) {
		cr := newTestCR("ddi", "default", 2, nil)
		cr.Status.Conditions = written
		client := dynamicfake.NewSimpleDynamicClient(fakeScheme(), unstructuredCR(t, cr))

		require.NoError(t, updateStatusConditions(t.Context(), client, cr, statuses))
		assert.Empty(t, client.Actions(), "no API call when the cache shows the status is written")
	})

	t.Run("stale cache, live CR already has the conditions", func(t *testing.T) {
		live := newTestCR("ddi", "default", 2, nil)
		live.Status.Conditions = written
		client := dynamicfake.NewSimpleDynamicClient(fakeScheme(), unstructuredCR(t, live))
		cached := newTestCR("ddi", "default", 2, nil)

		require.NoError(t, updateStatusConditions(t.Context(), client, cached, statuses))
		assert.Zero(t, statusUpdates(client))
		assert.Equal(t, "from another replica", liveConditions(t, client, live)[0].Message)
	})

	t.Run("condition from an older generation is overwritten", func(t *testing.T) {
		cr := newTestCR("ddi", "default", 3, nil)
		cr.Status.Conditions = written
		client := dynamicfake.NewSimpleDynamicClient(fakeScheme(), unstructuredCR(t, cr))

		require.NoError(t, updateStatusConditions(t.Context(), client, cr, statuses))
		assert.Equal(t, 1, statusUpdates(client))
		got := liveConditions(t, client, cr)
		require.Len(t, got, 1)
		assert.Equal(t, "from this replica", got[0].Message)
		assert.Equal(t, int64(3), got[0].ObservedGeneration)
	})

	t.Run("live CR was recreated", func(t *testing.T) {
		live := newTestCR("ddi", "default", 1, nil)
		live.UID = "replacement"
		client := dynamicfake.NewSimpleDynamicClient(fakeScheme(), unstructuredCR(t, live))
		cached := newTestCR("ddi", "default", 5, nil)
		cached.UID = "original"

		require.NoError(t, updateStatusConditions(t.Context(), client, cached, statuses))
		assert.Zero(t, statusUpdates(client), "the replacement CR's own reconcile writes its status")
		assert.Empty(t, liveConditions(t, client, live))
	})

	t.Run("live CR has a newer generation", func(t *testing.T) {
		live := newTestCR("ddi", "default", 3, nil)
		client := dynamicfake.NewSimpleDynamicClient(fakeScheme(), unstructuredCR(t, live))
		cached := newTestCR("ddi", "default", 2, nil)

		require.NoError(t, updateStatusConditions(t.Context(), client, cached, statuses))
		assert.Zero(t, statusUpdates(client), "the reconcile of the newer generation writes its status")
	})
}

func TestUpdateStatusConditionsLosesRaceToAnotherReplica(t *testing.T) {
	cr := newTestCR("ddi", "default", 1, nil)
	client := dynamicfake.NewSimpleDynamicClient(fakeScheme(), unstructuredCR(t, cr))

	// The first status write loses the race: another replica writes its conditions just before,
	// so the API server rejects this one with a conflict.
	var attempts atomic.Int32
	client.PrependReactor("update", "datadoginstrumentations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "status" || attempts.Add(1) > 1 {
			return false, nil, nil
		}
		other := cr.DeepCopy()
		other.Status.Conditions = []metav1.Condition{
			{Type: "ChecksReady", Status: metav1.ConditionTrue, Reason: "Configured", Message: "from another replica", ObservedGeneration: 1},
		}
		if err := client.Tracker().Update(instrumentation.DatadogInstrumentationGVR, unstructuredCR(t, other), cr.Namespace); err != nil {
			return true, nil, err
		}
		return true, nil, apierrors.NewConflict(instrumentation.DatadogInstrumentationGVR.GroupResource(), cr.Name, nil)
	})

	statuses := []instrumentation.HandlerStatus{
		{Type: "ChecksReady", Status: metav1.ConditionTrue, Reason: "Configured", Message: "from this replica"},
	}
	require.NoError(t, updateStatusConditions(t.Context(), client, cr, statuses))

	assert.Equal(t, int32(1), attempts.Load(), "after the conflict, the re-fetch sees the status written and skips")
	got := liveConditions(t, client, cr)
	require.Len(t, got, 1)
	assert.Equal(t, "from another replica", got[0].Message)
}
