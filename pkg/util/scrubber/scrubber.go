// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package scrubber implements support for cleaning sensitive information out of strings
// and files.
//
// # Compatibility
//
// This module's API is not yet stable, and may change incompatibly from version to version.
package scrubber

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/DataDog/datadog-agent/pkg/version"
)

// Replacer represents a replacement of sensitive information with a "clean" version.
type Replacer struct {
	// Regex must match the sensitive information. The default replacers of all scrubbers share their Regex and
	// YAMLKeyRegex, so never call Longest() on them.
	Regex *regexp.Regexp
	// YAMLKeyRegex matches the key of sensitive information in a dict/map. This is used when iterating over a
	// map[string]interface{} to scrub data for all matching key before being serialized.
	YAMLKeyRegex *regexp.Regexp
	// ProcessValue is a callback to be executed when YAMLKeyRegex matches the key of a map/dict in a YAML object. The
	// value is passed to the function and replaced by the returned interface. This is useful to produce custom
	// scrubbing. Example: keeping the last 5 digit of an api key.
	ProcessValue func(data interface{}) interface{}
	// processValueAtPath is like ProcessValue, but also receives the dotted path of the value. It is used by
	// replacers that re-enter the scrubber on the value, so the nested paths they record are complete.
	processValueAtPath func(data interface{}, path string) interface{}
	// Hints, if given, are strings which must also be present in the text for the regexp to match.
	// Especially in single-line replacers, this can be used to limit the contexts where an otherwise
	// very broad Regex is actually replaced.
	Hints []string
	// hintsIgnoreCase makes the search for Hints, then given in lower case, ignore case, for a Regex that does
	hintsIgnoreCase bool
	// replFuncKeepingENC, if set, is called instead of ReplFunc with the matched bytes, and whether to leave their
	// ENC[] patterns as they are. A match holding one is then still replaced when ENC[] patterns are preserved, for
	// matches that hold more than the secrets they mask.
	replFuncKeepingENC func(b []byte, keepENC bool) []byte
	// Repl is the text to replace the substring matching Regex.  It can use the regexp package's
	// replacement characters ($1, etc.) (see regexp#Regexp.ReplaceAll).
	Repl []byte
	// ReplFunc, if set, is called with the matched bytes (see regexp#Regexp.ReplaceAllFunc). Only
	// one of Repl and ReplFunc should be set.
	ReplFunc func(b []byte) []byte

	// LastUpdated is the last version when the replacer was updated.
	// This is used to track when a replacer was last updated to compare with the flare version on the rapid side to decide to apply the replacer or not.
	LastUpdated *version.Version

	// jsonKeys are the keys of a replacer built by a matchYAMLKey* helper. Such a replacer also gets a replacer for
	// the keys written in JSON, see matchJSONKey. A pointer keeps Replacer small, as scrub copies each one.
	jsonKeys *jsonKeyNames
	// jsonMatcher, set on the replacer of keys written in JSON, matches in place of Regex
	jsonMatcher *jsonKeyMatcher
	// jsonOnly marks a replacer that only matches a JSON key, skipped on text that holds none
	jsonOnly bool
	// hintSlot, when not 0, is the slot of the hint answer shared by a key replacer and its JSON form, which have
	// the same hints: scrub looks for them once per text
	hintSlot int
}

// maxHintSlots is the number of hint answer slots, a replacer with a higher hintSlot looks for its hints itself
const maxHintSlots = 32

func parseVersion(versionString string) *version.Version {
	v, err := version.New(versionString, "")
	if err != nil {
		panic(err)
	}
	return &v
}

// ReplacerKind modifies how a Replacer is applied
type ReplacerKind int

const (
	// SingleLine indicates to Cleaner#AddReplacer that the replacer applies to
	// single lines.
	SingleLine ReplacerKind = iota
	// MultiLine indicates to Cleaner#AddReplacer that the replacer applies to
	// entire multiline text values.
	MultiLine
)

var commentRegex = regexp.MustCompile(`^\s*#.*$`)
var blankRegex = regexp.MustCompile(`^\s*$`)

