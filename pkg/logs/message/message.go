// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package message provides log message data structures and utilities
package message

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// TruncatedFlag is the flag that is added at the beginning
// or/and at the end of every trucated lines.
var TruncatedFlag = []byte("...TRUNCATED...")

// AggregatedJSONTag is added to recombined JSON log messages (if enabled).
const AggregatedJSONTag = "aggregated_json:true"

// EscapedLineFeed is used to escape new line character
// for multiline message.
// New line character needs to be escaped because they are used
// as delimiter for transport.
var EscapedLineFeed = []byte(`\n`)

// Payload represents an encoded collection of messages ready to be sent to the intake
type Payload struct {
	// The slice of sources message metadata encoded in the payload
	MessageMetas []*MessageMetadata
	// The encoded bytes to be sent to the intake (sometimes compressed)
	Encoded []byte
	// The content encoding. A header for HTTP, empty for TCP
	Encoding string
	// The size of the unencoded payload
	UnencodedSize int
}

// NewPayload creates a new payload with the given message metadata, encoded content, encoding type and unencoded size
func NewPayload(messageMetas []*MessageMetadata, encoded []byte, encoding string, unencodedSize int) *Payload {
	return &Payload{
		MessageMetas:  messageMetas,
		Encoded:       encoded,
		Encoding:      encoding,
		UnencodedSize: unencodedSize,
	}
}

// Count returns the number of messages
func (m *Payload) Count() int64 {
	return int64(len(m.MessageMetas))
}

// Size returns the size of the message.
func (m *Payload) Size() int64 {
	var size int64
	for _, m := range m.MessageMetas {
		size += m.Size()
	}
	return size
}

// Message represents a log line sent to datadog, with its metadata
type Message struct {
	MessageContent
	MessageMetadata
}

// MessageMetadata contains metadata information about a log message
//
//nolint:revive // exported: ignore package name struct conflict
type MessageMetadata struct {
	Hostname           string
	Origin             *Origin
	Status             string
	IngestionTimestamp int64 // In nanoseconds
	// routingToken identifies the original source record in an injected routed
	// pipeline. It is copied with a batch but never serialized into an intake.
	routingToken uint64
	// routingBarrier is used only by injected provider flush markers. Markers
	// never enter a batch or an intake payload.
	routingBarrier *routingBarrier
	// RawDataLen tracks the original size of the message content before any trimming/transformation.
	// This is used when calculating the tailer offset - so this will NOT always be equal to `len(Content)`
	// This is also used to track the original content size before the message is processed and encoded later
	// in the pipeline.
	RawDataLen int
	// checkpointRawDataLen is the number of source bytes that may be included
	// when advancing a file tailer's checkpoint after this message. It differs
	// from RawDataLen when partial records from multiple streams are interleaved:
	// a completed message can be sent while an earlier record remains buffered,
	// but it must not move the restart position past that record.
	//
	// The companion boolean distinguishes the default behavior (use RawDataLen)
	// from an explicit zero that holds the checkpoint at its prior value.
	checkpointRawDataLen    int
	hasCheckpointRawDataLen bool
	checkpointOnly          bool
	// Extra information from the parsers
	ParsingExtra
	// Extra information for Serverless Logs messages
	ServerlessExtra
}

// routingBarrier is allocated only for flush markers. Setters replace this
// state so metadata copies preserve their independent channel and context values.
type routingBarrier struct {
	done chan struct{}
	ctx  context.Context
}

// RoutingToken returns the internal source record identity, if one was set.
func (m *MessageMetadata) RoutingToken() uint64 { return m.routingToken }

// SetRoutingToken sets the internal identity before a record enters processors.
func (m *MessageMetadata) SetRoutingToken(token uint64) { m.routingToken = token }

// RoutingBarrier returns the internal flush marker acknowledgement channel.
func (m *MessageMetadata) RoutingBarrier() chan struct{} {
	if m.routingBarrier == nil {
		return nil
	}
	return m.routingBarrier.done
}

// SetRoutingBarrier marks an internal flush barrier before pipeline dispatch.
func (m *MessageMetadata) SetRoutingBarrier(done chan struct{}) {
	m.routingBarrier = &routingBarrier{done: done, ctx: m.RoutingBarrierContext()}
}

// SetRoutingBarrierContext lets dispatch abandon a cancelled flush's wait.
func (m *MessageMetadata) SetRoutingBarrierContext(ctx context.Context) {
	m.routingBarrier = &routingBarrier{done: m.RoutingBarrier(), ctx: ctx}
}

