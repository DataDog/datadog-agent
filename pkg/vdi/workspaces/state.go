// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package workspaces

import (
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/DataDog/datadog-agent/pkg/vdi/lifecycleevents"
)

const (
	bootJitter  = 30 * time.Second
	maxSessions = 64
	maxSeen     = 4096
)

var errInvalidCheckpoint = errors.New("invalid WorkSpaces lifecycle checkpoint")

type checkpoint struct {
	Incarnation    string              `json:"incarnation"`
	BootTimes      []int64             `json:"boot_times"`
	LastRecord     uint64              `json:"last_record"`
	LastRecordTime int64               `json:"last_record_time,omitempty"`
	Open           map[uint32]lifetime `json:"open"`
	Closed         map[uint32]lifetime `json:"closed"`
	Seen           []string            `json:"seen"`
	DCV            *dcvState           `json:"dcv,omitempty"`
}

type lifetime struct {
	UID             string `json:"uid"`
	StartedAt       *int64 `json:"started_at,omitempty"`
	LastTime        int64  `json:"last_time"`
	EndClockRewound bool   `json:"end_clock_rewound,omitempty"`
	Record          uint64 `json:"record"`
	State           string `json:"state,omitempty"`
	Partial         bool   `json:"partial,omitempty"`
	UserName        string `json:"user_name,omitempty"`
	UserDomain      string `json:"user_domain,omitempty"`

	DCVLink *dcvLink `json:"dcv_link,omitempty"`
}

// Restore restores a checkpoint, or creates an identity for an empty cache.
// It discards cached accounts that are ineligible for the current service account.
func Restore(raw string, boot time.Time, serviceAccount string, now func() time.Time) (*Tracker, error) {
	var state checkpoint
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &state); err != nil || len(state.Incarnation) != 32 ||
			len(state.BootTimes) == 0 || len(state.BootTimes) > 2 || len(state.Open) > maxSessions ||
			len(state.Closed) > maxSessions || len(state.Seen) > maxSeen || (state.DCV != nil && !state.DCV.valid()) {
			return nil, errInvalidCheckpoint
		}
		for _, s := range state.Open {
			if s.StartedAt == nil {
				return nil, errInvalidCheckpoint
			}
		}
	} else {
		state.Incarnation = newIncarnation()
	}

	sameBoot := len(state.BootTimes) != 0 && boot.Sub(time.UnixMilli(state.BootTimes[0])).Abs() <= bootJitter
	if !sameBoot {
		state = checkpoint{
			Incarnation: state.Incarnation,
			BootTimes:   slices.Insert(state.BootTimes, 0, boot.UnixMilli()),
		}
		if len(state.BootTimes) > 2 {
			state.BootTimes = state.BootTimes[:2]
		}
	}
	if state.DCV != nil {
		if state.DCV.Incarnation == "" {
			state.DCV.Incarnation = state.Incarnation
		}
		for id, link := range state.DCV.Links {
			if link.BindingAt <= 0 || (lifecycleevents.DCV{SessionID: link.SessionID}).ValidateSessionID() != nil {
				delete(state.DCV.Links, id)
			}
		}
	}
	if state.Open == nil {
		state.Open = make(map[uint32]lifetime)
	}
	if state.Closed == nil {
		state.Closed = make(map[uint32]lifetime)
	}
	for id, s := range state.Open {
		user := lifecycleevents.User{Name: s.UserName, Domain: s.UserDomain}
		if eligibleAccount(user, serviceAccount).Name == "" {
			s.UserName, s.UserDomain = "", ""
		}
		if s.DCVLink != nil && (s.Partial || !s.DCVLink.validFor(*s.StartedAt)) {
			s.DCVLink = nil
		}
		state.Open[id] = s
	}
	for id, s := range state.Closed {
		s.UserName, s.UserDomain, s.DCVLink = "", "", nil
		state.Closed[id] = s
	}
	return &Tracker{
		state:   state,
		bootUID: uid("boot_", millisKey(state.BootTimes[0])),
		now:     now,
	}, nil
}

// Checkpoint encodes the tracker state for an atomic write before advancing the bookmark.
func (t *Tracker) Checkpoint() (string, error) {
	data, err := json.Marshal(t.state)
	return string(data), err
}

func keepNewest(sessions map[uint32]lifetime, id uint32, s lifetime) {
	sessions[id] = s
	if len(sessions) <= maxSessions {
		return
	}
	oldest := id
	for candidate, entry := range sessions {
		if entry.Record < sessions[oldest].Record {
			oldest = candidate
		}
	}
	delete(sessions, oldest)
}
