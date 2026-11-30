// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package resources

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/genresources"
)

const testUUID = "GPU-12345678-1234-5678-1234-111111111111"

type recordingSender struct{ payloads [][]byte }

func (r *recordingSender) EventPlatformEvent(payload []byte, track string) {
	if track != "genresources" {
		panic("incorrect event track")
	}
	r.payloads = append(r.payloads, payload)
}

func decodeEvent(t *testing.T, payload []byte) (*genresources.GenericResourceEvent, map[string]any) {
	t.Helper()
	var event genresources.GenericResourceEvent
	require.NoError(t, proto.Unmarshal(payload, &event))
	var fields map[string]any
	require.NoError(t, json.Unmarshal(event.Resource.FieldsJson, &fields))
	return &event, fields
}

func newTestPublisher(t *testing.T) *Publisher {
	t.Helper()
	p, err := NewPublisher(Options{TTL: 15 * time.Minute, MaxPerRun: 64})
	require.NoError(t, err)
	return p
}

func gpuSub(devices ...Device) Submission {
	items := make([]Resource, len(devices))
	for i, d := range devices {
		items[i] = d
	}
	return Submission{Type: TypeGPUDevice, Items: items, Healthy: true}
}

type stubResource struct {
	Type     string `json:"-"`
	Key      string `json:"key"`
	Hostname string `json:"hostname"`
	Payload  string `json:"payload,omitempty"`
}

func (s *stubResource) ResourceType() string { return s.Type }
func (s *stubResource) ResourceKey() string  { return strings.ToLower(s.Key) }

func TestPublisherEnvelopeAndRefresh(t *testing.T) {
	p := newTestPublisher(t)
	sender := &recordingSender{}
	now := time.Unix(1700000000, 123).UTC()
	clique := uint32(0)
	device := Device{Hostname: "canonical-host", UUID: strings.ToLower(testUUID), Model: "tesla_t4", FabricCliqueID: &clique}
	require.NoError(t, p.Publish(now, []Submission{gpuSub(device)}, sender))
	require.Len(t, sender.payloads, 1)
	event, fields := decodeEvent(t, sender.payloads[0])
	require.Equal(t, "integrations-core", event.Source)
	require.Equal(t, "gpu_device", event.Resource.Type)
	require.Equal(t, strings.ToLower(testUUID), event.Resource.Key)
	require.Equal(t, event.Resource.Key, fields["gpu_uuid"])
	require.Equal(t, "canonical-host", fields["hostname"])
	require.Equal(t, float64(0), fields["gpu_fabric_clique_id"])
	require.NotContains(t, fields, "gpu_peers")
	require.NotContains(t, fields, "gpu_numa_node")
	require.NotContains(t, fields, "memory_total_bytes")
	require.Equal(t, now, event.Resource.SeenAt.AsTime())
	require.Equal(t, now.Add(15*time.Minute), event.Resource.ExpireAt.AsTime())
	// Before minimum jittered refresh (0.9 * 3m45s = 3m22.5s): no republish.
	require.NoError(t, p.Publish(now.Add(3*time.Minute), []Submission{gpuSub(device)}, sender))
	require.Len(t, sender.payloads, 1)
	// After maximum jittered refresh (1.1 * 3m45s = 4m7.5s): republished.
	refreshAt := now.Add(5 * time.Minute)
	require.NoError(t, p.Publish(refreshAt, []Submission{gpuSub(device)}, sender))
	require.Len(t, sender.payloads, 2)
	refreshed, _ := decodeEvent(t, sender.payloads[1])
	require.Equal(t, refreshAt, refreshed.Resource.SeenAt.AsTime())
}

