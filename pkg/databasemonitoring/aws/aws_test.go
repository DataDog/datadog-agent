// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build ec2

package aws

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/rds/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMakeInstanceForwardTags(t *testing.T) {
	tag := func(key, value string) types.Tag {
		return types.Tag{Key: aws.String(key), Value: aws.String(value)}
	}

	testCases := []struct {
		name         string
		forwardTags  []string
		instanceTags []types.Tag
		cluster      *types.DBCluster
		expected     []string
	}{
		{
			name:         "no tags are forwarded by default",
			instanceTags: []types.Tag{tag("team", "payments")},
		},
		{
			name:         "only the configured keys are forwarded, sorted",
			forwardTags:  []string{"team", "environment", "missing"},
			instanceTags: []types.Tag{tag("team", "payments"), tag("cost-center", "42"), tag("environment", "production")},
			expected:     []string{"environment:production", "team:payments"},
		},
		{
			name:         "keys match case-insensitively and are lowercased, values are unchanged",
			forwardTags:  []string{"team", "TRIBE"},
			instanceTags: []types.Tag{tag("Team", "Payments"), tag("tribe", "money")},
			expected:     []string{"team:Payments", "tribe:money"},
		},
		{
			name:         "tags without a key or a value are ignored",
			forwardTags:  []string{"team", "tribe"},
			instanceTags: []types.Tag{{Value: aws.String("payments")}, {Key: aws.String("team")}, tag("tribe", "")},
		},
		{
			name:         "instance tags override cluster tags",
			forwardTags:  []string{"team", "tribe"},
			instanceTags: []types.Tag{tag("Team", "payments")},
			cluster:      &types.DBCluster{TagList: []types.Tag{tag("team", "platform"), tag("tribe", "money")}},
			expected:     []string{"team:payments", "tribe:money"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			instance, err := makeInstance(types.DBInstance{
				Endpoint: &types.Endpoint{Address: aws.String("my-endpoint")},
				Engine:   aws.String(postgresEngine),
				TagList:  tc.instanceTags,
			}, tc.cluster, Config{ForwardTags: tc.forwardTags})
			require.NoError(t, err)
			assert.Equal(t, tc.expected, instance.Tags)
		})
	}
}
