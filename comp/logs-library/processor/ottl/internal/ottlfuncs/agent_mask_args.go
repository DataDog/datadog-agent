// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package ottlfuncs

import "github.com/open-telemetry/opentelemetry-collector-contrib/pkg/ottl"

// MaskArguments returns the target and the assigned value or replacement of the
// set, replace_pattern and replace_match arguments. The target is a Setter for
// set and a GetSetter for the others. value is only set for set, replacement
// only for the replace functions. optional reports that a replace function sets
// its optional Function or ReplacementFormat argument; the Agent cannot run
// either, so callers reject them at setup. ok is false for any other arguments.
func MaskArguments[K any](args ottl.Arguments) (target any, value ottl.Getter[K], replacement ottl.StringGetter[K], optional, ok bool) {
	switch a := args.(type) {
	case *setArguments[K]:
		return a.Target, a.Value, nil, false, true
	case *replacePatternArguments[K]:
		return a.Target, nil, a.Replacement, !a.Function.IsEmpty() || !a.ReplacementFormat.IsEmpty(), true
	case *replaceMatchArguments[K]:
		return a.Target, nil, a.Replacement, !a.Function.IsEmpty() || !a.ReplacementFormat.IsEmpty(), true
	default:
		return nil, nil, nil, false, false
	}
}
