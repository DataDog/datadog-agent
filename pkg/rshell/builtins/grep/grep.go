// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package grep implements the grep builtin command.
//
// grep — print lines that match patterns
//
// Usage: grep [OPTION]... PATTERN [FILE]...
//
//	grep [OPTION]... -e PATTERN [-e PATTERN]... [FILE]...
//
// Search for PATTERN in each FILE. When FILE is -, read standard input.
// With no FILE, read standard input.
//
// Accepted flags:
//
//	-E, --extended-regexp
//	    Interpret PATTERN as an extended regular expression (ERE).
//
//	-F, --fixed-strings
//	    Interpret PATTERN as a list of fixed strings (not regexps),
//	    separated by newlines, any of which is to be matched.
//
//	-G, --basic-regexp
//	    Interpret PATTERN as a basic regular expression (BRE). This is
//	    the default.
//
//	-i, --ignore-case
//	    Ignore case distinctions in patterns and input data.
//
//	-v, --invert-match
//	    Invert the sense of matching, to select non-matching lines.
//
//	-c, --count
//	    Suppress normal output; instead print a count of matching lines
//	    for each input file.
//
//	-l, --files-with-matches
//	    Suppress normal output; instead print the name of each input
//	    file from which output would normally have been printed.
//
//	-L, --files-without-match
//	    Suppress normal output; instead print the name of each input
//	    file from which no output would normally have been printed.
//
//	-n, --line-number
//	    Prefix each line of output with the 1-based line number within
//	    its input file.
//
//	-H, --with-filename
//	    Print the file name for each match. This is the default when
//	    there is more than one file to search.
//
//	-h, --no-filename
//	    Suppress the prefixing of file names on output.
//
//	-o, --only-matching
//	    Print only the matched (non-empty) parts of a matching line,
//	    with each such part on a separate output line.
//
//	-q, --quiet, --silent
//	    Quiet. Do not write anything to standard output. Exit with zero
//	    status if any match is found, even if an error was detected.
//
//	-s, --no-messages
//	    Suppress error messages about nonexistent or unreadable files.
//
//	-x, --line-regexp
//	    Select only those matches that exactly match the whole line.
//
//	-w, --word-regexp
//	    Select only those lines containing matches that form whole
//	    words.
//
//	-e PATTERN, --regexp=PATTERN
//	    Use PATTERN as the pattern. If this option is used multiple
//	    times, search for all patterns given.
//
//	-a, --text
//	    Process a binary file as if it were text; all lines (including
//	    those containing NUL bytes) are treated as text and may match.
//
//	-m NUM, --max-count=NUM
//	    Stop reading a file after NUM matching lines.
//
//	-A NUM, --after-context=NUM
//	    Print NUM lines of trailing context after matching lines.
//
//	-B NUM, --before-context=NUM
//	    Print NUM lines of leading context before matching lines.
//
//	-C NUM, --context=NUM
//	    Print NUM lines of output context. Equivalent to -A NUM -B NUM.
//
// Exit codes:
//
//	0  At least one match was found.
//	1  No matches were found.
//	2  An error occurred.
//
// Memory safety:
//
//	All processing is streaming: input is read line-by-line with a per-line
//	cap of MaxLineBytes (1 MiB). Lines exceeding this cap cause an error
//	rather than an unbounded allocation. All read loops check ctx.Err() at
//	each iteration to honour the shell's execution timeout and support
//	graceful cancellation. Go's regexp package uses the RE2 engine which
//	guarantees linear-time matching, preventing ReDoS attacks.
package grep

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
)

// Cmd is the grep builtin command descriptor.
var Cmd = builtins.Command{
	Name:        "grep",
	Description: "print lines that match patterns",
	MakeFlags:   registerFlags,
}

// MaxLineBytes is the per-line buffer cap for the line scanner. Lines
// longer than this are reported as an error instead of being buffered.
const MaxLineBytes = 1 << 20 // 1 MiB

// MaxContextLines caps -A/-B/-C to prevent excessive memory use.
const MaxContextLines = 1_000 // 1k lines

// MaxContextBytes is the aggregate byte cap applied per match group to both
// the before-context sliding window and the after-context output stream.
// A single match group may emit at most this many bytes of context lines
// (before and after counted separately). The global executor output limit
// acts as the ceiling across all groups combined.
const MaxContextBytes = 512 * 1024 // 512 KiB

const scanBufInit = 4096 // initial scanner buffer

// containsNUL reports whether p contains a NUL byte, which is the
// heuristic GNU grep uses to detect binary files.
func containsNUL(p []byte) bool {
	return bytes.IndexByte(p, 0) >= 0
}