// RoutingBarrierContext returns the originating flush context, if any.
func (m *MessageMetadata) RoutingBarrierContext() context.Context {
	if m.routingBarrier == nil {
		return nil
	}
	return m.routingBarrier.ctx
}

// MessageContent contains the message and possibly the tailer internal representation
// of every message.
//
// To use the MessageContent struct, use `GetContent() []byte` or SetContent([]byte)`
// makes sure of doing the right thing depending on the MessageContent state.
//
// MessageContent different states:
//
//	+-------------------+
//	| StateUnstructured | ------
//	+-------------------+      |
//	                           |
//	                           v
//	                      ( Processor )    +---------------+    ( Processor )    +--------------+
//	                      (  Renders  ) -> | StateRendered | -> (  Encodes  ) -> | StateEncoded |
//	                           ^           +---------------+                     +--------------+
//	                           |                 |
//	+-------------------+      |                 v
//	|  StateStructured  | ------          (   Diagnostic   )
//	+-------------------+                 (Message Receiver)
//
// In `StateUnstructured`, the content in `Content` is the raw log collected by the tailer.
// In `StateStructured`, `Content` is empty and the log information are in `StructuredContent`.
// In `StateRendered`, `Content` contains rendered data (from raw/structured logs to something
// ready to be encoded), the rest should not be used.
// In `StateEncoded`, `Content` contains the encoded data, the rest should not be used.
//
// Note that there is no state distinction between parsed and unparsed content as none was needed
// for the current implementation, but it is a potential future change with a `StateParsed` state.
type MessageContent struct { //nolint:revive
	// unstructured content
	content []byte
	// structured content
	structuredContent StructuredContent
	State             MessageContentState
}

// MessageContentState is used to represent the MessageContent state.
type MessageContentState uint32 // nolint:revive

const (
	// StateUnstructured for unstructured content (e.g. file tailing)
	StateUnstructured MessageContentState = iota
	// StateStructured for structured content (e.g. journald tailing, windowsevent tailing)
	StateStructured
	// StateRendered means that the MessageContent contains rendered (i.e. structured content has been rendered)
	StateRendered
	// StateEncoded means the MessageContent passed through the encoder (e.g. json encoder, proto encoder, ...)
	StateEncoded
)

// HasContent reports whether the message carries meaningful data.
// For structured messages, content lives in metadata fields (e.g. "siem",
// "journald"), so the message has content even when the "message" key is empty.
// For unstructured messages, content is present only when the raw bytes are
// non-empty.
func (m *MessageContent) HasContent() bool {
	if m.State == StateStructured {
		return m.structuredContent != nil
	}
	return len(m.content) > 0
}

// GetStructuredAttribute retrieves a dot-delimited attribute from structured
// content. For example, "siem.device_vendor" walks Data["siem"] ->
// map["device_vendor"]. Returns the string value and true if found.
// Non-string leaf types (int, float64, bool) are converted via strconv.
func (m *MessageContent) GetStructuredAttribute(path string) (string, bool) {
	if m.State != StateStructured {
		return "", false
	}
	return m.structuredContent.GetAttribute(path)
}

// splitEscapedPath splits a dot-delimited attribute path while respecting
// backslash escapes: \. represents a literal dot, \\ represents a literal
// backslash. Segments are unescaped after splitting.
func splitEscapedPath(s string) []string {
	var parts []string
	var seg []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case '.':
				seg = append(seg, '.')
			case '\\':
				seg = append(seg, '\\')
			default:
				seg = append(seg, '\\', s[i+1])
			}
			i++
			continue
		}
		if s[i] == '.' {
			parts = append(parts, string(seg))
			seg = seg[:0]
			continue
		}
		seg = append(seg, s[i])
	}
	parts = append(parts, string(seg))
	return parts
}

// GetContent returns the bytes array containing only the message content
// E.g. from a structured log:
//
//	Sep 12 14:38:14 user my-app[1316]: time="2023-09-12T14:38:14Z" level=info msg="Starting the main execution"
//
// It would only return the `[]byte` containing "Starting the main execution"
// While for unstructured log and for source configured with ProcessRawMessage=true,
// the whole `[]byte` content is returned.
// See `MessageContent` comment for more information as this method could also
// return the message content in different state (rendered, encoded).
func (m *MessageContent) GetContent() []byte {
	switch m.State {
	// for raw, rendered or encoded message, the data has
	// been written into m.Content
	case StateUnstructured, StateRendered, StateEncoded:
		return m.content
	// when using GetContent() on a structured log, we want
	// to only return the part containing the content (e.g. for message
	// processing or for scrubbing)
	case StateStructured:
		return m.structuredContent.GetContent()
	default:
		log.Error("Unknown state for message on call to SetContent:", m.State)
		return m.content
	}
}

