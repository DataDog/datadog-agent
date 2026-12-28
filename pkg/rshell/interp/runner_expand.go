// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package interp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"sync"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"

	"github.com/DataDog/datadog-agent/pkg/rshell/allowedpaths"
)

func (r *Runner) fillExpandConfig(ctx context.Context) {
	r.ectx = ctx
	r.ecfg = &expand.Config{
		Env:      expandEnv{r},
		CmdSubst: r.cmdSubst,
	}
	r.updateExpandOpts()
}

func (r *Runner) updateExpandOpts() {
	r.ecfg.ReadDir2 = func(s string) ([]fs.DirEntry, error) {
		if r.globReadDirCount != nil {
			if r.globReadDirCount.Add(1) > MaxGlobReadDirCalls {
				return nil, fmt.Errorf("glob expansion exceeded maximum number of directory reads (%d)", MaxGlobReadDirCalls)
			}
		}
		ctx := r.handlerCtx(r.ectx, todoPos)
		if r.readDirHandler != nil {
			return r.readDirHandler(ctx, s)
		}
		// Fallback when a custom openHandler was set without a readDirHandler.
		return r.sandbox.ReadDirForGlob(s, HandlerCtx(ctx).Dir)
	}
}

// maxCmdSubstOutput is the maximum number of bytes a command substitution
// can capture before being truncated. This prevents memory exhaustion from
// commands that produce unbounded output.
const maxCmdSubstOutput = 1 << 20 // 1 MiB

// MaxExpandedArgumentsPerCommand is the maximum number of arguments one
// command may receive after shell expansion. The command name itself does not
// count against this limit. The same value bounds a for-loop's expanded word
// list, where there is no command-name field.
const MaxExpandedArgumentsPerCommand = 16 << 10

// MaxExpandedBytesPerCommand is the maximum combined size of fields produced
// for one command or for-loop word list.
const MaxExpandedBytesPerCommand = 10 << 20 // 10 MiB

// MaxExpandedBytesPerRun is the cumulative expansion budget shared by the
// entire Run invocation, including subshells and pipeline stages.
const MaxExpandedBytesPerRun = 64 << 20 // 64 MiB

// maxStdoutBytes is the maximum number of bytes a script can write to stdout
// before further output is silently discarded. This caps total script output
// to prevent memory exhaustion from runaway commands (e.g. infinite loops
// writing to stdout).
const maxStdoutBytes = 10 * 1024 * 1024 // 10 MiB

// maxStderrBytes is the maximum number of bytes a script can write to stderr
// before further output is silently discarded. Symmetric with maxStdoutBytes:
// without an stderr cap, a script that pipes stdin through `while read line;
// do echo "$line" >&2; done` can exhaust the memory of any consumer that
// buffers stderr (test harnesses, agent SDKs, log shippers).
const maxStderrBytes = 10 * 1024 * 1024 // 10 MiB

// MaxGlobReadDirCalls is the maximum number of ReadDirForGlob invocations
// allowed per Run() call. This prevents memory exhaustion from scripts that
// trigger an excessive number of glob expansions (e.g. millions of unquoted
// * tokens, or deeply nested glob patterns in loops).
const MaxGlobReadDirCalls = 10_000

