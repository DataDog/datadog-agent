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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
// Checked against a real .evtx: FilterXMLFiles reports the file:// forms and
// returns them unchanged; a bare path is treated as a channel, and the service
// then refuses it as an invalid channel; and the control shows the service
// really does open file://, which is why the caller must check the files.
func TestFilterXmlFilePathIsNotOpened(t *testing.T) {
	path := exportEventLogFixture(t)

	for _, scheme := range []string{"file://", "FILE://"} {
		files, err := FilterXMLFiles(structuredQuery(t, scheme+path))
		if err != nil {
			t.Fatalf("FilterXMLFiles(%s<fixture>): %v", scheme, err)
		}
		if len(files) != 1 || files[0] != path {
			t.Errorf("FilterXMLFiles(%s<fixture>) = %q, want [%q]", scheme, files, path)
		}
	}
	if _, err := FilterXMLFiles(structuredQuery(t, "file:///"+filepath.ToSlash(path))); err == nil {
		t.Error("FilterXMLFiles accepted a non-canonical file:/// path")
	}

	// A bare path is a channel name: nothing to sandbox-check, and the
	// service must refuse it (EvtQueryChannelPath).
	bare := structuredQuery(t, path)
	if files, err := FilterXMLFiles(bare); err != nil || len(files) != 0 {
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

// These cases depend on Windows pathname cleanup semantics, so they must run
// on Windows even though the XML parser itself is shared across platforms.
func TestFilterXmlFilesAcceptsCanonicalPaths(t *testing.T) {
	cases := []struct{ xml, want string }{
		{filterXMLWithPath(`file://C:\logs\app.evtx`), `C:\logs\app.evtx`},
		{filterXMLWithPath(`FILE://c:\logs\app.evtx`), `c:\logs\app.evtx`},
		{filterXMLWithPath(`File://C:\Program Files\x y\app.evtx`), `C:\Program Files\x y\app.evtx`},
		{filterXMLWithPath(`file://C:\PROGRA~1\app.evtx`), `C:\PROGRA~1\app.evtx`},
		{filterXMLWithPath(`file&#58;//C:\logs\app.evtx`), `C:\logs\app.evtx`},
		{`<QueryList><Query Id="0" Path="file://C:\a.evtx"><Select Path="file://C:\a.evtx">*</Select><Suppress Path="file://C:\b.evtx">*</Suppress></Query></QueryList>`, `C:\a.evtx|C:\b.evtx`},
		{`<QueryList><Query Id="0"><Select path="file://C:\lower.evtx">*</Select></Query></QueryList>`, `C:\lower.evtx`},
		{`<QueryList xmlns:x="urn:x"><Query Id="0"><Select x:Path="file://C:\ns.evtx" Path="System">*</Select></Query></QueryList>`, `C:\ns.evtx`},
	}
	for _, tc := range cases {
		files, err := FilterXMLFiles(tc.xml)
		require.NoError(t, err, tc.xml)
		assert.Equal(t, tc.want, strings.Join(files, "|"), tc.xml)
	}
}

func TestFilterXmlFilesRejectsNonCanonicalPaths(t *testing.T) {
	for _, p := range []string{
		`file://`, `file://C:`, `file://C:\`, `file://x.evtx`, `file://\x.evtx`, `file://C:x.evtx`,
		`file:///C:/x.evtx`, `file://C:/x.evtx`, `file://localhost/C:/x.evtx`,
		`file://C:\a\..\x.evtx`, `file://C:\.\x.evtx`, `file://C:\a\\x.evtx`, `file://C:\a\`,
		`file://C:\x.evtx.`, `file://C:\x.evtx `, `file://C:\dir.\x.evtx`, `file://C:\dir \x.evtx`,
		`file://\\?\C:\x.evtx`, `file://\\.\C:\x.evtx`, `file://\\server\share\x.evtx`,
		`file://C:\x.evtx::$DATA`, `file://C:\x.evtx:s`,
		`file://C:\NUL`, `file://C:\a\con.evtx`, `file://C:\COM1.evtx`, `file://C:\lpt9`, `file://C:\COM¹`, `file://C:\CONOUT$`,
		`file://C:\a&#9;b.evtx`, `file://C:\a&#10;b.evtx`, `file://C:\*.evtx`, `file://C:\a?.evtx`, `file://C:\a&quot;b.evtx`,
		`file://%SystemDrive%\x.evtx`,
	} {
		_, err := FilterXMLFiles(filterXMLWithPath(p))
		require.Error(t, err, "Path %q must be rejected", p)
		assert.Contains(t, err.Error(), "canonical absolute path", "Path %q", p)
	}
}
