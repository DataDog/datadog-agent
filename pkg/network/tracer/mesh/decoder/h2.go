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

// hpackDesyncThreshold is the number of consecutive HPACK failures after which an
// h2Stream stops trying to decode dynamic-table references and enters desync mode.
const hpackDesyncThreshold = 3

// hpackStaticTableLen is the number of entries in the RFC 7541 Appendix A static table.
// Indices above it reference the per-connection dynamic table.
const hpackStaticTableLen = 61

// hpackMaxAllowedTableSize is the largest dynamic table size update we accept. A passive
// observer does not enforce the peer's SETTINGS_HEADER_TABLE_SIZE, so allow generous updates
// instead of failing (and desyncing) on a peer that advertised more than the 4 KiB default.
const hpackMaxAllowedTableSize = 64 * 1024

// h2Stream reassembles and HPACK-decodes a single unidirectional HTTP/2 byte stream.
// Shared by outer HBONE tunnels (ztunnel & Envoy), Envoy sidecar HTTP/2/gRPC, and
// waypoint inner-HBONE HTTP/2 streams.
//
// HPACK state handling: a decoder that has missed only a prefix of the peer's history
// is safe (the entries it holds sit at the same indices as on the peer, and references
// to entries it lacks fail), so a fresh decoder never produces wrong fields. After
// hpackDesyncThreshold consecutive failures the stream is marked desynced: header blocks
// that reference the dynamic table are skipped and counted instead of decoded-and-reset,
// until the peer clears its table (dynamic table size update to 0) or the connection
// closes (the stream state is then discarded, and a new connection starts fresh).
type h2Stream struct {
	aligned          bool
	buf              []byte
	maxBufBytes      int
	dec              *hpack.Decoder
	pending          []hpack.HeaderField
	block            []byte // header block fragments reassembled until END_HEADERS
	headerStreamID   uint32
	inHeaderBlock    bool
	endStreamPending bool

	desynced   bool // peer references dynamic-table entries this decoder never saw
	failStreak int  // consecutive HPACK failures while not desynced
	inserts    bool // the decoder's dynamic table may hold entries (a known gap then needs a reset)
}

func newH2Stream(maxBufBytes int) *h2Stream {
	s := &h2Stream{maxBufBytes: maxBufBytes}
	s.resetHPACK()
	return s
}

// resetHPACK discards the header block in progress and starts a fresh HPACK decoder.
// It does not clear the desynced state: a fresh decoder still lacks the peer's entries.
func (s *h2Stream) resetHPACK() {
	s.pending = nil
	s.block = s.block[:0]
	s.inHeaderBlock = false
	s.headerStreamID = 0
	s.endStreamPending = false
	s.inserts = false
	s.dec = hpack.NewDecoder(4096, func(hf hpack.HeaderField) {
		s.pending = append(s.pending, hf)
	})
	s.dec.SetAllowedMaxDynamicTableSize(hpackMaxAllowedTableSize)
}

// noteLoss records that bytes of this stream were lost after it may have decoded HEADERS
// (frame resync, truncated or dropped events). The dynamic table may now have a gap in the
// middle, which could silently decode wrong values, so fall back to a fresh decoder.
func (s *h2Stream) noteLoss(stats *Stats) {
	if s.inHeaderBlock {
		s.block = s.block[:0]
		s.pending = nil
		s.inHeaderBlock = false
		s.endStreamPending = false
	}
	if !s.inserts || s.desynced {
		return
	}
	stats.H2HPACKResets++
	s.resetHPACK()
}

// hpackFailure handles a header block that could not be decoded.
func (s *h2Stream) hpackFailure(stats *Stats) {
	if s.desynced {
		stats.H2HPACKDesyncSkipped++
		s.resetHPACK() // drop any partial decoder state; cheap and rare (malformed block)
		return
	}
	s.failStreak++
	if s.failStreak >= hpackDesyncThreshold {
		s.desynced = true
		s.failStreak = 0
		stats.H2HPACKDesyncs++
		s.resetHPACK()
		return
	}
	stats.H2HPACKResets++
	s.resetHPACK()
}

// finishHeaderBlock decodes a complete header block (HEADERS plus any CONTINUATION).
func (s *h2Stream) finishHeaderBlock(stats *Stats, cb h2Callbacks) {
	block := s.block
	streamID := s.headerStreamID
	endStream := s.endStreamPending
	s.inHeaderBlock = false
	s.endStreamPending = false
	defer func() { s.block = s.block[:0] }()

	info, ok := scanHPACKBlock(block)
	if !ok {
		s.hpackFailure(stats)
		return
	}
	if s.desynced {
		switch {
		case info.tableCleared:
			// The peer emptied its dynamic table: both sides agree again from here on.
			s.desynced = false
			s.failStreak = 0
			stats.H2HPACKResyncs++
			s.resetHPACK()
		case info.dynamicRefs:
			stats.H2HPACKDesyncSkipped++
			return
		}
		// Static-table and literal-only blocks decode correctly with any table state.
	}

	s.pending = nil
	if _, err := s.dec.Write(block); err != nil {
		s.hpackFailure(stats)
		return
	}
	if err := s.dec.Close(); err != nil {
		s.hpackFailure(stats)
		return
	}
	if info.inserts {
		s.inserts = true
	}
	if info.dynamicRefs || info.tableCleared {
		// A successful dynamic-table reference shows the decoder is in step with the peer.
		s.failStreak = 0
	}
	fields := s.pending
	s.pending = nil
	if cb.onHeaders != nil {
		cb.onHeaders(streamID, fields, endStream)
	}
}