// cmdSubst handles command substitution ($(...) and `...`).
// It runs the commands in a subshell and writes their stdout to w.
//
// Special case: the POSIX `$(<file)` shortcut reads file contents
// directly without spawning a subshell. Because that path performs a
// file read without invoking any command, it would bypass the
// AllowedCommands allowlist if left unchecked. We therefore gate the
// shortcut on `cat` being an allowed command — `$(<file)` is treated as
// an implicit `$(cat file)` for allowlist purposes.
func (r *Runner) cmdSubst(w io.Writer, cs *syntax.CmdSubst) error {
	if len(cs.Stmts) == 0 {
		return nil
	}

	// $(<file) shortcut: read file contents directly without a subshell.
	if word := catShortcutArg(cs.Stmts[0]); word != nil && len(cs.Stmts) == 1 {
		if !r.allowAllCommands && !r.allowedCommands["cat"] {
			r.errf("$(<file): file read not permitted (cat not in allowed commands)\n")
			r.lastExpandExit = exitStatus{code: 1}
			r.lastExit = r.lastExpandExit
			return nil
		}
		path, err := r.redirectWord(r.ectx, word)
		if err != nil {
			r.lastExpandExit = exitStatus{code: 1}
			r.lastExit = r.lastExpandExit
			return nil
		}
		f, err := r.open(r.ectx, path, os.O_RDONLY, 0, true)
		if err != nil {
			// r.open already printed the error; set exit status and
			// return nil so the expand layer does not double-report.
			r.lastExpandExit = exitStatus{code: 1}
			r.lastExit = r.lastExpandExit
			return nil
		}
		// Close on ctx end: a read from a FIFO with no writer only returns on Close.
		f = allowedpaths.WithContextClose(r.ectx, f)
		defer f.Close()
		// If the path is a directory, silently produce empty output (matches bash).
		if st, ok := f.(interface{ Stat() (fs.FileInfo, error) }); ok {
			if fi, serr := st.Stat(); serr == nil && fi.IsDir() {
				r.lastExpandExit = exitStatus{code: 0}
				r.lastExit = r.lastExpandExit
				return nil
			}
		}
		var buf bytes.Buffer
		_, err = io.Copy(&buf, io.LimitReader(f, maxCmdSubstOutput))
		// A source closed by ctx reads as EOF; report the cancellation, not a short read.
		if ctxErr := r.ectx.Err(); ctxErr != nil {
			r.exit.fatal(ctxErr)
			return ctxErr
		}
		var exitCode uint8
		if err != nil {
			exitCode = 1
		}
		r.lastExpandExit = exitStatus{code: exitCode}
		r.lastExit = r.lastExpandExit
		if err != nil {
			return err
		}
		if err := r.chargeSplitSubstOutput(cs, buf.Bytes()); err != nil {
			return err
		}
		_, err = w.Write(buf.Bytes())
		return err
	}

	// General case: run statements in a subshell, capturing stdout.
	var buf bytes.Buffer
	r2 := r.subshell(false)
	r2.stdout = &limitWriter{w: &buf, limit: maxCmdSubstOutput}
	// $(...) inherits the parent's loop context: bash silently no-ops
	// break/continue invoked inside a command substitution rather than
	// printing the "only useful in a loop" diagnostic. Counters do not
	// escape the subshell — only the diagnostic is suppressed.
	r2.inLoop = r.inLoop
	r2.stmts(r.ectx, cs.Stmts)
	r2.releaseVarStorage()
	r2.exit.exiting = false
	r.lastExpandExit = r2.exit
	r.lastExit = r.lastExpandExit
	if r2.exit.fatalExit {
		// Propagate the fatal state to the parent runner so that
		// callers (e.g. for loops iterating over $(…)) cannot
		// silently continue after a context cancellation or other
		// fatal error in the subshell.
		r.exit.fatal(r2.exit.err)
		return r2.exit.err
	}
	if r2.exit.limitExit {
		r.exit.code = 1
		r.exit.exiting = true
		r.exit.limitExit = true
		return nil
	}
	if err := r.chargeSplitSubstOutput(cs, buf.Bytes()); err != nil {
		return err
	}
	_, err := w.Write(buf.Bytes())
	return err
}

// catShortcutArg detects the $(<file) pattern: a single statement with no
// command and exactly one input redirection. Returns the redirect word if
// matched, nil otherwise.
func catShortcutArg(stmt *syntax.Stmt) *syntax.Word {
	if stmt.Cmd != nil || stmt.Negated || stmt.Background || stmt.Coprocess || stmt.Disown {
		return nil
	}
	if len(stmt.Redirs) != 1 {
		return nil
	}
	rd := stmt.Redirs[0]
	if rd.Op != syntax.RdrIn {
		return nil
	}
	return rd.Word
}

// limitWriter wraps a writer and stops writing after limit bytes.
// When the limit is exceeded, exceeded is set to true and further writes
// are silently discarded so that callers do not see spurious short-write
// errors mid-execution. The exceeded flag can be checked after execution
// via isExceeded to surface the event as an error.
//
// limitWriter is safe for concurrent use: the mutex serialises writes so
// that the byte counter and exceeded flag are always consistent, even when
// background goroutines write to the same writer concurrently.
type limitWriter struct {
	mu       sync.Mutex
	w        io.Writer
	limit    int64
	n        int64
	exceeded bool
}

func (lw *limitWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	if lw.n >= lw.limit {
		lw.exceeded = true
		return len(p), nil // silently discard excess
	}
	remaining := lw.limit - lw.n
	if int64(len(p)) > remaining {
		if _, err := lw.w.Write(p[:remaining]); err != nil {
			return int(remaining), err
		}
		lw.n = lw.limit
		lw.exceeded = true
		return len(p), nil // report all bytes consumed to avoid short-write errors
	}
	n, err := lw.w.Write(p)
	lw.n += int64(n)
	return n, err
}

