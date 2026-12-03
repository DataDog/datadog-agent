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

func newTestTypePublisher(t *testing.T, resourceType string, opts Options) *TypePublisher {
	t.Helper()
	tp, err := NewTypePublisher(resourceType, opts)
	require.NoError(t, err)
	return tp
}

type providerFunc func(now time.Time, sender Submitter) (bool, error)

func (f providerFunc) Publish(now time.Time, sender Submitter) (bool, error) {
	return f(now, sender)
}

type stubResource struct {
	Key      string `json:"key"`
	Hostname string `json:"hostname"`
	Payload  string `json:"payload,omitempty"`
}

func (s *stubResource) ResourceKey() string { return strings.ToLower(s.Key) }

func TestPublisherEnvelopeAndRefresh(t *testing.T) {
	p := newTestPublisher(t)
	tp := newTestTypePublisher(t, TypeGPUDevice, p.Options())
	p.RegisterProvider(PriorityGPUDevice, providerFunc(tp.PublishNext))
	sender := &recordingSender{}
	now := time.Unix(1700000000, 123).UTC()
	clique := uint32(0)
	device := Device{Hostname: "canonical-host", UUID: strings.ToLower(testUUID), Model: "tesla_t4", FabricCliqueID: &clique}
	require.NoError(t, SubmitTyped(tp, []Device{device}, true))
	require.NoError(t, p.Publish(now, sender))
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
	require.NoError(t, p.Publish(now.Add(3*time.Minute), sender))
	require.Len(t, sender.payloads, 1)
	// After maximum jittered refresh (1.1 * 3m45s = 4m7.5s): republished.
	refreshAt := now.Add(5 * time.Minute)
	require.NoError(t, p.Publish(refreshAt, sender))
	require.Len(t, sender.payloads, 2)
	refreshed, _ := decodeEvent(t, sender.payloads[1])
	require.Equal(t, refreshAt, refreshed.Resource.SeenAt.AsTime())
}

func TestPublisherChangesAndDroppedFields(t *testing.T) {
	p := newTestPublisher(t)
	tp := newTestTypePublisher(t, TypeGPUDevice, p.Options())
	p.RegisterProvider(PriorityGPUDevice, providerFunc(tp.PublishNext))
	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)
	d := Device{Hostname: "host", UUID: strings.ToLower(testUUID), Model: "tesla_t4", DriverVersion: "580.1"}
	require.NoError(t, SubmitTyped(tp, []Device{d}, true))
	require.NoError(t, p.Publish(now, sender))

	d.DriverVersion = ""
	require.NoError(t, SubmitTyped(tp, []Device{d}, true))
	require.NoError(t, p.Publish(now.Add(time.Second), sender))
	require.Len(t, sender.payloads, 2, "a dropped field is a change")
	_, fields := decodeEvent(t, sender.payloads[1])
	require.NotContains(t, fields, "gpu_driver_version")
	require.Equal(t, "tesla_t4", fields["gpu_device"])

	d.Model = "new_model"
	require.NoError(t, SubmitTyped(tp, []Device{d}, true))
	require.NoError(t, p.Publish(now.Add(2*time.Second), sender))
	_, fields = decodeEvent(t, sender.payloads[2])
	require.Equal(t, "new_model", fields["gpu_device"])

	d.Hostname = "new-host"
	require.NoError(t, SubmitTyped(tp, []Device{d}, true))
	require.NoError(t, p.Publish(now.Add(3*time.Second), sender))
	_, fields = decodeEvent(t, sender.payloads[3])
	require.Equal(t, "new-host", fields["hostname"])

	require.NoError(t, SubmitTyped(tp, []Device(nil), true))
	require.NoError(t, p.Publish(now.Add(4*time.Second), sender))
	require.Empty(t, tp.last)
	require.Len(t, sender.payloads, 4, "disappearance must not emit a tombstone")
}

