// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package interp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/DataDog/datadog-agent/pkg/rshell/allowedpaths"
)

// MaxHeredocBytes is the maximum size of a heredoc body in bytes.
// Heredocs exceeding this limit are rejected to prevent memory exhaustion.
const MaxHeredocBytes = 10 << 20 // 10 MiB

// isQuotedHdoc reports whether the heredoc delimiter contains any quoting.
// Per POSIX, if any part of the delimiter is quoted, the heredoc body
// must not undergo expansion or backslash processing.
func isQuotedHdoc(rd *syntax.Redirect) bool {
	for _, part := range rd.Word.Parts {
		switch p := part.(type) {
		case *syntax.SglQuoted, *syntax.DblQuoted:
			return true
		case *syntax.Lit:
			if strings.ContainsRune(p.Value, '\\') {
				return true
			}
		}
	}
	return false
}

// hdocWordRawSize returns the total byte count of literal parts in a heredoc
// word. This is used as a fast pre-check before expensive expansion — if the
// raw literals alone exceed the size limit, the expanded output will too.
func hdocWordRawSize(w *syntax.Word) int {
	var n int
	for _, part := range w.Parts {
		if lit, ok := part.(*syntax.Lit); ok {
			n += len(lit.Value)
		}
	}
	return n
}

// hdocLiteral reconstructs the literal (unexpanded) text of a heredoc body.
// This is used for quoted delimiters where no expansion should occur.
func hdocLiteral(word *syntax.Word) string {
	var buf strings.Builder
	for _, part := range word.Parts {
		hdocLiteralPart(&buf, part)
	}
	return buf.String()
}

func hdocLiteralPart(buf *strings.Builder, part syntax.WordPart) {
	switch x := part.(type) {
	case *syntax.Lit:
		buf.WriteString(x.Value)
	case *syntax.ParamExp:
		buf.WriteByte('$')
		if !x.Short {
			buf.WriteByte('{')
			buf.WriteString(x.Param.Value)
			buf.WriteByte('}')
		} else {
			buf.WriteString(x.Param.Value)
		}
	case *syntax.SglQuoted:
		buf.WriteString(x.Value)
	case *syntax.DblQuoted:
		for _, p := range x.Parts {
			hdocLiteralPart(buf, p)
		}
	}
}

// stripDashHdocTabs returns a copy of w with leading tab characters removed
// from each physical line of literal parts, matching POSIX/Bash <<- behavior.
// Tabs following an expansion or non-tab character on the same line are
// preserved, and tabs produced by expansions are untouched.
func stripDashHdocTabs(w *syntax.Word) *syntax.Word {
	if w == nil {
		return nil
	}
	parts := make([]syntax.WordPart, 0, len(w.Parts))
	atLineStart := true
	for _, wp := range w.Parts {
		lit, ok := wp.(*syntax.Lit)
		if !ok {
			parts = append(parts, wp)
			atLineStart = false
			continue
		}
		s := lit.Value
		if len(s) == 0 {
			continue
		}
		if (!atLineStart || s[0] != '\t') && !strings.Contains(s, "\n\t") {
			parts = append(parts, lit)
			atLineStart = s[len(s)-1] == '\n'
			continue
		}
		var sb strings.Builder
		for {
			if atLineStart {
				s = strings.TrimLeft(s, "\t")
			}
			nl := strings.IndexByte(s, '\n')
			if nl < 0 {
				if len(s) > 0 {
					sb.WriteString(s)
					atLineStart = false
				}
				break
			}
			sb.WriteString(s[:nl+1])
			s = s[nl+1:]
			atLineStart = true
		}
		if sb.Len() > 0 {
			parts = append(parts, &syntax.Lit{Value: sb.String()})
		}
	}
	return &syntax.Word{Parts: parts}
}

