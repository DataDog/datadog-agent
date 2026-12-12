// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build darwin

package darwin

import (
	"encoding/json"
	"net/netip"
	"time"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// Allow the reply and Endpoint Security to catch up to the packet stream.
	handshakeWindow    = time.Second
	processHistory     = 5 * time.Second
	maxPendingFlows    = 4096
	maxProcessVersions = 16384
)

// PktapConfig selects the interfaces and BPF filter for the local packet feed.
type PktapConfig struct {
	Interfaces string
	Filter     string
}

type processNode struct {
	PID  uint32 `json:"pid"`
	PPID uint32 `json:"ppid"`
	Path string `json:"path"`
}

type processImage struct {
	processNode
	From        time.Time     `json:"observed_from"`
	Source      string        `json:"source"`
	Ancestors   []processNode `json:"ancestors,omitempty"`
	until       time.Time
	pidVersion  uint32
	unconfirmed bool
}

type handshakeKey struct {
	iface         string
	local, remote netip.AddrPort
	seq           uint32
}

type handshake struct {
	firstSeen  time.Time
	synAt      time.Time
	syn, reply pktapPacket
	conflict   bool
}

type joinedFlow struct {
	Interface string         `json:"interface"`
	Local     netip.AddrPort `json:"local"`
	Remote    netip.AddrPort `json:"remote"`
	SYNAt     *time.Time     `json:"syn_at,omitempty"`
	ReplyAt   *time.Time     `json:"reply_at,omitempty"`
	SYNPID    uint32         `json:"syn_pid,omitempty"`
	ReplyPID  uint32         `json:"reply_pid,omitempty"`
	Status    string         `json:"status"`
	Process   *processImage  `json:"process,omitempty"`
}

// Only the collector's event loop mutates the join state. It copies the
// process tree while the resolver still owns it, so later eviction is safe.
type pktapJoin struct {
	flows                           map[handshakeKey]handshake
	images                          map[uint32][]processImage
	versions                        int
	discardedFlows, discardedImages uint64
}

func newPktapJoin() *pktapJoin {
	return &pktapJoin{
		flows:  make(map[handshakeKey]handshake),
		images: make(map[uint32][]processImage),
	}
}

func (j *pktapJoin) addPacket(p pktapPacket, now time.Time) {
	k := handshakeKey{iface: p.iface, local: p.local, remote: p.remote, seq: p.seq}
	f, exists := j.flows[k]
	if !exists {
		if len(j.flows) >= maxPendingFlows {
			j.discardedFlows++
			return
		}
		f.firstSeen = now
	}
	side := &f.syn
	if p.reply {
		side = &f.reply
	} else if f.synAt.IsZero() || p.at.Before(f.synAt) {
		f.synAt = p.at
	}
	if side.pid != 0 && p.pid != 0 && side.pid != p.pid {
		f.conflict = true
	}
	if side.at.IsZero() || (side.pid == 0 && p.pid != 0) {
		*side = p
	}
	j.flows[k] = f
}

func (j *pktapJoin) finishImage(pid, pidVersion uint32, at time.Time) {
	history := j.images[pid]
	if len(history) == 0 {
		return
	}
	last := &history[len(history)-1]
	if !last.until.IsZero() || at.Before(last.From) {
		return
	}
	sameImage := pidVersion != 0 && pidVersion == last.pidVersion
	if (pidVersion != 0 && last.pidVersion != 0 && !sameImage) || (last.unconfirmed && !sameImage) {
		return
	}
	last.until = at
	last.unconfirmed = false
}

