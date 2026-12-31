// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build ncm

package networkconfigmanagementimpl

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	demultiplexer "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/def"
	agentconfig "github.com/DataDog/datadog-agent/comp/core/config"
	hostnamemock "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	"github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/profile"
)

type senderOnlyDemux struct {
	demultiplexer.Component
	sender sender.Sender
}

func (d senderOnlyDemux) GetSender(checkid.ID) (sender.Sender, error) {
	return d.sender, nil
}

// The Agent always builds this component, so the constructor must not load the
// profiles: that would compile their regexes on hosts that do not use NCM.
func TestNewComponentDoesNotLoadProfiles(t *testing.T) {
	loads := 0
	original := profile.DefaultProfiles
	t.Cleanup(func() { profile.DefaultProfiles = original })
	profile.DefaultProfiles = func() profile.Map {
		loads++
		return profile.TestProfiles
	}

	hostname, _ := hostnamemock.NewMock("test-agent-host")
	comp, err := newComponent(Requires{
		Config:          agentconfig.NewMock(t),
		Logger:          logmock.New(t),
		Demux:           senderOnlyDemux{sender: new(mocksender.MockSender)},
		HostnameService: hostname,
	})
	require.NoError(t, err)
	assert.Zero(t, loads)

	require.NoError(t, comp.RegisterDevice(createTestDevice()))
	assert.Equal(t, 1, loads)
}

func TestResolveConfigsPerDeviceLimits(t *testing.T) {
	tests := []struct {
		name    string
		min     int
		max     int
		wantMin int
		wantMax int
	}{
		{
			name:    "within bounds, no adjustment",
			min:     3,
			max:     50,
			wantMin: 3,
			wantMax: 50,
		},
		{
			name:    "min below floor is raised to floor",
			min:     0,
			max:     50,
			wantMin: minConfigsPerDeviceFloor,
			wantMax: 50,
		},
		{
			name:    "min above max is lowered to max",
			min:     5,
			max:     2,
			wantMin: 2,
			wantMax: 2,
		},
		{
			name:    "max below floor is raised to floor",
			min:     3,
			max:     0,
			wantMin: minConfigsPerDeviceFloor,
			wantMax: minConfigsPerDeviceFloor,
		},
		{
			name:    "min above max is lowered to max, after max is floored",
			min:     5,
			max:     1,
			wantMin: minConfigsPerDeviceFloor,
			wantMax: minConfigsPerDeviceFloor,
		},
		{
			name:    "min and max equal, no adjustment",
			min:     4,
			max:     4,
			wantMin: 4,
			wantMax: 4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := logmock.New(t)
			gotMin, gotMax := resolveConfigsPerDeviceLimits(tt.min, tt.max, logger)
			assert.Equal(t, tt.wantMin, gotMin)
			assert.Equal(t, tt.wantMax, gotMax)
		})
	}
}
