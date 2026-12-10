// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package ndmdiscoveryimpl

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/DataDog/datadog-agent/pkg/persistentcache"
)

const cursorKeyPrefix = "ndmdiscovery"

// cursorRetention is how long the cursor of a range outside the configuration is kept.
const cursorRetention = 7 * 24 * time.Hour

// cursorState is the resumable progress of one autodiscovery cycle.
type cursorState struct {
	RunID        string `json:"run_id"`
	NextChunk    int    `json:"next_chunk"`
	Scanned      int64  `json:"scanned"`
	StartedAtMs  int64  `json:"started_at_ms"`
	ConfigDigest string `json:"config_digest"`
	// Failed marks a cycle that already reported a terminal failed status for RunID.
	Failed bool `json:"failed"`
	// EndedAtMs is when the cycle ended, and zero while it is in flight.
	EndedAtMs int64 `json:"ended_at_ms"`
	// UnscheduledAtMs is when the range was first seen outside the configuration, and zero while it is in it.
	UnscheduledAtMs int64 `json:"unscheduled_at_ms,omitempty"`
}

// cursorStore persists the cycle progress of each configured range.
type cursorStore interface {
	Load(autodiscoveryID string) (cursorState, bool)
	Save(autodiscoveryID string, s cursorState) error
	Delete(autodiscoveryID string) error
	// Outside returns the ids of the stored cursors whose range is not in keep.
	Outside(keep map[string]struct{}) ([]string, error)
}

var _ cursorStore = (*persistentCursorStore)(nil)

// persistentCursorStore stores cursors under the agent run_path.
type persistentCursorStore struct{}

func newPersistentCursorStore() *persistentCursorStore {
	return &persistentCursorStore{}
}

func cursorKey(autodiscoveryID string) string {
	// persistentcache splits the key on ":" and uses the first part as the directory name.
	return fmt.Sprintf("%s:%s", cursorKeyPrefix, autodiscoveryID)
}

func (s *persistentCursorStore) Load(autodiscoveryID string) (cursorState, bool) {
	raw, err := persistentcache.Read(cursorKey(autodiscoveryID))
	if err != nil || raw == "" {
		return cursorState{}, false
	}

	var state cursorState
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return cursorState{}, false
	}
	return state, true
}

func (s *persistentCursorStore) Save(autodiscoveryID string, state cursorState) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return persistentcache.Write(cursorKey(autodiscoveryID), string(raw))
}

func (s *persistentCursorStore) Delete(autodiscoveryID string) error {
	path, err := persistentcache.GetFileForKey(cursorKey(autodiscoveryID))
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (s *persistentCursorStore) Outside(keep map[string]struct{}) ([]string, error) {
	sample, err := persistentcache.GetFileForKey(cursorKey("_"))
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(sample)

	// Matched on file names, which persistentcache derives from the id.
	kept := make(map[string]struct{}, len(keep))
	for id := range keep {
		path, err := persistentcache.GetFileForKey(cursorKey(id))
		if err != nil {
			return nil, err
		}
		kept[filepath.Base(path)] = struct{}{}
	}

	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var ids []string
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		if _, ok := kept[entry.Name()]; !ok {
			ids = append(ids, entry.Name())
		}
	}
	return ids, nil
}

// rangeDigest fingerprints the addresses probed and each probe's configuration.
func rangeDigest(cfg rangeConfig, fingerprints []string) string {
	h := sha256.New()
	fmt.Fprintf(h, "network_address=%s\n", cfg.NetworkAddress)
	fmt.Fprintf(h, "chunk_size=%d\n", chunkSize)

	ignored := append([]string(nil), cfg.IgnoredIPAddresses...)
	sort.Strings(ignored)
	for _, ip := range ignored {
		fmt.Fprintf(h, "ignored=%s\n", ip)
	}

	probes := append([]string(nil), fingerprints...)
	sort.Strings(probes)
	for _, f := range probes {
		fmt.Fprintf(h, "probe=%s\n", f)
	}

	return hex.EncodeToString(h.Sum(nil))
}