// hpackBlockInfo summarizes the representations in an HPACK header block (RFC 7541 §6).
type hpackBlockInfo struct {
	dynamicRefs  bool // an indexed field or indexed name references the dynamic table
	inserts      bool // a literal with incremental indexing adds a dynamic-table entry
	tableCleared bool // a leading dynamic table size update sets the size to 0
}

// scanHPACKBlock walks the representations of a complete header block without decoding
// strings. ok is false when the block is malformed or truncated.
func scanHPACKBlock(b []byte) (info hpackBlockInfo, ok bool) {
	leading := true
	for len(b) > 0 {
		c := b[0]
		switch {
		case c&0x80 != 0: // indexed header field
			idx, rest, ok := hpackReadVarInt(b, 7)
			if !ok || idx == 0 {
				return info, false
			}
			if idx > hpackStaticTableLen {
				info.dynamicRefs = true
			}
			b = rest
			leading = false
		case c&0xe0 == 0x20: // dynamic table size update
			size, rest, ok := hpackReadVarInt(b, 5)
			if !ok || !leading {
				return info, false
			}
			if size == 0 {
				info.tableCleared = true
			}
			b = rest
		default: // literal: 01 incremental indexing (6-bit), 0000 without / 0001 never indexed (4-bit)
			prefix := uint8(4)
			if c&0xc0 == 0x40 {
				prefix = 6
				info.inserts = true
			}
			idx, rest, ok := hpackReadVarInt(b, prefix)
			if !ok {
				return info, false
			}
			b = rest
			if idx == 0 {
				if b, ok = hpackSkipString(b); !ok {
					return info, false
				}
			} else if idx > hpackStaticTableLen {
				info.dynamicRefs = true
			}
			if b, ok = hpackSkipString(b); !ok {
				return info, false
			}
			leading = false
		}
	}
	return info, true
}

// hpackReadVarInt decodes an RFC 7541 §5.1 prefixed integer.
func hpackReadVarInt(b []byte, n uint8) (uint64, []byte, bool) {
	if len(b) == 0 {
		return 0, b, false
	}
	mask := uint64(1)<<n - 1
	v := uint64(b[0]) & mask
	b = b[1:]
	if v < mask {
		return v, b, true
	}
	var m uint
	for len(b) > 0 {
		c := b[0]
		b = b[1:]
		v += uint64(c&0x7f) << m
		if c&0x80 == 0 {
			return v, b, true
		}
		m += 7
		if m >= 63 {
			return 0, b, false
		}
	}
	return 0, b, false
}

// hpackSkipString skips an RFC 7541 §5.2 string literal (Huffman or raw).
func hpackSkipString(b []byte) ([]byte, bool) {
	ln, rest, ok := hpackReadVarInt(b, 7)
	if !ok || ln > uint64(len(rest)) {
		return b, false
	}
	return rest[ln:], true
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
		s.noteLoss(stats)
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
			// Skipped bytes may have held HEADERS that changed the peer's dynamic table.
			s.noteLoss(stats)
			if s.aligned {
				// Preface-aligned stream produced invalid framing (e.g., ringbuf drop or
				// >16 KiB truncation): abandon framing & reset HPACK so garbage cannot
				// poison subsequent real HEADERS frames.
				s.aligned = false
				s.noteLoss(stats)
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
			if s.inHeaderBlock {
				// The previous block's CONTINUATION frames were lost.
				s.noteLoss(stats)
			}
			s.block = append(s.block[:0], fr.HeaderBlockFragment()...)
			s.inHeaderBlock = true
			s.headerStreamID = fr.StreamID
			s.endStreamPending = fr.StreamEnded()
			if fr.HeadersEnded() {
				s.finishHeaderBlock(stats, cb)
			}

		case *http2.ContinuationFrame:
			if !s.inHeaderBlock || fr.StreamID != s.headerStreamID {
				// Orphaned CONTINUATION: its HEADERS frame was lost.
				s.noteLoss(stats)
				continue
			}
			frag := fr.HeaderBlockFragment()
			if len(s.block)+len(frag) > s.maxBufBytes {
				s.noteLoss(stats)
				continue
			}
			s.block = append(s.block, frag...)
			if fr.HeadersEnded() {
				s.finishHeaderBlock(stats, cb)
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
