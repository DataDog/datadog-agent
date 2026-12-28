// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package interp

import (
	"fmt"
	"iter"
	"strconv"
	"strings"
	"unicode/utf8"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

const ifsWhitespace = " \t\n\r\v\f"

func envFieldSplitIFS(env expand.Environ) string {
	if vr := env.Get("IFS"); vr.IsSet() {
		return vr.String()
	}
	return " \t\n"
}

// fieldsSeq works around mvdan.cc/sh/v3's coalescing of all IFS characters.
// Non-whitespace separators must preserve leading and adjacent empty fields.
// braceSplit must already have syntax.SplitBraces applied on a copy of word.
func (c *fieldCollector) fieldsSeq(word, braceSplit *syntax.Word, ifs string) iter.Seq2[string, error] {
	return expandFieldsSeq(
		c.r.ecfg, word, braceSplit, ifs, c.maxFields-len(c.fields),
		c.fieldLimitError,
		func() bool { return c.r.stop(c.r.ectx) },
	)
}

func expandFieldsSeq(
	cfg *expand.Config,
	word, braceSplit *syntax.Word,
	ifs string,
	maxFields int,
	limitErr func() error,
	stop func() bool,
) iter.Seq2[string, error] {
	if strings.TrimLeft(ifs, ifsWhitespace) == "" {
		return expand.FieldsSeq(cfg, word)
	}
	return func(yield func(string, error) bool) {
		remaining := maxFields
		for w, err := range expand.BracesSeq(cfg, braceSplit) {
			if err != nil {
				yield("", err)
				return
			}
			if stop != nil && stop() {
				return
			}
			for value, err := range splitWordFieldsSeq(cfg, w, ifs, remaining, limitErr, stop) {
				if !yield(value, err) || err != nil {
					return
				}
				remaining--
			}
			if stop != nil && stop() {
				return
			}
		}
	}
}

// splitFieldEnv holds already-expanded, unquoted fragments. Passing them back
// as parameters with IFS disabled preserves globbing without interpreting their
// backslashes, braces, or tildes as shell source. It never changes the runner's env.
type splitFieldEnv struct {
	expand.Environ
	values map[string]expand.Variable
}

func (e splitFieldEnv) Get(name string) expand.Variable {
	if name == "IFS" {
		return expand.Variable{Set: true, Kind: expand.String}
	}
	if value, ok := e.values[name]; ok {
		return value
	}
	return e.Environ.Get(name)
}

type expandedWordPart struct {
	lit   *syntax.Lit
	value string
	split bool
}

// expandWordParts evaluates all parts of word left-to-right before any field
// is yielded, preserving command-substitution execution order and budget checks.
func expandWordParts(
	baseCfg *expand.Config,
	word *syntax.Word,
	stop func() bool,
) ([]expandedWordPart, error) {
	expanded := make([]expandedWordPart, 0, len(word.Parts))
	for _, part := range word.Parts {
		switch part := part.(type) {
		case *syntax.Lit:
			expanded = append(expanded, expandedWordPart{lit: part})
		case *syntax.SglQuoted, *syntax.DblQuoted:
			value, err := expand.Literal(baseCfg, &syntax.Word{Parts: []syntax.WordPart{part}})
			if err != nil {
				return nil, err
			}
			if stop != nil && stop() {
				return nil, nil
			}
			expanded = append(expanded, expandedWordPart{value: value})
		case *syntax.ParamExp, *syntax.CmdSubst:
			value, err := expand.Literal(baseCfg, &syntax.Word{Parts: []syntax.WordPart{part}})
			if err != nil {
				return nil, err
			}
			if stop != nil && stop() {
				return nil, nil
			}
			expanded = append(expanded, expandedWordPart{value: value, split: true})
		default:
			return nil, fmt.Errorf("unsupported word part in field splitting: %T", part)
		}
	}
	return expanded, nil
}

func splitWordFieldsSeq(
	baseCfg *expand.Config,
	word *syntax.Word,
	ifs string,
	maxFields int,
	limitErr func() error,
	stop func() bool,
) iter.Seq2[string, error] {
	return func(yield func(string, error) bool) {
		expanded, err := expandWordParts(baseCfg, word, stop)
		if err != nil {
			yield("", err)
			return
		}
		if stop != nil && stop() {
			return
		}
		cfg := *baseCfg
		env := splitFieldEnv{Environ: cfg.Env, values: make(map[string]expand.Variable)}
		cfg.Env = env
		var parts []syntax.WordPart
		remaining := maxFields
		// Whitespace immediately before a non-whitespace separator belongs to the
		// same delimiter. Keep this state across adjacent expansions, including empty ones.
		afterWhitespace := false
		flush := func() bool {
			if len(parts) == 0 {
				parts = []syntax.WordPart{&syntax.SglQuoted{}}
			}
			field := &syntax.Word{Parts: parts}
			parts = nil
			defer clear(env.values)
			if remaining <= 0 {
				yield("", limitErr())
				return false
			}
			for value, err := range expand.FieldsSeq(&cfg, field) {
				if err != nil {
					yield("", err)
					return false
				}
				if stop != nil && stop() {
					return false
				}
				if remaining <= 0 {
					yield("", limitErr())
					return false
				}
				remaining--
				if !yield(value, nil) {
					return false
				}
			}
			return true
		}
		addPart := func(part syntax.WordPart) {
			parts = append(parts, part)
			afterWhitespace = false
		}
		addValue := func(value string) {
			if value == "" {
				return
			}
			name := "_rshell_field_" + strconv.Itoa(len(env.values))
			env.values[name] = expand.Variable{Set: true, Kind: expand.String, Str: value}
			addPart(&syntax.ParamExp{Param: &syntax.Lit{Value: name}})
		}
		// Avoid passing *syntax.Lit back into expand.FieldsSeq, which would run
		// SplitBraces a second time on literals made adjacent by empty expansions.
		// Backslash escapes become quoted parts; unescaped runs stay unquoted via
		// splitFieldEnv so glob metacharacters still expand.
		addLit := func(s string) {
			if s == "" {
				addPart(&syntax.SglQuoted{})
				return
			}
			for {
				i := strings.IndexByte(s, '\\')
				if i < 0 || i == len(s)-1 {
					addValue(s)
					return
				}
				addValue(s[:i])
				_, size := utf8.DecodeRuneInString(s[i+1:])
				addPart(&syntax.SglQuoted{Value: s[i+1 : i+1+size]})
				s = s[i+1+size:]
			}
		}
		for _, part := range expanded {
			switch {
			case part.lit != nil:
				addLit(part.lit.Value)
			case !part.split:
				addPart(&syntax.SglQuoted{Value: part.value})
			default:
				value := part.value
				start := 0
				for pos := 0; pos < len(value); {
					r, size := utf8.DecodeRuneInString(value[pos:])
					if !strings.ContainsRune(ifs, r) {
						pos += size
						continue
					}
					addValue(value[start:pos])
					if strings.ContainsRune(ifsWhitespace, r) {
						if len(parts) > 0 {
							if !flush() {
								return
							}
							afterWhitespace = true
						}
					} else {
						if !afterWhitespace {
							if !flush() {
								return
							}
						}
						afterWhitespace = false
					}
					pos += size
					start = pos
				}
				addValue(value[start:])
			}
		}
		if len(parts) > 0 {
			flush()
		}
	}
}