// expandDashHdoc expands a tab-stripped <<- heredoc one physical line at a
// time so checkWordExpansionSize's per-CmdSubst intermediate reservation does
// not accumulate across unrelated lines, while still bounding the total
// expanded heredoc to MaxHeredocBytes.
func (r *Runner) expandDashHdoc(word *syntax.Word) (string, error) {
	if word == nil {
		return "", nil
	}
	var buf strings.Builder
	var cur []syntax.WordPart
	flushLine := func() error {
		if len(cur) == 0 {
			return nil
		}
		expanded, err := r.document(&syntax.Word{Parts: cur}, MaxHeredocBytes-buf.Len())
		cur = cur[:0]
		if err != nil {
			return err
		}
		buf.WriteString(expanded)
		return nil
	}
	for _, wp := range word.Parts {
		lit, ok := wp.(*syntax.Lit)
		if !ok {
			cur = append(cur, wp)
			continue
		}
		s := lit.Value
		for {
			nl := strings.IndexByte(s, '\n')
			if nl < 0 {
				if len(s) > 0 {
					cur = append(cur, &syntax.Lit{Value: s})
				}
				break
			}
			cur = append(cur, &syntax.Lit{Value: s[:nl+1]})
			if err := flushLine(); err != nil {
				return "", err
			}
			s = s[nl+1:]
		}
	}
	if err := flushLine(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func (r *Runner) hdocReader(ctx context.Context, rd *syntax.Redirect) (*os.File, error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	// We write to the pipe in a new goroutine,
	// as pipe writes may block once the buffer gets full.
	// We still construct and buffer the entire heredoc first,
	// as doing it concurrently would lead to different semantics and be racy.
	word := rd.Hdoc
	if rd.Op == syntax.DashHdoc {
		word = stripDashHdocTabs(word)
	}
	// Fast pre-check: if the raw literal content already exceeds the
	// limit, reject before the expensive expansion pass. This avoids
	// timeouts on very large heredocs (e.g. under the race detector).
	if hdocWordRawSize(word) > MaxHeredocBytes {
		pr.Close()
		pw.Close()
		err := &expansionLimitError{message: fmt.Sprintf(
			"heredoc: content exceeds maximum size (%d bytes)", MaxHeredocBytes)}
		r.expandErr(err)
		return nil, err
	}
	var hdoc string
	switch {
	case isQuotedHdoc(rd):
		hdoc = hdocLiteral(word)
	case rd.Op == syntax.DashHdoc:
		hdoc, err = r.expandDashHdoc(word)
	default:
		hdoc, err = r.document(word, MaxHeredocBytes)
	}
	if err != nil {
		pr.Close()
		pw.Close()
		r.expandErr(err)
		return nil, err
	}
	if len(hdoc) > MaxHeredocBytes {
		pr.Close()
		pw.Close()
		err := &expansionLimitError{message: fmt.Sprintf(
			"heredoc: content exceeds maximum size (%d bytes)", MaxHeredocBytes)}
		r.expandErr(err)
		return nil, err
	}
	if err := r.chargeExpansionBytes(int64(len(hdoc))); err != nil {
		pr.Close()
		pw.Close()
		r.expandErr(err)
		return nil, err
	}
	go func() {
		defer pw.Close()
		const chunkSize = 32 * 1024
		data := []byte(hdoc)
		for len(data) > 0 {
			if ctx.Err() != nil {
				return
			}
			n := min(chunkSize, len(data))
			if _, err := pw.Write(data[:n]); err != nil {
				return
			}
			data = data[n:]
		}
	}()
	return pr, nil
}

func (r *Runner) redirectWord(ctx context.Context, word *syntax.Word) (string, error) {
	// $(<word) runs inside another expansion; keep its scratch buffers separate.
	previousConfig, previousContext := r.ecfg, r.ectx
	r.fillExpandConfig(ctx)
	defer func() { r.ecfg, r.ectx = previousConfig, previousContext }()

	collector := r.newFieldCollector(MaxExpandedArgumentsPerCommand)
	if !collector.add(word) {
		return "", errors.New("redirect expansion failed")
	}
	if len(collector.fields) != 1 {
		err := errors.New("ambiguous redirect")
		r.errf("%v\n", err)
		return "", err
	}
	return collector.fields[0], nil
}

func (r *Runner) redir(ctx context.Context, rd *syntax.Redirect) (io.Closer, error) {
	if rd.Hdoc != nil {
		pr, err := r.hdocReader(ctx, rd)
		if err != nil {
			return nil, err
		}
		r.stdin = pr
		return pr, nil
	}
	if rd.Op == syntax.Hdoc || rd.Op == syntax.DashHdoc {
		pr, pw, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		go func() { pw.Close() }()
		r.stdin = pr
		return pr, nil
	}

	arg, err := r.redirectWord(ctx, rd.Word)
	if err != nil {
		return nil, err
	}

	// Determine which fd this redirect targets (default: stdout for output ops).
	orig := &r.stdout
	if rd.N != nil {
		switch rd.N.Value {
		case "0":
			// fd 0 is stdin – only valid for input redirects.
			if rd.Op != syntax.RdrIn {
				r.errf("%s: unsupported fd\n", rd.N.Value)
				return nil, fmt.Errorf("%s: unsupported fd", rd.N.Value)
			}
		case "1":
			// default (stdout)
		case "2":
			orig = &r.stderr
		default:
			r.errf("%s: unsupported fd\n", rd.N.Value)
			return nil, fmt.Errorf("%s: unsupported fd", rd.N.Value)
		}
	}

	switch rd.Op {
	case syntax.RdrIn:
		// An input redirect reads a file without invoking any command, so
		// authorizing the command it is attached to is not enough: an
		// allowed stdin filter would otherwise become a general file
		// reader. Treat `< file` as an implicit `cat file` for allowlist
		// purposes, exactly like the `$(<file)` shortcut in cmdSubst.
		// The platform's null device yields no data, so it is exempt (it is
		// still subject to AllowedPaths when opened below). Only its native
		// spelling counts: on Windows "/dev/null" opens an ordinary file.
		if !isNativeDevNull(arg) && !r.allowAllCommands && !r.allowedCommands["cat"] {
			r.errf("< %s: file read not permitted (cat not in allowed commands)\n", arg)
			return nil, fmt.Errorf("< %s: file read not permitted (cat not in allowed commands)", arg)
		}
		// open further below

	case syntax.RdrOut, syntax.RdrClob, syntax.AppOut:
		// /dev/null is short-circuited to io.Discard in all modes.
		if isDevNull(arg) {
			*orig = io.Discard
			return nil, nil
		}
		// In read-only mode, a literal file target is already blocked at
		// validation. This runtime check is the authoritative one for targets
		// the validator cannot resolve statically (e.g. `> $F`), and remains
		// defense-in-depth for any path that bypasses the validator (e.g. a
		// custom caller that skips validateNode).
		if !r.remediationMode {
			r.errf("> %s: file redirection is only supported for /dev/null\n", arg)
			return nil, fmt.Errorf("> %s: file redirection is only supported for /dev/null", arg)
		}
		return r.openWriteRedirect(ctx, rd.Op, arg, orig)

	case syntax.RdrAll, syntax.AppAll:
		// Note: these ops redirect both stdout and stderr, so they assign
		// r.stdout and r.stderr directly rather than going through *orig.
		// Bash does not allow an explicit fd prefix on &>/&>>.
		if isDevNull(arg) {
			r.stdout = io.Discard
			r.stderr = io.Discard
			return nil, nil
		}
		if !r.remediationMode {
			r.errf("&> %s: file redirection is only supported for /dev/null\n", arg)
			return nil, fmt.Errorf("&> %s: file redirection is only supported for /dev/null", arg)
		}
		return r.openWriteAllRedirect(ctx, rd.Op, arg)

	case syntax.DplOut:
		switch arg {
		case "1":
			*orig = r.stdout
		case "2":
			*orig = r.stderr
		default:
			r.errf(">&%s: unsupported fd\n", arg)
			return nil, fmt.Errorf(">&%s: unsupported fd", arg)
		}
		return nil, nil

	default:
		return nil, fmt.Errorf("unhandled redirect op: %v", rd.Op)
	}

	f, err := r.open(ctx, arg, os.O_RDONLY, 0, true)
	if err != nil {
		return nil, err
	}
	// Close on ctx end: a read from a FIFO with no writer only returns on Close.
	closer := inputRedirCloser{src: allowedpaths.WithContextClose(ctx, f)}
	stdin, err := stdinFile(ctx, f)
	if err != nil {
		closer.Close() //nolint:errcheck
		return nil, err
	}
	if src, ok := f.(*os.File); !ok || src != stdin {
		closer.pipe = stdin
	}
	r.stdin = stdin
	return closer, nil
}

// inputRedirCloser closes an input redirect source and, when stdinFile put a
// pipe in front of it, the pipe's read end so the copy goroutine can exit.
type inputRedirCloser struct {
	src  io.Closer
	pipe io.Closer
}

func (c inputRedirCloser) Close() error {
	err := c.src.Close()
	if c.pipe != nil {
		c.pipe.Close() //nolint:errcheck
	}
	return err
}