// SetContent stores the given content as the content message.
// SetContent uses the current message state to know where
// to store the content.
func (m *MessageContent) SetContent(content []byte) {
	switch m.State {
	case StateStructured:
		m.structuredContent.SetContent(content)
	case StateUnstructured, StateRendered, StateEncoded:
		m.content = content
	default:
		log.Error("Unknown state for message on call to SetContent:", m.State)
		m.content = content
	}
}

// SetRendered sets the content for the MessageContent and sets MessageContent state to rendered.
func (m *MessageContent) SetRendered(content []byte) {
	m.content = content
	m.State = StateRendered
}

// SetEncoded sets the content for the MessageContent and sets MessageContent state to encoded.
func (m *MessageContent) SetEncoded(content []byte) {
	m.content = content
	m.State = StateEncoded
}

// ParsingExtra ships extra information parsers want to make available
// to the rest of the pipeline.
// E.g. Timestamp is used by the docker parsers to transmit a tailing offset.
type ParsingExtra struct {
	// Used by docker parsers to transmit an offset.
	Timestamp string
	// Stream identifies the container output stream used to reassemble partial lines.
	Stream      string
	IsPartial   bool
	IsTruncated bool
	IsMultiLine bool
	IsMRFAllow  bool
	Tags        []string
}

const (
	// StreamStdout identifies a container log record emitted on stdout.
	StreamStdout = "stdout"
	// StreamStderr identifies a container log record emitted on stderr.
	StreamStderr = "stderr"
)

// ServerlessExtra ships extra information from logs processing in serverless envs.
type ServerlessExtra struct {
	// Optional. Must be UTC. If not provided, time.Now().UTC() will be used
	// Used in the Serverless Agent
	Timestamp time.Time
}

// NewMessageWithSource constructs an unstructured message
// with content, status and a log source.
func NewMessageWithSource(content []byte, status string, source *sources.LogSource, ingestionTimestamp int64) *Message {
	return NewMessage(content, NewOrigin(source), status, ingestionTimestamp)
}

// NewMessageWithSourceWithParsingExtra adds isTruncated to the parsingExtra tag for a new unstructured message with content, status, source and ingestionTimestamp
func NewMessageWithSourceWithParsingExtra(content []byte, status string, source *sources.LogSource, ingestionTimestamp int64, isTruncated bool) *Message {
	msg := NewMessageWithSource(content, status, source, ingestionTimestamp)
	msg.ParsingExtra.IsTruncated = isTruncated
	return msg
}

// NewMessage constructs an unstructured message with content,
// status, origin and the ingestion timestamp.
func NewMessage(content []byte, origin *Origin, status string, ingestionTimestamp int64) *Message {
	return &Message{
		MessageContent: MessageContent{
			content: content,
			State:   StateUnstructured,
		},
		MessageMetadata: MessageMetadata{
			Origin:             origin,
			Status:             status,
			RawDataLen:         len(content),
			IngestionTimestamp: ingestionTimestamp,
		},
	}
}

// NewCheckpointOnlyMessage carries a sampled log's file checkpoint delta without its content.
func NewCheckpointOnlyMessage(checkpointRawDataLen int) *Message {
	msg := &Message{MessageContent: MessageContent{State: StateUnstructured}}
	msg.SetRawDataLenForCheckpoint(checkpointRawDataLen)
	msg.checkpointOnly = true
	return msg
}

// NewMessageWithParsingExtra adds parsingExtra data to a new message
func NewMessageWithParsingExtra(content []byte, origin *Origin, status string, ingestionTimestamp int64, parsingExtra ParsingExtra) *Message {
	msg := NewMessage(content, origin, status, ingestionTimestamp)
	msg.ParsingExtra = parsingExtra
	return msg
}

