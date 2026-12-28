// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package sizeguard decides, before a JSON metadata payload is sent, whether it is sent as is,
// split into chunks, trimmed, or dropped, so that what reaches the intake fits the limit the
// intake advertises.
//
// The framework owns the pipeline (measure, split, trim, drop), the size accounting, the markers
// written into the payload and the decision reported to the caller. Payload owners own the policy:
// a payload type opts in by implementing Splitter, Trimmer, both, or neither. Trimming is a loss
// decision: what a Trimmer removes, and in which order, is decided by the team that owns the data.
//
// The size of a payload is the length of the bytes the Agent sends, before compression: the
// output of its MarshalJSON method plus the markers the framework adds.
package sizeguard

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"github.com/DataDog/datadog-agent/pkg/serializer/marshaler"
)

// Decision is what the guard did with a payload. Values are a bounded set, usable as telemetry tags.
type Decision string

// Decisions.
const (
	// DecisionNoop means the payload fits the limit and is sent unchanged.
	DecisionNoop Decision = "noop"
	// DecisionSplit means the payload is sent as several chunks that each fit the limit.
	DecisionSplit Decision = "split"
	// DecisionTrim means low-value sections were removed from the payload so that it fits.
	DecisionTrim Decision = "trim"
	// DecisionSplitTrim means the payload was split and at least one chunk was trimmed.
	DecisionSplitTrim Decision = "split_trim"
	// DecisionDrop means the payload can't be made to fit and nothing is sent.
	DecisionDrop Decision = "drop"
	// DecisionOverLimit means the payload is over the limit but is sent unchanged: the mode is
	// ModeReport, or isn't a known mode.
	DecisionOverLimit Decision = "over_limit"
)

// Reason explains a drop. Values are a bounded set, usable as telemetry tags.
type Reason string

// Drop reasons.
const (
	ReasonNone Reason = ""
	// ReasonOverTarget means a part is over the limit and can't be sent: the mode is ModeDropOnly,
	// which drops it without trying to split or trim it, or the mode is ModeReshape and the part is
	// still over the limit after its whole trim ladder, has no trim ladder, or is a split whose
	// base is over the limit on its own. The mode, reported with the decision, tells which.
	ReasonOverTarget Reason = "over_target"
	// ReasonTooManyChunks means the split needs more chunks than allowed.
	ReasonTooManyChunks Reason = "too_many_chunks"
	// ReasonOverCompressedLimit means a part is over the compressed limit after compression. The
	// guard works on uncompressed sizes: the caller checks this one after compressing the parts.
	ReasonOverCompressedLimit Reason = "over_compressed_limit"
	// ReasonPolicyError means a Splitter or a trim step returned an error, or a part could not be
	// marshalled.
	ReasonPolicyError Reason = "policy_error"
)

var (
	// ErrTooManyChunks is returned by a Splitter when the payload needs more chunks than allowed.
	ErrTooManyChunks = errors.New("payload needs too many chunks")
	// ErrBaseTooLarge is returned by a Splitter when the part of the payload every chunk repeats
	// (its base) is over the target on its own, so that no chunk can fit. The framework then drops
	// the payload, even when it implements Trimmer: trimming the base before splitting is not
	// supported. A single unit over the target is not an error: it gets a chunk of its own.
	ErrBaseTooLarge = errors.New("the base of the payload is too large for one chunk")
)

// Splitter is implemented by the owner of a payload type that can be cut along its backend units.
//
// Split returns at most maxChunks chunks whose size is at most target, except for a chunk that holds a single unit
// too large on its own: that chunk may be over target, and the framework then trims it if the
// chunk's payload implements Trimmer, or drops the whole payload otherwise. The chunks must follow
// the payload's backend units, keep the invariants the backend relies on, and be deterministic for
// a given input. The chunks, and the data they reference, must not change until the plan has been
// emitted: Emit marshals them then.
//
// Each chunk reports its size, computed without marshalling it (see PackGroups and MemberSize).
// The framework plans the split from these sizes, and checks them when the chunks are marshalled:
// a chunk whose JSON differs in size from what it reported is an error, and the payload is
// dropped. Chunks must therefore not share data that a trim step of another chunk changes.
//
// The top-level names _chunk and _trimmed are reserved for the framework's markers: neither the
// payload nor its chunks may have them.
//
// Split returns ErrTooManyChunks or ErrBaseTooLarge, wrapped or not, when the payload can't be
// split within these bounds: the framework then drops it with the matching reason. In particular,
// a payload whose base (what every chunk repeats) is over target on its own is dropped, without
// trimming: the base can't be trimmed before the split, since the split needs its final size.
type Splitter interface {
	Split(target, maxChunks int) ([]Chunk, error)
}