// Exit code constants matching POSIX grep convention.
const (
	exitMatch   = 0
	exitNoMatch = 1
	exitError   = 2
)

func registerFlags(fs *builtins.FlagSet) builtins.HandlerFunc {
	// Binary mode flag.
	textMode := fs.BoolP("text", "a", false, "process binary file as if it were text")

	// Pattern mode flags.
	extendedRegexp := fs.BoolP("extended-regexp", "E", false, "use extended regular expressions")
	fixedStrings := fs.BoolP("fixed-strings", "F", false, "interpret pattern as fixed strings")
	basicRegexp := fs.BoolP("basic-regexp", "G", false, "use basic regular expressions (default)")

	// Matching flags.
	ignoreCase := fs.BoolP("ignore-case", "i", false, "ignore case distinctions")
	invertMatch := fs.BoolP("invert-match", "v", false, "select non-matching lines")
	wordRegexp := fs.BoolP("word-regexp", "w", false, "match only whole words")
	lineRegexp := fs.BoolP("line-regexp", "x", false, "match only whole lines")

	// Output flags.
	count := fs.BoolP("count", "c", false, "print only a count of matching lines per file")
	var outputSeq int
	filesWithMatches := newOrderedBoolFlag(&outputSeq)
	filesWithoutMatch := newOrderedBoolFlag(&outputSeq)
	fs.VarP(filesWithMatches, "files-with-matches", "l", "print only names of files with matches")
	fs.VarP(filesWithoutMatch, "files-without-match", "L", "print only names of files without matches")
	fs.Lookup("files-with-matches").NoOptDefVal = "true"
	fs.Lookup("files-without-match").NoOptDefVal = "true"
	lineNumber := fs.BoolP("line-number", "n", false, "prefix output with line numbers")
	var filenameSeq int
	withFilename := newOrderedBoolFlag(&filenameSeq)
	noFilename := newOrderedBoolFlag(&filenameSeq)
	fs.VarP(withFilename, "with-filename", "H", "always print filename prefix")
	fs.VarP(noFilename, "no-filename", "h", "suppress filename prefix")
	fs.Lookup("with-filename").NoOptDefVal = "true"
	fs.Lookup("no-filename").NoOptDefVal = "true"
	onlyMatching := fs.BoolP("only-matching", "o", false, "print only the matched parts")
	quiet := fs.BoolP("quiet", "q", false, "suppress all output")
	_ = fs.Bool("silent", false, "alias for --quiet")
	noMessages := fs.BoolP("no-messages", "s", false, "suppress error messages")
	maxCount := fs.IntP("max-count", "m", -1, "stop after NUM matches per file")

	// Context flags.
	afterContext := fs.IntP("after-context", "A", 0, "print NUM lines after each match")
	beforeContext := fs.IntP("before-context", "B", 0, "print NUM lines before each match")
	contextLines := fs.IntP("context", "C", -1, "print NUM lines of context around each match")

	// Pattern flags (multiple -e allowed).
	var patterns patternSlice
	fs.VarP(&patterns, "regexp", "e", "use PATTERN as the pattern")

	// Help flag (long-only; -h is taken by --no-filename).
	help := fs.Bool("help", false, "print usage and exit")

	return func(ctx context.Context, callCtx *builtins.CallContext, args []string) builtins.Result {
		if *help {
			callCtx.Out("Usage: grep [OPTION]... PATTERN [FILE]...\n")
			callCtx.Out("Search for PATTERN in each FILE.\n")
			callCtx.Out("When FILE is -, read standard input. With no FILE, read standard input.\n\n")
			fs.SetOutput(callCtx.Stdout)
			fs.PrintDefaults()
			return builtins.Result{}
		}

		// --silent is an alias for --quiet.
		if fs.Changed("silent") {
			*quiet = true
		}

		// Determine context sizes: -C sets both if -A/-B not explicitly set.
		after := *afterContext
		before := *beforeContext
		if *contextLines >= 0 {
			if !fs.Changed("after-context") {
				after = *contextLines
			}
			if !fs.Changed("before-context") {
				before = *contextLines
			}
		}
		// Clamp context values.
		if after < 0 {
			after = 0
		}
		if before < 0 {
			before = 0
		}
		if after > MaxContextLines {
			after = MaxContextLines
		}
		if before > MaxContextLines {
			before = MaxContextLines
		}

		// Collect patterns: from -e flags and/or first positional argument.
		// Each pattern may contain newline-separated sub-patterns (GNU grep behavior).
		var allPatterns []string
		for _, p := range []string(patterns) {
			allPatterns = append(allPatterns, strings.Split(p, "\n")...)
		}
		if len(allPatterns) == 0 {
			if len(args) == 0 {
				callCtx.Errf("grep: no pattern specified\n")
				return builtins.Result{Code: exitError}
			}
			allPatterns = append(allPatterns, strings.Split(args[0], "\n")...)
			args = args[1:]
		}

		// Determine regex mode. GNU grep rejects conflicting matchers.
		matcherCount := 0
		if *extendedRegexp {
			matcherCount++
		}
		if *fixedStrings {
			matcherCount++
		}
		if *basicRegexp {
			matcherCount++
		}
		if matcherCount > 1 {
			callCtx.Errf("grep: conflicting matchers specified\n")
			return builtins.Result{Code: exitError}
		}

		mode := modeBRE
		if *extendedRegexp {
			mode = modeERE
		}
		if *fixedStrings {
			mode = modeFixed
		}

		// Compile pattern(s).
		re, wm, err := compilePatterns(allPatterns, mode, *ignoreCase, *wordRegexp, *lineRegexp, *onlyMatching)
		if err != nil {
			callCtx.Errf("grep: %s\n", err.Error())
			return builtins.Result{Code: exitError}
		}

		files := args
		if len(files) == 0 {
			files = []string{"-"}
		}

		// Determine filename printing behavior: last of -h/-H wins.
		showFilename := len(files) > 1
		if withFilename.pos > 0 || noFilename.pos > 0 {
			showFilename = withFilename.pos > noFilename.pos
		}

		contextFlagUsed := fs.Changed("after-context") || fs.Changed("before-context") || fs.Changed("context")

		// GNU grep: -o suppresses context output.
		if *onlyMatching {
			after = 0
			before = 0
			contextFlagUsed = false
		}

		resolvedFilesWithMatches := filesWithMatches.pos > filesWithoutMatch.pos
		resolvedFilesWithoutMatch := filesWithoutMatch.pos > filesWithMatches.pos
		resolvedCount := *count && !resolvedFilesWithMatches && !resolvedFilesWithoutMatch

		opts := &grepOpts{
			re:                re,
			wordMatcher:       wm,
			invertMatch:       *invertMatch,
			count:             resolvedCount,
			filesWithMatches:  resolvedFilesWithMatches,
			filesWithoutMatch: resolvedFilesWithoutMatch,
			lineNumber:        *lineNumber,
			showFilename:      showFilename,
			onlyMatching:      *onlyMatching,
			quiet:             *quiet,
			noMessages:        *noMessages,
			maxCount:          *maxCount,
			afterContext:      after,
			beforeContext:     before,
			contextRequested:  contextFlagUsed,
			textMode:          *textMode,
		}

		anyMatch := false
		anyError := false

		for _, file := range files {
			if ctx.Err() != nil {
				break
			}
			matched, err := grepFile(ctx, callCtx, file, opts)
			if err != nil {
				if !opts.noMessages {
					name := file
					if file == "-" {
						name = "(standard input)"
					}
					callCtx.Errf("grep: %s: %s\n", name, callCtx.PortableErr(err))
				}
				anyError = true
				continue
			}
			if matched {
				anyMatch = true
				if opts.quiet {
					return builtins.Result{Code: exitMatch}
				}
			}
		}

		// GNU grep: error takes precedence over match (exit 2 > exit 0).
		if anyError {
			return builtins.Result{Code: exitError}
		}
		if anyMatch {
			return builtins.Result{Code: exitMatch}
		}
		return builtins.Result{Code: exitNoMatch}
	}
}