func TestPublisherChangesAndDroppedFields(t *testing.T) {
	p := newTestPublisher(t)
	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)
	d := Device{Hostname: "host", UUID: strings.ToLower(testUUID), Model: "tesla_t4", DriverVersion: "580.1"}
	require.NoError(t, p.Publish(now, []Submission{gpuSub(d)}, sender))
	d.DriverVersion = ""
	require.NoError(t, p.Publish(now.Add(time.Second), []Submission{gpuSub(d)}, sender))
	require.Len(t, sender.payloads, 2, "a dropped field is a change")
	_, fields := decodeEvent(t, sender.payloads[1])
	require.NotContains(t, fields, "gpu_driver_version")
	require.Equal(t, "tesla_t4", fields["gpu_device"])
	d.Model = "new_model"
	require.NoError(t, p.Publish(now.Add(2*time.Second), []Submission{gpuSub(d)}, sender))
	_, fields = decodeEvent(t, sender.payloads[2])
	require.Equal(t, "new_model", fields["gpu_device"])
	d.Hostname = "new-host"
	require.NoError(t, p.Publish(now.Add(3*time.Second), []Submission{gpuSub(d)}, sender))
	_, fields = decodeEvent(t, sender.payloads[3])
	require.Equal(t, "new-host", fields["hostname"])
	require.NoError(t, p.Publish(now.Add(4*time.Second), []Submission{gpuSub()}, sender))
	require.Empty(t, p.last)
	require.Len(t, sender.payloads, 4, "disappearance must not emit a tombstone")
}

func TestPublisherClearsFabricFieldsWhenDeviceLeavesPartition(t *testing.T) {
	p := newTestPublisher(t)
	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)
	clique := uint32(3)
	d := Device{
		Hostname: "host", UUID: strings.ToLower(testUUID), Model: "h100",
		FabricClusterUUID: "cluster-1", FabricCliqueID: &clique, NVLinkPartition: "cluster-1:3",
	}
	require.NoError(t, p.Publish(now, []Submission{gpuSub(d)}, sender))
	_, fields := decodeEvent(t, sender.payloads[0])
	require.Equal(t, "cluster-1:3", fields["gpu_nvlink_partition"])
	require.NotContains(t, fields, "nvlink_domain")

	d.FabricClusterUUID, d.FabricCliqueID, d.NVLinkPartition = "", nil, ""
	require.NoError(t, p.Publish(now.Add(time.Second), []Submission{gpuSub(d)}, sender))
	require.Len(t, sender.payloads, 2)
	_, fields = decodeEvent(t, sender.payloads[1])
	require.NotContains(t, fields, "gpu_fabric_cluster_uuid")
	require.NotContains(t, fields, "gpu_fabric_clique_id")
	require.NotContains(t, fields, "gpu_nvlink_partition")
	require.NotContains(t, fields, "nvlink_domain")
	require.Equal(t, "h100", fields["gpu_device"])
}

func TestPublisherReportsPayloadFailures(t *testing.T) {
	now := time.Unix(1700000000, 0)
	sender := &recordingSender{}
	p := newTestPublisher(t)
	err := p.Publish(now, []Submission{gpuSub(Device{Hostname: "host", UUID: testUUID, Model: strings.Repeat("x", maxFieldsBytes)})}, sender)
	require.ErrorContains(t, err, strings.ToLower(testUUID))
	require.ErrorContains(t, err, "exceeding limit")
	require.Empty(t, sender.payloads)
	require.NoError(t, p.Publish(now, []Submission{gpuSub(Device{Hostname: "host", UUID: testUUID})}, sender))
	require.Len(t, sender.payloads, 1, "failure must not mark the resource submitted")
}

func TestPublisherJoinsFailuresAndContinues(t *testing.T) {
	sender := &recordingSender{}
	p := newTestPublisher(t)
	oversized := strings.Repeat("x", maxFieldsBytes)
	err := p.Publish(time.Unix(1700000000, 0), []Submission{gpuSub(
		Device{Hostname: "host", UUID: "gpu-a", Model: oversized},
		Device{Hostname: "host", UUID: "gpu-b", Model: oversized},
		Device{Hostname: "host", UUID: "gpu-c"},
	)}, sender)
	require.ErrorContains(t, err, "gpu_device gpu-a:")
	require.ErrorContains(t, err, "gpu_device gpu-b:")
	require.Len(t, sender.payloads, 1)
	event, _ := decodeEvent(t, sender.payloads[0])
	require.Equal(t, "gpu-c", event.Resource.Key)
}

