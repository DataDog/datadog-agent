// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sizeguard

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// LimitHeader is the response header in which the intake advertises the metadata payload limits
// of the organization, for example "uncompressed=3145728, compressed=3200000, mode=enforce".
const LimitHeader = "DD-Max-Metadata-Payload-Size"

// MinLimit is the smallest limit the Agent accepts from the intake. A header with a lower limit
// is ignored, as if it were missing, so that a proxy or a bug can't make the Agent trim or drop
// every metadata payload.
const MinLimit = 1 << 20

// IntakeMode is how a destination asks the Agent to treat its limit.
type IntakeMode string

// Intake modes.
const (
	// IntakeModeReport means the destination accepts payloads over its limit: the Agent sends them
	// unchanged, and only reports their sizes.
	IntakeModeReport IntakeMode = "report"
	// IntakeModeEnforce means the destination rejects payloads over its limit: the Agent applies
	// its own Mode to them.
	IntakeModeEnforce IntakeMode = "enforce"
)

// Limits are the limits advertised by one destination.
type Limits struct {
	// Uncompressed is the limit on the size of the uncompressed payload, in bytes.
	Uncompressed int
	// Compressed is the limit on the size of the compressed payload, in bytes, or 0 when the
	// destination doesn't advertise one.
	Compressed int
	Mode       IntakeMode
}

// ParseLimitHeader parses the value of LimitHeader: comma-separated name=value pairs. Names the
// Agent doesn't know are ignored, so that the intake can add limits later. A missing or unknown
// mode counts as IntakeModeReport. ok is false when the header must be ignored: the uncompressed limit is
// missing, a known limit is repeated or is not an integer, or a limit is below MinLimit.
func ParseLimitHeader(value string) (l Limits, ok bool) {
	l.Mode = IntakeModeReport
	seen := map[string]bool{}
	for field := range strings.SplitSeq(value, ",") {
		name, val, found := strings.Cut(field, "=")
		if !found {
			if strings.TrimSpace(field) == "" {
				continue
			}
			return Limits{}, false
		}
		name = strings.ToLower(strings.TrimSpace(name))
		val = strings.TrimSpace(val)
		switch name {
		case "uncompressed", "compressed":
			if seen[name] {
				return Limits{}, false
			}
			n, err := strconv.Atoi(val)
			if err != nil || n < MinLimit {
				return Limits{}, false
			}
			if name == "uncompressed" {
				l.Uncompressed = n
			} else {
				l.Compressed = n
			}
		case "mode":
			if seen[name] {
				return Limits{}, false
			}
			if IntakeMode(strings.ToLower(val)) == IntakeModeEnforce {
				l.Mode = IntakeModeEnforce
			}
		}
		seen[name] = true
	}
	return l, l.Uncompressed > 0
}

// Effective is the limit the Agent applies, derived from every destination's advertised limits.
type Effective struct {
	// Advertised is false until a destination advertises its limits. The Agent then keeps its
	// existing behaviour and only reports payload sizes.
	Advertised bool
	// Mode is what the guard does with a payload over Target: the Agent's mode when a destination
	// enforces its limit, ModeReport otherwise.
	Mode Mode
	// Target is the uncompressed limit: when the Agent enforces, the lowest limit of the
	// destinations that enforce theirs; otherwise, the lowest advertised limit.
	Target int
	// Compressed is the lowest compressed limit among the same destinations, or 0 when none is
	// advertised.
	Compressed int
}

// Store holds the limits advertised by each destination. The serializer encodes a payload once
// and the forwarder sends it to every destination, so the Agent applies the lowest limit. It is
// safe for concurrent use.
//
// A destination's limits change only when one of its responses carries a valid LimitHeader: a
// response without it, whatever its status, may come from a proxy or from an intake instance that
// doesn't know the header, and changes nothing. Limits are kept in memory only.
//
// A destination is never forgotten. When one goes away at runtime, for example when an API key
// is removed or the keys are reordered, its last limits still count toward the lowest limit until
// the Agent restarts. This is a known limitation: removing a key at runtime is rare.
//
// Responses are recorded in the order they arrive. While a destination changes its limit, a
// delayed response can still carry the previous one and replace the new limit, until the next
// response restores it.
type Store struct {
	mu            sync.RWMutex
	byDestination map[string]Limits
	effective     Effective
	mode          Mode
}

// NewStore returns an empty Store for an Agent in the given mode: what it does with a payload over
// the limit of a destination that enforces it. With ModeReport, the Agent never drops, splits or
// trims, whatever the destinations advertise.
func NewStore(mode Mode) *Store {
	if _, ok := ParseMode(string(mode)); !ok {
		mode = ModeReport
	}
	return &Store{byDestination: map[string]Limits{}, mode: mode}
}

// Observe records the limits a destination advertises in a response header. It returns true when
// the header was valid and recorded. A header sent on several lines is read as one comma-separated
// list, as HTTP defines it.
func (s *Store) Observe(destination string, header http.Header) bool {
	value := strings.Join(header.Values(LimitHeader), ",")
	if value == "" {
		return false
	}
	l, ok := ParseLimitHeader(value)
	if !ok {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byDestination[destination] == l {
		return true
	}
	s.byDestination[destination] = l
	s.effective = s.compute()
	return true
}

// Effective returns the limit the Agent applies now.
func (s *Store) Effective() Effective {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.effective
}

func (s *Store) compute() Effective {
	var report, enforce Effective
	for _, l := range s.byDestination {
		lowest(&report, l)
		if l.Mode == IntakeModeEnforce && s.mode != ModeReport {
			lowest(&enforce, l)
		}
	}
	if enforce.Advertised {
		enforce.Mode = s.mode
		return enforce
	}
	report.Mode = ModeReport
	return report
}

func lowest(e *Effective, l Limits) {
	if !e.Advertised || l.Uncompressed < e.Target {
		e.Target = l.Uncompressed
	}
	if l.Compressed > 0 && (e.Compressed == 0 || l.Compressed < e.Compressed) {
		e.Compressed = l.Compressed
	}
	e.Advertised = true
}

// ShouldResend reports whether a payload rejected with HTTP 413 should be produced and sent again:
// only in ModeReshape, where a new payload is shaped to the new limit, and only when a limit now in effect is lower than the one the rejected
// payload was shaped to. Otherwise a new send would be rejected again. shapedTarget and
// shapedCompressed are the uncompressed and compressed limits the payload was shaped to, 0 when it
// wasn't shaped to any.
func (s *Store) ShouldResend(shapedTarget, shapedCompressed int) bool {
	e := s.Effective()
	if e.Mode != ModeReshape || e.Target <= 0 {
		return false
	}
	if shapedTarget <= 0 || e.Target < shapedTarget {
		return true
	}
	return e.Compressed > 0 && (shapedCompressed <= 0 || e.Compressed < shapedCompressed)
}
