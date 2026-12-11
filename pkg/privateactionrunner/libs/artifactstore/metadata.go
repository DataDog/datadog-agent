// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package artifactstore

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
)

// sizeRecord holds an artifact's size so Prune does not walk artifacts. It is
// written before an artifact is published. Prune counts an artifact without a
// readable record as zero bytes, so sizes are approximate.
type sizeRecord struct {
	path string
}

func (r sizeRecord) load() (int64, bool) {
	raw, err := os.ReadFile(r.path)
	if err != nil {
		return 0, false
	}
	sizeBytes, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || sizeBytes < 0 {
		return 0, false
	}
	return sizeBytes, true
}

func (r sizeRecord) store(sizeBytes int64) error {
	if err := createPrivateDirectory(filepath.Dir(r.path)); err != nil {
		return err
	}
	return os.WriteFile(r.path, []byte(strconv.FormatInt(sizeBytes, 10)), 0o600)
}

func (r sizeRecord) remove() {
	_ = os.Remove(r.path)
}

// measure returns the total size of the regular files under root.
func measure(ctx context.Context, root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	return total, err
}