type regexMode int

const (
	modeBRE regexMode = iota
	modeERE
	modeFixed
)

type grepOpts struct {
	re                *regexp.Regexp
	wordMatcher       *wordMatcher
	invertMatch       bool
	count             bool
	filesWithMatches  bool
	filesWithoutMatch bool
	lineNumber        bool
	showFilename      bool
	onlyMatching      bool
	quiet             bool
	noMessages        bool
	maxCount          int
	afterContext      int
	beforeContext     int
	contextRequested  bool // true when any -A/-B/-C flag was used (even with 0)
	textMode          bool // -a/--text: treat binary files as text
}

type orderedBoolFlag struct {
	seq *int
	pos int
}

func newOrderedBoolFlag(seq *int) *orderedBoolFlag {
	return &orderedBoolFlag{seq: seq}
}

func (f *orderedBoolFlag) String() string {
	if f.pos > 0 {
		return "true"
	}
	return "false"
}

func (f *orderedBoolFlag) Set(s string) error {
	b, err := strconv.ParseBool(s)
	if err != nil {
		return err
	}
	if !b {
		f.pos = 0
		return nil
	}
	*f.seq = *f.seq + 1
	f.pos = *f.seq
	return nil
}

func (f *orderedBoolFlag) Type() string { return "bool" }

