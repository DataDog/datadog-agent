// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package aggregator

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/mock"

	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	nooptagger "github.com/DataDog/datadog-agent/comp/core/tagger/impl-noop"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadfilterfxmock "github.com/DataDog/datadog-agent/comp/core/workloadfilter/fx-mock"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	integrations "github.com/DataDog/datadog-agent/comp/logs/integrations/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	"github.com/DataDog/datadog-agent/pkg/metrics/event"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

/*
#include "rtloader_types.h"
*/
import "C"

func testSubmitMetric(t *testing.T) {
	sender := mocksender.NewMockSender(t, checkid.ID("testID"))
	logReceiver := option.None[integrations.Component]()
	tagger := nooptagger.NewComponent()
	filterStore := workloadfilterfxmock.SetupMockFilter(t)
	release := ScopeInitCheckContext(sender.GetSenderManager(), logReceiver, tagger, filterStore)
	defer release()

	sender.SetupAcceptAll()

	cTags := []*C.char{C.CString("tag1"), C.CString("tag2"), nil}
	SubmitMetric(C.CString("testID"),
		C.DATADOG_AGENT_RTLOADER_GAUGE,
		C.CString("test_gauge"),
		C.double(21),
		&cTags[0],
		C.CString("my_hostname"),
		C.bool(false))
	SubmitMetric(C.CString("testID"),
		C.DATADOG_AGENT_RTLOADER_RATE,
		C.CString("test_rate"),
		C.double(21),
		&cTags[0],
		C.CString("my_hostname"),
		C.bool(false))
	SubmitMetric(C.CString("testID"),
		C.DATADOG_AGENT_RTLOADER_COUNT,
		C.CString("test_count"),
		C.double(21),
		&cTags[0],
		C.CString("my_hostname"),
		C.bool(false))
	SubmitMetric(C.CString("testID"),
		C.DATADOG_AGENT_RTLOADER_MONOTONIC_COUNT,
		C.CString("test_monotonic_count"),
		C.double(21),
		&cTags[0],
		C.CString("my_hostname"),
		C.bool(false))
	SubmitMetric(C.CString("testID"),
		C.DATADOG_AGENT_RTLOADER_MONOTONIC_COUNT,
		C.CString("test_monotonic_count_flush_first_value"),
		C.double(21),
		&cTags[0],
		C.CString("my_hostname"),
		C.bool(true))
	SubmitMetric(C.CString("testID"),
		C.DATADOG_AGENT_RTLOADER_COUNTER,
		C.CString("test_counter"),
		C.double(21),
		&cTags[0],
		C.CString("my_hostname"),
		C.bool(false))
	SubmitMetric(C.CString("testID"),
		C.DATADOG_AGENT_RTLOADER_HISTOGRAM,
		C.CString("test_histogram"),
		C.double(21),
		&cTags[0],
		C.CString("my_hostname"),
		C.bool(false))
	SubmitMetric(C.CString("testID"),
		C.DATADOG_AGENT_RTLOADER_HISTORATE,
		C.CString("test_historate"),
		C.double(21),
		&cTags[0],
		C.CString("my_hostname"),
		C.bool(false))

	sender.AssertMetric(t, "Gauge", "test_gauge", 21, "my_hostname", []string{"tag1", "tag2"})
	sender.AssertMetric(t, "Rate", "test_rate", 21, "my_hostname", []string{"tag1", "tag2"})
	sender.AssertMetric(t, "Count", "test_count", 21, "my_hostname", []string{"tag1", "tag2"})
	sender.AssertMonotonicCount(t, "MonotonicCountWithFlushFirstValue", "test_monotonic_count", 21, "my_hostname", []string{"tag1", "tag2"}, false)
	sender.AssertMonotonicCount(t, "MonotonicCountWithFlushFirstValue", "test_monotonic_count_flush_first_value", 21, "my_hostname", []string{"tag1", "tag2"}, true)
	sender.AssertMetric(t, "Counter", "test_counter", 21, "my_hostname", []string{"tag1", "tag2"})
	sender.AssertMetric(t, "Histogram", "test_histogram", 21, "my_hostname", []string{"tag1", "tag2"})
	sender.AssertMetric(t, "Historate", "test_historate", 21, "my_hostname", []string{"tag1", "tag2"})
}

