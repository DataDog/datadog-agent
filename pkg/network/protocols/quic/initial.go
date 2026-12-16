// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package quic reads the TLS handshake of QUIC connections from their Initial packets, whose keys are derived from
// a value sent in the clear (RFC 9001 Section 5.2), and turns it into the same TLS tags the TCP classifier produces.
package quic

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
)

const (
	versionV1 uint32 = 0x00000001
	versionV2 uint32 = 0x6b3343cf
)

// Version-independent packet types; v2 puts them on the wire in a different order (RFC 9369 Section 3.2)
const (
	packetInitial   uint8 = 0
	packetZeroRTT   uint8 = 1
	packetHandshake uint8 = 2
	packetRetry     uint8 = 3
)

// Initial salts: RFC 9001 Section 5.2 (v1) and RFC 9369 Section 3.3.1 (v2)
var (
	saltV1 = []byte{0x38, 0x76, 0x2c, 0xf7, 0xf5, 0x59, 0x34, 0xb3, 0x4d, 0x17, 0x9a, 0xe6, 0xa4, 0xc8, 0x0c, 0xad, 0xcc, 0xbb, 0x7f, 0x0a}
	saltV2 = []byte{0x0d, 0xed, 0xe3, 0xde, 0xf7, 0x00, 0xa6, 0xdb, 0x81, 0x93, 0x81, 0xbe, 0x6e, 0x26, 0x9d, 0xcb, 0xf9, 0xbd, 0x2e, 0xd9}
)

type initialKeys struct {
	aead cipher.AEAD
	iv   []byte
	hp   cipher.Block
}

func hkdfExpandLabel(secret []byte, label string, length int) ([]byte, error) {
	full := "tls13 " + label
	info := make([]byte, 0, 4+len(full))
	info = binary.BigEndian.AppendUint16(info, uint16(length))
	info = append(info, byte(len(full)))
	info = append(info, full...)
	info = append(info, 0) // empty context
	return hkdf.Expand(sha256.New, secret, string(info), length)
}

// deriveInitialKeys returns the client and server Initial keys for a connection whose client chose dcid as its first
// Destination Connection ID.
func deriveInitialKeys(version uint32, dcid []byte) (client, server *initialKeys, err error) {
	salt, prefix := saltV1, "quic "
	switch version {
	case versionV1:
	case versionV2:
		salt, prefix = saltV2, "quicv2 "
	default:
		return nil, nil, fmt.Errorf("unsupported QUIC version %#x", version)
	}
	initial, err := hkdf.Extract(sha256.New, dcid, salt)
	if err != nil {
		return nil, nil, err
	}
	if client, err = newInitialKeys(initial, "client in", prefix); err != nil {
		return nil, nil, err
	}
	if server, err = newInitialKeys(initial, "server in", prefix); err != nil {
		return nil, nil, err
	}
	return client, server, nil
}

func newInitialKeys(initial []byte, label, prefix string) (*initialKeys, error) {
	key, iv, hpKey, err := initialKeyMaterial(initial, label, prefix)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	hp, err := aes.NewCipher(hpKey)
	if err != nil {
		return nil, err
	}
	return &initialKeys{aead: aead, iv: iv, hp: hp}, nil
}

func initialKeyMaterial(initial []byte, label, prefix string) (key, iv, hp []byte, err error) {
	secret, err := hkdfExpandLabel(initial, label, 32)
	if err != nil {
		return nil, nil, nil, err
	}
	if key, err = hkdfExpandLabel(secret, prefix+"key", 16); err != nil {
		return nil, nil, nil, err
	}
	if iv, err = hkdfExpandLabel(secret, prefix+"iv", 12); err != nil {
		return nil, nil, nil, err
	}
	if hp, err = hkdfExpandLabel(secret, prefix+"hp", 16); err != nil {
		return nil, nil, nil, err
	}
	return key, iv, hp, nil
}

// longHeader is a parsed QUIC long-header packet whose payload is still protected.
type longHeader struct {
	version  uint32
	typ      uint8
	dcid     []byte
	scid     []byte
	token    []byte
	pnOffset int
	packet   []byte // this packet only, without any coalesced packets after it
}

var errNotLongHeader = errors.New("not a long-header packet")

