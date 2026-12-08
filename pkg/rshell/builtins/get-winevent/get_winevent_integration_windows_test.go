// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package get_winevent_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins/testutil"
	"github.com/DataDog/datadog-agent/pkg/rshell/interp"
)

// copyApplicationEventLog creates a disposable fixture for a real EvtQuery by
// exporting the Application log with `wevtutil epl`, which (unlike reading
// winevt\Logs directly) needs no administrator rights. Callers skip if the
// export is unavailable rather than treating that as a failure.
func copyApplicationEventLog(t *testing.T, dst string) {
	t.Helper()
	exportFixture(t, dst)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func TestGetWinEventPathUsesWorkDirInsideAllowedPaths(t *testing.T) {
	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	if err := os.Mkdir(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	copyApplicationEventLog(t, filepath.Join(workDir, "copy.evtx"))

	stdout, stderr, code := testutil.RunScript(t,
		"get-winevent --Path copy.evtx --MaxEvents 1 --NoMessage",
		workDir, interp.AllowedPaths([]string{root}))
	if code != 0 {
		t.Fatalf("get-winevent in allowed WorkDir failed (stdout %q, stderr %q)", stdout, stderr)
	}
}

func TestGetWinEventPathOutsideAllowedPathsIsRejectedBeforeQuery(t *testing.T) {
	root := t.TempDir()
	allowed := filepath.Join(root, "allowed")
	if err := os.Mkdir(allowed, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside.evtx")
	copyApplicationEventLog(t, outside)

	stdout, stderr, code := testutil.RunScript(t,
		"get-winevent --Path "+shellQuote(outside)+" --MaxEvents 1 --NoMessage",
		allowed, interp.AllowedPaths([]string{allowed}))
	if code != 1 {
		t.Fatalf("get-winevent outside AllowedPaths code = %d, want 1 (stdout %q, stderr %q)", code, stdout, stderr)
	}
	if stdout != "" {
		t.Errorf("get-winevent wrote event data before the sandbox denial: %q", stdout)
	}
	if !strings.Contains(stderr, "permission denied") {
		t.Errorf("stderr = %q, want the sandbox permission denial", stderr)
	}
}

func TestGetWinEventHelpDocumentsMaxEventsAndMessageSanitization(t *testing.T) {
	stdout, stderr, code := testutil.RunScript(t,
		"get-winevent --help", "", interp.AllowedCommands([]string{"rshell:get-winevent"}))
	if code != 0 {
		t.Fatalf("get-winevent --help code = %d, stderr %q", code, stderr)
	}
	for _, want := range []string{
		"maximum events to return (default 256; capped at 1024)",
		"Channel query:",
		"Access: --Path and --FilterXml file:// paths are checked and pinned",
		"AllowedPaths; Windows token permissions control those reads.",
		"Formatted messages strip U+200E",
		"get-winevent --LogName System --FilterXPath \"*[System[(Level=2)]]\"",
		"Errors only (Level: 1=Critical, 2=Error, 3=Warning, 4=Information, 5=Verbose).",
		"get-winevent --LogName System --FilterXPath \"*[System[Provider[@Name='Microsoft-Windows-Kernel-Power']]]\"",
		"Only events from a specific provider.",
		"get-winevent --LogName System --FilterXPath \"*[System[TimeCreated[timediff(@SystemTime)<=3600000]]]\"",
		"Events from the last hour (timediff() takes milliseconds, no calendar math needed).",
		"get-winevent --LogName System --FilterXPath \"*[System[TimeCreated[@SystemTime>='2026-09-16T00:00:00.000Z' and @SystemTime<='2026-09-16T12:00:00.000Z']]]\"",
		"Use UTC timestamps YYYY-MM-DDTHH:MM:SS.fffZ (milliseconds) or",
		"YYYY-MM-DDTHH:MM:SS.fffffffZ (100 ns) in XPath; Windows evaluates",
		"Whole-second equality can miss subsecond events.",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("help output missing %q:\n%s", want, stdout)
		}
	}
}

func TestGetWinEventMaxEventsParseErrorIsUserFacing(t *testing.T) {
	_, stderr, code := testutil.RunScript(t,
		"get-winevent --LogName Application --MaxEvents abc", "", interp.AllowedCommands([]string{"rshell:get-winevent"}))
	if code != 1 {
		t.Fatalf("invalid --MaxEvents code = %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stderr, "--MaxEvents must be a whole number") {
		t.Errorf("stderr = %q, want user-facing integer error", stderr)
	}
	if strings.Contains(stderr, "strconv.ParseInt") {
		t.Errorf("stderr leaked strconv internals: %q", stderr)
	}
}

func exportFixture(t *testing.T, dst string) {
	t.Helper()
	if out, err := exec.Command("wevtutil.exe", "epl", "Application", dst).CombinedOutput(); err != nil {
		t.Skipf("cannot export Application log fixture: %v: %s", err, out)
	}
}

func filterXMLFor(paths ...string) string {
	var b strings.Builder
	b.WriteString("<QueryList>")
	for i, p := range paths {
		b.WriteString(`<Query Id="` + strconv.Itoa(i) + `" Path="` + p + `"><Select Path="` + p + `">*</Select></Query>`)
	}
	b.WriteString("</QueryList>")
	return b.String()
}

// A file:// Path in --FilterXml is opened by the Event Log service as an
// .evtx file, so it must pass the same AllowedPaths check as --Path. Any other
// Path is a channel name.
func TestGetWinEventFilterXmlFilePaths(t *testing.T) {
	allowed := longTempDir(t)
	inside := filepath.Join(allowed, "inside.evtx")
	exportFixture(t, inside)
	outside := filepath.Join(t.TempDir(), "outside.evtx")
	exportFixture(t, outside)

	run := func(xml string) (string, string, int) {
		return testutil.RunScript(t,
			"get-winevent --FilterXml "+shellQuote(xml)+" --MaxEvents 1 --NoMessage",
			allowed, interp.AllowedPaths([]string{allowed}))
	}
	cases := []struct {
		name       string
		xml        string
		wantOK     bool
		wantStderr string
	}{
		{"file inside AllowedPaths", filterXMLFor("file://" + inside), true, ""},
		{"upper-case scheme inside AllowedPaths", filterXMLFor("FILE://" + inside), true, ""},
		{"file outside AllowedPaths", filterXMLFor("file://" + outside), false, "--FilterXml: file://" + outside},
		{"upper-case scheme outside AllowedPaths", filterXMLFor("FILE://" + outside), false, "--FilterXml: file://" + outside},
		{"one inside, one outside", filterXMLFor("file://"+inside, "file://"+outside), false, "--FilterXml: file://" + outside},
		{"bare path is a channel", filterXMLFor(outside), false, "channel path is invalid"},
		{"non-canonical file path", filterXMLFor("file:///" + filepath.ToSlash(outside)), false, "canonical absolute path"},
		{"trailing dot", filterXMLFor("file://" + inside + "."), false, "canonical absolute path"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code := run(tc.xml)
			if tc.wantOK {
				if code != 0 || stdout == "" {
					t.Fatalf("code %d, stdout %q, stderr %q; want events", code, stdout, stderr)
				}
				return
			}
			if code == 0 || stdout != "" {
				t.Errorf("code %d, stdout %q; want rejection with no events", code, stdout)
			}
			if !strings.Contains(stderr, tc.wantStderr) {
				t.Errorf("stderr %q, want it to contain %q", stderr, tc.wantStderr)
			}
		})
	}
}

// A link inside AllowedPaths must not be usable as a --Path (or a --FilterXml
// file://) target, even when it points at a file that is itself allowed.
// EvtQuery re-resolves the name and follows links, and a link's target can be
// changed between the sandbox check and the read; refusing links keeps the
// validated entry and the one the service opens the same. (The refusal comes
// from the sandbox: os.Root will not cross a junction, and FileIdentity does
// not resolve a symlink, so the pin step fails.)
func TestGetWinEventPathRefusesInRootLinks(t *testing.T) {
	allowed := t.TempDir()
	realDir := filepath.Join(allowed, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(realDir, "x.evtx")
	exportFixture(t, target)

	// Control: the file itself is readable.
	if stdout, stderr, code := testutil.RunScript(t, "get-winevent --Path "+shellQuote(target)+" --MaxEvents 1 --NoMessage",
		allowed, interp.AllowedPaths([]string{allowed})); code != 0 || stdout == "" {
		t.Fatalf("control: code %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	cases := []struct {
		name, kind, link, linkTarget, path string
	}{
		{"file symlink", "", "link.evtx", target, "link.evtx"},
		{"directory symlink", "/D", "dlink", realDir, `dlink\x.evtx`},
		{"directory junction", "/J", "junction", realDir, `junction\x.evtx`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			link := filepath.Join(allowed, tc.link)
			args := []string{"/c", "mklink"}
			if tc.kind != "" {
				args = append(args, tc.kind)
			}
			if out, err := exec.Command("cmd.exe", append(args, link, tc.linkTarget)...).CombinedOutput(); err != nil {
				t.Skipf("cannot create %s (needs symlink privilege or Developer Mode): %v: %s", tc.name, err, out)
			}
			t.Cleanup(func() { _ = os.Remove(link) })
			linked := filepath.Join(allowed, tc.path)
			for _, script := range []string{
				"get-winevent --Path " + shellQuote(linked) + " --MaxEvents 1 --NoMessage",
				"get-winevent --FilterXml " + shellQuote(filterXMLFor("file://"+linked)) + " --MaxEvents 1 --NoMessage",
			} {
				stdout, stderr, code := testutil.RunScript(t, script, allowed, interp.AllowedPaths([]string{allowed}))
				if code == 0 || stdout != "" {
					t.Errorf("%s: code %d, stdout %q, stderr %q; want refusal with no events", script, code, stdout, stderr)
				}
			}
		})
	}
}

// AllowedPaths reached through a link above the root: --Path still works (it
// queries the pin's real path), but a --FilterXml file:// path is passed to
// the service as written, so it must already be the real path. The link path
// is refused as an alias, and the real path is outside the AllowedPaths entry
// as written, so file:// cannot be used under such a root; use --Path.
func TestGetWinEventLinkedRoot(t *testing.T) {
	lab := t.TempDir()
	realDir := filepath.Join(lab, "real", "root")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	exportFixture(t, filepath.Join(realDir, "x.evtx"))
	link := filepath.Join(lab, "J")
	if out, err := exec.Command("cmd.exe", "/c", "mklink", "/J", link, filepath.Join(lab, "real")).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = os.Remove(link) })
	allowed := filepath.Join(link, "root")
	viaLink := filepath.Join(allowed, "x.evtx")
	run := func(script string) (string, string, int) {
		return testutil.RunScript(t, script+" --MaxEvents 1 --NoMessage", lab, interp.AllowedPaths([]string{allowed}))
	}

	if stdout, stderr, code := run("get-winevent --Path " + shellQuote(viaLink)); code != 0 || stdout == "" {
		t.Errorf("--Path through linked root: code %d, stdout %q, stderr %q; want events", code, stdout, stderr)
	}
	stdout, stderr, code := run("get-winevent --FilterXml " + shellQuote(filterXMLFor("file://"+viaLink)))
	if code == 0 || stdout != "" || !strings.Contains(stderr, "goes through a link or alias") {
		t.Errorf("--FilterXml link path: code %d, stdout %q, stderr %q; want alias refusal", code, stdout, stderr)
	}
	stdout, _, code = run("get-winevent --FilterXml " + shellQuote(filterXMLFor("file://"+filepath.Join(realDir, "x.evtx"))))
	if code == 0 || stdout != "" {
		t.Errorf("--FilterXml real path outside the AllowedPaths entry as written: code %d, stdout %q; want refusal", code, stdout)
	}
}

// longTempDir is t.TempDir() with 8.3 short names expanded (some CI hosts
// have TEMP=C:\Users\RUNNER~1\...). --FilterXml file:// paths must be the
// file's real path, so tests that expect them to be accepted need it.
func longTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetLongPathName(p, &buf[0], uint32(len(buf)))
	if err != nil || int(n) >= len(buf) {
		t.Fatalf("GetLongPathName(%s): n=%d err=%v", dir, n, err)
	}
	return windows.UTF16ToString(buf[:n])
}
