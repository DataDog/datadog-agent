// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package dyninst_test

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/go-json-experiment/json/jsontext"
	"github.com/stretchr/testify/require"
)

type matcher interface {
	matches(ptr jsontext.Pointer) bool
}

type replacer interface {
	replace(jsontext.Value) jsontext.Value
}

type regexpReplacer regexp.Regexp

func newRegexpReplacer(re string) *regexpReplacer {
	return (*regexpReplacer)(regexp.MustCompile(re))
}

func (r *regexpReplacer) replace(v jsontext.Value) jsontext.Value {
	re := (*regexp.Regexp)(r)
	if v.Kind() != '"' {
		return v
	}
	var s string
	_ = json.Unmarshal(v, &s)
	match := re.FindStringSubmatchIndex(s)
	if len(match) == 0 {
		return v
	}
	var offset int
	var sb strings.Builder
	names := re.SubexpNames()
	for i := 2; i < len(match); i += 2 {
		if match[i] < 0 {
			return jsontext.Value(`"invalid match: overlaps"`)
		}
		sb.WriteString(s[offset:match[i]])
		if name := names[i/2]; name != "" {
			sb.WriteRune('[')
			sb.WriteString(name)
			sb.WriteRune(']')
		} else {
			sb.WriteString(s[match[i]:match[i+1]])
		}
		offset = match[i+1]
	}
	sb.WriteString(s[offset:])
	marshalled, _ := json.Marshal(sb.String())
	return jsontext.Value(marshalled)
}

type jsonRedactor struct {
	matcher  matcher
	replacer replacer
}

type exactMatcher string

func (m exactMatcher) matches(ptr jsontext.Pointer) bool {
	return string(ptr) == string(m)
}

type reMatcher regexp.Regexp

func matchRegexp(re string) matcher {
	return (*reMatcher)(regexp.MustCompile(re))
}

func (m *reMatcher) matches(ptr jsontext.Pointer) bool {
	return (*regexp.Regexp)(m).MatchString(string(ptr))
}

type replacement jsontext.Value

func (r replacement) replace(jsontext.Value) jsontext.Value {
	return jsontext.Value(r)
}

type prefixSuffixMatcher [2]string

func prefixMatcher(prefix string) prefixSuffixMatcher {
	return prefixSuffixMatcher{prefix, ""}
}

func (m prefixSuffixMatcher) matches(ptr jsontext.Pointer) bool {
	return strings.HasPrefix(string(ptr), m[0]) &&
		strings.HasSuffix(string(ptr), m[1])
}

type replacerFunc func(jsontext.Value) jsontext.Value

func (f replacerFunc) replace(v jsontext.Value) jsontext.Value {
	return f(v)
}

func redactor(matcher matcher, replacer replacer) jsonRedactor {
	return jsonRedactor{
		matcher:  matcher,
		replacer: replacer,
	}
}

type entriesSorter struct{}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

var notCapturedReason = []byte(`"notCapturedReason"`)

func compareNotCapturedReason(a, b []byte) int {
	return cmp.Compare(
		boolToInt(bytes.Contains(a, notCapturedReason)),
		boolToInt(bytes.Contains(b, notCapturedReason)),
	)
}

func (e entriesSorter) replace(v jsontext.Value) jsontext.Value {
	var entries [][2]jsontext.Value
	if err := json.Unmarshal(v, &entries); err != nil {
		return v // Return original value if unmarshal fails
	}
	slices.SortFunc(entries, func(a, b [2]jsontext.Value) int {
		return cmp.Or(
			compareNotCapturedReason(a[0], b[0]),
			bytes.Compare(a[0], b[0]),
		)
	})
	sorted, err := json.Marshal(entries)
	if err != nil {
		return v // Return original value if marshal fails
	}
	return sorted
}