func (f *orderedBoolFlag) IsBoolFlag() bool { return true }

// patternSlice collects multiple -e PATTERN values.
type patternSlice []string

func (p *patternSlice) String() string { return strings.Join(*p, "\n") }
func (p *patternSlice) Set(val string) error {
	*p = append(*p, val)
	return nil
}
func (p *patternSlice) Type() string { return "string" }

// nonWordChar matches a single rune that is not a word-constituent character
// (Unicode letter, decimal digit, or underscore), matching GNU grep -w in UTF-8 locales.
const nonWordChar = `[^\p{L}\p{Nd}_]`

// maxWordAlts caps top-level alternation splitting in wordMatcher so large
// multi-pattern invocations keep using a single combined regexp.
const maxWordAlts = 16

// wordMatcher finds non-overlapping leftmost-longest whole-word matches for -w -o.
// startRe and contRes use Longest() to prefer longer alternatives at the same
// start position; startEndRe/contEndRe break the end-of-line tie where a shorter
// match plus a trailing non-word rune has the same overall byte length as a
// longer match ending at $.
// Top-level alternatives are compiled into separate contRes so findAll can cache
// each alternative's next match and skip dead or distant alternatives (e.g. a.*X
// in a|a.*X) instead of rescanning the tail on every match.
type wordMatcher struct {
	startRe    *regexp.Regexp
	startEndRe *regexp.Regexp
	contRes    []*regexp.Regexp
	contEndRe  *regexp.Regexp
}

func compileWordMatcher(combined string, ignoreCase bool) (*wordMatcher, error) {
	prefix := ""
	if ignoreCase {
		prefix = "(?i)"
	}
	compile := func(expr string, longest bool) (*regexp.Regexp, error) {
		re, err := regexp.Compile(prefix + expr)
		if err != nil {
			return nil, errors.New("invalid regular expression: " + err.Error())
		}
		if longest {
			re.Longest()
		}
		return re, nil
	}
	startRe, err := compile(`^(`+combined+`)(?:$|`+nonWordChar+`)`, true)
	if err != nil {
		return nil, err
	}
	startEndRe, err := compile(`^(?:`+combined+`)$`, false)
	if err != nil {
		return nil, err
	}
	contEndRe, err := compile(`^(?:`+nonWordChar+`)(?:`+combined+`)$`, false)
	if err != nil {
		return nil, err
	}

	var contRes []*regexp.Regexp
	alts := splitTopLevelAlts(combined)
	if len(alts) > 1 && len(alts) <= maxWordAlts {
		contRes = make([]*regexp.Regexp, 0, len(alts))
		for _, alt := range alts {
			re, err := compile(`(?:`+nonWordChar+`)(`+alt+`)(?:$|`+nonWordChar+`)`, true)
			if err != nil {
				contRes = nil
				break
			}
			contRes = append(contRes, re)
		}
	}
	if len(contRes) == 0 {
		contRe, err := compile(`(?:`+nonWordChar+`)(`+combined+`)(?:$|`+nonWordChar+`)`, true)
		if err != nil {
			return nil, err
		}
		contRes = []*regexp.Regexp{contRe}
	}

	return &wordMatcher{
		startRe:    startRe,
		startEndRe: startEndRe,
		contRes:    contRes,
		contEndRe:  contEndRe,
	}, nil
}

// skipQuote returns the index after the matching \E for a \Q at expr[i:i+2],
// or -1 if unclosed.
func skipQuote(expr string, i int) int {
	for j := i + 2; j+1 < len(expr); j++ {
		if expr[j] == '\\' && expr[j+1] == 'E' {
			return j + 2
		}
	}
	return -1
}

// skipCharClass returns the index after the closing ']' for a '[' at expr[i].
func skipCharClass(expr string, i int) int {
	i++ // skip '['
	if i < len(expr) && expr[i] == '^' {
		i++
	}
	if i < len(expr) && expr[i] == ']' {
		i++ // leading ']' is literal in RE2
	}
	for i < len(expr) {
		switch expr[i] {
		case '\\':
			i += 2
		case '[':
			if i+1 < len(expr) && expr[i+1] == ':' {
				j := i + 2
				if j < len(expr) && expr[j] == '^' {
					j++
				}
				for j < len(expr) && ((expr[j] >= 'a' && expr[j] <= 'z') || (expr[j] >= 'A' && expr[j] <= 'Z')) {
					j++
				}
				if j+1 < len(expr) && expr[j] == ':' && expr[j+1] == ']' {
					i = j + 2
					continue
				}
			}
			i++
		case ']':
			return i + 1
		default:
			i++
		}
	}
	return len(expr)
}