func TestPublisherClearsFabricFieldsWhenDeviceLeavesPartition(t *testing.T) {
	p := newTestPublisher(t)
	tp := newTestTypePublisher(t, TypeGPUDevice, p.Options())
	p.RegisterProvider(PriorityGPUDevice, providerFunc(tp.PublishNext))
	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)
	clique := uint32(3)
	d := Device{
		Hostname: "host", UUID: strings.ToLower(testUUID), Model: "h100",
		FabricClusterUUID: "cluster-1", FabricCliqueID: &clique, NVLinkPartition: "cluster-1:3",
	}
	require.NoError(t, SubmitTyped(tp, []Device{d}, true))
	require.NoError(t, p.Publish(now, sender))
	_, fields := decodeEvent(t, sender.payloads[0])
	require.Equal(t, "cluster-1:3", fields["gpu_nvlink_partition"])
	require.NotContains(t, fields, "nvlink_domain")

	d.FabricClusterUUID, d.FabricCliqueID, d.NVLinkPartition = "", nil, ""
	require.NoError(t, SubmitTyped(tp, []Device{d}, true))
	require.NoError(t, p.Publish(now.Add(time.Second), sender))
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
	tp := newTestTypePublisher(t, TypeGPUDevice, p.Options())
	p.RegisterProvider(PriorityGPUDevice, providerFunc(tp.PublishNext))
	require.NoError(t, SubmitTyped(tp, []Device{{Hostname: "host", UUID: testUUID, Model: strings.Repeat("x", maxFieldsBytes)}}, true))
	err := p.Publish(now, sender)
	require.ErrorContains(t, err, strings.ToLower(testUUID))
	require.ErrorContains(t, err, "exceeding limit")
	require.Empty(t, sender.payloads)
	require.NoError(t, SubmitTyped(tp, []Device{{Hostname: "host", UUID: testUUID}}, true))
	require.NoError(t, p.Publish(now, sender))
	require.Len(t, sender.payloads, 1, "failure must not mark the resource submitted")
}

func TestPublisherJoinsFailuresAndContinues(t *testing.T) {
	sender := &recordingSender{}
	p := newTestPublisher(t)
	tp := newTestTypePublisher(t, TypeGPUDevice, p.Options())
	p.RegisterProvider(PriorityGPUDevice, providerFunc(tp.PublishNext))
	oversized := strings.Repeat("x", maxFieldsBytes)
	require.NoError(t, SubmitTyped(tp, []Device{
		{Hostname: "host", UUID: "gpu-a", Model: oversized},
		{Hostname: "host", UUID: "gpu-b", Model: oversized},
		{Hostname: "host", UUID: "gpu-c"},
	}, true))
	err := p.Publish(time.Unix(1700000000, 0), sender)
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
	tp := newTestTypePublisher(t, TypeGPUDevice, p.Options())
	p.RegisterProvider(PriorityGPUDevice, providerFunc(tp.PublishNext))
	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)
	devices := []Device{{Hostname: "host", UUID: "gpu-1"}, {Hostname: "host", UUID: "gpu-2"}, {Hostname: "host", UUID: "gpu-3"}}
	require.NoError(t, SubmitTyped(tp, devices, true))
	require.NoError(t, p.Publish(now, sender))
	require.Len(t, sender.payloads, 2)
	event, _ := decodeEvent(t, sender.payloads[0])
	require.Equal(t, 8*time.Minute, event.Resource.ExpireAt.AsTime().Sub(event.Resource.SeenAt.AsTime()))
	require.NoError(t, SubmitTyped(tp, devices[:2], true))
	require.NoError(t, p.Publish(now.Add(2*time.Minute), sender))
	require.Len(t, sender.payloads, 4)
}