func TestPublisherTimingOptions(t *testing.T) {
	for _, options := range []Options{
		{TTL: -time.Minute, MaxPerRun: 64},
		{TTL: time.Minute, RefreshInterval: time.Minute, MaxPerRun: 64},
		{TTL: time.Minute, MaxPerRun: -1},
	} {
		_, err := NewPublisher(options)
		require.Error(t, err)
	}
	p, err := NewPublisher(Options{TTL: 8 * time.Minute, RefreshInterval: time.Minute, MaxPerRun: 2})
	require.NoError(t, err)
	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)
	devices := []Device{{Hostname: "host", UUID: "gpu-1"}, {Hostname: "host", UUID: "gpu-2"}, {Hostname: "host", UUID: "gpu-3"}}
	require.NoError(t, p.Publish(now, []Submission{gpuSub(devices...)}, sender))
	require.Len(t, sender.payloads, 2)
	event, _ := decodeEvent(t, sender.payloads[0])
	require.Equal(t, 8*time.Minute, event.Resource.ExpireAt.AsTime().Sub(event.Resource.SeenAt.AsTime()))
	require.NoError(t, p.Publish(now.Add(2*time.Minute), []Submission{gpuSub(devices[:2]...)}, sender))
	require.Len(t, sender.payloads, 4)
}

func TestPublisherBoundsSubmissionsWithoutStarvingDevices(t *testing.T) {
	p := newTestPublisher(t)
	sender := &recordingSender{}
	devices := make([]Device, 64+7)
	for i := range devices {
		devices[i].Hostname = "host"
		devices[i].UUID = fmt.Sprintf("GPU-12345678-1234-5678-1234-%012d", i+1)
	}
	now := time.Unix(1700000000, 0)
	require.NoError(t, p.Publish(now, []Submission{gpuSub(devices...)}, sender))
	require.Len(t, sender.payloads, 64)
	require.NoError(t, p.Publish(now.Add(time.Second), []Submission{gpuSub(devices...)}, sender))
	require.Len(t, sender.payloads, len(devices))
	seen := make(map[string]bool)
	for _, payload := range sender.payloads {
		event, _ := decodeEvent(t, payload)
		require.False(t, seen[event.Resource.Key])
		seen[event.Resource.Key] = true
	}
}

func TestPublisherMultiTypeDedup(t *testing.T) {
	p := newTestPublisher(t)
	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)

	nic := &stubResource{Type: "gpu_rdma_nic", Key: "shared-key", Hostname: "host", Payload: "v1"}
	sw := &stubResource{Type: "gpu_nvswitch", Key: "shared-key", Hostname: "host", Payload: "v1"}

	subs := []Submission{
		{Type: "gpu_rdma_nic", Items: []Resource{nic}, Healthy: true},
		{Type: "gpu_nvswitch", Items: []Resource{sw}, Healthy: true},
	}
	require.NoError(t, p.Publish(now, subs, sender))
	require.Len(t, sender.payloads, 2)
	// Same key across different types must be tracked independently.
	require.NoError(t, p.Publish(now.Add(time.Second), subs, sender))
	require.Len(t, sender.payloads, 2)

	// Changing one type republishes only that type.
	nic.Payload = "v2"
	require.NoError(t, p.Publish(now.Add(2*time.Second), subs, sender))
	require.Len(t, sender.payloads, 3)
	ev, fields := decodeEvent(t, sender.payloads[2])
	require.Equal(t, "gpu_rdma_nic", ev.Resource.Type)
	require.Equal(t, "v2", fields["payload"])
}