// redactContextSpanID replaces the value of the span_id entry inside a
// context.Context entries map. dd-trace-go generates the server span id per
// request, so it is non-deterministic across runs, whereas trace_id and
// parent_id are fixed by the test's traceparent and are left intact. It is safe
// to apply to any entries map: only a "span_id" key is touched, which appears
// only in the context map.
func redactContextSpanID(v jsontext.Value) jsontext.Value {
	var entries [][2]jsontext.Value
	if err := json.Unmarshal(v, &entries); err != nil {
		return v
	}
	for i := range entries {
		var key struct {
			Value string `json:"value"`
		}
		if err := json.Unmarshal(entries[i][0], &key); err != nil || key.Value != "span_id" {
			continue
		}
		var value struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		}
		if err := json.Unmarshal(entries[i][1], &value); err != nil {
			continue
		}
		value.Value = "[span_id]"
		marshaled, err := json.Marshal(value)
		if err != nil {
			continue
		}
		entries[i][1] = marshaled
	}
	out, err := json.Marshal(entries)
	if err != nil {
		return v
	}
	return out
}

type stackFrame struct {
	Function   string `json:"function"`
	FileName   string `json:"fileName"`
	LineNumber any    `json:"lineNumber"`
}

func redactStackFrame(v jsontext.Value) jsontext.Value {
	if v.Kind() != '{' {
		return v
	}
	d := json.NewDecoder(bytes.NewReader(v))
	d.UseNumber()
	var f stackFrame
	err := d.Decode(&f)
	if err != nil {
		return v
	}
	// Native Bazel fixtures use workspace-relative application paths and
	// GOROOT/src (Go) or src (assembly) prefixes for standard-library sources.
	// Keep the snapshot paths independent of the fixture builder.
	originalFileName := f.FileName
	f.FileName = strings.TrimPrefix(f.FileName, "GOROOT/src/")
	if strings.HasPrefix(f.FileName, "src/runtime/") {
		f.FileName = strings.TrimPrefix(f.FileName, "src/")
	}
	if strings.HasPrefix(f.FileName, "pkg/dyninst/testprogs/progs/") {
		f.FileName = "github.com/DataDog/datadog-agent/" + f.FileName
	}
	isAsm := strings.HasPrefix(f.FileName, "runtime/asm_")
	isRuntime := strings.HasPrefix(f.FileName, "runtime/")
	if !isRuntime && f.FileName == originalFileName {
		return v
	}
	if isAsm {
		f.FileName = "runtime/asm_[arch].s"
	}
	if isRuntime {
		f.LineNumber = "[lineNumber]"
	}
	buf, err := json.Marshal(f)
	if err != nil {
		return v
	}
	return jsontext.Value(buf)
}

func redactStack(v jsontext.Value) jsontext.Value {
	if v.Kind() != '[' {
		return v
	}
	var frames []jsontext.Value
	if err := json.Unmarshal(v, &frames); err != nil {
		return v
	}
	for i := range frames {
		frames[i] = redactStackFrame(frames[i])
	}
	out, err := json.Marshal(frames)
	if err != nil {
		return v
	}
	return jsontext.Value(out)
}

