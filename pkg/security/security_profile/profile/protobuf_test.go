// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package profile

import (
	"bytes"
	"testing"
	"time"

	adprotov1 "github.com/DataDog/agent-payload/v5/cws/dumpsv1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	activity_tree "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree"
)

func TestUnattributedActivityRoundtrip(t *testing.T) {
	in := newProfileWithSelector(t)
	in.observedRollups = true
	in.versionContexts["v1"] = &VersionContext{}
	v1 := in.ActivityTree.GetOrInsertImageTag("v1")
	now := time.Now()
	ua := &activity_tree.ProcessNode{
		NodeBase: activity_tree.NewNodeBase(),
		Syscalls: map[int]*activity_tree.SyscallNode{42: activity_tree.NewSyscallNode(42, now, v1, activity_tree.Runtime)},
	}
	ua.AppendImageTagID(v1, now)
	in.ActivityTree.UnattributedActivity = ua

	assertDecoded := func(t *testing.T, out *Profile) {
		t.Helper()
		require.NotNil(t, out.ActivityTree.UnattributedActivity)
		assert.Empty(t, out.ActivityTree.ProcessNodes)
		assert.True(t, out.ActivityTree.UnattributedActivity.HasImageTag(out.ActivityTree.GetImageTagID("v1")))
		assert.Equal(t, []uint32{42}, out.ActivityTree.SyscallsByImageTagID()[out.ActivityTree.GetImageTagID("v1")])
	}

	t.Run("secdump", func(t *testing.T) {
		buf, err := in.EncodeSecDumpProtobuf()
		require.NoError(t, err)

		out := newProfileWithSelector(t)
		require.NoError(t, out.DecodeSecDumpProtobuf(bytes.NewReader(buf.Bytes())))
		assertDecoded(t, out)
	})

	t.Run("security profile", func(t *testing.T) {
		pp, err := profileToSecurityProfileProto(in)
		require.NoError(t, err)
		assert.Equal(t, []uint32{42}, pp.ProfileContexts["v1"].Syscalls, "the syscalls of a version include the unattributed ones")

		buf, err := in.EncodeSecurityProfileProtobuf()
		require.NoError(t, err)

		out := newProfileWithSelector(t)
		require.NoError(t, out.DecodeSecurityProfileProtobuf(bytes.NewReader(buf.Bytes())))
		assertDecoded(t, out)
	})
}

func TestProfileDumpTagsOrchClusterID(t *testing.T) {
	const clusterID = "87654321-4321-4321-4321-210987654321"

	t.Run("attaches orch_cluster_id when missing from version contexts", func(t *testing.T) {
		p := newProfileWithSelector(t)
		p.PrepareNewVersion("v1", []string{"image_name:nginx", "image_tag:v1"}, 2, 1)
		p.SetOrchClusterID(clusterID)

		assert.ElementsMatch(t, []string{
			"image_name:nginx",
			"image_tag:v1",
			"orch_cluster_id:" + clusterID,
		}, p.GetDumpTags())

		buf, err := p.EncodeSecDumpProtobuf()
		require.NoError(t, err)
		var decoded adprotov1.SecDump
		require.NoError(t, decoded.UnmarshalVT(buf.Bytes()))
		assert.Contains(t, decoded.Tags, "orch_cluster_id:"+clusterID)
	})

	t.Run("does not emit empty orch_cluster_id or duplicate existing one", func(t *testing.T) {
		p := newProfileWithSelector(t)
		p.PrepareNewVersion("v1", []string{"image_name:nginx", "image_tag:v1"}, 2, 1)
		p.SetOrchClusterID("")
		assert.ElementsMatch(t, []string{"image_name:nginx", "image_tag:v1"}, p.GetDumpTags())

		p.PrepareNewVersion("v1", []string{"orch_cluster_id:" + clusterID}, 2, 2)
		p.SetOrchClusterID(clusterID)
		count := 0
		for _, tag := range p.GetDumpTags() {
			if tag == "orch_cluster_id:"+clusterID {
				count++
			}
		}
		assert.Equal(t, 1, count)
	})
	t.Run("retains cluster ID when reloading a profile", func(t *testing.T) {
		dst := newProfileWithSelector(t)
		dst.SetOrchClusterID(clusterID)
		src := newProfileWithSelector(t)
		dst.LoadFromNewProfile(src)
		assert.Equal(t, []string{"orch_cluster_id:" + clusterID}, dst.GetDumpTags())

		src = newProfileWithSelector(t)
		src.SetOrchClusterID("source-id")
		dst.LoadFromNewProfile(src)
		assert.Equal(t, []string{"orch_cluster_id:source-id"}, dst.GetDumpTags())
	})

	t.Run("preserves the original cluster ID when transcoding a JSON dump", func(t *testing.T) {
		src := newProfileWithSelector(t)
		src.SetOrchClusterID(clusterID)
		encoded, err := src.EncodeJSON("")
		require.NoError(t, err)

		dst := newProfileWithSelector(t)
		require.NoError(t, dst.DecodeJSON(encoded))
		dst.SetOrchClusterID("local-id")
		encoded, err = dst.EncodeSecDumpProtobuf()
		require.NoError(t, err)
		var decoded adprotov1.SecDump
		require.NoError(t, decoded.UnmarshalVT(encoded.Bytes()))
		assert.Equal(t, []string{"orch_cluster_id:" + clusterID}, decoded.Tags)
	})

}
