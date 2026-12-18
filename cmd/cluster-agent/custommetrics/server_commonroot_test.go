// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2017-present Datadog, Inc.

//go:build kubeapiserver && linux

package custommetrics

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
)

func TestDefaultCertDir(t *testing.T) {
	defaultpaths.SetCommonRootForTest(t, "")
	assert.Equal(t, "/etc/datadog-agent/certificates", defaultCertDir())

	defaultpaths.SetCommonRootForTest(t, "/opt/datadog-agent")
	assert.Equal(t, "/opt/datadog-agent/etc/certificates", defaultCertDir())
}