func testSubmitMetricUsesRegisteredSenderManager(t *testing.T) {
	defaultSender := mocksender.NewMockSender(t, checkid.ID("normalID"))
	overrideSender := mocksender.NewMockSender(t, checkid.ID("shadowID"))
	reloadedOverrideSender := mocksender.NewMockSender(t, checkid.ID("shadowID"))
	logReceiver := option.None[integrations.Component]()
	tagger := nooptagger.NewComponent()
	filterStore := workloadfilterfxmock.SetupMockFilter(t)
	release := ScopeInitCheckContext(defaultSender.GetSenderManager(), logReceiver, tagger, filterStore)
	defer release()

	defaultSender.SetupAcceptAll()
	overrideSender.SetupAcceptAll()
	reloadedOverrideSender.SetupAcceptAll()
	mocksender.SetSender(defaultSender, checkid.ID("shadowID"))
	unregister, ok := RegisterCheckSenderManager(checkid.ID("shadowID"), overrideSender.GetSenderManager())
	if !ok {
		t.Fatal("expected sender manager override registration to succeed")
	}

	cTags := []*C.char{C.CString("tag1"), nil}
	SubmitMetric(C.CString("shadowID"),
		C.DATADOG_AGENT_RTLOADER_GAUGE,
		C.CString("test_shadow_gauge"),
		C.double(21),
		&cTags[0],
		C.CString("my_hostname"),
		C.bool(false))

	defaultSender.AssertMetricMissing(t, "Gauge", "test_shadow_gauge")
	overrideSender.AssertMetric(t, "Gauge", "test_shadow_gauge", 21, "my_hostname", []string{"tag1"})

	reloadedUnregister, ok := RegisterCheckSenderManager(checkid.ID("shadowID"), reloadedOverrideSender.GetSenderManager())
	if !ok {
		t.Fatal("expected reloaded sender manager override registration to succeed")
	}
	unregister()
	unregister()
	SubmitMetric(C.CString("shadowID"),
		C.DATADOG_AGENT_RTLOADER_GAUGE,
		C.CString("test_reloaded_gauge"),
		C.double(22),
		&cTags[0],
		C.CString("my_hostname"),
		C.bool(false))

	defaultSender.AssertMetricMissing(t, "Gauge", "test_reloaded_gauge")
	overrideSender.AssertMetricMissing(t, "Gauge", "test_reloaded_gauge")
	reloadedOverrideSender.AssertMetric(t, "Gauge", "test_reloaded_gauge", 22, "my_hostname", []string{"tag1"})

	reloadedUnregister()
	SubmitMetric(C.CString("shadowID"),
		C.DATADOG_AGENT_RTLOADER_GAUGE,
		C.CString("test_default_gauge"),
		C.double(23),
		&cTags[0],
		C.CString("my_hostname"),
		C.bool(false))

	defaultSender.AssertMetric(t, "Gauge", "test_default_gauge", 23, "my_hostname", []string{"tag1"})
	reloadedOverrideSender.AssertMetricMissing(t, "Gauge", "test_default_gauge")
}

func testSubmitMetricEmptyTags(t *testing.T) {
	sender := mocksender.NewMockSender(t, checkid.ID("testID"))
	logReceiver := option.None[integrations.Component]()
	tagger := nooptagger.NewComponent()
	filterStore := workloadfilterfxmock.SetupMockFilter(t)
	release := ScopeInitCheckContext(sender.GetSenderManager(), logReceiver, tagger, filterStore)
	defer release()

	sender.SetupAcceptAll()

	cTags := []*C.char{nil}
	SubmitMetric(C.CString("testID"),
		C.DATADOG_AGENT_RTLOADER_GAUGE,
		C.CString("test_gauge"),
		C.double(21),
		&cTags[0],
		C.CString("my_hostname"),
		C.bool(false))

	sender.AssertMetric(t, "Gauge", "test_gauge", 21, "my_hostname", nil)
}

