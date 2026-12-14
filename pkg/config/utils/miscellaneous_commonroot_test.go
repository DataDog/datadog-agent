// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package utils

import (
	"testing"

	"github.com/stretchr/testify/assert"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
)

func TestConfFileDirectoryFollowsCommonRoot(t *testing.T) {
	defaultpaths.SetCommonRootForTest(t, "/opt/datadog-agent")

	mockConfig := configmock.New(t)
	mockConfig.SetConfigFile("")
	assert.Equal(t, "/opt/datadog-agent/etc", ConfFileDirectory(mockConfig))
}
