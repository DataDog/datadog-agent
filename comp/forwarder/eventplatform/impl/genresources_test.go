// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package eventplatformimpl

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	secretsnoopimpl "github.com/DataDog/datadog-agent/comp/core/secrets/noop-impl"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	"github.com/DataDog/datadog-agent/comp/logs-library/client"
	logshttp "github.com/DataDog/datadog-agent/comp/logs-library/client/http"
	gpuresources "github.com/DataDog/datadog-agent/pkg/gpu/resources"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/genresources"
	"google.golang.org/protobuf/proto"
)

type resourceSubmitter struct {
	forwarder eventplatform.Forwarder
	err       error
}

func (suite *EventPlatformForwarderTestSuite) TestGenResourcesQueueFull() {
	pipeline := &passthroughPipeline{in: make(chan *message.Message, 1), eventPlatformReceiver: suite.receiver}
	f := &defaultEventPlatformForwarder{pipelines: map[string]*passthroughPipeline{eventplatform.EventTypeGenResources: pipeline}}
	msg := message.NewMessage([]byte("resource"), nil, "", 0)
	suite.Require().NoError(f.SendEventPlatformEvent(msg, eventplatform.EventTypeGenResources))
	suite.ErrorContains(f.SendEventPlatformEvent(msg, eventplatform.EventTypeGenResources), "channel is full")
	suite.Len(f.Purge()[eventplatform.EventTypeGenResources], 1)
}

type idleStrategy struct{}

func (idleStrategy) Start() {}
func (idleStrategy) Stop()  {}

// A full pipeline that has a consumer reports ErrPipelineFull, so callers know to retry.
func (suite *EventPlatformForwarderTestSuite) TestQueueFullWithConsumerIsRetryable() {
	pipeline := &passthroughPipeline{in: make(chan *message.Message, 1), eventPlatformReceiver: suite.receiver, strategy: idleStrategy{}}
	f := &defaultEventPlatformForwarder{pipelines: map[string]*passthroughPipeline{eventplatform.EventTypeGenResources: pipeline}}
	msg := message.NewMessage([]byte("resource"), nil, "", 0)
	suite.Require().NoError(f.SendEventPlatformEvent(msg, eventplatform.EventTypeGenResources))

	err := f.SendEventPlatformEvent(msg, eventplatform.EventTypeGenResources)

	suite.ErrorIs(err, eventplatform.ErrPipelineFull)
	suite.ErrorContains(err, "eventType=genresources")
	suite.Len(f.Purge()[eventplatform.EventTypeGenResources], 1, "the rejected message must not be queued")
}

// Without a consumer (noop forwarder, `agent check`) the channel never drains: not retryable.
func (suite *EventPlatformForwarderTestSuite) TestQueueFullWithoutConsumerIsNotRetryable() {
	pipeline := &passthroughPipeline{in: make(chan *message.Message, 1), eventPlatformReceiver: suite.receiver}
	f := &defaultEventPlatformForwarder{pipelines: map[string]*passthroughPipeline{eventplatform.EventTypeGenResources: pipeline}}
	msg := message.NewMessage([]byte("resource"), nil, "", 0)
	suite.Require().NoError(f.SendEventPlatformEvent(msg, eventplatform.EventTypeGenResources))

	err := f.SendEventPlatformEvent(msg, eventplatform.EventTypeGenResources)

	suite.Error(err)
	suite.NotErrorIs(err, eventplatform.ErrPipelineFull)
}

func (suite *EventPlatformForwarderTestSuite) TestUnknownEventTypeIsNotRetryable() {
	f := &defaultEventPlatformForwarder{pipelines: map[string]*passthroughPipeline{}}
	err := f.SendEventPlatformEvent(message.NewMessage([]byte("x"), nil, "", 0), eventplatform.EventTypeGenResources)
	suite.ErrorContains(err, "unknown eventType")
	suite.NotErrorIs(err, eventplatform.ErrPipelineFull)
}

func (s *resourceSubmitter) EventPlatformEvent(payload []byte, track string) {
	s.err = s.forwarder.SendEventPlatformEvent(message.NewMessage(payload, nil, "", time.Now().UnixNano()), track)
}

func (suite *EventPlatformForwarderTestSuite) TestGPUResourcesProtobufHTTP() {
	type request struct {
		body    []byte
		path    string
		headers http.Header
		err     error
	}
	requests := make(chan request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		select {
		case requests <- request{body: body, path: r.URL.Path, headers: r.Header.Clone(), err: err}:
		default:
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	suite.T().Cleanup(server.Close)
	suite.config.SetInTest("api_key", "test-gpu-api-key")
	suite.config.SetInTest("genresources.logs_dd_url", strings.TrimPrefix(server.URL, "http://"))
	suite.config.SetInTest("genresources.logs_no_ssl", true)
	suite.config.SetInTest("genresources.use_compression", false)
	ctx := client.NewDestinationsContext()
	pipeline, err := newHTTPPassthroughPipeline(suite.config, suite.receiver, suite.compression, getGenResourcesPipelines()[0], ctx, 0, "canonical-host", secretsnoopimpl.NewComponent().Comp)
	suite.Require().NoError(err)
	f := &defaultEventPlatformForwarder{pipelines: map[string]*passthroughPipeline{eventplatform.EventTypeGenResources: pipeline}, destinationsCtx: ctx}
	f.Start()
	suite.T().Cleanup(func() { ctx.Stop(); f.Stop() })
	sender := &resourceSubmitter{forwarder: f}
	now := time.Unix(1700000000, 0).UTC()
	suite.config.SetInTest("hostname", "canonical-host")
	publisher, err := gpuresources.NewPublisher(gpuresources.Options{TTL: 15 * time.Minute, MaxPerRun: 64})
	suite.Require().NoError(err)
	bp, err := gpuresources.NewBaseProvider[gpuresources.Device](gpuresources.TypeGPUDevice, publisher.Options(), nil)
	suite.Require().NoError(err)
	suite.Require().NoError(bp.Submit([]gpuresources.Device{{Hostname: "canonical-host", UUID: "gpu-12345678-1234-5678-1234-111111111111", Model: "tesla_t4"}}, true))
	publisher.RegisterProvider(gpuresources.PriorityGPUDevice, bp)
	suite.Require().NoError(publisher.Publish(now, sender))
	suite.Require().NoError(sender.err)
	select {
	case received := <-requests:
		suite.Require().NoError(received.err)
		suite.Equal("/api/v2/genresources", received.path)
		suite.Equal(logshttp.ProtobufContentType, received.headers.Get("Content-Type"))
		suite.Equal("test-gpu-api-key", received.headers.Get("DD-API-KEY"))
		var event genresources.GenericResourceEvent
		suite.Require().NoError(proto.Unmarshal(received.body, &event))
		suite.Equal("integrations-core", event.Source)
		suite.Equal("gpu_device", event.Resource.Type)
		suite.Equal(now, event.Resource.SeenAt.AsTime())
		suite.Equal(now.Add(15*time.Minute), event.Resource.ExpireAt.AsTime())
		var fields map[string]any
		suite.Require().NoError(json.Unmarshal(event.Resource.FieldsJson, &fields))
		suite.Equal("canonical-host", fields["hostname"])
		suite.Equal(event.Resource.Key, fields["gpu_uuid"])
	case <-time.After(5 * time.Second):
		suite.FailNow("timed out waiting for GPU resource HTTP request")
	}
}