func TestRedactStackPipeline(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "first and subsequent frames",
			input: `[{"function":"main.callMe","fileName":"pkg/dyninst/testprogs/progs/fault/main.go","lineNumber":55},{"function":"runtime.main","fileName":"GOROOT/src/runtime/proc.go","lineNumber":272},{"function":"runtime.goexit","fileName":"src/runtime/asm_amd64.s","lineNumber":1700}]`,
			want:  `[{"function":"main.callMe","fileName":"github.com/DataDog/datadog-agent/pkg/dyninst/testprogs/progs/fault/main.go","lineNumber":55},{"function":"runtime.main","fileName":"runtime/proc.go","lineNumber":"[lineNumber]"},{"function":"runtime.goexit","fileName":"runtime/asm_[arch].s","lineNumber":"[lineNumber]"}]`,
		},
		{
			name:  "single application frame",
			input: `[{"function":"main.callMe","fileName":"pkg/dyninst/testprogs/progs/fault/main.go","lineNumber":55}]`,
			want:  `[{"function":"main.callMe","fileName":"github.com/DataDog/datadog-agent/pkg/dyninst/testprogs/progs/fault/main.go","lineNumber":55}]`,
		},
		{
			name:  "first runtime frame",
			input: `[{"function":"runtime.main","fileName":"GOROOT/src/runtime/proc.go","lineNumber":272},{"function":"other.call","fileName":"example.com/app/main.go","lineNumber":123}]`,
			want:  `[{"function":"runtime.main","fileName":"runtime/proc.go","lineNumber":"[lineNumber]"},{"function":"other.call","fileName":"example.com/app/main.go","lineNumber":123}]`,
		},
		{name: "empty stack", input: `[]`, want: `[]`},
		{name: "null stack", input: `null`, want: `null`},
		{name: "non-array stack", input: `"unchanged"`, want: `"unchanged"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := fmt.Sprintf(`{"debugger":{"snapshot":{"stack":%s}}}`, tc.input)
			want := fmt.Sprintf(`{"debugger":{"snapshot":{"stack":%s}}}`, tc.want)
			actual := redactJSON(t, "", []byte(input), defaultRedactors)
			require.JSONEq(t, want, string(actual))
			require.JSONEq(t, string(actual), string(redactJSON(t, "", actual, defaultRedactors)))
		})
	}
}

func TestRedactStackFrame(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fileName string
		wantFile string
		runtime  bool
	}{
		{"module application", "github.com/DataDog/datadog-agent/pkg/dyninst/testprogs/progs/simple/main.go", "github.com/DataDog/datadog-agent/pkg/dyninst/testprogs/progs/simple/main.go", false},
		{"bazel application", "pkg/dyninst/testprogs/progs/simple/main.go", "github.com/DataDog/datadog-agent/pkg/dyninst/testprogs/progs/simple/main.go", false},
		{"module runtime", "runtime/proc.go", "runtime/proc.go", true},
		{"bazel runtime", "GOROOT/src/runtime/proc.go", "runtime/proc.go", true},
		{"module assembly", "runtime/asm_amd64.s", "runtime/asm_[arch].s", true},
		{"bazel amd64 assembly", "src/runtime/asm_amd64.s", "runtime/asm_[arch].s", true},
		{"bazel arm64 assembly", "src/runtime/asm_arm64.s", "runtime/asm_[arch].s", true},
		{"bazel GOROOT assembly", "GOROOT/src/runtime/asm_arm64.s", "runtime/asm_[arch].s", true},
		{"module standard library", "fmt/print.go", "fmt/print.go", false},
		{"bazel standard library", "GOROOT/src/fmt/print.go", "fmt/print.go", false},
		{"unrelated application", "example.com/app/main.go", "example.com/app/main.go", false},
		{"unrelated src path", "src/app/main.go", "src/app/main.go", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := stackFrame{Function: "example.function", FileName: tc.fileName, LineNumber: 123}
			encoded, err := json.Marshal(input)
			require.NoError(t, err)
			want := stackFrame{Function: input.Function, FileName: tc.wantFile, LineNumber: input.LineNumber}
			if tc.runtime {
				want.LineNumber = "[lineNumber]"
			}
			wantJSON, err := json.Marshal(want)
			require.NoError(t, err)
			actual := redactStackFrame(jsontext.Value(encoded))
			require.JSONEq(t, string(wantJSON), string(actual))
			require.JSONEq(t, string(actual), string(redactStackFrame(actual)))
		})
	}
}

var defaultRedactors = []jsonRedactor{
	redactor(
		exactMatcher(`/logger/thread_id`),
		replacerFunc(redactGoID),
	),
	redactor(
		// Match the array before traversal: StackPointer still names the array
		// itself before its first element, so an element matcher misses frame 0.
		exactMatcher(`/debugger/snapshot/stack`),
		replacerFunc(redactStack),
	),
	redactor(
		exactMatcher(`/debugger/snapshot/id`),
		replacement(`"[id]"`),
	),
	redactor(
		exactMatcher(`/debugger/snapshot/timestamp`),
		replacement(`"[ts]"`),
	),
	redactor(
		exactMatcher(`/timestamp`),
		replacement(`"[ts]"`),
	),
	redactor(
		exactMatcher(`/duration`),
		replacerFunc(redactNonZeroDuration),
	),
	redactor(
		matchRegexp(`/debugger/snapshot/captures/[^/]+/captureExpressions/[^/]+$`),
		replacerFunc(redactDurationCaptureExpression),
	),
	redactor(
		prefixSuffixMatcher{"/debugger/snapshot/captures/", "/address"},
		replacerFunc(redactNonZeroAddress),
	),
	redactor(
		exactMatcher(`/debugger/snapshot/captures/return/locals/@return/value`),
		regexpStringReplacer("0x[[:xdigit:]]+", "0x[addr]"),
	),
	redactor(
		prefixSuffixMatcher{"/debugger/snapshot/captures/entry/arguments/redactMyEntries", "/entries"},
		replacement(`"[redacted-entries]"`),
	),
	redactor(
		prefixSuffixMatcher{"/debugger/snapshot/captures/", "/entries"},
		entriesSorter{},
	),
	redactor(
		matchRegexp(`/debugger/snapshot/captures/entry/arguments/.*`),
		replacerFunc(redactTypesThatDependOnVersion),
	),
	redactor(
		matchRegexp(`/debugger/snapshot/captures/entry/arguments/.*/type`),
		regexpStringReplacer(
			`UnknownType\(0x[[:xdigit:]]+\)`,
			`UnknownType(0x[GoRuntimeType])`,
		),
	),
	redactor(
		exactMatcher(`/message`),
		regexpStringReplacer(
			`0x[[:xdigit:]]+`,
			`0x[addr]`,
		),
	),
	redactor(
		matchRegexp(`/debugger/snapshot/evaluationErrors/[[:digit:]]+/message$`),
		regexpStringReplacer(`0x[[:xdigit:]]+`, `0x[addr]`),
	),
	redactor(
		exactMatcher(`/message`),
		regexpStringReplacer(
			`map\[.*, \.\.\.\]`,
			`map[{redacted-entries}, ...]`,
		),
	),
	redactor(
		exactMatcher(`/message`),
		regexpStringReplacer(
			`\{mu: `+mutexInternalsRegexp+`\}|`+mutexInternalsRegexp,
			`{mutex internals}`,
		),
	),
	redactor(
		exactMatcher(`/message`),
		regexpStringReplacer(
			`[0-9]+\.[0-9]+ms`,
			`[duration]ms`,
		),
	),
	redactor(
		prefixSuffixMatcher{"/debugger/snapshot/captures/", "/value"},
		func() replacer {
			// Replace the long string with a string that tells us how long it was.
			re := regexp.MustCompile(`(?P<longString>\d+)x{10,}x+`)
			return replacerFunc(func(v jsontext.Value) jsontext.Value {
				if v.Kind() != '"' {
					return v
				}
				var s string
				if err := json.Unmarshal(v, &s); err != nil {
					return v
				}
				match := re.FindStringSubmatch(s)
				if len(match) == 0 {
					return v
				}
				s = fmt.Sprintf(`<%d byte string>`, len(s))
				buf, err := json.Marshal(s)
				if err != nil {
					return v
				}
				return jsontext.Value(buf)
			})
		}(),
	),
}

const mutexInternalsRegexp = `\{state: [[:digit:]]+, sema: [[:digit:]]+\}`

func redactGoID(v jsontext.Value) jsontext.Value {
	if v.Kind() != '0' {
		return v
	}
	var goid uint64
	if err := json.Unmarshal(v, &goid); err != nil {
		return v
	}
	if goid == 0 {
		return v
	}
	buf, err := json.Marshal("[goid]")
	if err != nil {
		return v
	}
	return jsontext.Value(buf)
}

// redactDurationCaptureExpression replaces the (non-deterministic)
// numeric value of a captureExpression whose type is "@duration" so
// snapshot tests are stable.
func redactDurationCaptureExpression(v jsontext.Value) jsontext.Value {
	if v.Kind() != '{' {
		return v
	}
	var obj struct {
		Type  string `json:"type"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(v, &obj); err != nil {
		return v
	}
	if obj.Type != "@duration" {
		return v
	}
	obj.Value = "[duration]"
	buf, err := json.Marshal(obj)
	if err != nil {
		return v
	}
	return jsontext.Value(buf)
}