func testSubmitMetricEmptyHostname(t *testing.T) {
	sender := mocksender.NewMockSender(t, checkid.ID("testID"))
	logReceiver := option.None[integrations.Component]()
	tagger := nooptagger.NewComponent()
	filterStore := workloadfilterfxmock.SetupMockFilter(t)
	release := ScopeInitCheckContext(sender.GetSenderManager(), logReceiver, tagger, filterStore)
	defer release()

	sender.SetupAcceptAll()

	cTags := []*C.char{nil}
	SubmitMetric(C.CString("testID"),
		C.DATADOG_AGENT_RTLOADER_GAUGE,
		C.CString("test_gauge"),
		C.double(21),
		&cTags[0],
		nil,
		C.bool(false))

	sender.AssertMetric(t, "Gauge", "test_gauge", 21, "", nil)
}

func testSubmitServiceCheck(t *testing.T) {
	sender := mocksender.NewMockSender(t, checkid.ID("testID"))
	logReceiver := option.None[integrations.Component]()
	tagger := nooptagger.NewComponent()
	filterStore := workloadfilterfxmock.SetupMockFilter(t)
	release := ScopeInitCheckContext(sender.GetSenderManager(), logReceiver, tagger, filterStore)
	defer release()

	sender.SetupAcceptAll()

	cTags := []*C.char{C.CString("tag1"), C.CString("tag2"), nil}
	SubmitServiceCheck(C.CString("testID"),
		C.CString("service_name"),
		C.int(1),
		&cTags[0],
		C.CString("my_hostname"),
		C.CString("my_message"))

	sender.AssertServiceCheck(t, "service_name", servicecheck.ServiceCheckWarning, "my_hostname", []string{"tag1", "tag2"}, "my_message")
}

func testSubmitServiceCheckEmptyTag(t *testing.T) {
	sender := mocksender.NewMockSender(t, checkid.ID("testID"))
	logReceiver := option.None[integrations.Component]()
	tagger := nooptagger.NewComponent()
	filterStore := workloadfilterfxmock.SetupMockFilter(t)
	release := ScopeInitCheckContext(sender.GetSenderManager(), logReceiver, tagger, filterStore)
	defer release()

	sender.SetupAcceptAll()

	cTags := []*C.char{nil}
	SubmitServiceCheck(C.CString("testID"),
		C.CString("service_name"),
		C.int(1),
		&cTags[0],
		C.CString("my_hostname"),
		C.CString("my_message"))

	sender.AssertServiceCheck(t, "service_name", servicecheck.ServiceCheckWarning, "my_hostname", nil, "my_message")
}

func testSubmitServiceCheckEmptyHostame(t *testing.T) {
	sender := mocksender.NewMockSender(t, checkid.ID("testID"))
	logReceiver := option.None[integrations.Component]()
	tagger := nooptagger.NewComponent()
	filterStore := workloadfilterfxmock.SetupMockFilter(t)
	release := ScopeInitCheckContext(sender.GetSenderManager(), logReceiver, tagger, filterStore)
	defer release()

	sender.SetupAcceptAll()

	cTags := []*C.char{nil}
	SubmitServiceCheck(C.CString("testID"),
		C.CString("service_name"),
		C.int(1),
		&cTags[0],
		nil,
		C.CString("my_message"))

	sender.AssertServiceCheck(t, "service_name", servicecheck.ServiceCheckWarning, "", nil, "my_message")
}