// Retry integrity keys (RFC 9001 Section 5.8, RFC 9369 Section 3.3.3)
var (
	retryKeyV1   = []byte{0xbe, 0x0c, 0x69, 0x0b, 0x9f, 0x66, 0x57, 0x5a, 0x1d, 0x76, 0x6b, 0x54, 0xe3, 0x68, 0xc8, 0x4e}
	retryNonceV1 = []byte{0x46, 0x15, 0x99, 0xd3, 0x5d, 0x63, 0x2b, 0xf2, 0x23, 0x98, 0x25, 0xbb}
	retryKeyV2   = []byte{0x8f, 0xb4, 0xb0, 0x1b, 0x56, 0xac, 0x48, 0xe2, 0x60, 0xfb, 0xcb, 0xce, 0xad, 0x7c, 0xcc, 0x92}
	retryNonceV2 = []byte{0xd8, 0x69, 0x69, 0xbc, 0x2d, 0x7c, 0x6d, 0x99, 0x90, 0xef, 0xb0, 0x4a}
)

var retryAEADs = sync.OnceValue(func() (aeads [2]cipher.AEAD) {
	for i, key := range [][]byte{retryKeyV1, retryKeyV2} {
		if block, err := aes.NewCipher(key); err == nil {
			aeads[i], _ = cipher.NewGCM(block)
		}
	}
	return aeads
})

// retryAuthentic reports whether a Retry packet's integrity tag matches the client's original DCID, as a client checks
// before acting on it.
func retryAuthentic(version uint32, odcid, packet []byte) bool {
	aeads := retryAEADs()
	aead, nonce := aeads[0], retryNonceV1
	if version == versionV2 {
		aead, nonce = aeads[1], retryNonceV2
	}
	if aead == nil {
		return false
	}
	tagAt := len(packet) - 16
	pseudo := make([]byte, 0, 1+len(odcid)+tagAt)
	pseudo = append(append(append(pseudo, byte(len(odcid))), odcid...), packet[:tagAt]...)
	_, err := aead.Open(nil, nonce, packet[tagAt:], pseudo)
	return err == nil
}

func readVarint(b []byte) (uint64, int, bool) {
	if len(b) == 0 {
		return 0, 0, false
	}
	n := 1 << (b[0] >> 6)
	if len(b) < n {
		return 0, 0, false
	}
	v := uint64(b[0] & 0x3f)
	for i := 1; i < n; i++ {
		v = v<<8 | uint64(b[i])
	}
	return v, n, true
}

func packetType(version uint32, bits uint8) uint8 {
	if version == versionV2 {
		return (bits + 3) % 4
	}
	return bits
}

// parseLongHeader parses the first packet in a datagram and returns it with whatever is coalesced after it.
func parseLongHeader(datagram []byte) (*longHeader, []byte, error) {
	h := new(longHeader)
	rest, err := h.parse(datagram)
	if err != nil {
		return nil, nil, err
	}
	return h, rest, nil
}

// parse is parseLongHeader into h, which it overwrites.
func (h *longHeader) parse(datagram []byte) ([]byte, error) {
	if len(datagram) < 7 || datagram[0]&0x80 == 0 {
		return nil, errNotLongHeader
	}
	*h = longHeader{version: binary.BigEndian.Uint32(datagram[1:5])}
	if h.version != versionV1 && h.version != versionV2 {
		return nil, fmt.Errorf("unsupported QUIC version %#x", h.version)
	}
	h.typ = packetType(h.version, (datagram[0]>>4)&0x3)
	off := 5
	dl := int(datagram[off])
	off++
	if dl > 20 || off+dl+1 > len(datagram) {
		return nil, errors.New("bad dcid")
	}
	h.dcid = datagram[off : off+dl]
	off += dl
	sl := int(datagram[off])
	off++
	if sl > 20 || off+sl > len(datagram) {
		return nil, errors.New("bad scid")
	}
	h.scid = datagram[off : off+sl]
	off += sl
	if h.typ == packetRetry {
		// the token runs to the 16-byte integrity tag
		if len(datagram) < off+16 {
			return nil, errors.New("short retry")
		}
		h.token = datagram[off : len(datagram)-16]
		h.packet = datagram
		return nil, nil
	}
	if h.typ == packetInitial {
		tl, n, ok := readVarint(datagram[off:])
		if !ok || tl > uint64(len(datagram)) || off+n+int(tl) > len(datagram) {
			return nil, errors.New("bad token")
		}
		off += n
		h.token = datagram[off : off+int(tl)]
		off += int(tl)
	}
	length, n, ok := readVarint(datagram[off:])
	if !ok || length > uint64(len(datagram)) {
		return nil, errors.New("bad length")
	}
	off += n
	end := off + int(length)
	if end > len(datagram) {
		return nil, fmt.Errorf("length %d past datagram end", length)
	}
	h.pnOffset = off
	h.packet = datagram[:end]
	return datagram[end:], nil
}