func redactNonZeroDuration(v jsontext.Value) jsontext.Value {
	if v.Kind() != '0' {
		return v
	}
	var duration int64
	if err := json.Unmarshal(v, &duration); err != nil {
		return v
	}
	if duration == 0 {
		return v
	}
	buf, err := json.Marshal("[duration]")
	if err != nil {
		return v
	}
	return jsontext.Value(buf)
}

func redactNonZeroAddress(v jsontext.Value) jsontext.Value {
	if v.Kind() != '"' {
		return v
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return v
	}
	addr, err := strconv.ParseUint(s, 0, 64)
	if err != nil {
		return v
	}
	if addr == 0 {
		return v
	}
	s = "[addr]"
	buf, err := json.Marshal(s)
	if err != nil {
		return v
	}
	return jsontext.Value(buf)
}

// The structure of some types from the stdlib changed over time. Redact them so
// that golden files are valid across versions.
func redactTypesThatDependOnVersion(v jsontext.Value) jsontext.Value {
	var t = struct {
		Type string `json:"type"`
	}{}
	if err := json.Unmarshal(v, &t); err != nil {
		return v
	}
	if t.Type != "sync.Mutex" && t.Type != "sync.Once" {
		return v
	}
	return jsontext.Value(fmt.Sprintf(
		`"[%s (different in different versions)]"`,
		t.Type))
}

