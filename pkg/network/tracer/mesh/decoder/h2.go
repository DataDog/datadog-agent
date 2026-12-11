// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package decoder

import (
	"bytes"
	"io"
	"regexp"
	"strconv"
	"strings"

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

// hpackDefaultTableSize is the RFC 7541 initial dynamic table size (SETTINGS_HEADER_TABLE_SIZE default).
const hpackDefaultTableSize = 4096

// maxDesyncModelEntries bounds the inserts a desynced stream remembers. Forgetting the oldest
// is always safe: references to them then count as unresolvable and the block is skipped.
const maxDesyncModelEntries = 1024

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
// hpackDesyncThreshold consecutive failures the stream is marked desynced: instead of
// decode-and-reset per block, it tracks the peer's inserts from then on (desyncModel) and
// emits only fields that resolve to them, leaving out the rest. It returns to a normal
// decoder once the tracked inserts account for the peer's whole table, when the peer
// clears its table (dynamic table size update to 0), or when the connection closes.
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

	model         desyncModel // inserts seen since the stream desynced
	peerTableSize uint64      // the peer encoder's dynamic table size, from size updates seen
	// learnNames lets a desynced stream name an unknown-name entry from its value's shape
	// (see valueShapeName). Set only for ztunnel HBONE streams, whose CONNECT header set is
	// fixed; Envoy streams carry arbitrary application headers.
	learnNames bool
}

func newH2Stream(maxBufBytes int) *h2Stream {
	s := &h2Stream{maxBufBytes: maxBufBytes, peerTableSize: hpackDefaultTableSize}
	s.resetHPACK()
	return s
}

func (s *h2Stream) newDecoder(tableSize uint32) *hpack.Decoder {
	dec := hpack.NewDecoder(tableSize, func(hf hpack.HeaderField) {
		s.pending = append(s.pending, hf)
	})
	dec.SetAllowedMaxDynamicTableSize(hpackMaxAllowedTableSize)
	return dec
}

// markDesynced enters desync mode with an empty insert model: everything the peer inserted
// before this point is unknown.
func (s *h2Stream) markDesynced(stats *Stats) {
	s.desynced = true
	s.failStreak = 0
	s.model.reset()
	stats.H2HPACKDesyncs++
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
	s.dec = s.newDecoder(hpackDefaultTableSize)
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
	if s.desynced {
		// Lost blocks may have inserted entries: the model's indices can no longer be trusted.
		s.model.reset()
		return
	}
	if !s.inserts {
		return
	}
	stats.H2HPACKResets++
	s.resetHPACK()
}