// matchingCloseParen returns the index of the ')' matching '(' at openIdx, or -1.
func matchingCloseParen(expr string, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(expr); {
		switch expr[i] {
		case '\\':
			if i+1 < len(expr) && expr[i+1] == 'Q' {
				next := skipQuote(expr, i)
				if next < 0 {
					return -1
				}
				i = next
			} else {
				i += 2
			}
		case '[':
			i = skipCharClass(expr, i)
		case '(':
			depth++
			i++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
			i++
		default:
			i++
		}
	}
	return -1
}

// unwrapOuterGroup strips redundant outermost (...) or (?:...) groups enclosing
// the entire expression with no flags or trailing quantifier.
func unwrapOuterGroup(expr string) string {
	for len(expr) >= 2 && expr[0] == '(' && expr[len(expr)-1] == ')' {
		bodyStart := 1
		if expr[1] == '?' {
			if len(expr) < 4 || expr[2] != ':' {
				break
			}
			bodyStart = 3
		}
		if matchingCloseParen(expr, 0) != len(expr)-1 {
			break
		}
		expr = expr[bodyStart : len(expr)-1]
	}
	return expr
}

// splitTopLevelAlts splits expr on top-level '|' outside groups, character
// classes, and \Q...\E quotes. Bails out on depth-0 standalone flag directives
// like (?i) whose scope spans subsequent alternatives.
func splitTopLevelAlts(expr string) []string {
	expr = unwrapOuterGroup(expr)
	var alts []string
	start := 0
	depth := 0
	for i := 0; i < len(expr); {
		switch expr[i] {
		case '\\':
			if i+1 < len(expr) && expr[i+1] == 'Q' {
				next := skipQuote(expr, i)
				if next < 0 {
					return []string{expr}
				}
				i = next
			} else {
				i += 2
			}
		case '[':
			i = skipCharClass(expr, i)
		case '(':
			if depth == 0 && i+1 < len(expr) && expr[i+1] == '?' {
				j := i + 2
				for j < len(expr) && (expr[j] == '-' || (expr[j] >= 'a' && expr[j] <= 'z') || (expr[j] >= 'A' && expr[j] <= 'Z')) {
					j++
				}
				if j < len(expr) && expr[j] == ')' {
					return []string{expr}
				}
			}
			depth++
			i++
		case ')':
			if depth == 0 {
				return []string{expr}
			}
			depth--
			i++
		case '|':
			if depth == 0 {
				alts = append(alts, expr[start:i])
				start = i + 1
			}
			i++
		default:
			i++
		}
	}
	if depth != 0 || len(alts) == 0 {
		return []string{expr}
	}
	alts = append(alts, expr[start:])
	return alts
}

// compilePatterns builds a single regexp from one or more patterns.
// When wordRegexp && !lineRegexp && onlyMatching, it also returns a wordMatcher
// used to find all non-overlapping leftmost-longest whole-word matches on a line.
func compilePatterns(patterns []string, mode regexMode, ignoreCase, wordRegexp, lineRegexp, onlyMatching bool) (*regexp.Regexp, *wordMatcher, error) {
	var parts []string
	for _, p := range patterns {
		converted, err := convertPattern(p, mode)
		if err != nil {
			return nil, nil, err
		}
		parts = append(parts, converted)
	}

	combined := strings.Join(parts, "|")
	var wm *wordMatcher

	if lineRegexp {
		combined = `^(?:` + combined + `)$`
	} else if wordRegexp {
		// GNU grep -w requires non-word neighbors (or line start/end), not \b transitions.
		if onlyMatching {
			var err error
			wm, err = compileWordMatcher(combined, ignoreCase)
			if err != nil {
				return nil, nil, err
			}
		}
		combined = `(?:^|` + nonWordChar + `)(` + combined + `)(?:$|` + nonWordChar + `)`
	}

	if ignoreCase {
		combined = "(?i)" + combined
	}

	re, err := regexp.Compile(combined)
	if err != nil {
		return nil, nil, errors.New("invalid regular expression: " + err.Error())
	}
	return re, wm, nil
}

