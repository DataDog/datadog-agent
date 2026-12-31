// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package admission

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"golang.org/x/mod/semver"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/discovery"

	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const apiServerDiscoveryTimeout = 30 * time.Second

var errAdmissionV1Unsupported = errors.New("admissionregistration.k8s.io/v1 API is not supported by the Kubernetes API server (Kubernetes 1.16+ is required)")

// Delays of 1, 2, 4 then 8s until apiServerDiscoveryTimeout. Steps must be
// positive for Factor to apply; once Cap is reached the delay stays at 8s.
var apiServerDiscoveryBackoff = wait.Backoff{
	Duration: time.Second,
	Factor:   2,
	Jitter:   0.1,
	Steps:    4,
	Cap:      8 * time.Second,
}

type apiServerFeatures struct {
	nsSelectorEnabled        bool
	matchConditionsSupported bool
}

// discoverAPIServerFeatures retries because the admission controller is only
// started once: a transient apiserver error here would leave this process
// without one for its whole lifetime, even if it becomes the leader.
func discoverAPIServerFeatures(ctx context.Context, discoveryCl discovery.DiscoveryInterface) (apiServerFeatures, error) {
	ctx, cancel := context.WithTimeout(ctx, apiServerDiscoveryTimeout)
	defer cancel()

	dc := discovery.ToDiscoveryInterfaceWithContext(discoveryCl)
	var features apiServerFeatures
	var lastErr error
	err := apiServerDiscoveryBackoff.DelayFunc().Until(ctx, true, true, func(ctx context.Context) (bool, error) {
		features, lastErr = getAPIServerFeatures(ctx, dc)
		if lastErr != nil {
			if errors.Is(lastErr, errAdmissionV1Unsupported) {
				return false, lastErr
			}
			log.Warnf("Cannot discover the API server features needed by the admission controller, will retry: %v", lastErr)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return features, fmt.Errorf("cannot discover the API server features needed by the admission controller: %w", lastErr)
	}
	return features, nil
}

func getAPIServerFeatures(ctx context.Context, dc discovery.DiscoveryInterfaceWithContext) (apiServerFeatures, error) {
	var features apiServerFeatures
	serverVersion, err := dc.ServerVersionWithContext(ctx)
	if err != nil {
		return features, fmt.Errorf("cannot get Kubernetes version: %w", err)
	}
	if features.nsSelectorEnabled, err = useNamespaceSelector(serverVersion); err != nil {
		return features, err
	}
	features.matchConditionsSupported = supportsMatchConditions(serverVersion)
	if err := checkAdmissionV1Supported(ctx, dc); err != nil {
		return features, err
	}
	return features, nil
}

func checkAdmissionV1Supported(ctx context.Context, client discovery.ServerGroupsInterfaceWithContext) error {
	groups, err := client.ServerGroupsWithContext(ctx)
	if err != nil {
		return err
	}

	for _, group := range groups.Groups {
		if group.Name == "admissionregistration.k8s.io" {
			for _, version := range group.Versions {
				if version.Version == "v1" {
					return nil
				}
			}
			return errAdmissionV1Unsupported
		}
	}

	return errAdmissionV1Unsupported
}

// supportsMatchConditions returns whether Kubernetes server version supports match conditions.
// Returns true if Kubernetes version is 1.28+. Otherwise, returns false.
// Match conditions are in alpha in 1.27 but require a feature gate to be enabled. They are not supported in 1.26.
func supportsMatchConditions(serverVersion *version.Info) bool {
	if semver.IsValid(serverVersion.String()) && semver.Compare(serverVersion.String(), "v1.28.0") >= 0 {
		return true
	}
	log.Debugf("Match conditions are not supported in Kubernetes version %s", serverVersion.String())
	return false
}

// useNamespaceSelector returns whether we need to fallback to using namespace selector instead of object selector.
// Returns true if `namespace_selector_fallback` is enabled and k8s version is between 1.10 and 1.14 (included).
// Kubernetes 1.15+ supports object selectors.
func useNamespaceSelector(serverVersion *version.Info) (bool, error) {
	if !pkgconfigsetup.Datadog().GetBool("admission_controller.namespace_selector_fallback") {
		return false, nil
	}

	log.Infof("Got Kubernetes server version, major: %q - minor: %q", serverVersion.Major, serverVersion.Minor)

	return shouldFallback(serverVersion)
}

// shouldFallback is separated from useNamespaceSelector to ease testing.
func shouldFallback(v *version.Info) (bool, error) {
	if v.Major == "1" && len(v.Minor) >= 2 {
		minor, err := strconv.Atoi(v.Minor[:2])
		if err != nil {
			return false, fmt.Errorf("cannot parse server minor version %q: %w", v.Minor[:2], err)
		}

		if minor <= 14 && minor >= 10 {
			return true, nil
		}
	}

	return false, nil
}
