// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build trivy

package scanner

import (
	xos "github.com/aquasecurity/trivy/pkg/x/os"

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// removeTrivyTempDir removes the directory where Trivy writes the temporary
// files of this process. Trivy creates it once per process, so no scan may
// run after this.
func removeTrivyTempDir() {
	if err := xos.Cleanup(); err != nil {
		log.Warnf("failed to remove the temporary directory of Trivy: %v", err)
	}
}