func (r Replacer) hasProcessValue() bool {
	return r.ProcessValue != nil || r.processValueAtPath != nil
}

// processValue calls processValueAtPath, or ProcessValue if it is not set
func (r Replacer) processValue(data interface{}, path string) interface{} {
	if r.processValueAtPath != nil {
		return r.processValueAtPath(data, path)
	}
	return r.ProcessValue(data)
}

// Scrubber implements support for cleaning sensitive information out of strings
// and files.  Its intended use is to "clean" data before it is logged or
// transmitted to a remote system, so that the meaning of the data remains
// clear without disclosing any sensitive information.
//
// Scrubber works by applying a set of replacers, in order.  It first applies
// all SingleLine replacers to each non-comment, non-blank line of the input.
//
// Comments and blank lines are omitted. Comments are considered to begin with `#`.
//
// It then applies all MultiLine replacers to the entire text of the input.
type Scrubber struct {
	singleLineReplacers []Replacer
	multiLineReplacers  []Replacer

	// shouldApply is a function that can be used to conditionally apply a replacer.
	// If the function returns false, the replacer will not be applied.
	shouldApply func(repl Replacer) bool

	// preserveENC controls whether ENC[] patterns should be preserved during scrubbing.
	// When true, matches containing ENC[] patterns will not be scrubbed.
	// This is primarily used by the flare to preserve ENC value in yaml files.
	preserveENC bool

	// strippedKeys records the paths of the settings whose values were scrubbed by ScrubDataObj
	strippedKeys      map[string]struct{}
	strippedKeysMutex sync.Mutex
}

// New creates a new scrubber with no replacers installed.
func New() *Scrubber {
	return &Scrubber{
		singleLineReplacers: make([]Replacer, 0),
		multiLineReplacers:  make([]Replacer, 0),
	}
}

// NewWithDefaults creates a new scrubber with the default replacers installed.
func NewWithDefaults() *Scrubber {
	s := New()
	AddDefaultReplacers(s)
	return s
}

// AddReplacer adds a replacer of the given kind to the scrubber.
func (c *Scrubber) AddReplacer(kind ReplacerKind, replacer Replacer) {
	switch kind {
	case SingleLine:
		c.singleLineReplacers = append(c.singleLineReplacers, replacer)
	case MultiLine:
		c.multiLineReplacers = append(c.multiLineReplacers, replacer)
	}
}

// SetShouldApply sets a condition function to the scrubber. If the function returns false, the replacer will not be applied.
func (c *Scrubber) SetShouldApply(shouldApply func(repl Replacer) bool) {
	c.shouldApply = shouldApply
}

// SetPreserveENC enables or disables ENC[] preservation during scrubbing.
// When enabled, regex matches containing ENC[] patterns will not be scrubbed in single-line replacers.
// This is primarily used by flare to preserve ENC[] values as they also implement YAML scrubbing.
// Multiline replacers always scrub regardless of this setting to prevent security leaks.
func (c *Scrubber) SetPreserveENC(preserve bool) {
	c.preserveENC = preserve
}

// GetStrippedKeys returns the sorted full dotted paths of the settings whose values were scrubbed by ScrubDataObj (and
// so ScrubYaml and ScrubJSON). This includes keys known to hold sensitive data (ex: "password", "authKey", or any key
// added through AddStrippedKeys) as well as keys whose value was detected to be a credential (ex: a raw API key, a
// bearer token or a password in a URL). Elements of a list use their index in the path (ex:
// "instances.0.community_string").
func (c *Scrubber) GetStrippedKeys() []string {
	c.strippedKeysMutex.Lock()
	defer c.strippedKeysMutex.Unlock()
	res := make([]string, 0, len(c.strippedKeys))
	for key := range c.strippedKeys {
		res = append(res, key)
	}
	slices.Sort(res)
	return res
}

// ClearStrippedKeys forgets the keys recorded by ScrubDataObj
func (c *Scrubber) ClearStrippedKeys() {
	c.strippedKeysMutex.Lock()
	defer c.strippedKeysMutex.Unlock()
	c.strippedKeys = nil
}

