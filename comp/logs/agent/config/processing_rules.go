// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package config

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
)

// Processing rule types
const (
	ExcludeAtMatch   = "exclude_at_match"
	IncludeAtMatch   = "include_at_match"
	MaskSequences    = "mask_sequences"
	MultiLine        = "multi_line"
	ExcludeTruncated = "exclude_truncated"
	RemapSource      = "remap_source"
)

// OTTL rule error handling modes.
const (
	OTTLOnErrorDrop         = "drop"
	OTTLMaskOnErrorContinue = "continue"
)

// SourceMatchEntry defines a single attribute-value-to-source match
// used by the RemapSource processing rule type.
type SourceMatchEntry struct {
	Attribute string `mapstructure:"attribute" json:"attribute" yaml:"attribute"`
	Value     string `mapstructure:"value" json:"value" yaml:"value"`
	NewSource string `mapstructure:"new_source" json:"new_source" yaml:"new_source"`
}

// ProcessingRule defines an exclusion or a masking rule to
// be applied on log lines
type ProcessingRule struct {
	Type               string
	Name               string
	ReplacePlaceholder string `mapstructure:"replace_placeholder" json:"replace_placeholder" yaml:"replace_placeholder"`
	Pattern            string
	OTTL               string           `mapstructure:"ottl" json:"ottl,omitempty" yaml:"ottl,omitempty"`
	OnError            string           `mapstructure:"on_error" json:"on_error,omitempty" yaml:"on_error,omitempty"`
	OTTLProgram        CompiledOTTLRule `mapstructure:"-" json:"-" yaml:"-"`
	Regex              *regexp.Regexp
	Placeholder        []byte
	Matching           []*SourceMatchEntry `mapstructure:"matching" json:"matching" yaml:"matching"`
}

// ValidateProcessingRules validates the rules and raises an error if one is misconfigured.
// Each processing rule must have:
// - a valid name
// - a valid type
// - a valid regex pattern, or an ottl expression instead (include_at_match, exclude_at_match, mask_sequences)
// OTTL syntax is validated by the logs runtime before the configuration is used.
func ValidateProcessingRules(rules []*ProcessingRule) error {
	for _, rule := range rules {
		if rule.Name == "" {
			return errors.New("all processing rules must have a name")
		}

		if rule.OnError != "" {
			if rule.OTTL == "" || (rule.Type != MaskSequences && rule.Type != IncludeAtMatch) {
				return fmt.Errorf("on_error is only supported for OTTL include_at_match and mask_sequences rules: %s", rule.Name)
			}
			switch rule.Type {
			case IncludeAtMatch:
				if rule.OnError != OTTLOnErrorDrop {
					return fmt.Errorf("on_error must be drop for OTTL include_at_match rule %s", rule.Name)
				}
			case MaskSequences:
				if rule.OnError != OTTLOnErrorDrop && rule.OnError != OTTLMaskOnErrorContinue {
					return fmt.Errorf("on_error must be drop or continue in processing rule %s", rule.Name)
				}
			}
		}

		if rule.OTTL != "" {
			switch rule.Type {
			case ExcludeAtMatch, IncludeAtMatch, MaskSequences:
			case "":
				return fmt.Errorf("type must be set for processing rule `%s`", rule.Name)
			default:
				return fmt.Errorf("ottl is not supported for processing rule type %s: %s", rule.Type, rule.Name)
			}
			if rule.Pattern != "" {
				return fmt.Errorf("processing rule %s sets both pattern and ottl; use pattern for a regular expression or ottl for an OTTL expression", rule.Name)
			}
			if rule.ReplacePlaceholder != "" {
				return fmt.Errorf("replace_placeholder cannot be used with ottl in processing rule: %s", rule.Name)
			}
			// The logs runtime validates OTTL syntax before accepting the source.
			continue
		}

		switch rule.Type {
		case ExcludeAtMatch, IncludeAtMatch, MaskSequences, MultiLine:
			if rule.Pattern == "" {
				return fmt.Errorf("no pattern provided for processing rule: %s", rule.Name)
			}
			_, err := regexp.Compile(rule.Pattern)
			if err != nil {
				return fmt.Errorf("invalid pattern %s for processing rule: %s", rule.Pattern, rule.Name)
			}
		case ExcludeTruncated:
			break
		case RemapSource:
			if len(rule.Matching) == 0 {
				return fmt.Errorf("no matching entries provided for processing rule: %s", rule.Name)
			}
			for i, m := range rule.Matching {
				if m.Attribute == "" {
					return fmt.Errorf("match %d has empty attribute in processing rule: %s", i, rule.Name)
				}
				if m.Value == "" {
					return fmt.Errorf("match %d has empty value in processing rule: %s", i, rule.Name)
				}
				if m.NewSource == "" {
					return fmt.Errorf("match %d has empty new_source in processing rule: %s", i, rule.Name)
				}
			}
		case "":
			return fmt.Errorf("type must be set for processing rule `%s`", rule.Name)
		default:
			return fmt.Errorf("type %s is not supported for processing rule `%s`", rule.Type, rule.Name)
		}
	}
	return nil
}

// CompileProcessingRules compiles regular expressions. OTTL compilation belongs to the logs runtime.
func CompileProcessingRules(rules []*ProcessingRule) error {
	for _, rule := range rules {
		if rule.OTTL != "" {
			continue
		}
		switch rule.Type {
		case ExcludeTruncated, RemapSource:
			continue
		}
		re, err := regexp.Compile(rule.Pattern)
		if err != nil {
			return err
		}
		switch rule.Type {
		case ExcludeAtMatch, IncludeAtMatch:
			rule.Regex = re
		case MaskSequences:
			rule.Regex = re
			rule.Placeholder = []byte(rule.ReplacePlaceholder)
		case MultiLine:
			rule.Regex, err = regexp.Compile("^" + rule.Pattern)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// ApplyMaskSequence applies a compiled mask_sequences rule to content.
func ApplyMaskSequence(content []byte, rule *ProcessingRule) ([]byte, bool) {
	if rule.Type != MaskSequences {
		return content, false
	}

	prefix, _ := rule.Regex.LiteralPrefix()
	if prefix != "" && !bytes.Contains(content, []byte(prefix)) {
		return content, false
	}

	masked := rule.Regex.ReplaceAll(content, rule.Placeholder)
	return masked, !bytes.Equal(content, masked)
}

// ErrOTTLNotJSON is returned, possibly wrapped, when an OTTL rule reads
// `attributes` and the message is not a JSON object: invalid JSON, or valid JSON
// whose root is an array or a scalar. Callers classify failures with errors.Is,
// so they need not link the OTTL runtime. It is a constant on purpose: errors from
// OTTL evaluation reach the Agent log and API callers, and must not quote the
// message or its key names.
var ErrOTTLNotJSON = errors.New("OTTL attributes require a JSON object")

// ErrOTTLMaskMissingParent is returned when a mask assignment targets a field
// whose parent is absent or null. Like ErrOTTLNotJSON, it contains no log data.
var ErrOTTLMaskMissingParent = errors.New("OTTL masking target has a missing parent")

// OTTLContext is the message-local state shared by compiled OTTL rules. Keeping
// this interface here lets config consumers avoid linking the OTTL engine.
type OTTLContext interface {
	Content() []byte
	Reset([]byte)
	Release()
}

// CompiledOTTLRule is attached by the logs runtime during setup, before rules are
// published to processors. Evaluate returns a filter match or a masking change.
// Implementations must support concurrent evaluation with separate contexts.
type CompiledOTTLRule interface {
	NewContext([]byte) OTTLContext
	Evaluate(OTTLContext) (bool, error)
}
