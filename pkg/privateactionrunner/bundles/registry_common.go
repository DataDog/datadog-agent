// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package privatebundles

import (
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/actions"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

var rootRoutedBundles = map[string]struct{}{
	"com.datadoghq.authoredscripts": {},
}

type Registry struct {
	Bundles map[string]types.Bundle
}

func (r *Registry) GetBundle(bundleID string) types.Bundle {
	if bundle := r.Bundles[bundleID]; bundle != nil {
		return bundle
	}

	rootBundleID := actions.GetRootBundle(bundleID)
	if _, ok := rootRoutedBundles[rootBundleID]; !ok {
		return nil
	}
	return r.Bundles[rootBundleID]
}