// firstRuneLen returns the byte length of the first UTF-8 rune in non-empty b.
func firstRuneLen(b []byte) int {
	n := min(len(b), 4)
	for i := range string(b[:n]) {
		if i > 0 {
			return i
		}
	}
	return n
}

// lastRuneStart returns the byte offset of the last UTF-8 rune in non-empty b.
func lastRuneStart(b []byte) int {
	lim := max(0, len(b)-4)
	last := 0
	for i := range string(b[lim:]) {
		last = i
	}
	return lim + last
}

// findAll returns all non-overlapping leftmost-longest submatch ranges of the
// inner pattern where each match is bounded by start/end of line or a non-word
// rune, without consuming adjacent non-word runes across matches.
func (wm *wordMatcher) findAll(ctx context.Context, line []byte) ([][]int, error) {
	var matches [][]int
	var nextPos, prevStart int

	if loc := wm.startRe.FindSubmatchIndex(line); loc != nil {
		mStart, mEnd := loc[2], loc[3]
		if loc[1] == len(line) && mEnd < len(line) && wm.startEndRe.Match(line) {
			mEnd = len(line)
		}
		matches = append(matches, []int{mStart, mEnd})

		nextPos = mEnd
		if mEnd == mStart {
			if nextPos >= len(line) {
				return matches, nil
			}
			nextPos += firstRuneLen(line[nextPos:])
		}
		if nextPos >= len(line) {
			return matches, nil
		}
		// Any subsequent match starts at >= nextPos (> 0), so it must be
		// preceded by a non-word rune starting at or after prevStart.
		prevStart = lastRuneStart(line[:nextPos])
	}

	type altState struct {
		start int
		end   int
		done  bool
	}
	var stateBuf [maxWordAlts]altState
	states := stateBuf[:len(wm.contRes)]
	for i := range states {
		states[i].start = -1
	}

	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		bestStart, bestEnd := -1, -1
		for i, re := range wm.contRes {
			st := &states[i]
			if st.done {
				continue
			}
			if st.start < nextPos {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				subLoc := re.FindSubmatchIndex(line[prevStart:])
				if subLoc == nil {
					st.done = true
					continue
				}
				mStart, mEnd := prevStart+subLoc[2], prevStart+subLoc[3]
				if prevStart+subLoc[1] == len(line) && mEnd < len(line) && wm.contEndRe.Match(line[prevStart+subLoc[0]:]) {
					mEnd = len(line)
				}
				st.start, st.end = mStart, mEnd
			}
			if bestStart < 0 || st.start < bestStart || (st.start == bestStart && st.end > bestEnd) {
				bestStart, bestEnd = st.start, st.end
			}
		}
		if bestStart < 0 {
			break
		}
		matches = append(matches, []int{bestStart, bestEnd})

		nextPos = bestEnd
		if bestEnd == bestStart {
			if nextPos >= len(line) {
				break
			}
			nextPos += firstRuneLen(line[nextPos:])
		}
		if nextPos >= len(line) {
			break
		}
		prevStart = lastRuneStart(line[:nextPos])
	}
	return matches, nil
}

// convertPattern translates a pattern to Go RE2 syntax based on the mode.
func convertPattern(pattern string, mode regexMode) (string, error) {
	switch mode {
	case modeFixed:
		return regexp.QuoteMeta(pattern), nil
	case modeERE:
		// Go's regexp is already ERE-compatible. Just validate.
		if _, err := regexp.Compile(pattern); err != nil {
			return "", errors.New("invalid regular expression: " + err.Error())
		}
		return pattern, nil
	case modeBRE:
		return breToERE(pattern), nil
	default:
		return pattern, nil
	}
}

// breToERE converts a POSIX Basic Regular Expression to an Extended Regular
// Expression compatible with Go's RE2 engine.
//
// In BRE:
//   - (, ), {, }, +, ? are literal unless backslash-escaped
//   - \(, \), \{, \}, \+, \? are metacharacters
//
// In ERE (and Go regex):
//   - (, ), {, }, +, ? are metacharacters
//   - \(, \), \{, \}, \+, \? are literal
//
// So the conversion swaps the escaping for these characters.
func breToERE(bre string) string {
	var out strings.Builder
	out.Grow(len(bre))
	i := 0
	for i < len(bre) {
		if bre[i] == '\\' && i+1 < len(bre) {
			next := bre[i+1]
			switch next {
			case '(', ')', '{', '}', '+', '?', '|':
				// BRE \X → ERE X (metacharacter)
				out.WriteByte(next)
				i += 2
			default:
				// Pass through other escapes
				out.WriteByte('\\')
				out.WriteByte(next)
				i += 2
			}
		} else {
			ch := bre[i]
			switch ch {
			case '(', ')', '{', '}', '+', '?', '|':
				// BRE literal X → ERE \X (escaped literal)
				out.WriteByte('\\')
				out.WriteByte(ch)
			default:
				out.WriteByte(ch)
			}
			i++
		}
	}
	return out.String()
}

