// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package file

import (
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// DidRotate returns true if the file has been log-rotated.
//
// On Windows, log rotation is identified by the file size being smaller
// than the last offset read.
func (t *Tailer) DidRotate() (bool, error) {
	rotation, err := t.DetectRotation()
	return rotation != RotationNone, err
}

// DetectRotation checks whether the file has been log-rotated on Windows.
// Because the Windows tailer does not hold an open file descriptor across reads
// and stops reading once didFileRotate is set, any detected rotation is reported
// as RotationRecreated so it uses the standard Windows rotation path.
func (t *Tailer) DetectRotation() (RotationType, error) {
	f, err := t.fileOpener.OpenLogFile(t.fullpath)
	if err != nil {
		return RotationNone, fmt.Errorf("open %q: %w", t.fullpath, err)
	}
	defer f.Close()
	lastReadOffset := t.lastReadOffset.Load()

	st, err := f.Stat()
	if err != nil {
		return RotationNone, fmt.Errorf("stat %q: %w", f.Name(), err)
	}

	// It is important to gather these values in this order, as both the file
	// size and read offset may be changing concurrently.  However, the offset
	// increases monotonically, and increments occur _after_ the file size has
	// increased, so the check that size < offset is valid as long as size is
	// polled before the offset.
	fileSize := st.Size()

	t.detectAndRecordRotationSizeMismatches(fileSize, lastReadOffset)

	if fileSize < lastReadOffset {
		log.Debugf("File rotation detected due to size change, lastReadOffset=%d, fileSize=%d", lastReadOffset, fileSize)
		return RotationRecreated, nil
	}

	return RotationNone, nil
}

// IsSameFileAsPath always returns false on Windows, where the tailer does not
// hold an open file descriptor across reads and stops reading once
// didFileRotate is set.
func (t *Tailer) IsSameFileAsPath() bool {
	return false
}
