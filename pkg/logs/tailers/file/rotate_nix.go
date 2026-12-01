// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !windows

package file

import (
	"fmt"
	"os"

	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// DidRotate returns true if the file has been log-rotated.
//
// On *nix, when a log rotation occurs, the file can be either:
// - renamed and recreated
// - removed and recreated
// - truncated
func (t *Tailer) DidRotate() (bool, error) {
	f, err := t.fileOpener.OpenLogFile(t.fullpath)
	if err != nil {
		return false, fmt.Errorf("open %q: %w", t.fullpath, err)
	}
	defer f.Close()
	lastReadOffset := t.lastReadOffset.Load()

	fi1, err := f.Stat()
	if err != nil {
		return false, fmt.Errorf("stat %q: %w", f.Name(), err)
	}

	fi2, err := t.osFile.Stat()
	if err != nil {
		return true, nil
	}

	fileSize := fi1.Size()
	t.detectAndRecordRotationSizeMismatches(fileSize, lastReadOffset)

	recreated := !os.SameFile(fi1, fi2)
	truncated := fileSize < lastReadOffset

	if recreated {
		log.Debugf("File rotation detected due to recreation, f1: %+v, f2: %+v", fi1, fi2)
		metrics.TlmRotationsNix.Inc("new_file")
	} else if truncated {
		log.Debugf("File rotation detected due to size change, lastReadOffset=%d, fileSize=%d", lastReadOffset, fileSize)
		metrics.TlmRotationsNix.Inc("truncated")
	}

	return recreated || truncated, nil
}

// IsSameFileAsPath reports whether the tailer's open file descriptor still
// refers to the same underlying file currently at t.fullpath (for example,
// after an in-place copytruncate rotation rather than a rename/recreate).
func (t *Tailer) IsSameFileAsPath() bool {
	if t.osFile == nil {
		return false
	}
	f, err := t.fileOpener.OpenLogFile(t.fullpath)
	if err != nil {
		return false
	}
	defer f.Close()

	fi1, err := f.Stat()
	if err != nil {
		return false
	}
	fi2, err := t.osFile.Stat()
	if err != nil {
		return false
	}
	return os.SameFile(fi1, fi2)
}