func (j *pktapJoin) recordImage(entry *model.ProcessCacheEntry, at time.Time, source string, pidVersion uint32) {
	if entry == nil {
		return
	}
	history := j.images[entry.Pid]
	if len(history) != 0 {
		last := &history[len(history)-1]
		if at.Before(last.From) {
			return
		}
		if last.until.IsZero() {
			if last.unconfirmed {
				*last = processImage{}
				j.images[entry.Pid] = history[:len(history)-1]
				j.versions--
			} else {
				last.until = at
			}
		}
	}
	if entry.FileEvent.PathnameStr == "" {
		return
	}
	if j.versions >= maxProcessVersions {
		j.discardedImages++
		return
	}
	node := func(e *model.ProcessCacheEntry) processNode {
		return processNode{PID: e.Pid, PPID: e.PPid, Path: e.FileEvent.PathnameStr}
	}
	image := processImage{processNode: node(entry), From: at, Source: source, pidVersion: pidVersion}
	for p := entry.Ancestor; p != nil && len(image.Ancestors) < 16; p = p.Ancestor {
		image.Ancestors = append(image.Ancestors, node(p))
	}
	j.images[entry.Pid] = append(j.images[entry.Pid], image)
	j.versions++
}

func (j *pktapJoin) imageAt(pid uint32, at time.Time) *processImage {
	history := j.images[pid]
	for i := len(history) - 1; i >= 0; i-- {
		image := &history[i]
		if !image.unconfirmed && !at.Before(image.From) && (image.until.IsZero() || at.Before(image.until)) {
			return image
		}
	}
	return nil
}

func (j *pktapJoin) result(k handshakeKey, f handshake) joinedFlow {
	flow := joinedFlow{Interface: k.iface, Local: k.local, Remote: k.remote,
		SYNPID: f.syn.pid, ReplyPID: f.reply.pid}
	if !f.synAt.IsZero() {
		flow.SYNAt = &f.synAt
	}
	if !f.reply.at.IsZero() {
		flow.ReplyAt = &f.reply.at
	}
	switch {
	case flow.SYNAt == nil:
		flow.Status = "missing_syn"
	case f.conflict || (f.syn.pid != 0 && f.reply.pid != 0 && f.syn.pid != f.reply.pid):
		flow.Status = "conflicting_pid"
	case flow.ReplyAt != nil && flow.ReplyAt.Before(*flow.SYNAt):
		flow.Status = "invalid_handshake_order"
	case f.syn.pid == 0 && f.reply.pid == 0:
		flow.Status = "missing_pid"
	default:
		// Resolve at capture time, never using the PID's current owner. A
		// reply-only attribution must still belong to the image alive at SYN.
		witness := f.syn
		if witness.pid == 0 {
			witness = f.reply
		}
		image := j.imageAt(witness.pid, witness.at)
		if image == nil || image != j.imageAt(witness.pid, f.synAt) ||
			(f.reply.pid != 0 && image != j.imageAt(f.reply.pid, f.reply.at)) {
			flow.Status = "missing_process_identity"
		} else {
			flow.Status = "joined"
			flow.Process = image
		}
	}
	return flow
}

func (j *pktapJoin) flush(now time.Time) {
	for k, f := range j.flows {
		if now.Sub(f.firstSeen) < handshakeWindow {
			continue
		}
		// Process and address metadata only. No argv, env, or packet contents.
		raw, err := json.Marshal(j.result(k, f))
		if err != nil {
			log.Warnf("encode pktap flow: %v", err)
		} else {
			log.Infof("pktap flow %s", raw)
		}
		delete(j.flows, k)
	}
	for pid, history := range j.images {
		first := 0
		for first < len(history) && !history[first].until.IsZero() && now.Sub(history[first].until) > processHistory {
			first++
		}
		if first == len(history) {
			delete(j.images, pid)
		} else if first != 0 {
			clear(history[:first])
			j.images[pid] = history[first:]
		}
		j.versions -= first
	}
}

func (j *pktapJoin) noteProcessGap() {
	// Closed images already have a known lifetime. An open image can be
	// trusted again if an exit proves the same audit-token PID version was
	// still active. Both PID reuse and exec change that version on macOS.
	for _, history := range j.images {
		if len(history) > 0 {
			last := &history[len(history)-1]
			if last.until.IsZero() {
				last.unconfirmed = true
			}
		}
	}
}
