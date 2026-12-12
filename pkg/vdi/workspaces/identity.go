// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package workspaces

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

func newIncarnation() string {
	var entropy [16]byte
	rand.Read(entropy[:])
	return hex.EncodeToString(entropy[:])
}

func uid(prefix string, parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return prefix + hex.EncodeToString(digest[:16])
}

func (t *Tracker) sessionUID(o Observation) string {
	return uid("ses_", t.state.Incarnation, t.bootUID, strconv.FormatUint(uint64(o.WindowsSessionID), 10), millisKey(o.OccurredAt))
}

func millisKey(n int64) string {
	return strconv.FormatInt(n, 10)
}
