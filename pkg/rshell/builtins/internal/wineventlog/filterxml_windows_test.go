// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package wineventlog

import (
	"bytes"
	"context"
	"encoding/xml"
	"os/exec"
	"path/filepath"
	"testing"
)

// exportEventLogFixture writes a disposable .evtx with `wevtutil epl`, which
// unlike reading winevt\Logs directly does not need administrator rights.
func exportEventLogFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "events.evtx")
	if out, err := exec.Command("wevtutil.exe", "epl", "Application", path).CombinedOutput(); err != nil {
		t.Skipf("cannot export Application log fixture: %v: %s", err, out)
	}
	n := 0
	err := Run(context.Background(), Query{Target: path, IsFile: true, MaxEvents: 1, BatchSize: 1, MaxBytes: 64 * 1024}, func(Event) (bool, error) {
		n++
		return true, nil
	}, nil)
	if err != nil {
		t.Fatalf("fixture is not queryable as an event log file: %v", err)
	}
	if n == 0 {
		t.Skip("exported Application log contains no events")
	}
	return path
}

func structuredQuery(t *testing.T, path string) string {
	t.Helper()
	var esc bytes.Buffer
	if err := xml.EscapeText(&esc, []byte(path)); err != nil {
		t.Fatal(err)
	}
	return `<QueryList><Query Id="0" Path="` + esc.String() + `"><Select Path="` + esc.String() + `">*</Select></Query></QueryList>`
}

func countStructured(target string) (int, error) {
	n := 0
	err := Run(context.Background(), Query{Target: target, IsStructured: true, MaxEvents: 1, BatchSize: 1, MaxBytes: 64 * 1024}, func(Event) (bool, error) {
		n++
		return true, nil
	}, nil)
	return n, err
}

// A structured query contains user-supplied Path attributes. The Event Log
// service opens a file:// Path as an .evtx file ([MS-EVEN6]), even with
// EvtQueryChannelPath set, so every such file must be reported to the caller
// for the AllowedPaths check; any other value must stay a channel.
//
// Checked against a real .evtx: FilterXmlFiles reports the file:// forms and
// returns them unchanged; a bare path is treated as a channel, and the service
// then refuses it as an invalid channel; and the control shows the service
// really does open file://, which is why the caller must check the files.
func TestFilterXmlFilePathIsNotOpened(t *testing.T) {
	path := exportEventLogFixture(t)

	for _, scheme := range []string{"file://", "FILE://"} {
		files, err := FilterXmlFiles(structuredQuery(t, scheme+path))
		if err != nil {
			t.Fatalf("FilterXmlFiles(%s<fixture>): %v", scheme, err)
		}
		if len(files) != 1 || files[0] != path {
			t.Errorf("FilterXmlFiles(%s<fixture>) = %q, want [%q]", scheme, files, path)
		}
	}
	if _, err := FilterXmlFiles(structuredQuery(t, "file:///"+filepath.ToSlash(path))); err == nil {
		t.Error("FilterXmlFiles accepted a non-canonical file:/// path")
	}

	// A bare path is a channel name: nothing to sandbox-check, and the
	// service must refuse it (EvtQueryChannelPath).
	bare := structuredQuery(t, path)
	if files, err := FilterXmlFiles(bare); err != nil || len(files) != 0 {
		t.Fatalf("bare path: files %q, err %v; want a channel with no files", files, err)
	}
	n, err := countStructured(bare)
	if n != 0 {
		t.Fatalf("structured query read %d events from a bare file path", n)
	}
	if err == nil {
		t.Fatal("structured query accepted a bare file path instead of rejecting it as an invalid channel")
	}

	// Control: the service opens file:// despite EvtQueryChannelPath.
	if n, err := countStructured(structuredQuery(t, "file://"+path)); n == 0 {
		t.Logf("note: the Event Log service no longer opens file:// Paths in structured queries (err=%v)", err)
	}
}
