// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package get_winevent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
	"github.com/DataDog/datadog-agent/pkg/rshell/builtins/internal/wineventlog"
)

// run is the Windows implementation. It dispatches to the appropriate
// wineventlog operation based on the selector flag.
func run(ctx context.Context, callCtx *builtins.CallContext, opts options) builtins.Result {
	if ctx.Err() != nil {
		return builtins.Result{Code: 1}
	}

	// validateOptions guarantees exactly one selector is set with a
	// non-empty value, so empty-string checks are sufficient here.
	switch {
	case opts.listLog:
		return runListLog(ctx, callCtx)
	case opts.listProvider:
		return runListProvider(ctx, callCtx)
	case opts.path != "":
		return runQueryFile(ctx, callCtx, opts)
	case opts.filterXML != "":
		return runQueryXML(ctx, callCtx, opts)
	case opts.logName != "":
		return runQueryChannel(ctx, callCtx, opts)
	}
	// Unreachable: validateOptions guarantees one selector.
	callCtx.Errf("get-winevent: no target selected\n")
	return builtins.Result{Code: 1}
}

func runListLog(ctx context.Context, callCtx *builtins.CallContext) builtins.Result {
	names, err := wineventlog.ListChannels(ctx)
	if err != nil {
		callCtx.Errf("get-winevent: %v\n", err)
		return builtins.Result{Code: 1}
	}
	for _, n := range names {
		if ctx.Err() != nil {
			return builtins.Result{Code: 1}
		}
		callCtx.Outf("%s\n", n)
	}
	return builtins.Result{}
}

func runListProvider(ctx context.Context, callCtx *builtins.CallContext) builtins.Result {
	names, err := wineventlog.ListProviders(ctx)
	if err != nil {
		callCtx.Errf("get-winevent: %v\n", err)
		return builtins.Result{Code: 1}
	}
	for _, n := range names {
		if ctx.Err() != nil {
			return builtins.Result{Code: 1}
		}
		callCtx.Outf("%s\n", n)
	}
	return builtins.Result{}
}

func runQueryChannel(ctx context.Context, callCtx *builtins.CallContext, opts options) builtins.Result {
	q := wineventlog.Query{
		Target:    opts.logName,
		IsFile:    false,
		XPath:     opts.xpath,
		MaxEvents: opts.maxEvents,
		Oldest:    opts.oldest,
		BatchSize: EvtNextBatchSize,
		MaxBytes:  MaxRenderBytes,
	}
	return runQuery(ctx, callCtx, q, opts)
}

func runQueryFile(ctx context.Context, callCtx *builtins.CallContext, opts options) builtins.Result {
	// Resolve relative paths against the shell's tracked WorkDir before
	// validating or querying. Without this, OpenFile (which resolves
	// against runner.Dir) and EvtQuery (which resolves against the
	// process CWD) can disagree — see TestPathRelativeUsesShellWorkDir.
	absPath := opts.path
	if !filepath.IsAbs(absPath) {
		absPath = filepath.Join(callCtx.WorkDir(), absPath)
	}

	pins, err := pinLogFiles(ctx, callCtx, "--Path", []string{absPath})
	if err != nil {
		callCtx.Errf("get-winevent: %s\n", err)
		return builtins.Result{Code: 1}
	}
	defer pins.Close()

	q := wineventlog.Query{
		// The real path from the pin, not absPath; see pinLogFiles.
		Target:          pins.names[0],
		IsFile:          true,
		XPath:           opts.xpath,
		MaxEvents:       opts.maxEvents,
		Oldest:          opts.oldest,
		BatchSize:       EvtNextBatchSize,
		MaxBytes:        MaxRenderBytes,
		VerifyAfterOpen: pins.Verify,
	}
	return runQuery(ctx, callCtx, q, opts)
}

// pinnedLogFiles holds the pinned handles and validated identities of the
// .evtx files a query will read.
type pinnedLogFiles struct {
	ctx     context.Context
	callCtx *builtins.CallContext
	flag    string
	paths   []string // as given, used for the sandbox re-check
	names   []string // real paths from the pins, passed to EvtQuery
	ids     []builtins.FileID
	pins    []builtins.PinnedFile
}

