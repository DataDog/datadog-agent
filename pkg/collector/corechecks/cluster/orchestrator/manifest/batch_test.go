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
	batch := NewBatch(Envelope{ClusterName: "cluster", ClusterID: "id"}, Limits{MaxCount: 2, MaxBytes: 14},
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
	// The serialized size counts the UID and the content with their field headers: 2 bytes each here.
	manifest := func(uid string, size int) *model.Manifest {
		m := &model.Manifest{Uid: uid, Content: make([]byte, size)}
		require.Equal(t, len(uid)+size+4, m.Size())
		return m
	}

	batch.Add(manifest("a", 2))
	batch.Add(manifest("b", 2))
	batch.Add(manifest("c", 2)) // the count limit flushes a and b
	batch.Add(manifest("d", 4)) // the size limit flushes c
	batch.Flush()
	batch.Flush()

	require.Equal(t, [][]string{{"a", "b"}, {"c"}, {"d"}}, sent)
}
