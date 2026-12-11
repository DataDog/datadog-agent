// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package remote implements a generic workloadmeta Collector that receives
// events from a remote workloadmeta server.
package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/mdlayher/vsock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"

	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/telemetry"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	grpcutil "github.com/DataDog/datadog-agent/pkg/util/grpc"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/system/socket"
)

const (
	noTimeout         = 0 * time.Minute
	streamRecvTimeout = 10 * time.Minute
)

var errWorkloadmetaStreamNotStarted = errors.New("workloadmeta stream not started")

// GrpcClient interface that represents a gRPC client for the remote workloadmeta.
type GrpcClient interface {
	// StreamEntities establishes the stream between the client and the remote gRPC server.
	StreamEntities(ctx context.Context) (Stream, error)
}

// Stream is an interface that represents a gRPC stream.
type Stream interface {
	// Recv returns a response of the gRPC server
	Recv() (interface{}, error)
}

// StreamHandler is an interface that defines a gRPC stream handler.
type StreamHandler interface {
	// Port returns the targeted port
	Port() int
	// Address returns the targeted address of the gRPC server.
	Address() string
	// IsEnabled returns if the feature is enabled
	IsEnabled() bool
	// Credentials
	Credentials() credentials.TransportCredentials
	// NewClient returns a client to connect to a remote gRPC server.
	NewClient(cc grpc.ClientConnInterface) GrpcClient
	// HandleResponse handles a response from the remote gRPC server.
	HandleResponse(store workloadmeta.Component, response interface{}) ([]workloadmeta.CollectorEvent, error)
	// HandleResync is called on resynchronization.
	HandleResync(store workloadmeta.Component, events []workloadmeta.CollectorEvent)
	// IsResyncComplete returns true if the given response marks the end of the
	// initial full-state snapshot. Implementations that don't support chunked
	// snapshots should always return true.
	IsResyncComplete(response interface{}) bool
}

// SocketPathProvider is optionally implemented by a StreamHandler whose server can also be
// reached on a unix socket. When SocketPath returns a non-empty path, the collector dials it
// while keeping Address() as the gRPC target (and so as the :authority used by TLS).
type SocketPathProvider interface {
	SocketPath() string
}

// GenericCollector is a generic remote workloadmeta collector with resync mechanisms.
type GenericCollector struct {
	CollectorID   string
	Catalog       workloadmeta.AgentType
	StreamHandler StreamHandler
	Config        pkgconfigmodel.Reader

	store        workloadmeta.Component
	resyncNeeded bool
	resyncEvents []workloadmeta.CollectorEvent

	client GrpcClient
	stream Stream

	streamCtx    context.Context
	streamCancel context.CancelFunc

	ctx    context.Context
	cancel context.CancelFunc

	IPC ipc.Component
}

// Start starts the generic collector
func (c *GenericCollector) Start(ctx context.Context, store workloadmeta.Component) error {
	if !c.StreamHandler.IsEnabled() {
		return fmt.Errorf("collector %s is not enabled", c.CollectorID)
	}

	c.store = store

	c.ctx, c.cancel = context.WithCancel(ctx)

	address := c.StreamHandler.Address()
	opts := []grpc.DialOption{grpc.WithContextDialer(c.dial)}

	opts = append(opts, grpc.WithTransportCredentials(c.StreamHandler.Credentials()))

	// Same max message size as core agent AgentSecure gRPC (impl-agent.BuildServer).
	maxMsgSize := c.Config.GetInt("cluster_agent.cluster_tagger.grpc_max_message_size")
	opts = append(opts, grpc.WithDefaultCallOptions(
		grpc.MaxCallRecvMsgSize(maxMsgSize),
		grpc.MaxCallSendMsgSize(maxMsgSize),
	))

	log.Infof("initializing remote collector with address: %s", address)

	conn, err := grpc.DialContext( //nolint:staticcheck // TODO (ASC) fix grpc.DialContext is deprecated
		c.ctx,
		address,
		opts...,
	)
	if err != nil {
		return err
	}

	c.client = c.StreamHandler.NewClient(conn)

	log.Info("remote workloadmeta initialized successfully")
	go c.Run()

	return nil
}

// Pull does nothing in workloadmeta collectors.
func (c *GenericCollector) Pull(context.Context) error {
	return nil
}