// pinLogFiles validates each absolute path against the shell's AllowedPaths
// sandbox and pins the validated file for the whole query.
//
// EvtQuery takes path *strings* (--Path, or file:// Paths inside --FilterXml),
// not handles, so the Event Log service re-resolves each name itself, and its
// resolver follows symlinks and junctions, which the sandbox does not accept
// for this command. Validating once is therefore not atomic with the read,
// and a plain sandbox handle does not close the gap: it is opened with
// FILE_SHARE_DELETE, so the entry can be renamed away, replaced by a symlink
// to another file while EvtQuery resolves it, and restored before the
// identity re-check. EvtQuery's own hold does not help either: it locks the
// file it ended up opening (the symlink target), not the entry that led
// there.
//
// OpenFilePinned opens each file through the sandbox and keeps a read-only
// handle to that same object that denies FILE_SHARE_DELETE. While it is held,
// the validated directory entry cannot be renamed, deleted or replaced, and
// its parent directories cannot be renamed (NTFS refuses to rename a
// directory with an open descendant). That blocks the swap-and-restore of the
// entry or a parent; it does not freeze the file's contents (writes stay
// shared) and is only verified on local NTFS. (Plain os.Open would also deny
// DELETE sharing but bypasses AllowedPaths and is forbidden by
// docs/RULES.md.) Verify, run as VerifyAfterOpen, remains as defence in
// depth.
//
// The pin locks only directories that contain the file. The path as given can
// also go through a link above the AllowedPaths root (or a root that is a
// link), which is not such a directory: retargeting it would send EvtQuery
// elsewhere while the sandbox, anchored to its root handle, still saw the
// approved file and passed Verify. So callers must give EvtQuery the pin's
// real path (names), which goes only through locked directories.
//
// On error every pin taken so far is released; the error is already
// user-facing (portable, prefixed with flag where useful).
func pinLogFiles(ctx context.Context, callCtx *builtins.CallContext, flag string, paths []string) (*pinnedLogFiles, error) {
	p := &pinnedLogFiles{ctx: ctx, callCtx: callCtx, flag: flag}
	if len(paths) == 0 {
		return p, nil
	}
	if callCtx.OpenFilePinned == nil {
		return nil, fmt.Errorf("%s files are not supported by this shell", flag)
	}
	for _, path := range paths {
		pin, err := callCtx.OpenFilePinned(ctx, path)
		if err != nil {
			p.Close()
			return nil, p.describe(path, err)
		}
		p.pins = append(p.pins, pin)

		// Identity of the validated object, taken through the sandbox
		// (FileIdentity opens via os.Root and reads the volume serial + file
		// index off the handle, so this is the identity of a real object, not
		// a name).
		id, err := sandboxFileID(ctx, callCtx, path)
		if err != nil {
			p.Close()
			return nil, p.describe(path, err)
		}
		p.paths = append(p.paths, path)
		p.names = append(p.names, pin.Name())
		p.ids = append(p.ids, id)
	}
	return p, nil
}

// Verify re-checks, after EvtQuery has opened its targets, that every path
// still identifies the object that was validated and pinned.
func (p *pinnedLogFiles) Verify() error {
	for i, path := range p.paths {
		gotID, err := sandboxFileID(p.ctx, p.callCtx, path)
		if err != nil {
			return fmt.Errorf("%s could not be re-validated after open: %w", p.flag, err)
		}
		if gotID != p.ids[i] {
			return fmt.Errorf("%s changed identity between validation and open; refusing to read (possible path substitution)", p.flag)
		}
	}
	return nil
}

// Close releases every pin.
func (p *pinnedLogFiles) Close() {
	for _, pin := range p.pins {
		_ = pin.Close()
	}
	p.pins = nil
}

// sandboxFileID returns the canonical identity (volume serial + file index)
// of absPath, resolved through the AllowedPaths sandbox. An error means the
// path is outside the sandbox, unreadable, or that identity could not be
// determined — all of which are treated as validation failures by callers.
func sandboxFileID(ctx context.Context, callCtx *builtins.CallContext, absPath string) (builtins.FileID, error) {
	info, err := callCtx.StatFile(ctx, absPath)
	if err != nil {
		return builtins.FileID{}, err
	}
	id, ok := callCtx.FileIdentity(absPath, info)
	if !ok {
		return builtins.FileID{}, errors.New("could not determine file identity")
	}
	return id, nil
}