func TestPublisherPerTypePruning(t *testing.T) {
	p := newTestPublisher(t)
	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)

	nic := &stubResource{Type: "gpu_rdma_nic", Key: "nic-1", Hostname: "host", Payload: "v1"}
	require.NoError(t, p.Publish(now, []Submission{
		gpuSub(Device{Hostname: "host", UUID: "gpu-1"}),
		{Type: "gpu_rdma_nic", Items: []Resource{nic}, Healthy: true},
	}, sender))
	require.Len(t, sender.payloads, 2)

	// Publishing only gpu_device (with gpu-1 removed) prunes gpu-1, but leaves gpu_rdma_nic untouched.
	require.NoError(t, p.Publish(now.Add(time.Second), []Submission{gpuSub()}, sender))
	require.Len(t, sender.payloads, 2)
	require.Contains(t, p.last, resourceID{resourceType: "gpu_rdma_nic", key: "nic-1"})
	require.NotContains(t, p.last, resourceID{resourceType: TypeGPUDevice, key: "gpu-1"})

	// Re-submitting unchanged gpu_rdma_nic before refresh does not re-send it.
	require.NoError(t, p.Publish(now.Add(2*time.Second), []Submission{
		{Type: "gpu_rdma_nic", Items: []Resource{nic}, Healthy: true},
	}, sender))
	require.Len(t, sender.payloads, 2)
}

func TestPublisherUnhealthySubmissionKeepsStateAndCursor(t *testing.T) {
	p, err := NewPublisher(Options{TTL: 15 * time.Minute, MaxPerRun: 1})
	require.NoError(t, err)
	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)

	nic1 := &stubResource{Type: "gpu_rdma_nic", Key: "nic-1", Hostname: "host"}
	nic2 := &stubResource{Type: "gpu_rdma_nic", Key: "nic-2", Hostname: "host"}
	require.NoError(t, p.Publish(now, []Submission{
		{Type: "gpu_rdma_nic", Items: []Resource{nic1, nic2}, Healthy: true},
	}, sender))
	require.Len(t, sender.payloads, 1)
	cursorBefore := p.cursor

	// Healthy: false skips send, prune, and cursor movement.
	require.NoError(t, p.Publish(now.Add(time.Second), []Submission{
		{Type: "gpu_rdma_nic", Items: nil, Healthy: false},
	}, sender))
	require.Len(t, sender.payloads, 1)
	require.Contains(t, p.last, resourceID{resourceType: "gpu_rdma_nic", key: "nic-1"})
	require.Equal(t, cursorBefore, p.cursor)

	// When healthy again, nic-1 is still deduped and nic-2 is sent next.
	require.NoError(t, p.Publish(now.Add(2*time.Second), []Submission{
		{Type: "gpu_rdma_nic", Items: []Resource{nic1, nic2}, Healthy: true},
	}, sender))
	require.Len(t, sender.payloads, 2)
	ev, _ := decodeEvent(t, sender.payloads[1])
	require.Equal(t, "nic-2", ev.Resource.Key)
}

func TestPublisherSharedBudgetRotatesAcrossTypes(t *testing.T) {
	p, err := NewPublisher(Options{TTL: 15 * time.Minute, MaxPerRun: 2})
	require.NoError(t, err)
	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)

	// Pass gpu_rdma_nic before gpu_device; process-wide MaxPerRun=2 rotates across sorted (type, key).
	subs := []Submission{
		{
			Type: "gpu_rdma_nic",
			Items: []Resource{
				&stubResource{Type: "gpu_rdma_nic", Key: "nic-1", Hostname: "host"},
				&stubResource{Type: "gpu_rdma_nic", Key: "nic-2", Hostname: "host"},
			},
			Healthy: true,
		},
		gpuSub(
			Device{Hostname: "host", UUID: "gpu-1"},
			Device{Hostname: "host", UUID: "gpu-2"},
			Device{Hostname: "host", UUID: "gpu-3"},
		),
	}

	// Run 1: gpu-1, gpu-2 (budget 2).
	require.NoError(t, p.Publish(now, subs, sender))
	require.Len(t, sender.payloads, 2)

	// Run 2: gpu-3, nic-1 (cursor continues across types).
	require.NoError(t, p.Publish(now.Add(time.Second), subs, sender))
	require.Len(t, sender.payloads, 4)

	// Run 3: nic-2 (remaining item).
	require.NoError(t, p.Publish(now.Add(2*time.Second), subs, sender))
	require.Len(t, sender.payloads, 5)

	expectedOrder := []struct{ typ, key string }{
		{TypeGPUDevice, "gpu-1"},
		{TypeGPUDevice, "gpu-2"},
		{TypeGPUDevice, "gpu-3"},
		{"gpu_rdma_nic", "nic-1"},
		{"gpu_rdma_nic", "nic-2"},
	}
	for i, exp := range expectedOrder {
		ev, _ := decodeEvent(t, sender.payloads[i])
		require.Equal(t, exp.typ, ev.Resource.Type)
		require.Equal(t, exp.key, ev.Resource.Key)
	}
}