// Chunk is one part of a split payload, with the size of its marshalled JSON computed by the owner.
// Body is optional: when the Splitter already has the chunk's marshalled JSON, the framework uses
// it, and Size, instead of marshalling Payload. It must be the JSON Payload marshals to.
type Chunk struct {
	Payload marshaler.TypedJSONMarshaler
	Body    []byte
	Size    int
}

// Trimmer is implemented by the owner of a payload type whose low-value sections can be left out
// when the payload is over the limit. It returns the trim ladder, from the least to the most
// valuable data. The framework applies the shortest prefix of the ladder that makes the payload
// fit. Anything the ladder doesn't cover is core data, and is never trimmed. The top-level names
// _chunk and _trimmed are reserved for the framework's markers: the payload may not have them.
type Trimmer interface {
	TrimLadder() []TrimStep
}

// Action is what a trim step does to its section. Values are a bounded set, usable as telemetry tags.
type Action string

// Trim actions.
const (
	// ActionRemove removes a section entirely.
	ActionRemove Action = "remove"
	// ActionCap shortens a section, for example by keeping only its first entries.
	ActionCap Action = "cap"
)

// TrimStep is one rung of a trim ladder.
type TrimStep struct {
	// Name identifies the step in telemetry and in the _trimmed marker. It must come from a short,
	// fixed list declared by the owner.
	Name   string
	Action Action
	// Apply trims the payload the ladder belongs to, in place, and returns the exact number of bytes
	// its marshalled JSON loses, and the number of items removed when the step removes whole items.
	// It may change only what the payload owns: when the payload shares nested maps or slices with
	// the component that built it, Apply copies them before changing them. The framework checks the
	// saving when it marshals the trimmed payload. A step that reports more than it saves only
	// costs a marshal; one that reports less makes the ladder apply more steps than needed.
	Apply func() (saved int, items int, err error)
}

// Mode is what the guard does with a payload over the limit. Values are a bounded set, usable as
// telemetry tags.
type Mode string

// Modes.
const (
	// ModeReport sends the payload unchanged, and only reports that it is over the limit.
	ModeReport Mode = "report"
	// ModeDropOnly drops the payload, without trying to split or trim it.
	ModeDropOnly Mode = "drop_only"
	// ModeReshape splits and trims the payload to fit the limit. Trimming removes data, and a
	// payload that can't be reshaped to fit is dropped, as is a payload whose type implements
	// neither Splitter nor Trimmer.
	ModeReshape Mode = "reshape"
)

// ParseMode returns the mode named s. ok is false when s names no mode.
func ParseMode(s string) (m Mode, ok bool) {
	switch m := Mode(s); m {
	case ModeReport, ModeDropOnly, ModeReshape:
		return m, true
	}
	return ModeReport, false
}

// Policy is the limit the guard enforces for one payload.
type Policy struct {
	// Target is the largest size allowed for each part sent, in bytes of uncompressed JSON.
	Target int
	// Mode is what the guard does when the payload is over Target. The zero value, like an unknown
	// mode, is ModeReport.
	Mode Mode
	// MaxChunks is the largest number of chunks a split may produce.
	MaxChunks int
}

// TrimRecord describes one trim step applied to a part. It is written in the _trimmed marker.
type TrimRecord struct {
	Step   string `json:"step"`
	Action Action `json:"action"`
	// Bytes is the saving reported by the step.
	Bytes int `json:"bytes"`
	// Items is the number of items removed, when the step removes whole items.
	Items  int    `json:"items,omitempty"`
	Reason string `json:"reason"`
}

// trimReasonSize is the reason written in TrimRecord: the step was applied to fit the size limit.
const trimReasonSize = "size"

// Part is one body to send.
type Part struct {
	// Body is read-only, and only valid during the call to the Emit callback.
	Body []byte
	// Trimmed is shared with the plan: callers must not modify it.
	Trimmed []TrimRecord
}

// Plan is what the guard decided for a payload. Its parts are marshalled only when emitted.
type Plan struct {
	Decision Decision
	Reason   Reason
	// InputSize is the size of the payload as marshalled by its MarshalJSON method.
	InputSize int
	// Mismatches counts the trims whose predicted size differed from the marshalled size. A
	// mismatch means a trim step reported a wrong saving; the framework then goes on from the real
	// size.
	Mismatches int

	parts   []plannedPart
	chunked bool
	groupID string
	target  int
}

type plannedPart struct {
	payload marshaler.TypedJSONMarshaler
	// body is set when the part was marshalled while planning: the input itself, or a trimmed part.
	body    []byte
	size    int
	trimmed []TrimRecord
}

