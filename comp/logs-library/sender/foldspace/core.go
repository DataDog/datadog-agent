// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package foldspace

// Core is the sans-I/O foldspace client the driver consumes.
//
// The contract forbids two callers inside one region at once. The regions are
// ingest, one per sender, and notification draining. A panic rather than an
// error, because the violation is memory-safe and silently protocol-breaking.
//
// A sender holds no stream until a PollSender finds it has work, and that
// poll is what yields the OpenStream. A stream that ends with nothing
// outstanding and nothing queued closes idle: the core asks for no new one
// until the sender has work again.
type Core interface {
	HasCapacity() bool
	PushLog(record Record, nowNanos uint64, metadataID uint64, route Route) (Admission, Progress)
	Flush() (Admission, Progress)
	BeginShutdown() (Admission, Progress)
	Abandon() Progress
	IsDrained() bool
	PollSender(sender SenderID) []Effect
	HandleStreamOpened(sender SenderID, stream StreamID) Progress
	HandleAck(sender SenderID, stream StreamID, batchID uint32, status int32) Progress
	HandleStreamError(sender SenderID, stream StreamID, message string) Progress
	HandleStreamAbandoned(sender SenderID, stream StreamID, message string) Progress
	HandleTimer(sender SenderID, stream StreamID, timer TimerKind) Progress
	// PollNotifications drains the outcomes waiting for the consumer, and
	// reports whether a record can be offered once they are drained. Draining
	// releases its records from the library's unresolved-record bound, so it
	// can restore capacity with no sender event to report it.
	PollNotifications() (notifications []Notification, hasCapacity bool)
	// SenderStats may be called from any goroutine: it enters no sender's
	// region.
	SenderStats(sender SenderID) SenderCounts
	// Stats may be called from any goroutine: like SenderStats, it enters no
	// region.
	Stats() CoreStats
	Close()
	SenderCount() int
	SenderClass(sender SenderID) SenderClass
}