// isExceeded reports whether any write has exceeded the byte limit.
// It is safe to call concurrently with Write.
func (lw *limitWriter) isExceeded() bool {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.exceeded
}

func (r *Runner) expandErr(err error) {
	if err == nil {
		return
	}
	errMsg := err.Error()
	fmt.Fprintln(r.stderr, errMsg)
	var storageErr *errTotalVarStorageExceeded
	var limitErr *expansionLimitError
	switch {
	case errors.As(err, &limitErr):
		// Resource-limit failures abort the script. Continuing would let a loop
		// repeatedly consume the same bounded allocation and CPU budget.
		r.exit.limitExit = true
	case errors.As(err, &expand.UnsetParameterError{}):
	case errors.As(err, &expand.UnexpectedCommandError{}):
		// Defense in depth: if the expand package encounters a command
		// substitution that our handler cannot process, treat it as fatal.
	case errors.As(err, &storageErr):
		// Total variable storage exhaustion via parameter expansion (e.g.
		// ${var:=value}) must abort the script, just as direct assignment
		// through setVar does.  Without this arm the error falls through to
		// the default case, which only sets exit code 1 and lets the script
		// continue — a cap bypass.
	case errMsg == "invalid indirect expansion":
		// TODO: These errors are treated as fatal by bash.
		// Make the error type reflect that.
	case strings.HasSuffix(errMsg, "not supported"):
		// TODO: This "has suffix" is a temporary measure until the expand
		// package supports all syntax nodes like extended globbing.
	default:
		// Non-fatal expansion errors (e.g. assignment to a readonly variable):
		// set non-zero exit status so the failure is visible, but do not exit
		// the script — bash continues execution in this case.
		r.exit.code = 1
		return
	}
	r.exit.code = 1
	r.exit.exiting = true
}

type expansionLimitError struct {
	message string
}

func (e *expansionLimitError) Error() string { return e.message }

// mvdan.cc/sh/v3 does not expose a typed error for its expansion caps.
// Keep the text dependency isolated; nested-limit tests pin fatal propagation.
const expansionLimitErrorPrefix = "expansion would exceed "

type fieldCollector struct {
	r         *Runner
	maxFields int
	fields    []string
	bytes     int64

	// The expander builds every field of a word (of one brace alternative)
	// before yielding the first, so the field cap must be enforced on an
	// upper bound before expansion rather than on the yielded fields alone.
	// wordSources bounds the fields the current word's literal parts and
	// unquoted parameters can produce; splitSubsts are its unquoted command
	// substitutions, whose output is only known once they run and is charged
	// to substSources by cmdSubst.
	wordSources  int
	splitSubsts  []splitSubst
	substSources int
}

// splitState tracks field-splitting boundaries across adjacent word parts.
// splitFresh dominates splitOpen and splitAfterWS (starting from splitFresh
// produces at least as many fields for any suffix), so it is the safe
// upper-bound state when the preceding state is unknown.
type splitState uint8

const (
	splitFresh   splitState = iota // before any field or after a non-whitespace IFS delimiter
	splitOpen                      // inside an open field
	splitAfterWS                   // after IFS whitespace that closed an open field
)

// deferNext describes a single field source from the part immediately after an
// unquoted command substitution whose counting is deferred until the
// substitution's output determines the splitState entering that part.
type deferNext uint8

const (
	deferNone      deferNext = iota
	deferIfNotOpen           // next part opens a field unless subst leaves splitOpen
	deferIfFresh             // next part emits an empty field only if subst leaves splitFresh
)

// splitSubst is an unquoted command substitution of the word being expanded,
// with what the static estimate assumed about its neighbours, so that its
// output can be charged with the same field continuation the expander uses.
type splitSubst struct {
	cs *syntax.CmdSubst
	// inBrace marks a substitution inside a brace alternative. Only the
	// largest alternative's sources are counted, so its output is charged
	// in full, without continuation credits.
	inBrace bool
	// stateBefore is the split state before the substitution, as far as the
	// static walk knows; prev is the index of an immediately preceding
	// substitution, whose actual output decides that instead.
	stateBefore splitState
	prev        int
	// deferredNext is whether the part after the substitution starts a field
	// depending on the state the substitution leaves. The static walk does
	// not count it; it is charged with the substitution's output, which runs
	// before the expander reaches that part.
	deferredNext deferNext

	// ran and stateAfter record the substitution's output once it has run.
	ran        bool
	stateAfter splitState
}