// Len returns the number of parts to send: 0 when the payload is dropped.
func (pl *Plan) Len() int {
	return len(pl.parts)
}

// Trimmed returns the trim steps applied to each part, in part order. The records are shared with
// the plan: callers must not modify them.
func (pl *Plan) Trimmed() [][]TrimRecord {
	out := make([][]TrimRecord, len(pl.parts))
	for i, part := range pl.parts {
		out[i] = part.trimmed
	}
	return out
}

// Emit marshals the parts one at a time, adds their markers, checks their size and passes them to
// fn, in order. Emit stops at the first error. The caller hands the parts to the forwarder only
// once Emit has returned nil, so that a split payload is submitted whole or not at all.
func (pl *Plan) Emit(fn func(Part) error) error {
	for i, part := range pl.parts {
		// A body kept by the plan is copied when the marker is added, so that Emit can run more
		// than once. A body marshalled here is owned by Emit: the marker is appended in place.
		body, owned := part.body, false
		if body == nil {
			var err error
			if body, err = part.payload.MarshalJSON(); err != nil {
				return fmt.Errorf("marshal %s chunk: %w", part.payload.PayloadType(), err)
			}
			// The chunk was planned from the size its Splitter reported. Sizes are exact, so a
			// difference, even below the target, means a wrong size or data that changed after
			// planning, for example trimmed through another chunk.
			if len(body) != part.size {
				return fmt.Errorf("size guard accounting error: part %d of %s is %d bytes, planned as %d",
					i, part.payload.PayloadType(), len(body), part.size)
			}
			owned = true
		}
		if pl.chunked {
			var err error
			marker := chunkMarker{ID: pl.groupID, Index: i, Count: len(pl.parts)}
			add := appendMember
			if owned {
				add = appendMemberOwned
			}
			if body, err = add(body, chunkKey, marker); err != nil {
				return err
			}
		}
		// Sizes are computed exactly, so this only guards against an accounting error, for example
		// a Splitter that reports a wrong chunk size.
		if pl.target > 0 && len(body) > pl.target {
			return fmt.Errorf("size guard accounting error: part %d of %s is %d bytes, over the target of %d",
				i, part.payload.PayloadType(), len(body), pl.target)
		}
		if err := fn(Part{Body: body, Trimmed: part.trimmed}); err != nil {
			return err
		}
	}
	return nil
}

// Collect emits every part and returns copies of their bodies. Their Trimmed records are shared
// with the plan, as in Emit. It holds every part in memory, so it is meant for tests and debugging,
// not for the send path.
func (pl *Plan) Collect() ([]Part, error) {
	var parts []Part
	err := pl.Emit(func(part Part) error {
		part.Body = slices.Clone(part.Body)
		parts = append(parts, part)
		return nil
	})
	return parts, err
}

// Guard runs the size policy on metadata payloads. It is safe for concurrent use.
type Guard struct {
	newID func() string
}

// New returns a Guard.
func New() *Guard {
	return &Guard{newID: newGroupID}
}

