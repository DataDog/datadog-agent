// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package workloadmeta implements the remote workloadmeta Collector.
package workloadmeta

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.uber.org/fx"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/grpclog"

	config "github.com/DataDog/datadog-agent/comp/core/config"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/internal/remote"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/proto"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	grpcutil "github.com/DataDog/datadog-agent/pkg/util/grpc"
)

const (
	collectorID = "remote-workloadmeta"
)

// These are the workloadmeta kinds that are supported by the remote
// workloadmeta collector.
//
// Not all of them are supported because the users of remote workloadmeta
// (security-agent, process-agent) don't need them, so sending them would be a
// waste of memory and bandwidth.
//
// In order to support a workloadmeta kind, we need to add its protobuf
// representation and also handle it in the functions that convert workloadmeta
// types to protobuf and vice versa.
var supportedKinds = []workloadmeta.Kind{
	workloadmeta.KindContainer,
	workloadmeta.KindContainerImageMetadata,
	workloadmeta.KindKubernetesPod,
	workloadmeta.KindECSTask,
	workloadmeta.KindProcess,
}

// Params defines the parameters of the remote workloadmeta collector.
type Params struct {
	Filter *workloadmeta.Filter
}

type dependencies struct {
	fx.In

	Params Params
	Config config.Component
	IPC    ipc.Component
}

type client struct {
	cl     pb.AgentSecureClient
	filter *workloadmeta.Filter
}

func (c *client) StreamEntities(ctx context.Context) (remote.Stream, error) {
	protoFilter, err := proto.ProtobufFilterFromWorkloadmetaFilter(c.filter)
	if err != nil {
		return nil, err
	}

	streamcl, err := c.cl.WorkloadmetaStreamEntities(
		ctx,
		&pb.WorkloadmetaStreamRequest{
			Filter: protoFilter,
		},
	)
	if err != nil {
		return nil, err
	}
	return &stream{cl: streamcl}, nil
}

type stream struct {
	cl pb.AgentSecure_WorkloadmetaStreamEntitiesClient
}

func (s *stream) Recv() (interface{}, error) {
	return s.cl.Recv()
}

type streamHandler struct {
	port   int
	ipc    ipc.Component
	filter *workloadmeta.Filter
	model.Reader
}

// NewCollector returns a CollectorProvider to build a remote workloadmeta collector, and an error if any.
func NewCollector(deps dependencies) (workloadmeta.CollectorProvider, error) {
	if filterHasUnsupportedKind(deps.Params.Filter) {
		return workloadmeta.CollectorProvider{}, errors.New("the filter specified contains unsupported kinds")
	}

	return workloadmeta.CollectorProvider{
		Collector: &remote.GenericCollector{
			CollectorID: collectorID,
			StreamHandler: &streamHandler{
				filter: deps.Params.Filter,
				ipc:    deps.IPC,
				Reader: deps.Config,
			},
			Catalog: workloadmeta.Remote,
			Config:  deps.Config,
			IPC:     deps.IPC,
		},
	}, nil
}

// GetFxOptions returns the FX framework options for the collector
func GetFxOptions() fx.Option {
	return fx.Provide(NewCollector)
}

func init() {
	// TODO(components): verify the grpclogin is initialized elsewhere and cleanup
	grpclog.SetLoggerV2(grpcutil.NewLogger())
}

func (s *streamHandler) Port() int {
	if s.port == 0 {
		return s.Reader.GetInt("cmd_port")
	}
	// for tests
	return s.port
}

func (s *streamHandler) Address() string {
	return fmt.Sprintf(":%d", s.Port())
}

// SocketPath returns the core agent CMD unix socket, if any. Address() is kept as the dial
// target so that the :authority and TLS server name are those of the TCP endpoint.
func (s *streamHandler) SocketPath() string {
	if s.port != 0 {
		// tests use a TCP port
		return ""
	}
	return s.Reader.GetString("cmd_socket_path")
}

func (s *streamHandler) Credentials() credentials.TransportCredentials {
	creds := credentials.NewTLS(s.ipc.GetTLSClientConfig())
	return creds
}

func (s *streamHandler) NewClient(cc grpc.ClientConnInterface) remote.GrpcClient {
	return &client{
		cl:     pb.NewAgentSecureClient(cc),
		filter: s.filter,
	}
}

// IsEnabled always return true for the remote workloadmeta because it uses the remote catalog
func (s *streamHandler) IsEnabled() bool {
	return true
}

func (s *streamHandler) HandleResponse(_ workloadmeta.Component, resp interface{}) ([]workloadmeta.CollectorEvent, error) {
	response, ok := resp.(*pb.WorkloadmetaStreamResponse)
	if !ok {
		return nil, errors.New("incorrect response type")
	}
	var collectorEvents []workloadmeta.CollectorEvent

	for _, protoEvent := range response.Events {
		workloadmetaEvent, err := proto.WorkloadmetaEventFromProtoEvent(protoEvent)
		if err != nil {
			return nil, err
		}

		collectorEvent := workloadmeta.CollectorEvent{
			Type:   workloadmetaEvent.Type,
			Source: workloadmeta.SourceRemoteWorkloadmeta,
			Entity: workloadmetaEvent.Entity,
		}

		collectorEvents = append(collectorEvents, collectorEvent)
	}

	return collectorEvents, nil
}

func (s *streamHandler) IsResyncComplete(response interface{}) bool {
	resp, ok := response.(*pb.WorkloadmetaStreamResponse)
	if !ok {
		return true
	}
	return resp.GetInitialSnapshotComplete()
}

func (s *streamHandler) HandleResync(store workloadmeta.Component, events []workloadmeta.CollectorEvent) {
	entities := make([]workloadmeta.Entity, 0, len(events))
	for _, event := range events {
		entities = append(entities, event.Entity)
	}
	// This should be the first response that we got from workloadmeta after
	// we lost the connection and specified that a re-sync is needed. So, at
	// this point we know that "entities" contains all the existing entities
	// in the store, because when a client subscribes to workloadmeta, the
	// first response is always a bundle of events with all the existing
	// entities in the store that match the filters specified (see
	// workloadmeta.Store#Subscribe).
	store.Reset(entities, workloadmeta.SourceRemoteWorkloadmeta)
}

func filterHasUnsupportedKind(filter *workloadmeta.Filter) bool {
	for _, kind := range filter.Kinds() {
		if !slices.Contains(supportedKinds, kind) {
			return true
		}
	}
	return false
}