func (r *Runner) newFieldCollector(maxFields int) *fieldCollector {
	return &fieldCollector{r: r, maxFields: maxFields}
}

func (c *fieldCollector) setCommandPrefixFields(n int) bool {
	c.maxFields = n + MaxExpandedArgumentsPerCommand
	if len(c.fields) > c.maxFields {
		c.r.expandErr(&expansionLimitError{message: fmt.Sprintf(
			"expansion exceeds maximum argument count (%d)", MaxExpandedArgumentsPerCommand)})
		return false
	}
	c.bytes = 0
	for _, field := range c.fields[n:] {
		c.bytes += int64(len(field))
	}
	return true
}

// isGlobPatternPanic reports whether rec is the panic raised by
// mvdan.cc/sh/v3's glob matcher (internal.ExtendedPatternMatcher, which calls
// regexp.MustCompile) on a pattern it produced but cannot compile — most
// notably an invalid character-class range such as `[1-0]`. Brace expansion can
// synthesize such a pattern from innocent-looking input: `{a..A}` expands over
// the ASCII range that includes `[`, `\` and `]`, so a field like `[1-0]` can
// appear and reach pathname expansion. mvdan panics instead of returning an
// error, so field expansion must recognise and convert it; any other panic is
// re-raised so genuine interpreter bugs still surface.
func isGlobPatternPanic(rec any) bool {
	// regexp.MustCompile (reached via mvdan's internal.ExtendedPatternMatcher)
	// panics with a string beginning "regexp: Compile(".
	var s string
	switch v := rec.(type) {
	case string:
		s = v
	case error:
		s = v.Error()
	default:
		return false
	}
	return strings.HasPrefix(s, "regexp: Compile(")
}

func (c *fieldCollector) fieldLimitError() error {
	return &expansionLimitError{message: fmt.Sprintf(
		"expansion exceeds maximum field count (%d)", c.maxFields)}
}

func (c *fieldCollector) add(words ...*syntax.Word) (ok bool) {
	previous := c.r.activeFields
	c.r.activeFields = c
	defer func() { c.r.activeFields = previous }()
	defer func() {
		if rec := recover(); rec != nil {
			if !isGlobPatternPanic(rec) {
				panic(rec)
			}
			c.r.expandErr(errors.New("invalid glob pattern in expansion"))
			ok = false
		}
	}()
	ifs := c.r.fieldSplitIFS()
	for _, word := range words {
		if c.r.stop(c.r.ectx) {
			return false
		}
		remaining := int64(MaxExpandedBytesPerCommand) - c.bytes
		estimatedWord, err := c.r.splitBracesBounded(word)
		if err != nil {
			c.r.expandErr(err)
			return false
		}
		if err := c.r.checkWordExpansionSize(&estimatedWord, remaining,
			fmt.Sprintf("expansion exceeds maximum command size (%d bytes)", MaxExpandedBytesPerCommand)); err != nil {
			c.r.expandErr(err)
			return false
		}
		c.splitSubsts = c.splitSubsts[:0]
		c.wordSources = c.r.wordFieldSources(estimatedWord.Parts, ifs, &c.splitSubsts)
		c.substSources = 0
		if c.wordSources > c.maxFields-len(c.fields) {
			c.r.expandErr(c.fieldLimitError())
			return false
		}

		for field, err := range c.fieldsSeq(word, &estimatedWord, ifs) {
			if err != nil {
				if strings.HasPrefix(err.Error(), expansionLimitErrorPrefix) {
					err = &expansionLimitError{message: err.Error()}
				}
				c.r.expandErr(err)
				return false
			}
			if c.r.stop(c.r.ectx) {
				return false
			}
			// A yield means the current brace alternative has been fully
			// expanded; later alternatives run their substitutions afresh.
			c.substSources = 0
			if len(c.fields) >= c.maxFields {
				c.r.expandErr(c.fieldLimitError())
				return false
			}
			fieldBytes := int64(len(field))
			if fieldBytes > int64(MaxExpandedBytesPerCommand)-c.bytes {
				c.r.expandErr(&expansionLimitError{message: fmt.Sprintf(
					"expansion exceeds maximum command size (%d bytes)", MaxExpandedBytesPerCommand)})
				return false
			}
			if err := c.r.chargeExpansionBytes(fieldBytes); err != nil {
				c.r.expandErr(err)
				return false
			}
			c.bytes += fieldBytes
			c.fields = append(c.fields, field)
		}
	}
	return true
}

// maxBraceSplitWork bounds the parts syntax.SplitBraces copies for one word.
const maxBraceSplitWork = 1 << 20