// decrypt removes header protection and decrypts h with keys, returning its frames.
func (h *longHeader) decrypt(keys *initialKeys) ([]byte, error) {
	var sc scratch
	return h.decryptInto(&sc, keys)
}

// scratch holds buffers reused across packets. Nothing read from them outlives the packet.
type scratch struct {
	header longHeader
	packet []byte
	frames []cryptoFrame
	mask   [16]byte
	nonce  [12]byte
}

// errShortSample is static so a flood of short packets doesn't allocate errors.
var errShortSample = errors.New("packet too short to sample")

// decryptInto is decrypt working in sc. The payload is only valid until sc is used again.
func (h *longHeader) decryptInto(sc *scratch, keys *initialKeys) ([]byte, error) {
	pkt := append(sc.packet[:0], h.packet...)
	sc.packet = pkt
	sampleOff := h.pnOffset + 4
	if sampleOff+16 > len(pkt) {
		return nil, errShortSample
	}
	mask := &sc.mask
	keys.hp.Encrypt(mask[:], pkt[sampleOff:sampleOff+16])
	pkt[0] ^= mask[0] & 0x0f
	pnLen := int(pkt[0]&0x03) + 1
	var pn uint64
	for i := 0; i < pnLen; i++ {
		pkt[h.pnOffset+i] ^= mask[1+i]
		pn = pn<<8 | uint64(pkt[h.pnOffset+i])
	}
	// The truncated packet number stands in for the full one: Initial packet numbers start at 0 and stay small.
	nonce := &sc.nonce
	copy(nonce[:], keys.iv)
	for i := 0; i < 8; i++ {
		nonce[len(nonce)-1-i] ^= byte(pn >> (8 * i))
	}
	hdr := pkt[:h.pnOffset+pnLen]
	ct := pkt[h.pnOffset+pnLen:]
	return keys.aead.Open(ct[:0], nonce[:], ct, hdr)
}

// cryptoFrame is the data of one CRYPTO frame at its offset in the handshake stream.
type cryptoFrame struct {
	offset uint64
	data   []byte
}

// cryptoFrames returns the CRYPTO frames in a decrypted Initial payload.
func cryptoFrames(payload []byte) ([]cryptoFrame, error) {
	return appendCryptoFrames(nil, payload)
}

// appendCryptoFrames appends the CRYPTO frames in a decrypted Initial payload to out.
func appendCryptoFrames(out []cryptoFrame, payload []byte) ([]cryptoFrame, error) {
	for i := 0; i < len(payload); {
		typ, n, ok := readVarint(payload[i:])
		if !ok {
			return out, errors.New("bad frame type")
		}
		i += n
		switch typ {
		case 0x00, 0x01: // PADDING, PING
		case 0x02, 0x03: // ACK, ACK with ECN counts
			// largest acknowledged, delay, range count, first range, then a gap and length per range
			fields := 4
			for k := 0; k < fields; k++ {
				v, n, ok := readVarint(payload[i:])
				if !ok {
					return out, errors.New("bad ack")
				}
				i += n
				if k == 2 {
					if v > uint64(len(payload)) {
						return out, errors.New("bad ack range count")
					}
					fields += 2 * int(v)
				}
			}
			if typ == 0x03 {
				for k := 0; k < 3; k++ {
					_, n, ok := readVarint(payload[i:])
					if !ok {
						return out, errors.New("bad ack ecn")
					}
					i += n
				}
			}
		case 0x06: // CRYPTO
			offset, n, ok := readVarint(payload[i:])
			if !ok {
				return out, errors.New("bad crypto offset")
			}
			i += n
			length, n, ok := readVarint(payload[i:])
			if !ok || length > uint64(len(payload)) || i+n+int(length) > len(payload) {
				return out, errors.New("bad crypto length")
			}
			i += n
			out = append(out, cryptoFrame{offset: offset, data: payload[i : i+int(length)]})
			i += int(length)
		case 0x1c, 0x1d: // CONNECTION_CLOSE ends the packet's useful content
			return out, nil
		default:
			return out, fmt.Errorf("unexpected frame type %#x in Initial", typ)
		}
	}
	return out, nil
}

