// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package foldspace drives the sans-I/O foldspace library from the logs agent.
//
// The library owns tokenize/cluster/intern/batch/encode/compress and stream
// lifecycle decisions. This package owns threads, gRPC, timers, and auditor
// release. It is a sender.Strategy, not a client.Destination: it consumes
// processor output as one record per call rather than already-batched JSON.
package foldspace

import (
	"fmt"
	"sync/atomic"
	"time"
)

// SenderID names one endpoint for the life of a client: SenderID(i) is
// Config.Endpoints[i].
type SenderID uint64

// StreamID names one connection generation. The library mints these; a
// consumer carries one back with the event it belongs to so the library can
// tell a live stream from one it has already replaced.
type StreamID uint64

// SenderClass is what a failure means for one endpoint.
type SenderClass uint8

const (
	// Reliable senders are the members of one reliable set, the library's
	// FOLDSPACE_SENDER_RELIABLE_SET. The first member on a payload's route to
	// acknowledge it makes it durable, as any one reliable HTTP destination
	// advances the auditor. A member replays what it has not had acknowledged
	// until the payload is durable, and the payload is abandoned only once
	// every member on its route has given it up. At least one sender must be
	// reliable.
	Reliable SenderClass = 0
	// Unreliable senders attempt once, discard what fails, and promise
	// nothing.
	Unreliable SenderClass = 1
)

// Compression is the encoding applied to every batch body.
//
// Numbering matches enum foldspace_encoding in foldspace_go.h exactly;
// core_native.go asserts that at construction, since this file cannot import
// "C" and stay buildable without the foldspace tag.
type Compression int

const (
	// Default asks the library for its own choice of encoding. It is the zero
	// value, so a zero-initialized Config cannot silently request an encoding
	// the library would not itself have picked.
	Default Compression = 0
	// Identity leaves bodies uncompressed.
	Identity Compression = 1
	// Zstd compresses each body at Config.ZstdLevel.
	Zstd Compression = 2
	// JSplit encodes each body as the JSON split, each part its own zstd
	// frame. Config.ZstdLevel does not apply.
	JSplit Compression = 3
	// JSplitStream carries the JSON split on one long-lived zstd stream per
	// stream, with its UUIDs in a column of their own. The encoder state
	// belongs to one stream and starts empty on every new one. Each stream is
	// stamped with Core.StreamContentEncoding, which falls back to JSplit for
	// a few streams when the intake refuses the token. Config.ZstdLevel does
	// not apply.
	JSplitStream Compression = 4
)

// Admission is what the library did with an offered record, or with a flush.
//
// Numbering matches enum foldspace_admission in foldspace_go.h exactly;
// core_native.go asserts that at construction.
type Admission int

const (
	// Accepted means the record and its metadata id belong to the library.
	Accepted Admission = 1
	// Refused means the retained set is at its bound. Nothing was translated,
	// batched, or sealed, and the same record can be offered again unchanged.
	Refused Admission = 2
	// TooLarge means no representation of the record fits a payload, so it was
	// not taken and offering it again unchanged cannot succeed.
	TooLarge Admission = 3
	// ShuttingDown means admission is closed and the retained set is draining.
	ShuttingDown Admission = 4
	// Empty means the record has an empty body, which the wire cannot express,
	// so it was not taken and offering it again unchanged cannot succeed.
	Empty Admission = 5
	// Unroutable means the record's route names a sender that does not exist:
	// the routing policy and the endpoint configuration disagree. Offering it
	// again unchanged cannot succeed.
	Unroutable Admission = 6
	// Unrouted means the record's route names no sender at all, so there is
	// nowhere to carry it. Offering it again unchanged cannot succeed.
	Unrouted Admission = 7
)

func (a Admission) String() string {
	switch a {
	case Accepted:
		return "accepted"
	case Refused:
		return "refused"
	case TooLarge:
		return "too large"
	case ShuttingDown:
		return "shutting down"
	case Empty:
		return "empty"
	case Unroutable:
		return "unroutable"
	case Unrouted:
		return "unrouted"
	default:
		return fmt.Sprintf("admission(%d)", int(a))
	}
}

// EffectKind is what the consumer must do.
type EffectKind int

const (
	// OpenStream asks for a new connection for this sender, after Effect.After.
	OpenStream EffectKind = 1
	// SendBatch asks for these bytes to go out on the stream it names.
	SendBatch EffectKind = 2
	// CloseStream asks for this sender's stream to be closed.
	CloseStream EffectKind = 3
	// ScheduleTimer asks for a timer to be fed back after Effect.After.
	ScheduleTimer EffectKind = 4
	// ReportError carries a protocol error against one sender.
	ReportError EffectKind = 5
)