func (c *GenericCollector) startWorkloadmetaStream(maxElapsed time.Duration) error {
	expBackoff := backoff.NewExponentialBackOff()
	expBackoff.InitialInterval = 500 * time.Millisecond
	expBackoff.MaxInterval = 5 * time.Minute

	_, err := backoff.Retry(c.ctx, func() (any, error) {
		select {
		case <-c.ctx.Done():
			return nil, backoff.Permanent(errWorkloadmetaStreamNotStarted)
		default:
		}

		var err error

		c.streamCtx, c.streamCancel = context.WithCancel(
			metadata.NewOutgoingContext(
				c.ctx,
				metadata.MD{
					"authorization": []string{
						"Bearer " + c.IPC.GetAuthToken(), // TODO IPC: Remove this raw usage of the auth token
					},
				},
			),
		)

		c.stream, err = c.client.StreamEntities(c.streamCtx)
		if err != nil {
			// Cancel the context created for this failed attempt so it is not
			// leaked when the next retry overwrites c.streamCancel.
			c.streamCancel()
			log.Infof("unable to establish stream, will possibly retry: %s", err)
			return nil, err
		}

		log.Info("workloadmeta stream established successfully")
		return nil, nil
	}, backoff.WithBackOff(expBackoff), backoff.WithMaxElapsedTime(maxElapsed))
	return err
}

// Run will run the generic collector streaming loop
func (c *GenericCollector) Run() {
	recvWithoutTimeout := c.Config.GetBool("workloadmeta.remote.recv_without_timeout")

	// A server may end each stream at once, as on an unknown service or an
	// invalid token, so a new stream waits a delay that grows until a response.
	expBackoff := backoff.NewExponentialBackOff()
	expBackoff.MaxInterval = 5 * time.Minute
	var opened time.Time

	for {
		select {
		case <-c.ctx.Done():
			return
		default:
		}

		if c.stream == nil {
			if err := c.startWorkloadmetaStream(noTimeout); err != nil {
				// The collector context is canceled when the Agent stops.
				if c.ctx.Err() != nil {
					log.Debugf("stopped trying to start stream: %s", err)
					return
				}
				log.Warnf("error received trying to start stream: %s", err)
				continue
			}
			opened = time.Now()
		}

		var (
			response interface{}
			err      error
		)
		if recvWithoutTimeout {
			response, err = c.stream.Recv()
		} else {
			// A receive that times out runs on while the loop replaces
			// c.stream, so it reads a copy.
			stream := c.stream
			err = grpcutil.DoWithTimeout(func() error {
				var err error
				response, err = stream.Recv()
				return err
			}, streamRecvTimeout)
		}
		if err != nil {
			c.streamCancel()

			// when Recv() returns an error, the stream is aborted and the
			// contents of our store are considered out of sync. The stream must
			// be re-established. No events are notified to the store until the
			// connection is re-established.
			c.stream = nil
			c.resyncNeeded = true
			c.resyncEvents = nil

			if err != io.EOF {
				telemetry.RemoteClientErrors.Inc(c.CollectorID)
				// The collector context is canceled when the Agent stops, which
				// makes Recv fail with codes.Canceled: that is not a stream error.
				if c.ctx.Err() != nil {
					log.Debugf("remote workloadmeta stream closed on stop: %s", err)
				} else {
					log.Warnf("error received from remote workloadmeta: %s", err)
				}
			}

			// A stream that outlived the longest delay restarts the delays, as a
			// response does.
			if time.Since(opened) > expBackoff.MaxInterval {
				expBackoff.Reset()
			}
			select {
			case <-c.ctx.Done():
				return
			case <-time.After(expBackoff.NextBackOff()):
			}
			continue
		}
		expBackoff.Reset()

		collectorEvents, err := c.StreamHandler.HandleResponse(c.store, response)
		if err != nil {
			log.Warnf("error processing event received from remote workloadmeta: %s", err)
			continue
		}

		if c.resyncNeeded {
			c.resyncEvents = append(c.resyncEvents, collectorEvents...)
			if c.StreamHandler.IsResyncComplete(response) {
				c.StreamHandler.HandleResync(c.store, c.resyncEvents)
				c.resyncEvents = nil
				c.resyncNeeded = false
			}
		} else {
			c.store.Notify(collectorEvents)
		}
	}
}

// GetID gets the identifier for the generic collector
func (c *GenericCollector) GetID() string {
	return c.CollectorID
}

// GetTargetCatalog gets the catalog this collector should target
func (c *GenericCollector) GetTargetCatalog() workloadmeta.AgentType {
	return c.Catalog
}

// dial connects to the stream server: over vsock when vsock_addr is set, over the handler's
// unix socket when it implements SocketPathProvider, over unix when url is an absolute path,
// else over TCP.
func (c *GenericCollector) dial(_ context.Context, url string) (net.Conn, error) {
	if vsockAddr := c.Config.GetString("vsock_addr"); vsockAddr != "" {
		cid, err := socket.ParseVSockAddress(vsockAddr)
		if err != nil {
			return nil, err
		}
		return vsock.Dial(cid, uint32(c.StreamHandler.Port()), &vsock.Config{})
	} else if p, ok := c.StreamHandler.(SocketPathProvider); ok && p.SocketPath() != "" {
		return net.Dial("unix", p.SocketPath())
	} else if filepath.IsAbs(url) {
		return net.Dial("unix", url)
	}

	return net.Dial("tcp", url)
}