const (
	// maxCryptoStream bounds the client's CRYPTO offsets kept, and the bytes held for them. A post-quantum
	// ClientHello, sent again after a HelloRetryRequest, fits well within it.
	maxCryptoStream = 8 * 1024
	// maxServerStream bounds the server's: its Initials carry only a ServerHello, after a HelloRetryRequest if it
	// sent one, and a post-quantum ServerHello is about 1.2 KB.
	maxServerStream = 3 * 1024
	// maxPendingFrames bounds the frames held ahead of a gap. Stacks that shuffle a ClientHello's CRYPTO frames send
	// a handful per packet.
	maxPendingFrames = 64
)

// cryptoStream reassembles a direction's CRYPTO data by offset. It keeps the bytes contiguous from offset 0, and holds
// frames that arrive ahead of a gap sorted by offset, so its memory follows the bytes received rather than the offsets
// claimed.
type cryptoStream struct {
	buf     []byte
	pending []cryptoFrame
	held    int // bytes in pending
	parsed  int // bytes of buf already returned as messages
}

func (s *cryptoStream) add(frames []cryptoFrame, limit int) {
	for _, f := range frames {
		if f.offset >= uint64(limit) || len(f.data) == 0 {
			continue
		}
		data := f.data
		if end := f.offset + uint64(len(data)); end > uint64(limit) {
			data = data[:uint64(limit)-f.offset]
		}
		if f.offset <= uint64(len(s.buf)) {
			s.extend(f.offset, data, limit)
			continue
		}
		if len(s.pending) >= maxPendingFrames || len(s.buf)+s.held+len(data) > limit {
			continue
		}
		i := sort.Search(len(s.pending), func(i int) bool { return s.pending[i].offset > f.offset })
		s.pending = slices.Insert(s.pending, i, cryptoFrame{offset: f.offset, data: append([]byte(nil), data...)})
		s.held += len(data)
	}
	// pending is sorted, so the frames a filled gap lets through are at its front
	n := 0
	for ; n < len(s.pending) && s.pending[n].offset <= uint64(len(s.buf)); n++ {
		s.extend(s.pending[n].offset, s.pending[n].data, limit)
		s.held -= len(s.pending[n].data)
	}
	s.pending = s.pending[n:]
}

// extend appends the part of data, which starts at offset, that lies past the contiguous bytes.
// The buffer grows no larger than limit, which add keeps the stream within.
func (s *cryptoStream) extend(offset uint64, data []byte, limit int) {
	skip := uint64(len(s.buf)) - offset
	if skip >= uint64(len(data)) {
		return
	}
	data = data[skip:]
	if n := len(s.buf) + len(data); n > cap(s.buf) {
		grown := make([]byte, len(s.buf), min(max(2*cap(s.buf), n), max(limit, n)))
		copy(grown, s.buf)
		s.buf = grown
	}
	s.buf = append(s.buf, data...)
}

// hopeless reports whether the stream can't start with a complete message of type want: a direction's first Initial
// message is its hello (a HelloRetryRequest is a ServerHello too), and a hello must fit within the stream's limit.
func (s *cryptoStream) hopeless(want uint8, limit int) bool {
	if len(s.buf) < 4 {
		return false
	}
	l := int(s.buf[1])<<16 | int(s.buf[2])<<8 | int(s.buf[3])
	return s.buf[0] != want || 4+l > limit
}

type handshakeMessage struct {
	typ  uint8
	body []byte
}

// messages returns the complete handshake messages not returned by an earlier call, so each byte is parsed once.
func (s *cryptoStream) messages() []handshakeMessage {
	var out []handshakeMessage
	for b := s.buf[s.parsed:]; len(b) >= 4; b = s.buf[s.parsed:] {
		l := int(b[1])<<16 | int(b[2])<<8 | int(b[3])
		if len(b) < 4+l {
			break
		}
		out = append(out, handshakeMessage{typ: b[0], body: b[4 : 4+l]})
		s.parsed += 4 + l
	}
	return out
}