func openReader(ctx context.Context, callCtx *builtins.CallContext, file string) (io.ReadCloser, error) {
	if file == "-" {
		if callCtx.Stdin == nil {
			return nil, nil
		}
		return io.NopCloser(callCtx.Stdin), nil
	}
	return callCtx.OpenFile(ctx, file, os.O_RDONLY, 0)
}

// grepFile searches a single file. Returns (matched, error).
func grepFile(ctx context.Context, callCtx *builtins.CallContext, file string, opts *grepOpts) (bool, error) {
	rc, err := openReader(ctx, callCtx, file)
	if err != nil {
		return false, err
	}
	if rc == nil {
		return false, nil
	}
	defer rc.Close()

	displayName := file
	if file == "-" {
		displayName = "(standard input)"
	}

	// Binary detection: probe the first binaryProbeSize bytes before scanning
	// so that binary status is known before any lines are emitted to stdout.
	// GNU grep reads an initial chunk (≥32 KiB) for the same reason; we match
	// that window so binary status is determined for the vast majority of
	// real-world binary files before any output is produced. We use a single
	// Read() (not ReadFull) so we never block waiting for a full buffer — on
	// a pipe we get whatever bytes are immediately available.
	const binaryProbeSize = 32 * 1024
	isBinary := false
	var reader io.Reader = rc
	if !opts.textMode {
		probeBuf := make([]byte, binaryProbeSize)
		n, _ := rc.Read(probeBuf) // EOF is fine; err is handled by the scanner.
		probeBuf = probeBuf[:n]
		if containsNUL(probeBuf) {
			isBinary = true
		}
		if n > 0 {
			reader = io.MultiReader(bytes.NewReader(probeBuf), rc)
		}
	}

	sc := bufio.NewScanner(reader)
	buf := make([]byte, scanBufInit)
	sc.Buffer(buf, MaxLineBytes)

	var matchCount int
	lineNum := 0

	// Context tracking. contextRequested is true when any -A/-B/-C flag was
	// used, even with value 0. This controls the "--" group separator.
	contextRequested := opts.afterContext > 0 || opts.beforeContext > 0 || opts.contextRequested
	var beforeBuf []contextLine // ring buffer for before-context
	beforeBufBytes := 0         // aggregate byte count of lines in beforeBuf
	afterRemaining := 0         // lines of after-context still to print
	afterGroupBytes := 0        // bytes of after-context emitted in current match group
	lastPrintedLine := 0        // last line number we printed (for separator)
	printedSeparator := false   // have we ever printed a match group?

	for sc.Scan() {
		if ctx.Err() != nil {
			return matchCount > 0, ctx.Err()
		}
		lineNum++
		lineBytes := sc.Bytes()

		// Detect NUL bytes in this line. Catches NULs beyond the initial
		// probe window. Once set, isBinary stays true for the file.
		if !opts.textMode && !isBinary && containsNUL(lineBytes) {
			isBinary = true
		}

		matched := opts.re.Match(lineBytes)
		if opts.invertMatch {
			matched = !matched
		}

		if matched {
			// Check max-count limit before incrementing/printing.
			if opts.maxCount >= 0 && matchCount >= opts.maxCount {
				break
			}

			matchCount++

			if opts.quiet {
				return true, nil
			}

			if isBinary {
				// For binary files, just count matches; don't print lines.
				continue
			}

			if opts.count || opts.filesWithMatches || opts.filesWithoutMatch {
				continue
			}

			// Print group separator if needed.
			if contextRequested && printedSeparator && lastPrintedLine > 0 && lineNum > lastPrintedLine+1 {
				callCtx.Out("--\n")
			}

			// Print before-context lines.
			if opts.beforeContext > 0 {
				for _, cl := range beforeBuf {
					if cl.num <= lastPrintedLine {
						continue
					}
					printContextLine(callCtx, displayName, cl.num, cl.text, opts, '-')
					lastPrintedLine = cl.num
				}
			}

			// Reset per-group counters.
			afterGroupBytes = 0

			// Print the match.
			if opts.onlyMatching && !opts.invertMatch {
				var indices [][]int
				if opts.wordMatcher != nil {
					var err error
					indices, err = opts.wordMatcher.findAll(ctx, lineBytes)
					if err != nil {
						return matchCount > 0, err
					}
				} else {
					indices = opts.re.FindAllIndex(lineBytes, -1)
				}
				for _, idx := range indices {
					if idx[0] == idx[1] {
						continue // suppress empty matches (GNU grep behavior)
					}
					printMatchLine(callCtx, displayName, lineNum, lineBytes[idx[0]:idx[1]], opts)
				}
			} else if !opts.onlyMatching {
				printMatchLine(callCtx, displayName, lineNum, lineBytes, opts)
			}
			lastPrintedLine = lineNum
			printedSeparator = true
			afterRemaining = opts.afterContext

			// Clear before buffer since we've consumed it.
			beforeBuf = beforeBuf[:0]
			beforeBufBytes = 0
		} else {
			// Non-matching line: might be after-context or before-context.
			if !isBinary && afterRemaining > 0 && !opts.quiet && !opts.count && !opts.filesWithMatches && !opts.filesWithoutMatch {
				if afterGroupBytes+len(lineBytes) <= MaxContextBytes {
					printContextLine(callCtx, displayName, lineNum, lineBytes, opts, '-')
					lastPrintedLine = lineNum
					afterGroupBytes += len(lineBytes)
				}
				afterRemaining--
			}

			// Add to before-context ring buffer.
			if !isBinary && opts.beforeContext > 0 {
				// Evict oldest lines until both the line-count and aggregate
				// byte limits are satisfied.
				for len(beforeBuf) > 0 && (len(beforeBuf) >= opts.beforeContext || beforeBufBytes+len(lineBytes) > MaxContextBytes) {
					beforeBufBytes -= len(beforeBuf[0].text)
					beforeBuf = beforeBuf[1:]
				}
				cp := make([]byte, len(lineBytes))
				copy(cp, lineBytes)
				beforeBuf = append(beforeBuf, contextLine{num: lineNum, text: cp})
				beforeBufBytes += len(lineBytes)
			}
		}
	}

	if err := sc.Err(); err != nil {
		return matchCount > 0, err
	}

	// For binary files: emit "binary file matches" in line-printing mode only.
	// For -c/-l/-L modes, GNU grep still emits aggregate output without the
	// binary message — fall through to the aggregate block below.
	if isBinary {
		if matchCount > 0 && !opts.quiet && !opts.count && !opts.filesWithMatches && !opts.filesWithoutMatch {
			callCtx.Errf("grep: %s: binary file matches\n", displayName)
		}
		if !opts.count && !opts.filesWithMatches && !opts.filesWithoutMatch {
			return matchCount > 0, nil
		}
	}

	// Handle -c, -l, -L output.
	if opts.count {
		if opts.showFilename {
			callCtx.Outf("%s:%s\n", displayName, strconv.Itoa(matchCount))
		} else {
			callCtx.Outf("%s\n", strconv.Itoa(matchCount))
		}
	}
	if opts.filesWithMatches && matchCount > 0 {
		callCtx.Outf("%s\n", displayName)
	}
	if opts.filesWithoutMatch && matchCount == 0 {
		callCtx.Outf("%s\n", displayName)
	}

	return matchCount > 0, nil
}