func TestPublisherBoundsSubmissionsWithoutStarvingDevices(t *testing.T) {
	p := newTestPublisher(t)
	tp := newTestTypePublisher(t, TypeGPUDevice, p.Options())
	p.RegisterProvider(PriorityGPUDevice, providerFunc(tp.PublishNext))
	sender := &recordingSender{}
	devices := make([]Device, 64+7)
	for i := range devices {
		devices[i].Hostname = "host"
		devices[i].UUID = fmt.Sprintf("GPU-12345678-1234-5678-1234-%012d", i+1)
	}
	now := time.Unix(1700000000, 0)
	require.NoError(t, SubmitTyped(tp, devices, true))
	require.NoError(t, p.Publish(now, sender))
	require.Len(t, sender.payloads, 64)
	require.NoError(t, p.Publish(now.Add(time.Second), sender))
	require.Len(t, sender.payloads, len(devices))
	seen := make(map[string]bool)
	for _, payload := range sender.payloads {
		event, _ := decodeEvent(t, payload)
		require.False(t, seen[event.Resource.Key])
		seen[event.Resource.Key] = true
	}
}

func TestPublisherMultiTypeDedupAndPruning(t *testing.T) {
	p := newTestPublisher(t)
	gpuTP := newTestTypePublisher(t, TypeGPUDevice, p.Options())
	nicTP := newTestTypePublisher(t, "gpu_rdma_nic", p.Options())
	p.RegisterProvider(100, providerFunc(gpuTP.PublishNext))
	p.RegisterProvider(50, providerFunc(nicTP.PublishNext))
	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)

	nic := &stubResource{Key: "shared-key", Hostname: "host", Payload: "v1"}
	require.NoError(t, SubmitTyped(gpuTP, []Device{{Hostname: "host", UUID: "shared-key"}}, true))
	require.NoError(t, nicTP.Submit([]Resource{nic}, true))
	require.NoError(t, p.Publish(now, sender))
	require.Len(t, sender.payloads, 2)

	// Unchanged: deduped.
	require.NoError(t, p.Publish(now.Add(time.Second), sender))
	require.Len(t, sender.payloads, 2)

	// Pruning gpu_device leaves gpu_rdma_nic untouched.
	require.NoError(t, SubmitTyped(gpuTP, []Device(nil), true))
	require.NoError(t, p.Publish(now.Add(2*time.Second), sender))
	require.Empty(t, gpuTP.last)
	require.Contains(t, nicTP.last, "shared-key")

	// Changing nic republishes only nic.
	nic.Payload = "v2"
	require.NoError(t, nicTP.Submit([]Resource{nic}, true))
	require.NoError(t, p.Publish(now.Add(3*time.Second), sender))
	require.Len(t, sender.payloads, 3)
	ev, fields := decodeEvent(t, sender.payloads[2])
	require.Equal(t, "gpu_rdma_nic", ev.Resource.Type)
	require.Equal(t, "v2", fields["payload"])
}

func TestTypePublisherIncompleteSubmissionKeepsStateAndCursor(t *testing.T) {
	p, err := NewPublisher(Options{TTL: 15 * time.Minute, MaxPerRun: 1})
	require.NoError(t, err)
	nicTP := newTestTypePublisher(t, "gpu_rdma_nic", p.Options())
	p.RegisterProvider(50, providerFunc(nicTP.PublishNext))
	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)

	nic1 := &stubResource{Key: "nic-1", Hostname: "host"}
	nic2 := &stubResource{Key: "nic-2", Hostname: "host"}
	require.NoError(t, nicTP.Submit([]Resource{nic1, nic2}, true))
	require.NoError(t, p.Publish(now, sender))
	require.Len(t, sender.payloads, 1)
	cursorBefore := nicTP.cursor

	// Complete: false skips send, prune, and cursor movement.
	require.NoError(t, nicTP.Submit(nil, false))
	require.NoError(t, p.Publish(now.Add(time.Second), sender))
	require.Len(t, sender.payloads, 1)
	require.Contains(t, nicTP.last, "nic-1")
	require.Equal(t, cursorBefore, nicTP.cursor)

	// When complete again, nic-1 is still deduped and nic-2 is sent next.
	require.NoError(t, nicTP.Submit([]Resource{nic1, nic2}, true))
	require.NoError(t, p.Publish(now.Add(2*time.Second), sender))
	require.Len(t, sender.payloads, 2)
	ev, _ := decodeEvent(t, sender.payloads[1])
	require.Equal(t, "nic-2", ev.Resource.Key)
}