func testSubmitEvent(t *testing.T) {
	sender := mocksender.NewMockSender(t, checkid.ID("testID"))
	logReceiver := option.None[integrations.Component]()
	tagger := nooptagger.NewComponent()
	filterStore := workloadfilterfxmock.SetupMockFilter(t)
	release := ScopeInitCheckContext(sender.GetSenderManager(), logReceiver, tagger, filterStore)
	defer release()

	sender.SetupAcceptAll()

	ev := C.event_t{}
	ev.title = C.CString("ev_title")
	ev.text = C.CString("ev_text")
	ev.ts = 21
	ev.priority = C.CString("ev_priority")
	ev.host = C.CString("ev_host")
	ev.alert_type = C.CString("alert_type")
	ev.aggregation_key = C.CString("aggregation_key")
	ev.source_type_name = C.CString("source_type")
	ev.event_type = C.CString("event_type")
	tags := []*C.char{C.CString("tag1"), C.CString("tag2"), nil}
	ev.tags = &tags[0]

	SubmitEvent(C.CString("testID"), &ev)

	expectedEvent := event.Event{
		Title:          "ev_title",
		Text:           "ev_text",
		Ts:             21,
		Priority:       "ev_priority",
		Host:           "ev_host",
		Tags:           []string{"tag1", "tag2"},
		AlertType:      "alert_type",
		AggregationKey: "aggregation_key",
		SourceTypeName: "source_type",
	}
	sender.AssertEvent(t, expectedEvent, 0)
}

func testSubmitHistogramBucket(t *testing.T) {
	// The exports take the bounds as different C types: float for SubmitHistogramBucket and
	// double for SubmitHistogramBucketMulti.
	submit := func(lowerBound, upperBound float64, tags **C.char) {
		SubmitHistogramBucket(C.CString("testID"), C.CString("test_histogram"), C.longlong(42), C.float(lowerBound), C.float(upperBound), C.int(1), C.CString("my_hostname"), tags, true)
	}
	submitMulti := func(lowerBound, upperBound float64, tags **C.char) {
		SubmitHistogramBucketMulti(C.CString("testID"), C.CString("test_histogram"), C.longlong(42), C.double(lowerBound), C.double(upperBound), C.int(1), C.CString("my_hostname"), tags, true)
	}

	cases := []struct {
		name       string
		submit     func(lowerBound, upperBound float64, tags **C.char)
		method     string
		lowerBound float64
		upperBound float64
	}{
		{"SubmitHistogramBucket", submit, "OpenmetricsBucket", 1.0, 2.0},
		{"SubmitHistogramBucketMulti", submitMulti, "HistogramBucket", 1.0, 2.0},
		// A float would round both bounds to 100000000, so the buckets would share their state
		{"SubmitHistogramBucketMulti/double precision bounds", submitMulti, "HistogramBucket", 100000001.0, 100000002.0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sender := mocksender.NewMockSender(t, checkid.ID("testID"))
			logReceiver := option.None[integrations.Component]()
			tagger := nooptagger.NewComponent()
			filterStore := workloadfilterfxmock.SetupMockFilter(t)
			release := ScopeInitCheckContext(sender.GetSenderManager(), logReceiver, tagger, filterStore)
			defer release()

			sender.SetupAcceptAll()

			cTags := []*C.char{C.CString("tag1"), C.CString("tag2"), nil}
			tc.submit(tc.lowerBound, tc.upperBound, &cTags[0])

			sender.AssertHistogramBucket(t, tc.method, "test_histogram", 42, tc.lowerBound, tc.upperBound, true, "my_hostname", []string{"tag1", "tag2"}, true)
		})
	}
}