func regexpStringReplacer(pat, replacement string) replacer {
	re := regexp.MustCompile(pat)
	return replacerFunc(func(v jsontext.Value) jsontext.Value {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return v
		}
		if !re.MatchString(s) {
			return v
		}
		replaced := re.ReplaceAllString(s, replacement)
		marshalled, err := json.Marshal(replaced)
		if err != nil {
			return v
		}
		return jsontext.Value(marshalled)
	})
}

func redactJSON(t *testing.T, ptrPrefix jsontext.Pointer, input []byte, redactors []jsonRedactor) []byte {
	d := jsontext.NewDecoder(bytes.NewReader(input))
	var buf bytes.Buffer
	e := jsontext.NewEncoder(
		&buf,
		jsontext.WithIndent("  "),
		jsontext.WithIndentPrefix("  "),
		jsontext.PreserveRawStrings(false),
		jsontext.EscapeForHTML(false),
		jsontext.EscapeForJS(false),
	)
	ptrPrefix = jsontext.Pointer(strings.TrimSuffix(string(ptrPrefix), "/"))
	stackPtr := func() jsontext.Pointer {
		return jsontext.Pointer(
			string(ptrPrefix) + "/" +
				strings.TrimPrefix(string(d.StackPointer()), "/"))
	}
	copyToken := func() (done bool) {
		tok, err := d.ReadToken()
		if errors.Is(err, io.EOF) {
			return true
		}
		err = e.WriteToken(tok)
		require.NoError(t, err)
		return false
	}
	for {
		kind, idx := d.StackIndex(d.StackDepth())
		if kind == 0 {
			if copyToken() {
				break
			}
			continue
		}
		// If we're in an object and this is a key, copy it across.
		switch d.PeekKind() {
		case ']', '}':
			require.False(t, copyToken(), "unexpected EOF")
			continue
		}
		if kind == '{' && idx%2 == 0 {
			require.False(t, copyToken(), "unexpected EOF")
		}

		ptr := stackPtr()
		var redacted []byte
		for _, redactor := range redactors {
			if redactor.matcher.matches(ptr) {
				if redacted == nil {
					v, err := d.ReadValue()
					require.NoError(t, err)
					redacted = v
				}
				redacted = redactor.replacer.replace(redacted)
			}
		}

		// If we read a whole value, recursively redact it and write that out,
		// otherwise just copy the token across.
		if redacted != nil {
			switch jsontext.Value(redacted).Kind() {
			case '{', '[': // apply recursive redaction
				redacted = redactJSON(t, ptr, redacted, redactors)
			}
			require.NoError(t, e.WriteValue(redacted))
		} else if copyToken() {
			break
		}
	}
	return bytes.TrimSpace(buf.Bytes())
}