// NewStructuredMessage creates a new message that had some structure the moment
// it has been captured through a tailer.
// e.g. a journald message which is a JSON object containing extra information, including
// the actual message of the entry. We need these objects to be able to apply
// processing on the message entry only, while we still have to send all
// the information to the intake.
func NewStructuredMessage(content StructuredContent, origin *Origin, status string, ingestionTimestamp int64) *Message {
	return &Message{
		MessageContent: MessageContent{
			structuredContent: content,
			State:             StateStructured,
		},
		MessageMetadata: MessageMetadata{
			Origin:             origin,
			Status:             status,
			IngestionTimestamp: ingestionTimestamp,
		},
	}
}

// NewStructuredMessageWithParsingExtra adds isTruncated to the parsingExtra tag for a new structured message with content, status, origin and ingestionTimestamp
func NewStructuredMessageWithParsingExtra(content StructuredContent, origin *Origin, status string, ingestionTimestamp int64, isTruncated bool) *Message {
	msg := NewStructuredMessage(content, origin, status, ingestionTimestamp)
	msg.ParsingExtra.IsTruncated = isTruncated
	return msg
}

// Render renders the message.
// The only state in which this call is changing the content for a StateStructured message.
func (m *Message) Render() ([]byte, error) {
	switch m.State {
	case StateUnstructured:
		return m.content, nil
	case StateStructured:
		data, err := m.MessageContent.structuredContent.Render()
		if err != nil {
			return nil, err
		}
		return data, nil
	case StateRendered:
		return m.content, nil
	case StateEncoded:
		return m.content, errors.New("render call on an encoded message")
	default:
		return m.content, errors.New("unknown message state for rendering")
	}
}

// Methods implementing observer.LogView for read-only observation.

// GetHostname returns the message hostname.
func (m *Message) GetHostname() string {
	return m.Hostname
}

// GetTimestampUnixMilli returns the message ingestion timestamp in Unix milliseconds.
func (m *Message) GetTimestampUnixMilli() int64 {
	return m.IngestionTimestamp / 1000000
}

// LogTimestamp returns the timestamp the log is sent with, taking the first of:
//   - ServerlessExtra.Timestamp, when set;
//   - ParsingExtra.Timestamp, when useContainerTimestamp is set and it parses
//     as RFC3339Nano;
//   - IngestionTimestamp, when positive, in UTC;
//   - the current time, in UTC.
//
// Callers must pass logs_config.use_container_timestamp.
func (m *MessageMetadata) LogTimestamp(useContainerTimestamp bool) time.Time {
	if !m.ServerlessExtra.Timestamp.IsZero() {
		return m.ServerlessExtra.Timestamp
	}
	if m.ParsingExtra.Timestamp != "" && useContainerTimestamp {
		if logTime, err := time.Parse(time.RFC3339Nano, m.ParsingExtra.Timestamp); err == nil {
			return logTime
		}
	}
	if m.IngestionTimestamp > 0 {
		return time.Unix(0, m.IngestionTimestamp).UTC()
	}
	return time.Now().UTC()
}

// StructuredContent stores enough information from a tailer to manipulate a
// structured log message (from journald or windowsevents) and to render it to
// be encoded later on in the pipeline.
type StructuredContent interface {
	Render() ([]byte, error)
	GetContent() []byte
	SetContent([]byte)
	// GetAttribute retrieves a dot-delimited attribute (e.g. "syslog.hostname").
	// Returns the string value and true if found, or ("", false) otherwise.
	GetAttribute(path string) (string, bool)
}

// BasicStructuredContent is used by tailers creating structured logs
// but with basic needs for transport.
// The message from the log is stored in the "message" key.
type BasicStructuredContent struct {
	Data map[string]interface{}
}

// Render renders in json the underlying data, it is then ready to be
// encoded and sent to the intake. See the `MessageContent` comment.
func (m *BasicStructuredContent) Render() ([]byte, error) {
	return json.Marshal(m.Data)
}

// GetContent returns the message part of the structured log,
// in the "message" key of the underlying map.
func (m *BasicStructuredContent) GetContent() []byte {
	if value, exists := m.Data["message"]; exists {
		return []byte(value.(string))
	}
	log.Error("BasicStructuredContent not containing any message")
	return []byte{}
}

// SetContent stores the message part of the structured log,
// in the "message" key of the underlying map.
func (m *BasicStructuredContent) SetContent(content []byte) {
	// we want to store it typed as a string for the json
	// marshaling to properly marshal it as a string.
	m.Data["message"] = string(content)
}

