// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package utils holds utils related files
package utils

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/process/procutil"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
)

var (
	additionals = []string{"*token*", "*jwt*"}
	// procutil sensitive words can't contain '-', so headers like `DD-API-KEY: <key>` need their own pattern
	keyValuePattern = regexp.MustCompile(`(?i)((?:api|app|application)[-_]?key\s*[:=]\s*)[^\s&;,"']+`)
)

func scrubKeyValues(s string) string {
	return keyValuePattern.ReplaceAllString(s, "${1}********")
}

// Scrubber is a struct that holds the proc scrubber and the regex scrubber
type Scrubber struct {
	procScrubber  *procutil.DataScrubber
	regexScrubber *scrubber.Scrubber
	// envsWithValue are the environment variables whose values are serialized
	envsWithValue map[string]bool
}

// NewScrubber creates a new scrubber
func NewScrubber(customSensitiveWords []string, regexps []string) (*Scrubber, error) {
	customSensitiveWords = append(customSensitiveWords, additionals...)
	s := &Scrubber{
		procScrubber: newProcScrubber(customSensitiveWords),
	}

	if len(regexps) > 0 {
		regexScrubber, err := newRegexScrubber(regexps)
		if err != nil {
			return nil, err
		}
		s.regexScrubber = regexScrubber
	}

	return s, nil
}

// WithEnvsWithValue sets the environment variables whose values are serialized,
// `envs_with_value`
func (s *Scrubber) WithEnvsWithValue(envs []string) *Scrubber {
	s.envsWithValue = make(map[string]bool, len(envs))
	for _, env := range envs {
		s.envsWithValue[env] = true
	}
	return s
}

// IsEnvWithValue returns whether the value of an environment variable is serialized
func (s *Scrubber) IsEnvWithValue(name string) bool {
	return s != nil && s.envsWithValue[name]
}

// FilterEnv returns an envp entry, KEY=value, with its value only when KEY is
// listed in envs_with_value
func (s *Scrubber) FilterEnv(entry string) string {
	if key, _, found := strings.Cut(entry, "="); found && !s.IsEnvWithValue(key) {
		return key
	}
	return entry
}

// ScrubCommand scrubs the command line using the proc scrubber and the regex scrubber
func (s *Scrubber) ScrubCommand(cmdline []string) []string {
	args := make([]string, len(cmdline))
	// before the procutil patterns, as the line is re-split on spaces once they change anything
	for i, arg := range cmdline {
		args[i] = scrubKeyValues(arg)
	}
	// procutil patterns only match a key preceded by a space, and the first argument can be a key
	if scrubbed, changed := maskSensitiveValues(s.procScrubber.SensitivePatterns, " "+strings.Join(args, " ")); changed {
		args = strings.Split(scrubbed[1:], " ")
	}

	if s.regexScrubber != nil {
		for i := range args {
			args[i] = s.regexScrubber.ScrubLine(args[i])
		}
	}

	return args
}

// sensitiveMatch locates a key token and the value it masks within the scrubbed line
type sensitiveMatch struct {
	key, valueStart, valueEnd int
}

// findSensitiveMatches matches every pattern against the original line, so one pattern finds a key
// that a match of another holds as its value, as `--token` is in `secrets.py --token abc`
func findSensitiveMatches(patterns []procutil.DataScrubberPattern, line string) []sensitiveMatch {
	lower := strings.ToLower(line)
	var matches []sensitiveMatch
	for _, p := range patterns {
		if !strings.Contains(lower, p.FastCheck) {
			continue
		}
		k, v := 2*p.Re.SubexpIndex("key"), 2*p.Re.SubexpIndex("value")
		// each search starts after the last key, so a pattern also finds a key in its own last value
		for pos := 0; ; {
			m := p.Re.FindStringSubmatchIndex(line[pos:])
			if m == nil {
				break
			}
			key := line[pos+m[k] : pos+m[k+1]]
			matches = append(matches, sensitiveMatch{pos + m[k] + len(key) - len(strings.TrimLeft(key, " ")), pos + m[v], pos + m[v+1]})
			pos += m[k+1]
		}
	}
	slices.SortFunc(matches, func(a, b sensitiveMatch) int { return cmp.Compare(a.key, b.key) })
	return matches
}

// sensitiveValueSpans drops each key that lies in the value of a key outside every value, unless
// the inner key is a flag (-x bare, quoted or escaped, or /x on Windows), so
// `--password secret -al` keeps `-al` while `secrets.py --token abc`, `--password "--token" abc`
// and `--password --api_key tokenfile abc` still mask `abc`
func sensitiveValueSpans(line string, matches []sensitiveMatch) [][2]int {
	var spans [][2]int
	// matches come sorted by key, and a key lies at or after the start of the value of any key
	// before it, so it lies in such a value when it comes before that value's end
	valueEnd, maskEnd := 0, 0
	for i, m := range matches {
		if i > 0 && m.key == matches[i-1].key {
			continue // matches at one key share its value
		}
		masked := m.key < maskEnd
		if m.key >= valueEnd {
			maskEnd = max(maskEnd, m.valueEnd)
		}
		valueEnd = max(valueEnd, m.valueEnd)
		rest := strings.TrimLeft(line[m.key:], "\"'\\`")
		if masked && !strings.HasPrefix(rest, "-") && !strings.HasPrefix(rest, "/") {
			continue
		}
		spans = append(spans, [2]int{m.valueStart, m.valueEnd})
	}
	slices.SortFunc(spans, func(a, b [2]int) int { return cmp.Compare(a[0], b[0]) })
	return spans
}

func maskSensitiveValues(patterns []procutil.DataScrubberPattern, line string) (string, bool) {
	spans := sensitiveValueSpans(line, findSensitiveMatches(patterns, line))
	if len(spans) == 0 {
		return line, false
	}

	var sb strings.Builder
	last := 0
	for i := 0; i < len(spans); {
		start, end := spans[i][0], spans[i][1]
		for i++; i < len(spans) && spans[i][0] <= end; i++ {
			end = max(end, spans[i][1])
		}
		sb.WriteString(line[last:start])
		sb.WriteString("********")
		last = end
	}
	sb.WriteString(line[last:])
	return sb.String(), true
}

// ScrubLine scrubs the line using the proc scrubber and the regex scrubber
func (s *Scrubber) ScrubLine(line string) string {
	line = scrubKeyValues(line)
	if s.regexScrubber != nil {
		return s.regexScrubber.ScrubLine(line)
	}
	return line
}

func newProcScrubber(customSensitiveWords []string) *procutil.DataScrubber {
	scrubber := procutil.NewDefaultDataScrubber()
	scrubber.AddCustomSensitiveWords(customSensitiveWords)

	// token is not always a sensitive word so we cannot change the default sensitive patterns
	// in the case of CWS we can assume token is something we want to scrub so we add it here
	for _, additional := range additionals {
		if !slices.Contains(customSensitiveWords, additional) {
			scrubber.AddCustomSensitiveWords([]string{additional})
		}
	}

	return scrubber
}

func newRegexScrubber(regexps []string) (*scrubber.Scrubber, error) {
	s := scrubber.New()

	addReplacer := func(expr string) error {
		r, err := regexp.Compile(expr)
		if err != nil {
			return fmt.Errorf("failed to compile regex: %w", err)
		}

		s.AddReplacer(scrubber.SingleLine, scrubber.Replacer{
			Regex: r,
			Repl:  []byte(`*****`),
		})
		return nil
	}

	for _, regex := range regexps {
		if err := addReplacer(regex); err != nil {
			return nil, err
		}
	}

	return s, nil
}
