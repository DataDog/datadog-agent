// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package controllerimpl

import (
	"context"
	"time"

	"github.com/cenkalti/backoff/v7"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"

	"github.com/DataDog/datadog-agent/pkg/clusteragent/instrumentation"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	crdCheckInitialInterval = 5 * time.Second
	crdCheckMaxInterval     = 5 * time.Minute
	crdCheckMultiplier      = 2.0
	// crdCheckMaxElapsedTime of 0 retries until the CRD appears or the context is cancelled.
	crdCheckMaxElapsedTime = 0
)

// checkCRD classifies a CRD probe error: authorization failures are permanent,
// everything else (including NotFound while the CRD is being installed) is retried.
func checkCRD(check func() error) error {
	if err := check(); err != nil {
		if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
			log.Errorf("DatadogInstrumentation CRD check failed: not retryable: %s", err)
			return backoff.Permanent(err)
		}
		return err
	}
	return nil
}

// waitForInstrumentationCRD blocks until DatadogInstrumentation resources can be listed,
// a permanent error occurs, or ctx is cancelled.
func waitForInstrumentationCRD(ctx context.Context, dynamicClient dynamic.Interface) error {
	exp := &backoff.ExponentialBackOff{
		InitialInterval:     crdCheckInitialInterval,
		RandomizationFactor: 0,
		Multiplier:          crdCheckMultiplier,
		MaxInterval:         crdCheckMaxInterval,
	}
	exp.Reset()

	check := func() error {
		_, err := dynamicClient.Resource(instrumentation.DatadogInstrumentationGVR).List(ctx, metav1.ListOptions{Limit: 1})
		return err
	}

	attempt := 0
	_, err := backoff.Retry(ctx, func() (any, error) {
		err := checkCRD(check)
		if err != nil {
			attempt++
			if apierrors.IsNotFound(err) {
				log.Debugf("DatadogInstrumentation CRD missing (attempt=%d): will retry", attempt)
			} else {
				log.Debugf("DatadogInstrumentation CRD check failed transiently (attempt=%d): %v: will retry", attempt, err)
			}
		}
		return nil, err
	}, backoff.WithBackOff(exp), backoff.WithMaxElapsedTime(crdCheckMaxElapsedTime))
	return err
}