// maxBraceAlternativeParts bounds the parts expand.BracesSeq holds at once
// while building one alternative: each brace level on the alternative's path
// keeps its own copy of the remaining parts until the alternative is yielded.
const maxBraceAlternativeParts = 1 << 20

// maxBraceExpansionWork bounds the parts copied and the value bytes scanned
// while expanding the braces of one word across all of its alternatives. The
// expander takes no context and an alternative that expands to no field never
// reaches a cancellation check, so the bound must cover the whole word, not
// one field.
const maxBraceExpansionWork = 1 << 25

// maxBraceAlternatives is the number of alternatives expand.BracesSeq builds
// before it fails the word.
const maxBraceAlternatives = 16<<10 + 1

func braceWorkLimitError() error {
	return &expansionLimitError{message: "brace expansion exceeds maximum word complexity"}
}

// splitBracesBounded returns a copy of word with its braces split, or an
// error if splitting or expanding them would exceed maxBraceSplitWork,
// maxBraceAlternativeParts or maxBraceExpansionWork. Check never reaches expand.FieldsSeq with an
// unquoted "{", so only Run needs it.
func (r *Runner) splitBracesBounded(word *syntax.Word) (syntax.Word, error) {
	if braceSplitWorkExceeds(word.Parts) {
		return syntax.Word{}, braceWorkLimitError()
	}
	split := *word
	if !syntax.SplitBraces(&split) {
		return split, nil
	}
	// An unsupported part fails checkWordExpansionSize right after this.
	size, err := r.wordPartsExpansionSize(split.Parts)
	if err == nil && braceExpansionWorkExceeds(split.Parts, size.known) {
		return syntax.Word{}, braceWorkLimitError()
	}
	return split, nil
}

// braceSplitWorkExceeds reports whether syntax.SplitBraces could exceed
// maxBraceSplitWork on parts. SplitBraces copies each part once per
// enclosing open brace beyond the first, so the bound is the maximum "{"
// nesting depth, tracked the way SplitBraces tracks open braces, less one,
// times the word's literal bytes plus its other parts.
func braceSplitWorkExceeds(parts []syntax.WordPart) bool {
	var depth, maxDepth, size int64
	for _, part := range parts {
		lit, ok := part.(*syntax.Lit)
		if !ok {
			size++
			continue
		}
		size += int64(len(lit.Value))
		for i := 0; i < len(lit.Value); i++ {
			switch lit.Value[i] {
			case '\\':
				i++
			case '{':
				depth++
				maxDepth = max(maxDepth, depth)
			case '}':
				depth = max(depth-1, 0)
			}
		}
	}
	return (maxDepth-1)*size > maxBraceSplitWork
}

// braceExpansionWorkExceeds reports whether expanding brace-split parts could
// exceed maxBraceAlternativeParts or maxBraceExpansionWork. For each alternative it builds,
// expand.BracesSeq copies the alternative's parts once per brace expression on
// its path, and the expander then scans up to alternativeBytes of literal and
// variable text, even when none of it becomes a field.
func braceExpansionWorkExceeds(parts []syntax.WordPart, alternativeBytes int64) bool {
	braces, length := braceAlternativeShape(parts)
	if braces*length > maxBraceAlternativeParts {
		return true
	}
	return (braces*length+alternativeBytes)*braceAlternatives(parts) > maxBraceExpansionWork
}

// braceAlternativeShape returns upper bounds on the brace expressions on any
// one alternative's path and on that alternative's parts, counting an
// unexpanded brace expression as at least one part. braceSplitWorkExceeds,
// checked first, bounds the recursion depth.
func braceAlternativeShape(parts []syntax.WordPart) (braces, length int64) {
	for _, part := range parts {
		br, ok := part.(*syntax.BraceExp)
		if !ok {
			length++
			continue
		}
		var elemBraces, elemLength int64
		for _, elem := range br.Elems {
			b, l := braceAlternativeShape(elem.Parts)
			elemBraces, elemLength = max(elemBraces, b), max(elemLength, l)
		}
		braces += 1 + elemBraces
		length += max(elemLength, 1)
	}
	return braces, length
}

// braceAlternatives returns the number of words expand.BracesSeq builds from
// brace-split parts, saturating at maxBraceAlternatives.
func braceAlternatives(parts []syntax.WordPart) int64 {
	n := int64(1)
	for _, part := range parts {
		br, ok := part.(*syntax.BraceExp)
		if !ok {
			continue
		}
		var m int64
		if br.Sequence {
			m = braceSequenceLength(br)
		} else {
			for _, elem := range br.Elems {
				m = min(m+braceAlternatives(elem.Parts), maxBraceAlternatives)
			}
		}
		n = min(n*m, maxBraceAlternatives)
	}
	return n
}