func TestPublisherRefreshJitterBoundsAndDeterminism(t *testing.T) {
	interval := 100 * time.Second
	minAllowed := interval - interval/10
	maxAllowed := interval + interval/10

	seen := make(map[time.Duration]struct{})
	for i := range 32 {
		id := resourceID{resourceType: "gpu_rdma_nic", key: fmt.Sprintf("nic-%02d", i)}
		j1 := refreshJitter(id, interval)
		j2 := refreshJitter(id, interval)
		require.Equal(t, j1, j2, "jitter must be deterministic for a key")
		actual := interval + j1
		require.GreaterOrEqual(t, actual, minAllowed)
		require.LessOrEqual(t, actual, maxAllowed)
		seen[j1] = struct{}{}
	}
	require.Greater(t, len(seen), 1, "jitter should spread keys rather than refresh in lockstep")
}

func TestPublisherValidationErrors(t *testing.T) {
	p := newTestPublisher(t)
	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)

	require.ErrorContains(t, p.Publish(now, []Submission{{Healthy: true}}, sender), "empty resource type")
	require.ErrorContains(t, p.Publish(now, []Submission{
		{Type: TypeGPUDevice, Healthy: true},
		{Type: TypeGPUDevice, Healthy: true},
	}, sender), "duplicate submission")
	require.ErrorContains(t, p.Publish(now, []Submission{
		{Type: TypeGPUDevice, Items: []Resource{nil}, Healthy: true},
	}, sender), "nil resource")
	var typedNil *Device
	err := p.Publish(now, []Submission{
		{Type: TypeGPUDevice, Items: []Resource{typedNil, Device{Hostname: "host", UUID: testUUID}}, Healthy: true},
	}, sender)
	require.ErrorContains(t, err, "nil resource")
	require.Len(t, sender.payloads, 1, "valid resources in the batch should still be published")
	ev, fields := decodeEvent(t, sender.payloads[0])
	require.Equal(t, strings.ToLower(testUUID), ev.Resource.Key)
	require.Equal(t, ev.Resource.Key, fields["gpu_uuid"])
	require.ErrorContains(t, p.Publish(now, []Submission{
		{Type: TypeGPUDevice, Items: []Resource{&stubResource{Type: "gpu_rdma_nic", Key: "nic-1"}}, Healthy: true},
	}, sender), "has type")
}

func TestPublicPythonWireFixture(t *testing.T) {
	// Generated with integrations-core's genericresource_pb2.py, not the Go
	// binding under test; protects the externally shared protobuf field numbers.
	payload, err := os.ReadFile("testdata/python_event.pb")
	require.NoError(t, err)
	event, fields := decodeEvent(t, payload)
	require.Equal(t, "agent", event.Source)
	require.Equal(t, "gpu_device", event.Resource.Type)
	require.Equal(t, strings.ToLower(testUUID), event.Resource.Key)
	require.Equal(t, "canonical-host", fields["hostname"])
	require.Equal(t, int64(1700000000), event.Resource.SeenAt.Seconds)
	require.Equal(t, int64(1700003600), event.Resource.ExpireAt.Seconds)
	roundTrip, err := proto.Marshal(event)
	require.NoError(t, err)
	require.Equal(t, payload, roundTrip)
}
