// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package ecs

import (
	"testing"

	"github.com/stretchr/testify/require"

	model "github.com/DataDog/agent-payload/v5/process"
)

func TestChunk(t *testing.T) {
	var tasks []*model.ECSTask
	for _, arn := range []string{"a", "b", "c", "d", "e"} {
		tasks = append(tasks, &model.ECSTask{Arn: arn})
	}
	arns := func(chunks [][]*model.ECSTask) [][]string {
		var all [][]string
		for _, chunk := range chunks {
			var arns []string
			for _, task := range chunk {
				arns = append(arns, task.Arn)
			}
			all = append(all, arns)
		}
		return all
	}

	require.Nil(t, chunk(nil, nil, 2, 100))
	require.Equal(t, [][]string{{"a", "b"}, {"c", "d"}, {"e"}}, arns(chunk(tasks, []int{1, 1, 1, 1, 1}, 2, 100)), "count limit")
	require.Equal(t, [][]string{{"a"}, {"b", "c"}, {"d", "e"}}, arns(chunk(tasks, []int{8, 4, 4, 8, 1}, 5, 10)), "weight limit")
}
