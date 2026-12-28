// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hubble

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// fakeObserver implements the Observer service for tests.
type fakeObserver struct {
	UnimplementedObserverServer

	flow    *Flow
	request chan *GetFlowsRequest
}

func (s *fakeObserver) GetFlows(req *GetFlowsRequest, srv Observer_GetFlowsServer) error {
	s.request <- req
	if s.flow != nil {
		if err := srv.Send(&GetFlowsResponse{ResponseTypes: &GetFlowsResponse_Flow{Flow: s.flow}}); err != nil {
			return err
		}
	}
	// Block until the client goes away.
	<-srv.Context().Done()
	return nil
}

// startFakeObserver serves a fakeObserver on a new unix socket and returns a
// client connected to it.
func startFakeObserver(t *testing.T, srv *fakeObserver) *Client {
	t.Helper()
	// Not under t.TempDir(): sandboxed test runs refuse connections to unix
	// sockets in its nested directories.
	sockPath := filepath.Join(os.TempDir(), fmt.Sprintf("hubble-client-test-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { os.Remove(sockPath) })
	lis, err := net.Listen("unix", sockPath)
	require.NoError(t, err)

	grpcServer := grpc.NewServer()
	RegisterObserverServer(grpcServer, srv)
	go grpcServer.Serve(lis)
	t.Cleanup(grpcServer.Stop)

	client, err := NewClient(sockPath)
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	return client
}

func TestClientStreamDrops(t *testing.T) {
	requests := make(chan *GetFlowsRequest, 1)
	client := startFakeObserver(t, &fakeObserver{
		flow: &Flow{
			Verdict:          Verdict_DROPPED,
			TrafficDirection: TrafficDirection_INGRESS,
			Source:           &Endpoint{PodName: "web", Namespace: "default", Identity: 100},
			Destination:      &Endpoint{PodName: "db", Namespace: "default", Identity: 101},
		},
		request: requests,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := client.StreamDrops(ctx, time.Time{})
	require.NoError(t, err)
	resp, err := stream.Recv()
	require.NoError(t, err)

	flow := resp.GetFlow()
	require.NotNil(t, flow)
	assert.Equal(t, Verdict_DROPPED, flow.GetVerdict())
	assert.Equal(t, TrafficDirection_INGRESS, flow.GetTrafficDirection())
	assert.Equal(t, "web", flow.GetSource().GetPodName())
	assert.Equal(t, uint32(100), flow.GetSource().GetIdentity())
	assert.Equal(t, "db", flow.GetDestination().GetPodName())
	assert.Equal(t, uint32(101), flow.GetDestination().GetIdentity())

	select {
	case req := <-requests:
		assert.True(t, req.GetFollow(), "the client must follow the stream")
		assert.WithinDuration(t, time.Now(), req.GetSince().AsTime(), time.Minute,
			"a zero since starts the stream at the current time")
		require.Len(t, req.GetWhitelist(), 1)
		assert.Equal(t, []Verdict{Verdict_DROPPED}, req.GetWhitelist()[0].GetVerdict(),
			"the stream must only carry dropped flows")
		eventTypes := req.GetWhitelist()[0].GetEventType()
		require.Len(t, eventTypes, 2, "the stream must carry drop and policy verdict notifications only")
		assert.Equal(t, MessageTypeDrop, eventTypes[0].GetType())
		assert.Equal(t, MessageTypePolicyVerdict, eventTypes[1].GetType())
		assert.False(t, eventTypes[0].GetMatchSubType())
		assert.False(t, eventTypes[1].GetMatchSubType())
		assert.Empty(t, req.GetBlacklist())
	default:
		t.Fatal("the server never received a GetFlows request")
	}
}

// TestClientStreamDropsSince verifies that a given since is sent as is, so
// that a stream can resume where an earlier one stopped.
func TestClientStreamDropsSince(t *testing.T) {
	requests := make(chan *GetFlowsRequest, 1)
	client := startFakeObserver(t, &fakeObserver{request: requests})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	since := time.Date(2026, 11, 2, 0, 0, 0, 5, time.UTC)
	_, err := client.StreamDrops(ctx, since)
	require.NoError(t, err)

	select {
	case req := <-requests:
		assert.True(t, since.Equal(req.GetSince().AsTime()), "since %v, sent %v", since, req.GetSince().AsTime())
	case <-ctx.Done():
		t.Fatal("the server never received a GetFlows request")
	}
}

// TestGetFlowsResponseWireCompatibility guards the trimmed response against
// drift from the upstream Cilium proto: a notice of lost events and the
// response time decode through our trimmed definition, and the node name,
// which it leaves out, is ignored.
func TestGetFlowsResponseWireCompatibility(t *testing.T) {
	// Hand-encoded with upstream field numbers:
	//   lost_events = 3 (message, LostEvent{source=1, num_events_lost=2, cpu=3})
	//   node_name = 1000 (string, not in the trimmed definition)
	//   time = 1001 (message, Timestamp{seconds=1, nanos=2})
	upstreamBytes := []byte{
		0x1a, 0x08, // lost_events (field 3): 8 bytes
		0x08, 0x01, // source = PERF_EVENT_RING_BUFFER
		0x10, 0x07, // num_events_lost = 7
		0x1a, 0x02, // cpu (field 3): 2 bytes
		0x08, 0x02, // value = 2
		0xc2, 0x3e, 0x02, 'n', '1', // node_name (field 1000) = "n1"
		0xca, 0x3e, 0x04, // time (field 1001): 4 bytes
		0x08, 0x64, // seconds = 100
		0x10, 0x05, // nanos = 5
	}

	var resp GetFlowsResponse
	require.NoError(t, proto.Unmarshal(upstreamBytes, &resp))

	assert.Nil(t, resp.GetFlow())
	lost := resp.GetLostEvents()
	require.NotNil(t, lost)
	assert.Equal(t, LostEventSource_PERF_EVENT_RING_BUFFER, lost.GetSource())
	assert.Equal(t, uint64(7), lost.GetNumEventsLost())
	assert.Equal(t, int32(2), lost.GetCpu().GetValue())
	assert.True(t, time.Unix(100, 5).Equal(resp.GetTime().AsTime()), "time %v", resp.GetTime().AsTime())

	// A flow, field 1 of the same oneof, decodes as before.
	var flowResp GetFlowsResponse
	require.NoError(t, proto.Unmarshal([]byte{0x0a, 0x02, 0x10, 0x02}, &flowResp))
	assert.Equal(t, Verdict_DROPPED, flowResp.GetFlow().GetVerdict())
	assert.Nil(t, flowResp.GetLostEvents())
}

// TestFlowWireCompatibility guards the trimmed field numbers against drift
// from the upstream Cilium proto: a Flow encoded with the upstream field
// numbers decodes correctly through our trimmed definition.
func TestFlowWireCompatibility(t *testing.T) {
	// Hand-encoded with upstream field numbers:
	//   verdict = 2 (varint, DROPPED=2)
	//   source = 8 (message, Endpoint{pod_name=5, namespace=3})
	//   destination = 9 (message, Endpoint{pod_name=5})
	//   traffic_direction = 22 (varint, INGRESS=1)
	//   is_reply = 26 (message, BoolValue{value=1})
	//   IP = 5 (message, IP{source=1, destination=2})
	//   l4 = 6 (message, Layer4{TCP=1: TCP{destination_port=2}})
	//   drop_reason_desc = 25 (varint, POLICY_DENIED=133)
	//   ingress_denied_by = 21005 (message, Policy{name=1, namespace=2, kind=5})
	//   destination.workloads = 6 (message, Workload{name=1, kind=2})
	//   event_type = 19 (message, CiliumEventType{type=1})
	upstreamBytes := []byte{
		0x10, 0x02, // verdict = DROPPED
		0x42, 0x0e, // source (field 8): 14 bytes
		0x1a, 0x07, 'd', 'e', 'f', 'a', 'u', 'l', 't', // namespace = "default"
		0x2a, 0x03, 'w', 'e', 'b', // pod_name = "web"
		0x4a, 0x17, // destination (field 9): 23 bytes
		0x2a, 0x04, 'd', 'b', 'b', 'b', // pod_name = "dbbb"
		0x32, 0x0f, // workloads (field 6): 15 bytes
		0x0a, 0x01, 'a', // name = "a"
		0x12, 0x0a, 'D', 'e', 'p', 'l', 'o', 'y', 'm', 'e', 'n', 't', // kind = "Deployment"
		0xb0, 0x01, 0x01, // traffic_direction (field 22) = INGRESS
		0xd2, 0x01, 0x02, // is_reply (field 26): 2 bytes
		0x08, 0x01, // value = true
		0x2a, 0x14, // IP (field 5): 20 bytes
		0x0a, 0x08, '1', '0', '.', '0', '.', '0', '.', '1', // source = "10.0.0.1"
		0x12, 0x08, '1', '0', '.', '0', '.', '0', '.', '2', // destination = "10.0.0.2"
		0x32, 0x04, // l4 (field 6): 4 bytes
		0x0a, 0x02, // TCP (field 1): 2 bytes
		0x10, 0x50, // destination_port = 80
		0xc8, 0x01, 0x85, 0x01, // drop_reason_desc (field 25) = POLICY_DENIED (133)
		0xea, 0xa0, 0x0a, 0x0f, // ingress_denied_by (field 21005): 15 bytes
		0x0a, 0x04, 'd', 'e', 'n', 'y', // name = "deny"
		0x12, 0x02, 'n', 's', // namespace = "ns"
		0x2a, 0x03, 'C', 'N', 'P', // kind = "CNP"
		0x9a, 0x01, 0x02, // event_type (field 19): 2 bytes
		0x08, 0x01, // type = 1 (drop notification)
	}

	var flow Flow
	require.NoError(t, proto.Unmarshal(upstreamBytes, &flow))

	assert.Equal(t, Verdict_DROPPED, flow.GetVerdict())
	assert.Equal(t, TrafficDirection_INGRESS, flow.GetTrafficDirection())
	assert.Equal(t, "web", flow.GetSource().GetPodName())
	assert.Equal(t, "default", flow.GetSource().GetNamespace())
	assert.Equal(t, "dbbb", flow.GetDestination().GetPodName())
	require.NotNil(t, flow.GetIsReply())
	assert.True(t, flow.GetIsReply().GetValue())
	assert.Equal(t, "10.0.0.1", flow.GetIP().GetSource())
	assert.Equal(t, "10.0.0.2", flow.GetIP().GetDestination())
	assert.Equal(t, uint32(80), flow.GetL4().GetTCP().GetDestinationPort())
	assert.Equal(t, DropReason_POLICY_DENIED, flow.GetDropReasonDesc())
	require.Len(t, flow.GetIngressDeniedBy(), 1)
	assert.Equal(t, "deny", flow.GetIngressDeniedBy()[0].GetName())
	assert.Equal(t, "ns", flow.GetIngressDeniedBy()[0].GetNamespace())
	assert.Equal(t, "CNP", flow.GetIngressDeniedBy()[0].GetKind())
	require.Len(t, flow.GetDestination().GetWorkloads(), 1)
	assert.Equal(t, "a", flow.GetDestination().GetWorkloads()[0].GetName())
	assert.Equal(t, "Deployment", flow.GetDestination().GetWorkloads()[0].GetKind())
	assert.Equal(t, MessageTypeDrop, flow.GetEventType().GetType())

	// Round-tripping through our own definition preserves the fields.
	encoded, err := proto.Marshal(&flow)
	require.NoError(t, err)
	var roundTripped Flow
	require.NoError(t, proto.Unmarshal(encoded, &roundTripped))
	assert.Equal(t, flow.String(), roundTripped.String())
}
