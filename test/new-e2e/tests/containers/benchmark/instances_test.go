// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package benchmark

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func series(tags ...[]string) []map[string]string {
	sets := make([]map[string]string, len(tags))
	for i, t := range tags {
		sets[i] = TagSet(t)
	}
	return sets
}

func TestTagSet(t *testing.T) {
	assert.Equal(t, map[string]string{"host": "ip-10-1-57-22", "check_id": "7cc0", "image": "repo:tag"},
		TagSet([]string{"host:ip-10-1-57-22", "check_id:7cc0", "image:repo:tag"}))
}

func TestVerifyInstances(t *testing.T) {
	tests := []struct {
		name     string
		series   []map[string]string
		agents   int
		perAgent int
		wantErr  string
	}{{
		name: "one instance per node Agent",
		series: series(
			[]string{"host:node1", "check_id:kubelet"},
			[]string{"host:node2", "check_id:kubelet"},
			[]string{"host:node3", "check_id:kubelet"},
		),
		agents: 3, perAgent: 1,
	}, {
		name: "the shards of a runner",
		series: series(
			[]string{"host:runner", "check_id:a"},
			[]string{"host:runner", "check_id:b"},
			[]string{"host:runner", "check_id:c"},
			[]string{"host:runner", "check_id:d"},
		),
		agents: 1, perAgent: 4,
	}, {
		name:   "no check_id, as before DD_TELEMETRY_CHECKS_INSTANCE_ID",
		series: series([]string{"host:runner", "check_id:N/A"}),
		agents: 1, perAgent: 4,
		wantErr: "has no check_id tag",
	}, {
		name:   "check_id absent from the tag set",
		series: series([]string{"host:runner"}),
		agents: 1, perAgent: 2,
		wantErr: "has no check_id tag",
	}, {
		name: "no check_id needed for a single instance per Agent, as on released Agents",
		series: series(
			[]string{"host:node1", "check_id:N/A"},
			[]string{"host:node2"},
		),
		agents: 2, perAgent: 1,
	}, {
		name:   "no host",
		series: series([]string{"host:N/A", "check_id:a"}),
		agents: 1, perAgent: 1,
		wantErr: "has no host tag",
	}, {
		name: "a missing shard",
		series: series(
			[]string{"host:runner", "check_id:a"},
			[]string{"host:runner", "check_id:b"},
			[]string{"host:runner", "check_id:c"},
		),
		agents: 1, perAgent: 4,
		wantErr: "the Agent of runner reports the run times of 3 instance(s) of the check, want 4",
	}, {
		name: "a silent node Agent",
		series: series(
			[]string{"host:node1", "check_id:kubelet"},
			[]string{"host:node2", "check_id:kubelet"},
		),
		agents: 3, perAgent: 1,
		wantErr: "the run times come from 2 Agent(s), want 3",
	}, {
		name: "the shards spread over two runners",
		series: series(
			[]string{"host:runner1", "check_id:a"},
			[]string{"host:runner2", "check_id:b"},
		),
		agents: 1, perAgent: 2,
		wantErr: "the run times come from 2 Agent(s), want 1",
	}, {
		name:   "no data",
		agents: 1, perAgent: 1,
		wantErr: "the run times come from 0 Agent(s), want 1",
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := VerifyInstances(tt.series, tt.agents, tt.perAgent)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}