func TestPublisherPriorityDrainsHigherPriorityFirst(t *testing.T) {
	p, err := NewPublisher(Options{TTL: 15 * time.Minute, MaxPerRun: 3})
	require.NoError(t, err)
	gpuTP := newTestTypePublisher(t, TypeGPUDevice, p.Options())
	swTP := newTestTypePublisher(t, "gpu_nvswitch", p.Options())
	nicTP := newTestTypePublisher(t, "gpu_rdma_nic", p.Options())
	// Register out of order to prove priority controls drain order.
	p.RegisterProvider(0, providerFunc(nicTP.PublishNext))
	p.RegisterProvider(50, providerFunc(swTP.PublishNext))
	p.RegisterProvider(100, providerFunc(gpuTP.PublishNext))

	require.NoError(t, SubmitTyped(gpuTP, []Device{{Hostname: "host", UUID: "gpu-1"}, {Hostname: "host", UUID: "gpu-2"}}, true))
	require.NoError(t, swTP.Submit([]Resource{
		&stubResource{Key: "sw-1", Hostname: "host"},
		&stubResource{Key: "sw-2", Hostname: "host"},
	}, true))
	require.NoError(t, nicTP.Submit([]Resource{
		&stubResource{Key: "nic-1", Hostname: "host"},
		&stubResource{Key: "nic-2", Hostname: "host"},
	}, true))

	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)

	// Run 1 (budget 3): both gpu_device + 1 gpu_nvswitch.
	require.NoError(t, p.Publish(now, sender))
	require.Len(t, sender.payloads, 3)

	// Run 2 (budget 3): remaining gpu_nvswitch + both gpu_rdma_nic.
	require.NoError(t, p.Publish(now.Add(time.Second), sender))
	require.Len(t, sender.payloads, 6)

	expectedOrder := []struct{ typ, key string }{
		{TypeGPUDevice, "gpu-1"},
		{TypeGPUDevice, "gpu-2"},
		{"gpu_nvswitch", "sw-1"},
		{"gpu_nvswitch", "sw-2"},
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
		key := fmt.Sprintf("nic-%02d", i)
		j1 := refreshJitter("gpu_rdma_nic", key, interval)
		j2 := refreshJitter("gpu_rdma_nic", key, interval)
		require.Equal(t, j1, j2, "jitter must be deterministic for a key")
		actual := interval + j1
		require.GreaterOrEqual(t, actual, minAllowed)
		require.LessOrEqual(t, actual, maxAllowed)
		seen[j1] = struct{}{}
	}
	require.Greater(t, len(seen), 1, "jitter should spread keys rather than refresh in lockstep")
}

func TestTypePublisherValidationErrors(t *testing.T) {
	_, err := NewTypePublisher("", Options{TTL: time.Minute})
	require.ErrorContains(t, err, "empty")

	p := newTestPublisher(t)
	tp := newTestTypePublisher(t, TypeGPUDevice, p.Options())
	p.RegisterProvider(PriorityGPUDevice, providerFunc(tp.PublishNext))
	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)

	require.ErrorContains(t, tp.Submit([]Resource{nil}, true), "nil resource")
	var typedNil *Device
	err = tp.Submit([]Resource{typedNil, Device{Hostname: "host", UUID: testUUID}}, true)
	require.ErrorContains(t, err, "nil resource")
	require.NoError(t, p.Publish(now, sender))
	require.Len(t, sender.payloads, 1, "valid resources in the batch should still be published")
	ev, fields := decodeEvent(t, sender.payloads[0])
	require.Equal(t, strings.ToLower(testUUID), ev.Resource.Key)
	require.Equal(t, ev.Resource.Key, fields["gpu_uuid"])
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