func (c *Scrubber) addStrippedKey(key string) {
	if key == "" {
		return
	}
	c.strippedKeysMutex.Lock()
	defer c.strippedKeysMutex.Unlock()
	if c.strippedKeys == nil {
		c.strippedKeys = map[string]struct{}{}
	}
	c.strippedKeys[key] = struct{}{}
}

// ScrubFile scrubs credentials from file given by pathname
func (c *Scrubber) ScrubFile(filePath string) ([]byte, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var sizeHint int
	stats, err := file.Stat()
	if err == nil {
		sizeHint = int(stats.Size())
	}

	return c.scrubReader(file, sizeHint)
}

// ScrubBytes scrubs credentials from slice of bytes
func (c *Scrubber) ScrubBytes(data []byte) ([]byte, error) {
	r := bytes.NewReader(data)
	return c.scrubReader(r, r.Len())
}

// ScrubLine scrubs credentials from a single line of text.  It can be safely
// applied to URLs or to strings containing URLs. It does not run multi-line
// replacers, and should not be used on multi-line inputs.
func (c *Scrubber) ScrubLine(message string) string {
	return string(c.scrub([]byte(message), c.singleLineReplacers, true))
}

// scrubReader applies the cleaning algorithm to a Reader
func (c *Scrubber) scrubReader(file io.Reader, sizeHint int) ([]byte, error) {
	var cleanedBuffer bytes.Buffer
	if sizeHint > 0 {
		cleanedBuffer.Grow(sizeHint)
	}

	scanner := bufio.NewScanner(file)
	if sizeHint+1 > bufio.MaxScanTokenSize {
		buffer := make([]byte, 0, sizeHint+1)
		scanner.Buffer(buffer, sizeHint+1)
	}

	// First, we go through the file line by line, applying any
	// single-line replacer that matches the line.
	first := true
	for scanner.Scan() {
		b := scanner.Bytes()
		if blankRegex.Match(b) {
			cleanedBuffer.WriteRune('\n')
		} else if !commentRegex.Match(b) {
			b = c.scrub(b, c.singleLineReplacers, true)
			if !first {
				cleanedBuffer.WriteRune('\n')
			}

			cleanedBuffer.Write(b)
			first = false
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}

	// Then we apply multiline replacers on the cleaned file
	// Note: ENC[] checking is disabled for multiline replacers to prevent
	// security leaks where a large multiline match containing ENC[] would
	// preserve secrets on other lines within the same match.
	cleanedFile := c.scrub(cleanedBuffer.Bytes(), c.multiLineReplacers, false)

	return cleanedFile, nil
}

// scrub applies the given replacers to the given data.
// If isSingleLineReplacer is true, replacers will skip matches that contain valid ENC[] patterns.
// This should be true for single-line replacers and false for multiline replacers when preserving ENC.
func (c *Scrubber) scrub(data []byte, replacers []Replacer, isSingleLineReplacer bool) []byte {
	// What scrub learns about data, forgotten once a replacer has changed it: whether it may hold a JSON key, and
	// whether it holds the hints of the replacers of each hint slot (0 not checked, 1 found, -1 not found)
	jsonKeyChecked, mayHoldJSONKey := false, false
	var hintAnswers [maxHintSlots]int8
	changed := false
	for _, repl := range replacers {
		if changed {
			jsonKeyChecked, changed = false, false
			clear(hintAnswers[:]) // all hint answers back to "not checked"
		}

		if repl.Regex == nil && repl.jsonMatcher == nil {
			// ignoring YAML only replacers
			continue
		}

		if c.shouldApply != nil && !c.shouldApply(repl) {
			continue
		}

		// The replacers of JSON keys skip text without a JSON key: a cheap check shared by all of them saves most
		// log lines their hint searches and regexes.
		if repl.jsonOnly {
			if !jsonKeyChecked {
				jsonKeyChecked, mayHoldJSONKey = true, holdsJSONKey(data)
			}
			if !mayHoldJSONKey {
				continue
			}
		}

		if containsHint(data, repl, &hintAnswers) {
			replaceMatch := func(match []byte) []byte {
				changed = true
				if repl.replFuncKeepingENC != nil {
					return repl.replFuncKeepingENC(match, isSingleLineReplacer && c.preserveENC)
				}
				if isSingleLineReplacer && c.preserveENC && containsValidENC(match) {
					return match
				}
				if repl.ReplFunc != nil {
					return repl.ReplFunc(match)
				}
				return repl.Regex.ReplaceAll(match, repl.Repl)
			}
			if repl.jsonMatcher != nil {
				data = repl.jsonMatcher.ReplaceAllFunc(data, replaceMatch)
			} else {
				data = repl.Regex.ReplaceAllFunc(data, replaceMatch)
			}
		}
	}
	return data
}

// containsHint tells if data holds one of the hints of repl, or if repl has none. The answer is kept in the hint
// slot of repl, for the other replacer of the slot.
func containsHint(data []byte, repl Replacer, hintAnswers *[maxHintSlots]int8) bool {
	if len(repl.Hints) == 0 {
		return true
	}
	shared := repl.hintSlot > 0 && repl.hintSlot < maxHintSlots
	if shared && hintAnswers[repl.hintSlot] != 0 {
		return hintAnswers[repl.hintSlot] > 0
	}
	found := false
	for _, hint := range repl.Hints {
		if repl.hintsIgnoreCase && containsFold(data, hint) || !repl.hintsIgnoreCase && bytes.Contains(data, []byte(hint)) {
			found = true
			break
		}
	}
	if shared {
		hintAnswers[repl.hintSlot] = -1
		if found {
			hintAnswers[repl.hintSlot] = 1
		}
	}
	return found
}

// containsFold tells if data holds hint, a lower case ASCII string, in any case. It looks for the first character of
// hint in either case with bytes.IndexByte, which is fast, and compares the rest only there. The next position of
// each case is searched again only once passed, so that the search takes linear time: data full of the lower case
// first character but without the upper case one must not be searched again for the latter at each position.
func containsFold(data []byte, hint string) bool {
	if hint == "" {
		return true
	}
	lower, upper := hint[0], hint[0]
	if 'a' <= lower && lower <= 'z' {
		upper = lower - 'a' + 'A'
	}
	nextLower, nextUpper := indexByteFrom(data, 0, lower), -1
	if upper != lower {
		nextUpper = indexByteFrom(data, 0, upper)
	}
	for {
		i := nextLower
		if i < 0 || (nextUpper >= 0 && nextUpper < i) {
			i = nextUpper
		}
		if i < 0 || len(data)-i < len(hint) {
			return false
		}
		if equalFoldASCII(data[i+1:i+len(hint)], hint[1:]) {
			return true
		}
		if i == nextLower {
			nextLower = indexByteFrom(data, i+1, lower)
		} else {
			nextUpper = indexByteFrom(data, i+1, upper)
		}
	}
}

// indexByteFrom returns the position of the first c in data from from on, -1 if none
func indexByteFrom(data []byte, from int, c byte) int {
	if j := bytes.IndexByte(data[from:], c); j >= 0 {
		return from + j
	}
	return -1
}

// equalFoldASCII tells if b equals lower, a lower case ASCII string, in any case
func equalFoldASCII(b []byte, lower string) bool {
	for i := 0; i < len(lower); i++ {
		c := b[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

// IsEnc returns true is the string match the 'ENC[...]' format
// Borrowed from comp/core/secrets/utils
func IsEnc(str string) bool {
	// trimming space and tabs
	str = strings.Trim(str, " \t")
	if strings.HasPrefix(str, "ENC[") && strings.HasSuffix(str, "]") {
		return true
	}
	return false
}

var encPattern = regexp.MustCompile(`ENC\[[^\]]*\]`)

func containsValidENC(data []byte) bool {
	return encPattern.Match(data)
}