// GetAttribute walks a dot-delimited path through the nested Data map.
// Non-string leaf types (int, float64, bool) are converted to strings.
func (m *BasicStructuredContent) GetAttribute(path string) (string, bool) {
	parts := splitEscapedPath(path)
	var current interface{} = m.Data
	for _, key := range parts {
		obj, ok := current.(map[string]interface{})
		if !ok {
			return "", false
		}
		current, ok = obj[key]
		if !ok {
			return "", false
		}
	}
	switch v := current.(type) {
	case string:
		return v, true
	case int:
		return strconv.Itoa(v), true
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64), true
	case bool:
		return strconv.FormatBool(v), true
	default:
		return "", false
	}
}

// GetStatus gets the status of the message.
// if status is not set, StatusInfo will be returned.
func (m *MessageMetadata) GetStatus() string {
	if m.Status == "" {
		return StatusInfo
	}
	return m.Status
}

// GetLatency returns the latency delta from ingestion time until now
func (m *MessageMetadata) GetLatency() int64 {
	return time.Now().UnixNano() - m.IngestionTimestamp
}

// Tags returns all tags that this message is attached with.
func (m *MessageMetadata) Tags() []string {
	return m.Origin.Tags()
}

// TagsToString returns all tags that this message is attached with, as a string.
func (m *MessageMetadata) TagsToString() string {
	return m.Origin.TagsToString()
}

// Count returns the number of messages
func (m *MessageMetadata) Count() int64 {
	return 1
}

// Size returns the size of the message.
func (m *MessageMetadata) Size() int64 {
	return int64(m.RawDataLen)
}

// RawDataLenForCheckpoint returns the number of source bytes that a file
// tailer may safely include when advancing its checkpoint for this message.
func (m *MessageMetadata) RawDataLenForCheckpoint() int {
	if !m.hasCheckpointRawDataLen {
		return m.RawDataLen
	}
	return m.checkpointRawDataLen
}

// SetRawDataLenForCheckpoint overrides the source byte count used to advance a
// file tailer's checkpoint. Passing zero explicitly holds the prior checkpoint.
func (m *MessageMetadata) SetRawDataLenForCheckpoint(rawDataLen int) {
	m.checkpointRawDataLen = rawDataLen
	m.hasCheckpointRawDataLen = true
}

// IsCheckpointOnly reports whether the message carries only a file checkpoint delta.
func (m *MessageMetadata) IsCheckpointOnly() bool {
	return m.checkpointOnly
}

// RecordProcessingRule records the application of a processing rule to a message.
func (m *MessageMetadata) RecordProcessingRule(ruleType string, ruleName string) {
	if m.Origin != nil && m.Origin.LogSource != nil {
		m.Origin.LogSource.ProcessingInfo.Inc(ruleType + ":" + ruleName)
	} else {
		nilSource := "LogSource"
		if m.Origin == nil {
			nilSource = "Origin"
		}
		log.Debugf("Unable to record processing rule: %s is nil", nilSource)
	}
}

// RecordProcessingRuleFailure records that a processing rule could not run on a message.
// The reason says why and the outcome what became of the message, such as "dropped"
// or "skipped". Both show in the source's status, so they must be short fixed labels,
// never message content or error text. It returns how many messages of the source this
// rule failed on for that reason and outcome, including this one, or 0 when the message
// has no source to record it on.
func (m *MessageMetadata) RecordProcessingRuleFailure(ruleType, ruleName, reason, outcome string) int64 {
	if m.Origin != nil && m.Origin.LogSource != nil {
		return m.Origin.LogSource.ProcessingInfo.IncFailure(ruleType+":"+ruleName, reason, outcome)
	}
	nilSource := "LogSource"
	if m.Origin == nil {
		nilSource = "Origin"
	}
	log.Debugf("Unable to record processing rule failure: %s is nil", nilSource)
	return 0
}

// TruncatedReasonTag returns a tag with the reason for truncation.
func TruncatedReasonTag(reason string) string {
	return "truncated:" + reason
}

// MultiLineSourceTag returns a tag for multiline logs.
func MultiLineSourceTag(source string) string {
	return "multiline:" + source
}

// LogSourceTag returns a tag indicating the stream a container log line came from.
// Example values: "logsource:stdout", "logsource:stderr".
func LogSourceTag(stream string) string {
	return "logsource:" + stream
}

// IsMRF returns true if the payload should be sent to MRF endpoints.
func (m *Payload) IsMRF() bool {
	if len(m.MessageMetas) == 0 {
		return false
	}
	// all messages in a payload are either all MRF or not
	return m.MessageMetas[0].IsMRFAllow
}