func testSubmitEventPlatformEvent(t *testing.T) {
	sender := mocksender.NewMockSender(t, "testID")
	logReceiver := option.None[integrations.Component]()
	tagger := nooptagger.NewComponent()
	filterStore := workloadfilterfxmock.SetupMockFilter(t)
	release := ScopeInitCheckContext(sender.GetSenderManager(), logReceiver, tagger, filterStore)
	defer release()

	sender.SetupAcceptAll()
	status := SubmitEventPlatformEvent(
		C.CString("testID"),
		C.CString("raw-event"),
		C.int(len("raw-event")),
		C.CString("dbm-sample"),
	)

	sender.AssertEventPlatformEvent(t, []byte("raw-event"), "dbm-sample")
	// A sender that cannot report acceptance keeps today's behavior: the event counts as accepted.
	if status != C.DATADOG_AGENT_RTLOADER_EVENT_PLATFORM_ACCEPTED {
		t.Fatalf("expected EVENT_PLATFORM_ACCEPTED, got %d", status)
	}
}

// trySender is a MockSender that also reports whether event platform events are accepted.
type trySender struct {
	*mocksender.MockSender
	err       error
	rawEvent  string
	eventType string
}

func (s *trySender) TryEventPlatformEvent(rawEvent []byte, eventType string) error {
	s.rawEvent, s.eventType = string(rawEvent), eventType
	return s.err
}

func testSubmitEventPlatformEventStatus(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want C.int
	}{
		{"accepted", nil, C.DATADOG_AGENT_RTLOADER_EVENT_PLATFORM_ACCEPTED},
		{"full", fmt.Errorf("%w: capacity 100", eventplatform.ErrPipelineFull), C.DATADOG_AGENT_RTLOADER_EVENT_PLATFORM_FULL},
		{"full wrapped twice", fmt.Errorf("outer: %w", fmt.Errorf("%w: capacity 100", eventplatform.ErrPipelineFull)), C.DATADOG_AGENT_RTLOADER_EVENT_PLATFORM_FULL},
		{"other error", errors.New("unknown eventType=genresources"), C.DATADOG_AGENT_RTLOADER_EVENT_PLATFORM_ERROR},
		{"full text without sentinel", errors.New("event platform forwarder pipeline channel is full"), C.DATADOG_AGENT_RTLOADER_EVENT_PLATFORM_ERROR},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ms := mocksender.NewMockSender(t, "testID")
			ts := &trySender{MockSender: ms, err: tc.err}
			if err := ms.GetSenderManager().SetSender(ts, "testID"); err != nil {
				t.Fatal(err)
			}
			release := ScopeInitCheckContext(ms.GetSenderManager(), option.None[integrations.Component](), nooptagger.NewComponent(), workloadfilterfxmock.SetupMockFilter(t))
			defer release()

			status := SubmitEventPlatformEvent(C.CString("testID"), C.CString("resource"), C.int(len("resource")), C.CString("genresources"))

			if status != tc.want {
				t.Fatalf("expected status %d, got %d", tc.want, status)
			}
			if ts.rawEvent != "resource" || ts.eventType != "genresources" {
				t.Fatalf("sender got rawEvent=%q eventType=%q", ts.rawEvent, ts.eventType)
			}
			ms.AssertNotCalled(t, "EventPlatformEvent", mock.Anything, mock.Anything)
		})
	}
}

func testSubmitEventPlatformEventNoCheckContext(t *testing.T) {
	releaseCheckContext()
	status := SubmitEventPlatformEvent(C.CString("testID"), C.CString("resource"), C.int(len("resource")), C.CString("genresources"))
	if status != C.DATADOG_AGENT_RTLOADER_EVENT_PLATFORM_ERROR {
		t.Fatalf("expected EVENT_PLATFORM_ERROR, got %d", status)
	}
}

// ScopeInitCheckContext releases and initializes a check context
func ScopeInitCheckContext(senderManager sender.SenderManager, logReceiver option.Option[integrations.Component], taggerComp tagger.Component, filterStore workloadfilter.Component) func() {
	// Ensure the check context is released before initializing a new one
	releaseCheckContext()
	InitializeCheckContext(senderManager, logReceiver, taggerComp, filterStore)
	return releaseCheckContext
}