func runQueryXML(ctx context.Context, callCtx *builtins.CallContext, opts options) builtins.Result {
	// A Path starting with file:// names an .evtx file the Event Log service
	// opens itself ([MS-EVEN6]); every other Path is a channel. The parser
	// returns each file (a canonical absolute path, passed to the service
	// unchanged), and each one gets the same AllowedPaths check and pin as
	// --Path, held for the whole query.
	files, err := wineventlog.FilterXMLFiles(opts.filterXML)
	if err != nil {
		callCtx.Errf("get-winevent: --FilterXml: %s\n", err)
		return builtins.Result{Code: 1}
	}
	pins, err := pinLogFiles(ctx, callCtx, "--FilterXml", files)
	if err != nil {
		callCtx.Errf("get-winevent: %s\n", err)
		return builtins.Result{Code: 1}
	}
	defer pins.Close()
	// The XML goes to the service as written, so a written path must already
	// be the real path; one that goes through a link the pin cannot lock (or
	// an 8.3 short name) is refused. See pinLogFiles.
	for i, written := range files {
		if !isRealPath(written, pins.names[i]) {
			callCtx.Errf("get-winevent: --FilterXml: file://%s: path goes through a link or alias (its real path is %s); write the real path, or use --Path\n", written, strings.TrimPrefix(pins.names[i], `\\?\`))
			return builtins.Result{Code: 1}
		}
	}

	q := wineventlog.Query{
		Target:       opts.filterXML,
		IsStructured: true,
		MaxEvents:    opts.maxEvents,
		Oldest:       opts.oldest,
		BatchSize:    EvtNextBatchSize,
		MaxBytes:     MaxRenderBytes,
	}
	if len(files) > 0 {
		q.VerifyAfterOpen = pins.Verify
	}
	return runQuery(ctx, callCtx, q, opts)
}

func runQuery(ctx context.Context, callCtx *builtins.CallContext, q wineventlog.Query, opts options) builtins.Result {
	// Resolving the publisher-formatted message is the dominant per-event
	// cost. Skip it when the user asked us to, and also when the selected
	// TSV columns cannot observe it — in that case the value would be
	// computed and thrown away, so skipping is a pure win with no output
	// change. --jsonl always emits Message, so it always needs it.
	q.NoMessage = opts.noMessage || (opts.output == "tsv" && !wineventlog.NeedsMessage(opts.columns))

	warn := func(warn string) {
		callCtx.Errf("get-winevent: %s\n", warn)
	}
	err := wineventlog.Run(ctx, q, func(ev wineventlog.Event) (bool, error) {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		row, err := serializeEvent(ev, opts)
		if err != nil {
			// Rendering failures are local to this event. Returning nil keeps
			// wineventlog.Run scanning and means omitted records do not consume
			// its successful-emission MaxEvents budget.
			warn(err.Error())
			return false, nil
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		callCtx.Out(string(row))
		return true, nil
	}, warn)
	if err != nil {
		callCtx.Errf("get-winevent: %v\n", err)
		return builtins.Result{Code: 1}
	}
	return builtins.Result{}
}

// describe makes a validation error user-facing. --Path keeps the sandbox's
// own message (the user typed the one path); --FilterXml can name several
// files, so it says which one failed.
func (p *pinnedLogFiles) describe(path string, err error) error {
	msg := p.callCtx.PortableErr(err)
	if p.flag == "--Path" {
		return errors.New(msg)
	}
	return fmt.Errorf("%s: file://%s: %s", p.flag, path, msg)
}

// isRealPath reports whether written (a canonical drive path from --FilterXml)
// is the same name as real, a pin's \\?\ path, ignoring case as NTFS does.
// Unicode case folding can differ from NTFS's table in rare cases; that only
// refuses a valid path, never accepts a different one.
func isRealPath(written, real string) bool {
	const prefix = `\\?\`
	if !strings.HasPrefix(real, prefix) {
		return false
	}
	return strings.EqualFold(written, real[len(prefix):])
}