// Evaluate plans what to send for p, whose marshalled body is body. body must be the output of
// p.MarshalJSON(), and the guard takes ownership of it. In ModeReshape, trim steps change p in
// place. The MarshalJSON methods of p and of the chunks a Splitter returns must return a compact
// JSON object in a new buffer on each call, as json.Marshal does: sizes are computed on compact
// JSON, and the guard appends its markers to that buffer in place.
//
// A payload that fits costs one length comparison. Only an oversized payload in ModeReshape is split
// or trimmed. While planning, only the parts over the target are marshalled, to be trimmed.
// When one of them can't fit, the payload is dropped before any other part is marshalled. Emit
// marshals the rest.
//
// The returned error describes a policy error; the plan is then a drop with ReasonPolicyError.
func (g *Guard) Evaluate(p marshaler.TypedJSONMarshaler, body []byte, pol Policy) (*Plan, error) {
	pl := &Plan{InputSize: len(body), target: pol.Target}
	whole := []plannedPart{{payload: p, body: body, size: len(body)}}

	if pol.Target <= 0 || len(body) <= pol.Target {
		pl.Decision = DecisionNoop
		pl.parts = whole
		pl.target = 0
		return pl, nil
	}
	if pol.Mode == ModeDropOnly {
		return drop(pl, ReasonOverTarget), nil
	}
	splitter, splits := p.(Splitter)
	_, trims := p.(Trimmer)
	if pol.Mode != ModeReshape {
		pl.Decision = DecisionOverLimit
		pl.parts = whole
		// The payload is sent over the limit on purpose: Emit must not reject it.
		pl.target = 0
		return pl, nil
	}
	if !splits && !trims {
		// Nothing can reshape the payload, and the intake would reject it.
		return drop(pl, ReasonOverTarget), nil
	}

	parts := whole
	// A split into at most one chunk can't make the payload smaller: it goes to the trim ladder,
	// and without the room a chunk marker would take, since a single part carries none.
	if splits && pol.MaxChunks > 1 {
		reserve := chunkMarkerReserve(pol.MaxChunks)
		if reserve >= pol.Target {
			return drop(pl, ReasonPolicyError), fmt.Errorf("target %d leaves no room for the chunk marker", pol.Target)
		}
		chunks, err := splitter.Split(pol.Target-reserve, pol.MaxChunks)
		switch {
		case errors.Is(err, ErrTooManyChunks):
			return drop(pl, ReasonTooManyChunks), nil
		case errors.Is(err, ErrBaseTooLarge):
			return drop(pl, ReasonOverTarget), nil
		case err != nil:
			return drop(pl, ReasonPolicyError), fmt.Errorf("split %s payload: %w", p.PayloadType(), err)
		}
		switch {
		case len(chunks) == 0:
			return drop(pl, ReasonPolicyError), fmt.Errorf("split %s payload: no chunk returned", p.PayloadType())
		case len(chunks) > pol.MaxChunks:
			return drop(pl, ReasonTooManyChunks), nil
		case len(chunks) > 1:
			pl.chunked = true
		}
		parts = make([]plannedPart, len(chunks))
		for i, c := range chunks {
			if c.Payload == nil {
				return drop(pl, ReasonPolicyError), fmt.Errorf("split %s payload: chunk %d has no payload", p.PayloadType(), i)
			}
			parts[i] = plannedPart{payload: c.Payload, size: c.Size}
			if c.Body != nil {
				// A Body is used as is: its size must still be the one the chunk reports.
				if len(c.Body) != c.Size {
					return drop(pl, ReasonPolicyError), fmt.Errorf("size guard accounting error: chunk %d of %s is %d bytes, reported as %d",
						i, p.PayloadType(), len(c.Body), c.Size)
				}
				parts[i].body = c.Body
			}
		}
	}

	trimmed := false
	for i := range parts {
		part := &parts[i]
		// Split was given room for the widest marker of MaxChunks chunks: each part is checked
		// against the marker it will carry.
		budget := pol.Target
		if pl.chunked {
			budget -= chunkMarkerSize(i, len(parts))
		}
		if part.body == nil && part.size <= budget {
			continue
		}
		if part.body != nil && len(part.body) <= budget {
			continue
		}
		t, ok := part.payload.(Trimmer)
		if !ok {
			return drop(pl, ReasonOverTarget), nil
		}
		if part.body == nil {
			var err error
			if part.body, err = part.payload.MarshalJSON(); err != nil {
				return drop(pl, ReasonPolicyError), fmt.Errorf("marshal %s chunk: %w", p.PayloadType(), err)
			}
			// Sizes are exact, as Emit checks for the chunks it marshals: a difference is an
			// accounting error, whichever stage finds it.
			if len(part.body) != part.size {
				return drop(pl, ReasonPolicyError), fmt.Errorf("size guard accounting error: part %d of %s is %d bytes, planned as %d",
					i, p.PayloadType(), len(part.body), part.size)
			}
		}
		res, err := runLadder(part.payload, t.TrimLadder(), part.body, budget)
		pl.Mismatches += res.mismatches
		if err != nil {
			return drop(pl, ReasonPolicyError), fmt.Errorf("trim %s payload: %w", p.PayloadType(), err)
		}
		if res.body == nil {
			// One part can't fit: drop the whole payload, so it is sent whole or not at all.
			return drop(pl, ReasonOverTarget), nil
		}
		part.body, part.trimmed, part.size = res.body, res.records, len(res.body)
		trimmed = true
	}

	pl.parts = parts
	// The chunk marker is added by Emit, within the reserve: each part must fit the target with it.
	if pl.chunked {
		pl.groupID = g.newID()
	}
	switch {
	case pl.chunked && trimmed:
		pl.Decision = DecisionSplitTrim
	case pl.chunked:
		pl.Decision = DecisionSplit
	case trimmed:
		pl.Decision = DecisionTrim
	default:
		// The Splitter returned a single chunk that fits: nothing was split or trimmed.
		pl.Decision = DecisionNoop
	}
	return pl, nil
}

func drop(pl *Plan, reason Reason) *Plan {
	pl.Decision = DecisionDrop
	pl.Reason = reason
	pl.parts = nil
	return pl
}

// groupIDBytes is the number of random bytes in a chunk marker's ID, written in hex.
const groupIDBytes = 16

func newGroupID() string {
	var b [groupIDBytes]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

var errNotObject = errors.New("payload is not a JSON object")