func (k EffectKind) String() string {
	switch k {
	case OpenStream:
		return "open stream"
	case SendBatch:
		return "send batch"
	case CloseStream:
		return "close stream"
	case ScheduleTimer:
		return "schedule timer"
	case ReportError:
		return "report error"
	default:
		return fmt.Sprintf("effect(%d)", int(k))
	}
}

// TimerKind is which timer to schedule.
type TimerKind int

const (
	// RotateStream ends a stream that has reached its lifetime.
	RotateStream TimerKind = 1
	// DrainExpired gives up waiting for a rotating stream's outstanding acks.
	DrainExpired TimerKind = 2
)

// CoreErrorKind is which protocol error the library reported.
type CoreErrorKind int

const (
	// AckMismatch names an acknowledgement for a batch that was not next.
	AckMismatch CoreErrorKind = 1
	// AckWithoutOutstandingBatch names an acknowledgement with nothing owed.
	AckWithoutOutstandingBatch CoreErrorKind = 2
	// BatchRejected names a batch the server did not accept.
	BatchRejected CoreErrorKind = 3
	// StreamFailed names a stream failure the consumer reported.
	StreamFailed CoreErrorKind = 4
)

// NotificationKind is which outcome a notification reports. Every
// notification is a resolution: it names records and ends their life.
// Numbering matches the FOLDSPACE_NOTIFICATION_* values in foldspace_go.h;
// core_native.go asserts that at construction.
type NotificationKind int

const (
	// PayloadDurable resolves every record it names.
	PayloadDurable NotificationKind = 1
	// PayloadAbandoned resolves every record it names as given up on, whether by
	// one sender's abandoning drop or a global Abandon.
	PayloadAbandoned NotificationKind = 2
)

// AckOK is the wire status of a batch the server accepted. Anything else
// recycles the stream.
const AckOK int32 = 1

// Endpoint is one destination and the delivery contract wanted from it.
//
// Nothing here crosses into the library except Class: addresses, credentials,
// TLS, flow control, connect bounds, and window depth are the consumer's.
type Endpoint struct {
	Address string
	Class   SenderClass
}

// Config describes one client.
type Config struct {
	Endpoints           []Endpoint
	MaxInflightPayloads int
	// MaxOpenBuffers is how many routes can accumulate a batch at once, one
	// open buffer each. Every open buffer counts against MaxInflightPayloads,
	// which has to be above it. Zero takes the library's default.
	MaxOpenBuffers         int
	BatchCapacity          int
	MaxPayloadBytes        int
	Compression            Compression
	ZstdLevel              int
	ReconnectBackoffBase   time.Duration
	ReconnectBackoffFactor uint32
	ReconnectBackoffCap    time.Duration
	DrainTimeout           time.Duration
	StreamLifetime         time.Duration
	// PatternSightingsBeforeAdmission is how many times a new pattern shape
	// is sent in its stateless form before the next sighting defines it. Zero
	// defines a pattern for every shape on its first sighting.
	PatternSightingsBeforeAdmission uint32
	// DictionaryBudgetBytes and PatternBudgetBytes replace the eviction
	// budgets of the library's dictionary and pattern tables, the
	// max_memory_bytes of dictionary_eviction and pattern_eviction. Zero keeps
	// the library's default.
	DictionaryBudgetBytes int
	PatternBudgetBytes    int
}

// Record is one log offered to the library.
//
// An empty string is absent. Nothing here is retained past the call that
// carries it.
type Record struct {
	Body            []byte
	TimestampMillis int64
	Service         string
	Status          string
	Source          string
	Hostname        string
	UUID            string
	Tags            []string
	ProcessingTags  []string
	// MRFAllowed mirrors pkg/logs/message/message.go's Payload.IsMRF(): whether
	// this record may reach an MRF sender, when failover is active.
	MRFAllowed bool
}

// Route names which senders a pushed record is bound for, as a bitset over
// sender indices. There is no value meaning "all of them": that can only mean
// "however many are configured", which is the caller's knowledge, not the
// library's or this package's.
type Route uint64

// AllSenders returns a Route naming every sender in [0, n).
func AllSenders(n int) Route { return Route(1)<<uint(n) - 1 }

// Contains reports whether sender is named in the route.
func (r Route) Contains(sender SenderID) bool { return r&(Route(1)<<uint(sender)) != 0 }

