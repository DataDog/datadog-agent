// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package cluster

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
)

func TestIsLeaderIsFalseWithoutErrorWhenLeaderElectionIsOff(t *testing.T) {
	cfg := configmock.New(t)
	cfg.Set("leader_election", false, model.SourceFile)

	leader, err := IsLeader(cfg)

	require.NoError(t, err)
	assert.False(t, leader)
}