// braceSequenceLength returns the number of elements expand.BracesSeq steps
// through for a sequence, or maxBraceAlternatives for any range it could step
// past the int64 bounds on, where its unchecked addition wraps.
func braceSequenceLength(br *syntax.BraceExp) int64 {
	const bound = 1 << 32
	fromLit, toLit := br.Elems[0].Lit(), br.Elems[1].Lit()
	from, err1 := strconv.ParseInt(fromLit, 10, 64)
	to, err2 := strconv.ParseInt(toLit, 10, 64)
	if err1 != nil || err2 != nil {
		from, to = int64(fromLit[0]), int64(toLit[0])
	}
	step := int64(1)
	if len(br.Elems) > 2 {
		n, _ := strconv.ParseInt(br.Elems[2].Lit(), 10, 64)
		if n != 0 {
			step = n
		}
	}
	if from < -bound || from > bound || to < -bound || to > bound || step < -bound || step > bound {
		return maxBraceAlternatives
	}
	if step < 0 {
		step = -step
	}
	return min((max(from, to)-min(from, to))/step+1, maxBraceAlternatives)
}

// fieldSplitIFS returns the IFS value the expander splits with, mirroring
// mvdan.cc/sh/v3/expand's default when IFS is unset.
func (r *Runner) fieldSplitIFS() string {
	if vr := r.lookupVar("IFS"); vr.IsSet() {
		return vr.String()
	}
	return " \t\n"
}

// wordFieldSources returns an upper bound on the number of fields one brace
// alternative of a word with these parts can produce, not counting the output
// of unquoted command substitutions, which are appended to splitSubsts.
//
// Every field emitted either opens from a literal/quoted/non-IFS part or is an
// empty field emitted by a non-whitespace IFS delimiter in splitFresh state.
// Counting those events therefore bounds the field count without expanding the
// word. The one field an all-empty word can still produce requires a quoted
// part, which opens a field.
func (r *Runner) wordFieldSources(parts []syntax.WordPart, ifs string, splitSubsts *[]splitSubst) int {
	sources, _ := r.partsFieldSources(parts, ifs, splitFresh, false, splitSubsts)
	return sources
}

// partsFieldSources counts the field sources of parts starting from state and
// returns the resulting splitState. When the state is unknown it returns
// splitFresh, which can only overcount the sources that follow.
func (r *Runner) partsFieldSources(parts []syntax.WordPart, ifs string, state splitState, inBrace bool, splitSubsts *[]splitSubst) (int, splitState) {
	sources := 0
	// afterSubst is the index of the substitution the previous part was, or
	// -1 when the previous part was something else.
	afterSubst := -1
	for _, part := range parts {
		var deferKind deferNext
		switch part := part.(type) {
		case *syntax.ParamExp:
			if part.Param != nil {
				value := r.lookupVar(part.Param.Value).String()
				if value == "" {
					continue
				}
				var n int
				n, state, deferKind = splitFieldSources(value, ifs, state)
				sources += n
			}
		case *syntax.CmdSubst:
			*splitSubsts = append(*splitSubsts, splitSubst{
				cs: part, inBrace: inBrace, stateBefore: state, prev: afterSubst,
			})
			afterSubst = len(*splitSubsts) - 1
			state = splitFresh
			continue
		case *syntax.BraceExp:
			// FieldsSeq expands each alternative as a separate word, so only
			// the largest alternative is built at once.
			largest := 0
			outState := state
			for i, elem := range part.Elems {
				n, elemState := r.partsFieldSources(elem.Parts, ifs, state, true, splitSubsts)
				largest = max(largest, n)
				if i == 0 {
					outState = elemState
				} else if outState != elemState {
					outState = splitFresh
				}
			}
			sources += largest
			state = outState
		default:
			if state != splitOpen {
				sources++
				deferKind = deferIfNotOpen
			}
			state = splitOpen
		}
		if afterSubst >= 0 && !inBrace && deferKind != deferNone {
			(*splitSubsts)[afterSubst].deferredNext = deferKind
			sources--
		}
		afterSubst = -1
	}
	return sources, state
}

