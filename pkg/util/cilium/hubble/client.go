// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package hubble provides a minimal gRPC client for the local Cilium Hubble
// observer API, along with a trimmed proto definition (hubble.proto) of the
// Flow message and Observer service copied from github.com/cilium/cilium
// (tag v1.17.4, Apache-2.0).
package hubble

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Client is a minimal client for the Hubble Observer gRPC API served on a
// local unix socket.
type Client struct {
	conn     *grpc.ClientConn
	observer ObserverClient
}

// NewClient creates a Client for the Hubble API listening on the given unix
// socket path. The gRPC connection is established lazily: connection errors
// surface on the first StreamDrops call, not here.
func NewClient(socketPath string) (*Client, error) {
	conn, err := grpc.NewClient("unix://"+socketPath, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("creating hubble client for %q: %w", socketPath, err)
	}
	return &Client{
		conn:     conn,
		observer: NewObserverClient(conn),
	}, nil
}

// Event types of flows (Cilium's pkg/monitor/api.MessageType*): decoded from
// datapath drop notifications, and from policy verdict notifications.
const (
	MessageTypeDrop          int32 = 1
	MessageTypePolicyVerdict int32 = 5
)

// StreamDrops opens a GetFlows stream over ctx that follows the DROPPED drop
// and policy verdict notifications observed from since on, or from now on if
// since is zero. Drops are a small fraction of all flows, so filtering
// server-side keeps the stream cheap, unlike streaming every flow.
//
// A since in the past replays the matching flows Hubble's ring buffer still
// holds, oldest first, before following new ones. Flows that the ring buffer
// no longer holds are skipped without notice.
//
// A packet denied by policy yields both notifications; only the policy
// verdict names the deny rules that matched (ingress_denied_by,
// egress_denied_by). Consumers count each packet from one of them.
//
// The stream also carries notices of lost events (GetLostEvents), which
// neither the filters nor since apply to: Hubble sends every notice between
// where it starts reading its ring buffer and the end, so a new stream can
// repeat notices an earlier one delivered, and consumers must tell them apart.
func (c *Client) StreamDrops(ctx context.Context, since time.Time) (Observer_GetFlowsClient, error) {
	if since.IsZero() {
		since = time.Now()
	}
	return c.observer.GetFlows(ctx, &GetFlowsRequest{
		Follow: true,
		Since:  timestamppb.New(since),
		Whitelist: []*FlowFilter{{
			Verdict:   []Verdict{Verdict_DROPPED},
			EventType: []*EventTypeFilter{{Type: MessageTypeDrop}, {Type: MessageTypePolicyVerdict}},
		}},
	})
}

// Close tears down the underlying gRPC connection.
func (c *Client) Close() error {
	return c.conn.Close()
}
