// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package regexdfa

import (
	"encoding/binary"
	"errors"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testMaxStates = 512

var testNames = []string{
	"", "a", "abc", "xabcx", "ab", "ABC", "aBc", "index.php", "index.php5", "index.phtml",
	"index.php.bak", "php", ".php", "foo", "bar", "foobar", "a.c", "abbc", "ac", "aaab",
	"aaaaab", "aab", "test.conf", "Test.conf", "x.sh", "run.sh.txt", "secret", "SECRET",
	"my_secret_key", "s3cret", "y", "xxy", "foo bar", "foo-bar", "a\nb", "passwd", "shadow",
	"012345678901234567890123456789",   // 30 bytes
	"0123456789012345678901234567890",  // 31 bytes, the longest name the kernel sees entirely
	"01234567890123456789012345678901", // 32 bytes, truncated
}

// exactPatterns only use constructs that the automaton implements exactly for ASCII names.
var exactPatterns = []string{
	`abc`, `^abc`, `abc$`, `^abc$`, `\.(php|phtml)[0-9]?$`, `a.c`, `(?i)secret`, `^[a-z]+\.conf$`,
	`foo|bar`, `a{3,5}b`, `x*y`, `[^/]+\.sh$`, `^(passwd|shadow)$`, `[0-9]{3}`, `^$`, `\Aabc\z`,
	`^.*$`, `ab+c`, `(?s)a.b`, `a.b`, `^(foo|bar)+$`,
}

func compileOne(t *testing.T, pattern string) *DFA {
	t.Helper()
	d, err := Compile([]Entry{{Pattern: pattern, Mask: 1}}, testMaxStates)
	require.NoError(t, err, pattern)
	return d
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func TestExactASCII(t *testing.T) {
	for _, pattern := range exactPatterns {
		re := regexp.MustCompile(pattern)
		d := compileOne(t, pattern)

		for _, name := range testNames {
			if len(name) >= BasenameBufferSize {
				continue
			}
			assert.Equal(t, re.MatchString(name), d.Matches(name, 1), "pattern `%s`, name %q", pattern, name)
		}
	}
}

func TestSound(t *testing.T) {
	patterns := append([]string{
		`\bfoo\b`, `(?m)^foo$`, `é`, `[^a]`, `(?i)k`, `(?i)s$`, `^.$`, `\pL+\.txt$`, `[α-ω]+`,
		`\x{FFFD}`, `^...$`, `(?i)straße`, `\Bbar`,
	}, exactPatterns...)

	names := append([]string{
		"é", "K", "K", "ſ", "é.txt", "αβγ", "\xff", "\xc3", "a\xffb", "€", "日本語",
		"straße", "STRASSE", "foobar", "foo.bar", "x" + strings.Repeat("é", 20) + ".txt",
	}, testNames...)

	for _, pattern := range patterns {
		re := regexp.MustCompile(pattern)
		d := compileOne(t, pattern)

		for _, name := range names {
			if re.MatchString(name) {
				assert.True(t, d.Matches(name, 1), "pattern `%s` matches %q but the automaton rejects it", pattern, name)
			}
		}
	}
}

func TestOverApproximation(t *testing.T) {
	// word boundaries are ignored
	d := compileOne(t, `\bfoo\b`)
	assert.True(t, d.Matches("xfoox", 1))

	// a non-ASCII rune matches any short sequence of high bytes
	d = compileOne(t, `^é$`)
	assert.True(t, d.Matches("é", 1))
	assert.True(t, d.Matches("ü", 1))
	assert.False(t, d.Matches("e", 1))
	assert.False(t, d.Matches("éé.", 1))
}

func TestTruncation(t *testing.T) {
	long := strings.Repeat("x", 40)

	d := compileOne(t, `\.php$`)
	assert.True(t, d.Matches(long+".php", 1), "the end of a truncated name is unknown")
	assert.True(t, d.Matches(long, 1), "the end of a truncated name is unknown")

	d = compileOne(t, `^abc`)
	assert.False(t, d.Matches(long, 1), "the prefix of a truncated name already rejects it")
	assert.True(t, d.Matches("abc"+long, 1))

	d = compileOne(t, `^0123456789012345678901234567890$`)
	assert.True(t, d.Matches("0123456789012345678901234567890", 1), "a 31-byte name is seen entirely")
	assert.False(t, d.Matches("012345678901234567890123456789", 1))
}

func TestUnion(t *testing.T) {
	const (
		open  = 1 << 0
		chmod = 1 << 1
		mkdir = 1 << 2
	)

	d, err := Compile([]Entry{
		{Pattern: `\.php$`, Mask: open},
		{Pattern: `^secret`, Mask: chmod},
		{Pattern: `\.php$`, Mask: chmod},
	}, testMaxStates)
	require.NoError(t, err)

	assert.Equal(t, uint64(open|chmod), d.EventMask)

	assert.True(t, d.Matches("index.php", open))
	assert.True(t, d.Matches("index.php", chmod))
	assert.False(t, d.Matches("index.php", mkdir))

	assert.False(t, d.Matches("secret.txt", open))
	assert.True(t, d.Matches("secret.txt", chmod))
	assert.False(t, d.Matches("mysecret", chmod))
}

func TestMinimization(t *testing.T) {
	a := compileOne(t, `(a|b)*c`)
	b := compileOne(t, `[ab]*c`)
	assert.Equal(t, a.NumStates(), b.NumStates())

	// unanchored `abc`: dead state, start, after `a`, after `ab`, accepting
	d := compileOne(t, `abc`)
	assert.Equal(t, 5, d.NumStates())

	// duplicates don't add states
	dup, err := Compile([]Entry{{Pattern: `abc`, Mask: 1}, {Pattern: `abc`, Mask: 1}}, testMaxStates)
	require.NoError(t, err)
	assert.Equal(t, d.NumStates(), dup.NumStates())

	// a pattern that can't match collapses into the dead state
	d = compileOne(t, `a^b`)
	assert.Equal(t, uint16(DeadState), d.Start)
	assert.False(t, d.Matches("ab", 1))
}

func TestDeadStateStopsAnchoredPatterns(t *testing.T) {
	d := compileOne(t, `^abc`)
	s := d.Next[d.Start]['z']
	assert.Equal(t, uint16(DeadState), s)
}

func TestTooManyStates(t *testing.T) {
	// the DFA of "the 12th byte from the end is an a" needs 2^12 states
	_, err := Compile([]Entry{{Pattern: `a` + strings.Repeat(`[ab]`, 12) + `$`, Mask: 1}}, testMaxStates)
	assert.True(t, errors.Is(err, ErrTooManyStates), "%v", err)

	// too many nodes in the non-deterministic automaton
	_, err = Compile([]Entry{{Pattern: strings.Repeat(`.`, 2048), Mask: 1}}, testMaxStates)
	assert.True(t, errors.Is(err, ErrTooManyStates), "%v", err)
}

func TestCappedRepeats(t *testing.T) {
	d := compileOne(t, `^a{20}$`)
	assert.True(t, d.Matches(strings.Repeat("a", 20), 1))
	assert.True(t, d.Matches(strings.Repeat("a", 9), 1), "large repetitions are over-approximated")
	assert.False(t, d.Matches(strings.Repeat("a", 7), 1))

	d = compileOne(t, `.{332}`)
	assert.True(t, d.Matches(strings.Repeat("x", 10), 1))
	assert.False(t, d.Matches("x", 1))
}

func TestInvalidPattern(t *testing.T) {
	_, err := Compile([]Entry{{Pattern: `a(`, Mask: 1}}, testMaxStates)
	assert.Error(t, err)
}

func TestMarshalBinary(t *testing.T) {
	d := compileOne(t, `abc`)

	buf, err := d.MarshalBinary(testMaxStates)
	require.NoError(t, err)
	require.Len(t, buf, BinarySize(testMaxStates))
	assert.Equal(t, 16+8*512+2*256*512, len(buf))

	assert.Equal(t, uint64(1), binary.NativeEndian.Uint64(buf[0:]))
	assert.Equal(t, uint32(d.Start), binary.NativeEndian.Uint32(buf[8:]))

	accept := 16
	next := accept + 8*testMaxStates
	for s := range d.NumStates() {
		assert.Equal(t, d.Accept[s], binary.NativeEndian.Uint64(buf[accept+8*s:]))
		assert.Equal(t, d.Next[s]['a'], binary.NativeEndian.Uint16(buf[next+2*(256*s+'a'):]))
	}

	_, err = d.MarshalBinary(2)
	assert.ErrorIs(t, err, ErrTooManyStates)
}

func FuzzSound(f *testing.F) {
	for _, p := range exactPatterns {
		f.Add(p, "index.php")
	}
	f.Add(`(?i)k$`, "K")
	f.Add(`\bfoo`, "a foo")

	f.Fuzz(func(t *testing.T, pattern, name string) {
		// filenames never contain NUL nor are longer than the kernel buffer for an exact check
		if strings.IndexByte(name, 0) >= 0 || len(pattern) > 64 {
			return
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return
		}
		d, err := Compile([]Entry{{Pattern: pattern, Mask: 1}}, testMaxStates)
		if errors.Is(err, ErrTooManyStates) {
			return
		}
		require.NoError(t, err)

		if re.MatchString(name) && !d.Matches(name, 1) {
			t.Fatalf("pattern `%s` matches %q but the automaton rejects it", pattern, name)
		}

		if isASCII(name) && utf8.ValidString(name) && len(name) < BasenameBufferSize && !strings.ContainsAny(pattern, `\^$`) {
			// without assertions, ASCII names are matched exactly
			if !re.MatchString(name) && d.Matches(name, 1) {
				t.Fatalf("pattern `%s` doesn't match %q but the automaton accepts it", pattern, name)
			}
		}
	})
}
