// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package decoder

import (
	"bytes"
	"io"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// h2Preface is the RFC 7540 HTTP/2 client connection preface.
var h2Preface = []byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")

// h2Callbacks receives parsed HTTP/2 frame semantics from h2Stream.
type h2Callbacks struct {
	onHeaders   func(streamID uint32, fields []hpack.HeaderField, endStream bool)
	onData      func(streamID uint32, payload []byte, endStream bool)
	onRSTStream func(streamID uint32)
	onGoAway    func(lastStreamID uint32)
}

// h2Stream reassembles and HPACK-decodes a single unidirectional HTTP/2 byte stream.
// Shared by outer HBONE tunnels (ztunnel & Envoy), Envoy sidecar HTTP/2/gRPC, and
// waypoint inner-HBONE HTTP/2 streams.
type h2Stream struct {
	aligned          bool
	buf              []byte
	maxBufBytes      int
	dec              *hpack.Decoder
	pending          []hpack.HeaderField
	headerStreamID   uint32
	inHeaderBlock    bool
	endStreamPending bool
}

func newH2Stream(maxBufBytes int) *h2Stream {
	s := &h2Stream{maxBufBytes: maxBufBytes}
	s.resetHPACK()
	return s
}

func (s *h2Stream) resetHPACK() {
	s.pending = nil
	s.inHeaderBlock = false
	s.headerStreamID = 0
	s.endStreamPending = false
	s.dec = hpack.NewDecoder(4096, func(hf hpack.HeaderField) {
		s.pending = append(s.pending, hf)
	})
}

// plausibleH2Frame sanity-checks a 9-byte HTTP/2 frame header before passing it
// to the framer/HPACK decoder, preventing misaligned payload garbage from
// poisoning the HPACK dynamic table.
func plausibleH2Frame(b []byte) bool {
	if len(b) < 9 {
		return false
	}
	ln := int(b[0])<<16 | int(b[1])<<8 | int(b[2])
	typ := b[3]
	// RFC 7540 §4.1: reserved bit (MSB of stream ID) must be 0.
	if b[5]&0x80 != 0 {
		return false
	}
	stream := uint32(b[5])<<24 | uint32(b[6])<<16 | uint32(b[7])<<8 | uint32(b[8])
	if ln > 16384 {
		return false
	}
	switch typ {
	case 0, 1, 2, 3, 9: // DATA, HEADERS, PRIORITY, RST_STREAM, CONTINUATION
		return stream != 0
	case 4, 6, 7: // SETTINGS, PING, GOAWAY
		return stream == 0
	case 8: // WINDOW_UPDATE
		return true
	default: // 5 PUSH_PROMISE + unknown
		return false
	}
}

// looksLikeH2 reports whether b starts with the HTTP/2 preface or a plausible HTTP/2 frame.
func looksLikeH2(b []byte) bool {
	if bytes.HasPrefix(b, h2Preface) {
		return true
	}
	// Require either a full preface prefix match for short chunks or a plausible frame header.
	if len(b) < len(h2Preface) && bytes.HasPrefix(h2Preface, b) {
		return true
	}
	return plausibleH2Frame(b)
}

func keepTail(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	return append(b[:0], b[len(b)-n:]...)
}

// resyncFrame scans an unaligned buffer for a plausible HTTP/2 frame header
// whose successor frame header (or exact buffer end) also validates.
func (s *h2Stream) resyncFrame() bool {
	b := s.buf
	for i := 1; i+9 <= len(b); i++ {
		if !plausibleH2Frame(b[i:]) {
			continue
		}
		ln := int(b[i])<<16 | int(b[i+1])<<8 | int(b[i+2])
		j := i + 9 + ln
		if j == len(b) {
			s.buf = append(s.buf[:0], b[i:]...)
			return true
		}
		if j+9 <= len(b) && plausibleH2Frame(b[j:]) {
			s.buf = append(s.buf[:0], b[i:]...)
			return true
		}
	}
	return false
}

// feed appends payload bytes and parses all complete HTTP/2 frames, updating stats.
func (s *h2Stream) feed(payload []byte, stats *Stats, cb h2Callbacks) {
	if len(s.buf)+len(payload) > s.maxBufBytes {
		// Guard against unbounded growth on corrupt/misaligned streams.
		s.aligned = false
		s.resetHPACK()
		s.buf = s.buf[:0]
		stats.H2StreamAbandons++
	}
	s.buf = append(s.buf, payload...)

	for {
		if bytes.HasPrefix(s.buf, h2Preface) {
			s.buf = append(s.buf[:0], s.buf[len(h2Preface):]...)
			s.aligned = true
		}

		if len(s.buf) < 9 {
			return
		}

		valid := plausibleH2Frame(s.buf)
		var f http2.Frame
		if valid {
			r := bytes.NewReader(s.buf)
			fr := http2.NewFramer(io.Discard, r)
			// Fresh Framer per frame has empty header-block state, so AllowIllegalReads
			// lets us parse standalone CONTINUATION frames and reassemble them ourselves.
			fr.AllowIllegalReads = true
			var err error
			f, err = fr.ReadFrame()
			if err != nil {
				ln := int(s.buf[0])<<16 | int(s.buf[1])<<8 | int(s.buf[2])
				if 9+ln > len(s.buf) {
					return // genuinely incomplete frame; wait for next record
				}
				valid = false
			} else {
				consumed := len(s.buf) - r.Len()
				s.buf = append(s.buf[:0], s.buf[consumed:]...)
			}
		}

		if !valid {
			stats.H2Resyncs++
			if s.aligned {
				// Preface-aligned stream produced invalid framing (e.g., ringbuf drop or
				// >16 KiB truncation): abandon framing & reset HPACK so garbage cannot
				// poison subsequent real HEADERS frames.
				s.aligned = false
				s.resetHPACK()
				s.buf = keepTail(s.buf, len(h2Preface)-1)
				stats.H2StreamAbandons++
				return
			}
			if idx := bytes.Index(s.buf, h2Preface); idx >= 0 {
				s.buf = append(s.buf[:0], s.buf[idx+len(h2Preface):]...)
				s.aligned = true
				continue
			}
			if s.resyncFrame() {
				continue
			}
			s.buf = keepTail(s.buf, len(h2Preface)-1)
			return
		}

		stats.H2Frames++

		switch fr := f.(type) {
		case *http2.HeadersFrame:
			stats.H2HeadersFrames++
			s.pending = nil
			s.inHeaderBlock = true
			s.headerStreamID = fr.StreamID
			s.endStreamPending = fr.StreamEnded()
			if _, err := s.dec.Write(fr.HeaderBlockFragment()); err != nil {
				stats.H2HPACKResets++
				s.resetHPACK()
				continue
			}
			if fr.HeadersEnded() {
				if err := s.dec.Close(); err != nil {
					stats.H2HPACKResets++
					s.resetHPACK()
					continue
				}
				fields := s.pending
				endStream := s.endStreamPending
				s.pending = nil
				s.inHeaderBlock = false
				s.endStreamPending = false
				if cb.onHeaders != nil {
					cb.onHeaders(fr.StreamID, fields, endStream)
				}
			}

		case *http2.ContinuationFrame:
			if !s.inHeaderBlock || fr.StreamID != s.headerStreamID {
				stats.H2HPACKResets++
				s.resetHPACK()
				continue
			}
			if _, err := s.dec.Write(fr.HeaderBlockFragment()); err != nil {
				stats.H2HPACKResets++
				s.resetHPACK()
				continue
			}
			if fr.HeadersEnded() {
				if err := s.dec.Close(); err != nil {
					stats.H2HPACKResets++
					s.resetHPACK()
					continue
				}
				fields := s.pending
				endStream := s.endStreamPending
				s.pending = nil
				s.inHeaderBlock = false
				s.endStreamPending = false
				if cb.onHeaders != nil {
					cb.onHeaders(fr.StreamID, fields, endStream)
				}
			}

		case *http2.DataFrame:
			if cb.onData != nil {
				cb.onData(fr.StreamID, fr.Data(), fr.StreamEnded())
			}

		case *http2.RSTStreamFrame:
			if cb.onRSTStream != nil {
				cb.onRSTStream(fr.StreamID)
			}

		case *http2.GoAwayFrame:
			if cb.onGoAway != nil {
				cb.onGoAway(fr.LastStreamID)
			}
		}
	}
}