// splitFieldSources counts the fields started or empty-emitted while splitting
// s with ifs from state, returning the resulting state and how the first source
// of s depends on an unknown preceding state (when called from splitFresh).
func splitFieldSources(s, ifs string, state splitState) (sources int, next splitState, deferKind deferNext) {
	if s == "" {
		return 0, state, deferNone
	}
	if ifs == "" {
		if state != splitOpen {
			sources = 1
		}
		return sources, splitOpen, deferIfNotOpen
	}
	sawLeadingWS := false
	firstResolved := false
	for _, c := range s {
		if !strings.ContainsRune(ifs, c) {
			if !firstResolved {
				firstResolved = true
				if !sawLeadingWS {
					deferKind = deferIfNotOpen
				}
			}
			if state != splitOpen {
				sources++
				state = splitOpen
			}
			continue
		}
		if strings.ContainsRune(ifsWhitespace, c) {
			if !firstResolved {
				sawLeadingWS = true
			}
			if state == splitOpen {
				state = splitAfterWS
			}
			continue
		}
		if !firstResolved {
			firstResolved = true
			deferKind = deferIfFresh
		}
		if state == splitFresh {
			sources++
		}
		state = splitFresh
	}
	return sources, state, deferKind
}

// chargeSplitSubstOutput charges the output of an unquoted command
// substitution against the field budget of the word being expanded, before
// the expander splits it into fields.
func (r *Runner) chargeSplitSubstOutput(cs *syntax.CmdSubst, out []byte) error {
	c := r.activeFields
	if c == nil {
		return nil
	}
	idx := -1
	for i := range c.splitSubsts {
		if c.splitSubsts[i].cs == cs {
			idx = i
		}
	}
	if idx < 0 {
		return nil
	}
	c.substSources += c.substFieldSources(idx, normalizeSubstOutput(out), r.fieldSplitIFS())
	if c.wordSources+c.substSources > c.maxFields-len(c.fields) {
		return c.fieldLimitError()
	}
	return nil
}

// normalizeSubstOutput returns the text the expander splits for a command
// substitution's output, mirroring mvdan.cc/sh/v3/expand: NUL bytes are
// removed and trailing newlines trimmed. Removing a NUL can join the bytes of
// a multi-byte IFS character, so counting the raw output could undercount.
func normalizeSubstOutput(out []byte) string {
	end := len(out)
	for end > 0 && (out[end-1] == '\n' || out[end-1] == 0) {
		end--
	}
	var sb strings.Builder
	sb.Grow(end)
	for _, b := range out[:end] {
		if b != 0 {
			sb.WriteByte(b)
		}
	}
	return sb.String()
}

// substFieldSources counts the field sources the idx-th substitution's
// normalized output adds, with the field continuation the expander applies
// across adjacent parts: a first run continues a field left open before it,
// and a deferred next part is charged according to the state the output leaves.
func (c *fieldCollector) substFieldSources(idx int, out, ifs string) int {
	s := &c.splitSubsts[idx]
	if s.inBrace {
		n, _, _ := splitFieldSources(out, ifs, splitFresh)
		return n
	}
	before := s.stateBefore
	if s.prev >= 0 && c.splitSubsts[s.prev].ran {
		before = c.splitSubsts[s.prev].stateAfter
	}
	n, after, _ := splitFieldSources(out, ifs, before)
	s.ran, s.stateAfter = true, after
	if (s.deferredNext == deferIfNotOpen && after != splitOpen) ||
		(s.deferredNext == deferIfFresh && after == splitFresh) {
		n++
	}
	return n
}

func (r *Runner) fields(words ...*syntax.Word) []string {
	collector := r.newFieldCollector(MaxExpandedArgumentsPerCommand)
	collector.add(words...)
	return collector.fields
}

func (r *Runner) assignmentLiteral(name string, word *syntax.Word) string {
	return r.literalBounded(word, MaxVarBytes,
		fmt.Sprintf("%s: value too large (limit %d bytes)", name, MaxVarBytes))
}

func (r *Runner) literalBounded(word *syntax.Word, limit int64, message string) string {
	if err := r.checkWordExpansionSize(word, limit, message); err != nil {
		r.expandErr(err)
		return ""
	}
	str, err := expand.Literal(r.ecfg, word)
	if err == nil && int64(len(str)) > limit {
		err = &expansionLimitError{message: message}
	}
	if err == nil {
		err = r.chargeExpansionBytes(int64(len(str)))
	}
	r.expandErr(err)
	if err != nil {
		return ""
	}
	return str
}