type contextLine struct {
	num  int
	text []byte
}

func printMatchLine(callCtx *builtins.CallContext, filename string, lineNum int, line []byte, opts *grepOpts) {
	if opts.showFilename {
		callCtx.Stdout.Write([]byte(filename)) //nolint:errcheck
		callCtx.Stdout.Write([]byte{':'})      //nolint:errcheck
	}
	if opts.lineNumber {
		callCtx.Stdout.Write([]byte(strconv.Itoa(lineNum))) //nolint:errcheck
		callCtx.Stdout.Write([]byte{':'})                   //nolint:errcheck
	}
	callCtx.Stdout.Write(line)         //nolint:errcheck
	callCtx.Stdout.Write([]byte{'\n'}) //nolint:errcheck
}

func printContextLine(callCtx *builtins.CallContext, filename string, lineNum int, line []byte, opts *grepOpts, sep byte) {
	if opts.showFilename {
		callCtx.Stdout.Write([]byte(filename)) //nolint:errcheck
		callCtx.Stdout.Write([]byte{sep})      //nolint:errcheck
	}
	if opts.lineNumber {
		callCtx.Stdout.Write([]byte(strconv.Itoa(lineNum))) //nolint:errcheck
		callCtx.Stdout.Write([]byte{sep})                   //nolint:errcheck
	}
	callCtx.Stdout.Write(line)         //nolint:errcheck
	callCtx.Stdout.Write([]byte{'\n'}) //nolint:errcheck
}
