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
	t.Run("no-container-or-cgroup-id", func(t *testing.T) {
		p := New()
		p.AddTags([]string{"image_name:img", "image_tag:v1"})
		assert.Nil(t, p.GetWorkloadSelector())
	})

	t.Run("container-id-without-image-name", func(t *testing.T) {
		p := New()
		p.Metadata.ContainerID = "0123456789abcdef"
		assert.Nil(t, p.GetWorkloadSelector())
	})

	t.Run("container-id-with-image-tags", func(t *testing.T) {
		p := New()
		p.Metadata.ContainerID = "0123456789abcdef"
		p.AddTags([]string{"image_name:img", "image_tag:v1"})
		selector := p.GetWorkloadSelector()
		require.NotNil(t, selector)
		assert.Equal(t, cgroupModel.WorkloadSelector{Image: "img", Tag: "v1"}, *selector)
	})

	t.Run("cgroup-id-with-service-tags", func(t *testing.T) {
		p := New()
		p.Metadata.CGroupContext.CGroupID = "/system.slice/app.service"
		p.AddTags([]string{"service:app", "version:v2"})
		selector := p.GetWorkloadSelector()
		require.NotNil(t, selector)
		assert.Equal(t, cgroupModel.WorkloadSelector{Image: "app", Tag: "v2", IsCGroup: true}, *selector)
	})

	t.Run("preset-selector-without-metadata", func(t *testing.T) {
		preset := cgroupModel.WorkloadSelector{Image: "img", Tag: "*"}
		p := New(WithWorkloadSelector(preset))
		selector := p.GetWorkloadSelector()
		require.NotNil(t, selector)
		assert.Equal(t, preset, *selector)
	})
}