func (r *Runner) document(word *syntax.Word) (string, error) {
	message := fmt.Sprintf("heredoc: content exceeds maximum size (%d bytes)", MaxHeredocBytes)
	if err := r.checkWordExpansionSize(word, MaxHeredocBytes, message); err != nil {
		return "", err
	}
	str, err := expand.Document(r.ecfg, word)
	if err == nil && len(str) > MaxHeredocBytes {
		err = &expansionLimitError{message: message}
	}
	if err != nil {
		return "", err
	}
	return str, nil
}

func (r *Runner) chargeExpansionBytes(n int64) error {
	if n <= 0 || r.expansionByteCount == nil {
		return nil
	}
	total := r.expansionByteCount.Add(n)
	if total > MaxExpandedBytesPerRun {
		return &expansionLimitError{message: fmt.Sprintf(
			"expansion exceeds maximum cumulative size (%d bytes)", MaxExpandedBytesPerRun)}
	}
	return nil
}

func (r *Runner) checkWordExpansionSize(word *syntax.Word, limit int64, message string) error {
	if word == nil {
		return nil
	}
	size, err := r.wordPartsExpansionSize(word.Parts)
	if err != nil {
		return err
	}
	if size.known > limit {
		return &expansionLimitError{message: message}
	}
	if size.maximum > MaxExpandedBytesPerCommand {
		return &expansionLimitError{message: fmt.Sprintf(
			"expansion exceeds maximum intermediate size (%d bytes)", MaxExpandedBytesPerCommand)}
	}
	return nil
}

type wordExpansionSize struct {
	// known is the exact upper bound of parts whose values are already
	// available. maximum also reserves the output cap of command
	// substitutions, whose actual size is unknowable until they run.
	known   int64
	maximum int64
}

func addExpansionSize(a, b int64) int64 {
	const saturated = int64(MaxExpandedBytesPerCommand) + 1
	if a >= saturated || b >= saturated || b > saturated-a {
		return saturated
	}
	return a + b
}

func (r *Runner) wordPartsExpansionSize(parts []syntax.WordPart) (wordExpansionSize, error) {
	var total wordExpansionSize
	for _, part := range parts {
		var size wordExpansionSize
		switch part := part.(type) {
		case *syntax.Lit:
			size.known = int64(len(part.Value))
			size.maximum = size.known
		case *syntax.SglQuoted:
			// ANSI-C quoting can only shrink the source representation: escape
			// sequences are decoded and embedded NUL terminates the value.
			size.known = int64(len(part.Value))
			size.maximum = size.known
		case *syntax.DblQuoted:
			var err error
			size, err = r.wordPartsExpansionSize(part.Parts)
			if err != nil {
				return wordExpansionSize{}, err
			}
		case *syntax.ParamExp:
			if part.Param == nil {
				return wordExpansionSize{}, errors.New("unsupported parameter expansion")
			}
			size.known = int64(len(r.lookupVar(part.Param.Value).String()))
			size.maximum = size.known
		case *syntax.CmdSubst:
			// The command has not run yet, so its minimum is unknown while its
			// maximum is the existing hard output cap. This lets ordinary forms
			// such as prefix$(cmd) proceed while still bounding the intermediate
			// string before the exact post-expansion check.
			size.maximum = maxCmdSubstOutput
		case *syntax.BraceExp:
			// A brace expansion emits one alternative at a time. Bound the
			// largest possible alternative; FieldsSeq separately caps how many
			// alternatives may be emitted.
			for _, elem := range part.Elems {
				elemSize, err := r.wordPartsExpansionSize(elem.Parts)
				if err != nil {
					return wordExpansionSize{}, err
				}
				if elemSize.known > size.known {
					size.known = elemSize.known
				}
				if elemSize.maximum > size.maximum {
					size.maximum = elemSize.maximum
				}
			}
		default:
			// validateNode rejects every other WordPart. Fail closed for direct
			// internal callers and any AST variants added upstream.
			return wordExpansionSize{}, fmt.Errorf("unsupported expansion part %T", part)
		}
		total.known = addExpansionSize(total.known, size.known)
		total.maximum = addExpansionSize(total.maximum, size.maximum)
	}
	return total, nil
}

// expandEnv exposes [Runner]'s variables to the expand package.
type expandEnv struct {
	r *Runner
}

var _ expand.WriteEnviron = expandEnv{}

func (e expandEnv) Get(name string) expand.Variable {
	return e.r.lookupVar(name)
}

func (e expandEnv) Set(name string, vr expand.Variable) error {
	if err := e.r.setVarErr(name, vr); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func (e expandEnv) Each(fn func(name string, vr expand.Variable) bool) {
	e.r.writeEnv.Each(fn)
}