// WithSender returns r with sender added.
func (r Route) WithSender(sender SenderID) Route { return r | Route(1)<<uint(sender) }

// Progress is what a state-changing call left behind. Every field is a level
// rather than an edge, so a consumer acting on one has not had to observe
// every prior call.
type Progress struct {
	Wake               []SenderID
	HasCapacity        bool
	NotificationsReady bool
}

// CoreError is a protocol error the library reported against one sender.
type CoreError struct {
	Kind            CoreErrorKind
	ExpectedBatchID uint32
	ActualBatchID   uint32
	BatchID         uint32
	BatchStatus     int32
	Message         string
}

func (e *CoreError) Error() string {
	if e == nil {
		return "foldspace: nil core error"
	}
	switch e.Kind {
	case AckMismatch:
		return fmt.Sprintf("batch %d acknowledged while %d was owed", e.ActualBatchID, e.ExpectedBatchID)
	case AckWithoutOutstandingBatch:
		return "a batch was acknowledged with none outstanding"
	case BatchRejected:
		return fmt.Sprintf("batch %d rejected with status %d", e.BatchID, e.BatchStatus)
	case StreamFailed:
		return "stream failed: " + e.Message
	default:
		return fmt.Sprintf("core error (%d)", int(e.Kind))
	}
}

// Effect is one thing the consumer must do. Which fields are meaningful
// follows from Kind.
type Effect struct {
	Kind    EffectKind
	Sender  SenderID
	Stream  StreamID
	After   time.Duration
	Timer   TimerKind
	BatchID uint32
	Batch   *Lease
	Err     *CoreError
}

// Notification is the final outcome for the records it names in MetadataIDs.
type Notification struct {
	Kind        NotificationKind
	MetadataIDs []uint64
}

// SenderCounts is what one sender has delivered and given up on, counted from
// construction. Under fan-out the same records count once for every sender
// that carried them. Sent counts payloads the sender had acknowledged, and
// Dropped payloads it gave up on, which a peer may still have delivered. Bytes
// are encoded payload sizes.
type SenderCounts struct {
	SentRecords    uint64
	SentBytes      uint64
	DroppedRecords uint64
	DroppedBytes   uint64
}

// CoreStats is what one client's buffer pool and rule store hold, as the
// library reports them in foldspace_core_stats.
//
// MaskEvictions and Retractions count from construction; the rest are levels.
// StoreEntries counts patterns and dictionary entries together, and
// SentEntries sums the rules each sender has told its destination. Retired
// rules are ones the store dropped and keeps while a payload still names them.
// The table bytes are measured the way each table's memory budget measures
// them; candidates are the values the admission gate holds back, outside the
// table and its budget.
type CoreStats struct {
	MaskEvictions              uint64
	OpenBuffers                uint64
	OldestOpenBufferIdlePushes uint64
	StoreEntries               uint64
	RetiredEntries             uint64
	RetiredBytes               uint64
	SentEntries                uint64
	Retractions                uint64
	PatternEntries             uint64
	PatternBytes               uint64
	PatternCandidates          uint64
	PatternCandidateBytes      uint64
	DictionaryEntries          uint64
	DictionaryBytes            uint64
	DictionaryCandidates       uint64
	DictionaryCandidateBytes   uint64
}

// Lease holds the bytes of one sealed batch.
//
// It is independent of the effect that carried it and of the client: a sender
// writing asynchronously outlives both, and every sender carrying one payload
// holds its own lease on the same bytes. Release it exactly once when the
// write is done.
type Lease struct {
	bytes     []byte
	released  atomic.Bool
	onRelease func()
}

// NewLease returns a lease over a copy of data. onRelease runs at most once,
// on the first Release.
func NewLease(data []byte, onRelease func()) *Lease {
	copied := append([]byte(nil), data...)
	return &Lease{bytes: copied, onRelease: onRelease}
}

// Bytes are the batch body, valid until Release. Do not retain the slice past
// it.
func (l *Lease) Bytes() []byte {
	if l == nil {
		return nil
	}
	return l.bytes
}

// Release frees the bytes. Calling it twice is a bug; calling it on nil is
// not, so a consumer can defer it unconditionally.
func (l *Lease) Release() {
	if l == nil {
		return
	}
	if l.released.CompareAndSwap(false, true) && l.onRelease != nil {
		l.onRelease()
	}
	l.bytes = nil
}

// Released reports whether Release has been called.
func (l *Lease) Released() bool {
	if l == nil {
		return true
	}
	return l.released.Load()
}
