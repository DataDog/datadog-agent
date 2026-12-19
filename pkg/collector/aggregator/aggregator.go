// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package aggregator provides an API for checks run through Cgo
package aggregator

import (
	"errors"
	"unsafe"

	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	aggsender "github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	metricsevent "github.com/DataDog/datadog-agent/pkg/metrics/event"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

/*
#cgo CFLAGS: -I "${SRCDIR}/../../../rtloader/include"

#include <stdbool.h>

#include "rtloader_types.h"
*/
import "C"

// SubmitMetric is the method exposed to scripts to submit metrics
//
//export SubmitMetric
func SubmitMetric(checkID *C.char, metricType C.metric_type_t, metricName *C.char, value C.double, tags **C.char, hostname *C.char, flushFirstValue C.bool) {
	goCheckID := C.GoString(checkID)

	checkContext, err := GetCheckContext()
	if err != nil {
		log.Errorf("check context: %v", err)
		return
	}

	sender, err := checkContext.GetSender(checkid.ID(goCheckID))
	if err != nil || sender == nil {
		log.Errorf("Error submitting metric to the Sender: %v", err)
		return
	}

	_name := C.GoString(metricName)
	_value := float64(value)
	_hostname := C.GoString(hostname)
	_tags := CStringArrayToSlice(unsafe.Pointer(tags))
	_flushFirstValue := bool(flushFirstValue)

	switch metricType {
	case C.DATADOG_AGENT_RTLOADER_GAUGE:
		sender.Gauge(_name, _value, _hostname, _tags)
	case C.DATADOG_AGENT_RTLOADER_RATE:
		sender.Rate(_name, _value, _hostname, _tags)
	case C.DATADOG_AGENT_RTLOADER_COUNT:
		sender.Count(_name, _value, _hostname, _tags)
	case C.DATADOG_AGENT_RTLOADER_MONOTONIC_COUNT:
		sender.MonotonicCountWithFlushFirstValue(_name, _value, _hostname, _tags, _flushFirstValue)
	case C.DATADOG_AGENT_RTLOADER_COUNTER:
		sender.Counter(_name, _value, _hostname, _tags)
	case C.DATADOG_AGENT_RTLOADER_HISTOGRAM:
		sender.Histogram(_name, _value, _hostname, _tags)
	case C.DATADOG_AGENT_RTLOADER_HISTORATE:
		sender.Historate(_name, _value, _hostname, _tags)
	}
}

// SubmitServiceCheck is the method exposed to scripts to submit service checks
//
//export SubmitServiceCheck
func SubmitServiceCheck(checkID *C.char, scName *C.char, status C.int, tags **C.char, hostname *C.char, message *C.char) {
	goCheckID := C.GoString(checkID)

	checkContext, err := GetCheckContext()
	if err != nil {
		log.Errorf("check context: %v", err)
		return
	}

	sender, err := checkContext.GetSender(checkid.ID(goCheckID))
	if err != nil || sender == nil {
		log.Errorf("Error submitting metric to the Sender: %v", err)
		return
	}

	_name := C.GoString(scName)
	_status := servicecheck.ServiceCheckStatus(status)
	_tags := CStringArrayToSlice(unsafe.Pointer(tags))
	_hostname := C.GoString(hostname)
	_message := C.GoString(message)

	sender.ServiceCheck(_name, _status, _hostname, _tags, _message)
}

func eventParseString(value *C.char, fieldName string) string {
	if value == nil {
		log.Tracef("Can't parse value for key '%s' in event submitted from python check", fieldName)
		return ""
	}
	return C.GoString(value)
}

// SubmitEvent is the method exposed to scripts to submit events
//
//export SubmitEvent
func SubmitEvent(checkID *C.char, event *C.event_t) {
	goCheckID := C.GoString(checkID)

	checkContext, err := GetCheckContext()
	if err != nil {
		log.Errorf("check context: %v", err)
		return
	}

	sender, err := checkContext.GetSender(checkid.ID(goCheckID))
	if err != nil || sender == nil {
		log.Errorf("Error submitting metric to the Sender: %v", err)
		return
	}

	_event := metricsevent.Event{
		Title:          eventParseString(event.title, "msg_title"),
		Text:           eventParseString(event.text, "msg_text"),
		Priority:       metricsevent.Priority(eventParseString(event.priority, "priority")),
		Host:           eventParseString(event.host, "host"),
		Tags:           CStringArrayToSlice(unsafe.Pointer(event.tags)),
		AlertType:      metricsevent.AlertType(eventParseString(event.alert_type, "alert_type")),
		AggregationKey: eventParseString(event.aggregation_key, "aggregation_key"),
		SourceTypeName: eventParseString(event.source_type_name, "source_type_name"),
		Ts:             int64(event.ts),
	}

	sender.Event(_event)
}

// SubmitHistogramBucket is the method exposed to scripts to submit histogram buckets that are
// each in their own context, usually because the bucket bounds are encoded in the tags.
//
//export SubmitHistogramBucket
func SubmitHistogramBucket(checkID *C.char, metricName *C.char, value C.longlong, lowerBound C.float, upperBound C.float, monotonic C.int, hostname *C.char, tags **C.char, flushFirstValue C.bool) {
	submitHistogramBucket(checkID, metricName, value, float64(lowerBound), float64(upperBound), monotonic, hostname, tags, flushFirstValue, false)
}

// SubmitHistogramBucketMulti is the method exposed to scripts to submit histogram buckets that
// share their context with the other buckets of their histogram, so the tags don't need to
// encode the bucket bounds. The bounds are doubles because the sender tells these buckets apart
// by their bounds, and a float can round adjacent bounds to the same value.
//
//export SubmitHistogramBucketMulti
func SubmitHistogramBucketMulti(checkID *C.char, metricName *C.char, value C.longlong, lowerBound C.double, upperBound C.double, monotonic C.int, hostname *C.char, tags **C.char, flushFirstValue C.bool) {
	submitHistogramBucket(checkID, metricName, value, float64(lowerBound), float64(upperBound), monotonic, hostname, tags, flushFirstValue, true)
}

func submitHistogramBucket(checkID *C.char, metricName *C.char, value C.longlong, lowerBound float64, upperBound float64, monotonic C.int, hostname *C.char, tags **C.char, flushFirstValue C.bool, multipleBuckets bool) {
	goCheckID := C.GoString(checkID)
	checkContext, err := GetCheckContext()
	if err != nil {
		log.Errorf("check context: %v", err)
		return
	}

	sender, err := checkContext.GetSender(checkid.ID(goCheckID))
	if err != nil || sender == nil {
		log.Errorf("Error submitting histogram bucket to the Sender: %v", err)
		return
	}

	_name := C.GoString(metricName)
	_value := int64(value)
	_monotonic := (monotonic != 0)
	_hostname := C.GoString(hostname)
	_tags := CStringArrayToSlice(unsafe.Pointer(tags))
	_flushFirstValue := bool(flushFirstValue)

	if multipleBuckets {
		// The sender tracks the state of each bucket by context and bounds
		sender.HistogramBucket(_name, _value, lowerBound, upperBound, _monotonic, _hostname, _tags, _flushFirstValue)
	} else {
		sender.OpenmetricsBucket(_name, _value, lowerBound, upperBound, _monotonic, _hostname, _tags, _flushFirstValue)
	}
}

// LogMsg routes a shared library check's log line through the agent logger.
// Levels must stay in sync with the LogLevel enum in pkg/collector/sharedlibrary/rustchecks/core/src/aggregator.rs.
// Not named LogMessage to avoid a cgo symbol collision with pkg/collector/python's LogMessage export.
//
//export LogMsg
func LogMsg(message *C.char, level C.int) {
	msg := C.GoString(message)

	switch level {
	case 50: // CRITICAL
		log.Critical(msg)
	case 40: // ERROR
		log.Error(msg)
	case 30: // WARNING
		log.Warn(msg)
	case 20: // INFO
		log.Info(msg)
	case 10: // DEBUG
		log.Debug(msg)
	case 7: // TRACE
		log.Trace(msg)
	default:
		log.Info(msg)
	}
}

// SubmitEventPlatformEvent is the method exposed to scripts to submit event platform events.
// For genresources it does not wait for room: it returns EVENT_PLATFORM_FULL so the check can retry.
// Other event types still go through the aggregator channel, as before.
//
//export SubmitEventPlatformEvent
func SubmitEventPlatformEvent(checkID *C.char, rawEventPtr *C.char, rawEventSize C.int, eventType *C.char) C.int {
	_checkID := C.GoString(checkID)
	checkContext, err := GetCheckContext()
	if err != nil {
		log.Errorf("check context: %v", err)
		return C.DATADOG_AGENT_RTLOADER_EVENT_PLATFORM_ERROR
	}

	sender, err := checkContext.GetSender(checkid.ID(_checkID))
	if err != nil || sender == nil {
		log.Errorf("Error submitting event platform event to the Sender: %v", err)
		return C.DATADOG_AGENT_RTLOADER_EVENT_PLATFORM_ERROR
	}
	rawEvent := C.GoBytes(unsafe.Pointer(rawEventPtr), rawEventSize)
	goEventType := C.GoString(eventType)
	trySender, ok := sender.(aggsender.EventPlatformEventTrySender)
	if !ok {
		sender.EventPlatformEvent(rawEvent, goEventType)
		return C.DATADOG_AGENT_RTLOADER_EVENT_PLATFORM_ACCEPTED
	}
	err = trySender.TryEventPlatformEvent(rawEvent, goEventType)
	switch {
	case err == nil:
		return C.DATADOG_AGENT_RTLOADER_EVENT_PLATFORM_ACCEPTED
	case errors.Is(err, eventplatform.ErrPipelineFull):
		return C.DATADOG_AGENT_RTLOADER_EVENT_PLATFORM_FULL
	default:
		return C.DATADOG_AGENT_RTLOADER_EVENT_PLATFORM_ERROR
	}
}
