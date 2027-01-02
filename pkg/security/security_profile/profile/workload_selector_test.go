// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package profile

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
)

func TestGetWorkloadSelector(t *testing.T) {
	t.Run("unset-selector", func(t *testing.T) {
		p := New()
		assert.Nil(t, p.GetWorkloadSelector())
	})

	t.Run("preset-selector-without-metadata", func(t *testing.T) {
		preset := cgroupModel.WorkloadSelector{Image: "img", Tag: "*"}
		p := New(WithWorkloadSelector(preset))
		selector := p.GetWorkloadSelector()
		require.NotNil(t, selector)
		assert.Equal(t, preset, *selector)
	})
}
