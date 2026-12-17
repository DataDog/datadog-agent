// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package controllerimpl

import (
	"context"

	datadoghq "github.com/DataDog/datadog-operator/api/datadoghq/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"

	"github.com/DataDog/datadog-agent/pkg/clusteragent/instrumentation"
)

var metaDatadogInstrumentation = metav1.TypeMeta{
	Kind:       "DatadogInstrumentation",
	APIVersion: datadoghq.GroupVersion.String(),
}

func conditionFromHandlerStatus(status instrumentation.HandlerStatus, generation int64) metav1.Condition {
	return metav1.Condition{
		Type:               status.Type,
		Status:             status.Status,
		Reason:             status.Reason,
		Message:            status.Message,
		ObservedGeneration: generation,
	}
}

// updateStatusConditions writes the handler statuses for cr's generation to the CR status.
//
// Every Cluster Agent replica reconciles the CR and calls this, so the write is first-writer-wins
// per generation rather than leader-only:
//   - If the cached cr already has a status for this generation, nothing is sent.
//   - Otherwise the CR is fetched from the API server and checked again, because the informer
//     cache can lag behind another replica's write.
//   - The write is skipped if the fetched CR was recreated (different UID) or has a newer
//     generation; its own reconcile writes that status.
//   - The write carries the fetched resourceVersion. If another replica wrote in between, it
//     fails with a conflict, and the retry fetches again and sees the conditions already there.
func updateStatusConditions(ctx context.Context, client dynamic.Interface, cr *datadoghq.DatadogInstrumentation, statuses []instrumentation.HandlerStatus) error {
	if client == nil || cr == nil || len(statuses) == 0 {
		return nil
	}

	generation := cr.Generation
	if statusWritten(cr, generation) {
		return nil
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latestObj, err := client.Resource(instrumentation.DatadogInstrumentationGVR).Namespace(cr.Namespace).Get(ctx, cr.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}

		latest := &datadoghq.DatadogInstrumentation{}
		if err := instrumentation.UnstructuredIntoDatadogInstrumentation(latestObj, latest); err != nil {
			return err
		}

		// A recreated CR or newer spec must be reconciled before its status is written.
		if latest.UID != cr.UID || latest.Generation > generation {
			return nil
		}
		if statusWritten(latest, generation) {
			return nil
		}

		for _, status := range statuses {
			if status.Type == "" {
				continue
			}
			meta.SetStatusCondition(&latest.Status.Conditions, conditionFromHandlerStatus(status, generation))
		}

		statusObj := &datadoghq.DatadogInstrumentation{
			TypeMeta: metaDatadogInstrumentation,
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       latest.Namespace,
				Name:            latest.Name,
				ResourceVersion: latest.ResourceVersion,
			},
			Status: latest.Status,
		}
		unstructuredStatusObj := &unstructured.Unstructured{}
		if err := instrumentation.UnstructuredFromDatadogInstrumentation(statusObj, unstructuredStatusObj); err != nil {
			return err
		}
		_, err = client.Resource(instrumentation.DatadogInstrumentationGVR).Namespace(latest.Namespace).UpdateStatus(ctx, unstructuredStatusObj, metav1.UpdateOptions{})
		return err
	})
}

// statusWritten reports whether cr's status was already written for generation. A replica writes
// all its conditions in one update stamped with the same generation, so any one condition at that
// generation (or later) means the status was written.
func statusWritten(cr *datadoghq.DatadogInstrumentation, generation int64) bool {
	for _, condition := range cr.Status.Conditions {
		if condition.ObservedGeneration >= generation {
			return true
		}
	}
	return false
}
