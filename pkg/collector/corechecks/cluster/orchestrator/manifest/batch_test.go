// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package manifest

import (
	"testing"

	"github.com/stretchr/testify/require"

	model "github.com/DataDog/agent-payload/v5/process"
)

func TestBatch(t *testing.T) {
	var sent [][]string
	var groupID int32
	batch := NewBatch(Envelope{ClusterName: "cluster", ClusterID: "id"}, Limits{MaxCount: 2, MaxBytes: 10},
		func() int32 { groupID++; return groupID },
		func(body model.MessageBody) {
			payload := body.(*model.CollectorManifest)
			require.Equal(t, int32(len(sent)+1), payload.GroupId)
			require.Equal(t, int32(1), payload.GroupSize)
			var uids []string
			for _, m := range payload.Manifests {
				uids = append(uids, m.Uid)
			}
			sent = append(sent, uids)
		})
	manifest := func(uid string, size int) *model.Manifest {
		return &model.Manifest{Uid: uid, Content: make([]byte, size)}
	}

	batch.Add(manifest("a", 4), 0)
	batch.Add(manifest("b", 4), 0)
	batch.Add(manifest("c", 4), 0) // the count limit flushes a and b
	batch.Add(manifest("d", 8), 0) // the size limit flushes c
	batch.Add(manifest("e", 1), 100)
	batch.Add(manifest("f", 1), 0) // a budget change flushes e
	batch.Flush()
	batch.Flush()

	require.Equal(t, [][]string{{"a", "b"}, {"c"}, {"d"}, {"e"}, {"f"}}, sent)
}