// hpackFailure handles a header block that could not be decoded.
func (s *h2Stream) hpackFailure(stats *Stats) {
	if s.desynced {
		// Malformed block: its inserts are unknown, so forget the model (cheap and rare).
		stats.H2HPACKDesyncSkipped++
		s.model.reset()
		return
	}
	s.failStreak++
	if s.failStreak >= hpackDesyncThreshold {
		s.markDesynced(stats)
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
	if info.sizeUpdate && info.lastSize <= hpackMaxAllowedTableSize {
		// Larger updates are rejected by the decoder; ignoring them keeps resync reachable.
		s.peerTableSize = info.lastSize
	}
	if s.desynced {
		if !info.tableCleared {
			s.finishDesyncedBlock(block, streamID, endStream, info, stats, cb)
			return
		}
		// The peer emptied its dynamic table: both sides agree again from here on.
		s.desynced = false
		s.failStreak = 0
		s.model.reset()
		stats.H2HPACKResyncs++
		s.resetHPACK()
	}

	s.pending = nil
	_, err := s.dec.Write(block)
	if err == nil {
		err = s.dec.Close()
	}
	if err != nil {
		if !s.inserts {
			// The decoder's table is empty, so the failure can only mean history this stream
			// never saw (it attached mid-connection): retrying cannot help. Go desynced now
			// and read this same block through the insert model.
			s.markDesynced(stats)
			s.resetHPACK()
			s.finishDesyncedBlock(block, streamID, endStream, info, stats, cb)
			return
		}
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
	sizeUpdate   bool // the block carries a dynamic table size update
	lastSize     uint64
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
			info.sizeUpdate = true
			info.lastSize = size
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

// finishDesyncedBlock handles a header block on a desynced stream. It records the block's
// inserts in the model and emits the fields that resolve to known entries. A field whose
// entry (or name) predates the desync is omitted, never guessed: that can drop metadata but
// cannot attribute a wrong value. A block in which nothing resolves is skipped. The stream
// returns to normal decoding once the peer's table is fully known.
func (s *h2Stream) finishDesyncedBlock(block []byte, streamID uint32, endStream bool, info hpackBlockInfo, stats *Stats, cb h2Callbacks) {
	fields, resolved, ok := s.model.decodeBlock(block, s.learnNames, stats)
	if !ok {
		s.hpackFailure(stats)
		return
	}
	s.maybeResync(stats)
	switch {
	case len(fields) == 0:
		stats.H2HPACKDesyncSkipped++
		return
	case !resolved:
		stats.H2HPACKDesyncPartial++
	case info.dynamicRefs:
		stats.H2HPACKDesyncDecoded++
	}
	if cb.onHeaders != nil {
		cb.onHeaders(streamID, fields, endStream)
	}
}

// maybeResync leaves desync mode once the newest entries the peer inserted are all known
// and already fill its table: no older (unknown) entry can still be in it. A fresh decoder
// seeded with those entries then matches the peer's table exactly. If peerTableSize is
// wrong, the seeded decoder only lacks or keeps extra entries, which fails references to
// them instead of decoding wrong values.
func (s *h2Stream) maybeResync(stats *Stats) {
	ents := s.model.ents
	var size uint64
	n := 0
	full := false
	for i := len(ents) - 1; i >= 0; i-- {
		e := ents[i]
		if !e.known {
			return
		}
		size += uint64(len(e.name) + len(e.value) + 32)
		n++
		// Every entry costs at least 32 octets: an older one no longer fits beside these.
		if size+32 > s.peerTableSize {
			full = true
			break
		}
	}
	if !full || s.peerTableSize > hpackMaxAllowedTableSize {
		return
	}
	seed := make([]byte, 0, size)
	for _, e := range ents[len(ents)-n:] {
		seed = append(seed, 0x40) // literal with incremental indexing, literal name
		seed = hpackAppendString(seed, e.name)
		seed = hpackAppendString(seed, e.value)
	}
	dec := s.newDecoder(uint32(s.peerTableSize))
	s.pending = nil
	if _, err := dec.Write(seed); err != nil {
		return
	}
	if err := dec.Close(); err != nil {
		return
	}
	s.pending = nil
	s.dec = dec
	s.desynced = false
	s.failStreak = 0
	s.inserts = true
	s.model.reset()
	stats.H2HPACKResyncs++
}

// hpackEntry is a dynamic-table entry the peer inserted; known is false when its name came
// from an entry this stream never saw.
type hpackEntry struct {
	name, value string
	known       bool
	class       int32 // for an unknown name: entries sharing a class share that name
}

// desyncModel records, in order, every dynamic-table insert the peer made since the stream
// desynced. HPACK indices count from the newest entry and eviction only drops the oldest,
// so index 62+k is the k-th newest insert whatever the peer's table size, as long as no
// insert since desync was missed (lost bytes reset the model). References beyond the model,
// or to entries with an unknown name, are unresolvable.
type desyncModel struct {
	ents  []hpackEntry // oldest first
	bytes int          // sum of entrySize over ents
	// Unknown names: an insert that references an unknown entry's name shares its class, so
	// a name learned for a class applies to the whole chain of inserts.
	nextClass int32
	learned   map[int32]string
}

// maxDesyncModelBytes bounds the model's memory. The peer's table never exceeds the largest
// size update we accept, so older entries cannot be referenced anyway; dropping is always safe.
const maxDesyncModelBytes = hpackMaxAllowedTableSize

func entrySize(e hpackEntry) int { return len(e.name) + len(e.value) + 32 }

func (m *desyncModel) reset() {
	clear(m.ents)
	m.ents = m.ents[:0]
	m.bytes = 0
	m.nextClass = 0
	clear(m.learned)
}

func (m *desyncModel) newClass() int32 {
	m.nextClass++
	return m.nextClass
}

// className returns the name of unknown-name class c for a field with value v. With learn,
// a value of a strict, unambiguous shape names the class (valueShapeName). A learned name
// is re-checked on every use: a value of any other shape drops it for good, since it shows
// the guess does not hold for this chain.
func (m *desyncModel) className(c int32, v string, learn bool, stats *Stats) (string, bool) {
	if !learn {
		return "", false
	}
	shape := valueShapeName(v)
	if name, ok := m.learned[c]; ok {
		if name == "" {
			return "", false // poisoned by an earlier conflict: never learned again
		}
		if shape == name {
			return name, true
		}
		m.learned[c] = ""
		stats.H2HPACKNameLearnConflicts++
		return "", false
	}
	if shape == "" {
		return "", false
	}
	if m.learned == nil {
		m.learned = make(map[int32]string)
	}
	m.learned[c] = shape
	stats.H2HPACKNamesLearned++
	return shape, true
}

// entry returns the dynamic-table entry at HPACK index idx (> static table), if tracked.
func (m *desyncModel) entry(idx uint64) (hpackEntry, bool) {
	k := idx - hpackStaticTableLen - 1 // 0 = newest
	if idx <= hpackStaticTableLen || k >= uint64(len(m.ents)) {
		return hpackEntry{}, false
	}
	return m.ents[len(m.ents)-1-int(k)], true
}

func (m *desyncModel) insert(e hpackEntry) {
	m.ents = append(m.ents, e)
	m.bytes += entrySize(e)
	drop := 0
	for len(m.ents)-drop > maxDesyncModelEntries || (m.bytes > maxDesyncModelBytes && len(m.ents)-drop > 1) {
		m.bytes -= entrySize(m.ents[drop])
		drop++
	}
	if drop > 0 {
		n := copy(m.ents, m.ents[drop:])
		clear(m.ents[n:])
		m.ents = m.ents[:n]
	}
}

// field resolves an HPACK index (1-based; static table first).
func (m *desyncModel) field(idx uint64) (hpack.HeaderField, bool) {
	if idx == 0 {
		return hpack.HeaderField{}, false
	}
	if idx <= hpackStaticTableLen {
		return hpackStaticTable[idx], true
	}
	k := idx - hpackStaticTableLen - 1 // 0 = newest
	if k >= uint64(len(m.ents)) {
		return hpack.HeaderField{}, false
	}
	e := m.ents[len(m.ents)-1-int(k)]
	return hpack.HeaderField{Name: e.name, Value: e.value}, e.known
}

// decodeBlock decodes a header block against the static table and the model, recording its
// inserts. Fields that reference an unknown entry are left out and resolved is false; ok is
// false when the block is malformed (the caller then resets the model). Consumers read each
// header's last occurrence and ignore blocks without :method or :status, so a left-out
// field leaves that record's field empty, or the block unused.
func (m *desyncModel) decodeBlock(b []byte, learn bool, stats *Stats) (fields []hpack.HeaderField, resolved bool, ok bool) {
	resolved = true
	for len(b) > 0 {
		c := b[0]
		switch {
		case c&0x80 != 0: // indexed header field
			idx, rest, ok := hpackReadVarInt(b, 7)
			if !ok || idx == 0 {
				return nil, false, false
			}
			b = rest
			if idx <= hpackStaticTableLen {
				fields = append(fields, hpackStaticTable[idx])
				continue
			}
			e, tracked := m.entry(idx)
			switch {
			case !tracked:
				resolved = false
			case e.known:
				fields = append(fields, hpack.HeaderField{Name: e.name, Value: e.value})
			default:
				if name, ok := m.className(e.class, e.value, learn, stats); ok {
					fields = append(fields, hpack.HeaderField{Name: name, Value: e.value})
				} else {
					resolved = false
				}
			}
		case c&0xe0 == 0x20: // dynamic table size update: eviction never shifts indices
			_, rest, ok := hpackReadVarInt(b, 5)
			if !ok {
				return nil, false, false
			}
			b = rest
		default:
			incremental := c&0xc0 == 0x40
			prefix := uint8(4)
			if incremental {
				prefix = 6
			}
			idx, rest, ok := hpackReadVarInt(b, prefix)
			if !ok {
				return nil, false, false
			}
			b = rest
			var name string
			nameKnown := true
			var class int32
			switch {
			case idx == 0:
				if name, b, ok = hpackReadString(b); !ok {
					return nil, false, false
				}
			case idx <= hpackStaticTableLen:
				name = hpackStaticTable[idx].Name
			default:
				if e, tracked := m.entry(idx); tracked && e.known {
					name = e.name
				} else if tracked {
					nameKnown, class = false, e.class
				} else {
					nameKnown, class = false, m.newClass()
				}
			}
			var value string
			if value, b, ok = hpackReadString(b); !ok {
				return nil, false, false
			}
			if incremental {
				m.insert(hpackEntry{name: name, value: value, known: nameKnown, class: class})
			}
			if !nameKnown {
				var learned bool
				if name, learned = m.className(class, value, learn, stats); !learned {
					resolved = false
					continue
				}
			}
			fields = append(fields, hpack.HeaderField{Name: name, Value: value, Sensitive: c&0xf0 == 0x10})
		}
	}
	return fields, resolved, true
}

var (
	// W3C Trace Context traceparent, version 00.
	traceparentRe = regexp.MustCompile(`^00-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$`)
	// RFC 7239 Forwarded: comma-separated elements of ";"-separated for/by/host/proto pairs,
	// each value an RFC 7230 token or a quoted string without escapes.
	forwardedPair = "(?i:for|by|host|proto)=(?:\"[^\"\\\\]*\"|[!#$%&'*+.^_`|~0-9A-Za-z-]+)"
	forwardedRe   = regexp.MustCompile(`^` + forwardedPair + `(?:;` + forwardedPair + `)*(?:\s*,\s*` + forwardedPair + `(?:;` + forwardedPair + `)*)*$`)
	forwardedFor  = regexp.MustCompile(`(?i)(?:^|[;,]\s*)for=`)
)

// valueShapeName names a header from its value when the value strictly matches the syntax
// of a header ztunnel puts on every HBONE CONNECT: "traceparent" (W3C, non-zero ids) or
// "forwarded" (RFC 7239, with a for= pair). Anything else is "".
func valueShapeName(v string) string {
	if traceparentRe.MatchString(v) {
		if v[3:35] != strings.Repeat("0", 32) && v[36:52] != strings.Repeat("0", 16) {
			return "traceparent"
		}
		return ""
	}
	if forwardedRe.MatchString(v) && forwardedFor.MatchString(v) {
		return "forwarded"
	}
	return ""
}

// hpackReadString decodes an RFC 7541 §5.2 string literal (Huffman or raw).
func hpackReadString(b []byte) (string, []byte, bool) {
	if len(b) == 0 {
		return "", b, false
	}
	huffman := b[0]&0x80 != 0
	ln, rest, ok := hpackReadVarInt(b, 7)
	if !ok || ln > uint64(len(rest)) {
		return "", b, false
	}
	raw := rest[:ln]
	rest = rest[ln:]
	if !huffman {
		return string(raw), rest, true
	}
	str, err := hpack.HuffmanDecodeToString(raw)
	if err != nil {
		return "", b, false
	}
	return str, rest, true
}

// hpackAppendString appends a raw (non-Huffman) RFC 7541 string literal.
func hpackAppendString(dst []byte, str string) []byte {
	n := uint64(len(str))
	if n < 127 {
		dst = append(dst, byte(n))
	} else {
		dst = append(dst, 127)
		n -= 127
		for n >= 128 {
			dst = append(dst, byte(n&0x7f|0x80))
			n >>= 7
		}
		dst = append(dst, byte(n))
	}
	return append(dst, str...)
}

// hpackStaticTable is the RFC 7541 Appendix A static table, indexed 1..61, read back from
// the hpack package so it cannot drift.
var hpackStaticTable = func() (t [hpackStaticTableLen + 1]hpack.HeaderField) {
	dec := hpack.NewDecoder(hpackDefaultTableSize, nil)
	for i := 1; i <= hpackStaticTableLen; i++ {
		fields, err := dec.DecodeFull([]byte{0x80 | byte(i)})
		if err != nil || len(fields) != 1 {
			panic("hpack static table entry " + strconv.Itoa(i))
		}
		t[i] = fields[0]
	}
	return t
}()
