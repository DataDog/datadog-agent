// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scrubber

import (
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// schemaSensitiveKeysFile is the list of key patterns the config schema linter (tasks/schema/lint.py) requires
// settings to be `sensitive: true` for.
const schemaSensitiveKeysFile = "../../../tasks/schema/sensitive_keys.yaml"

// structuralKeyPatterns are the YAML key patterns of replacers that walk into a value to scrub some of its fields,
// rather than masking the whole value: a setting with that name isn't a secret itself.
var structuralKeyPatterns = []string{
	`^(orchestrator_)?additional_endpoints$`,
	`^private_action_runner$`,
	`^scanning_rules$`,
}

// TestSchemaLinterSensitiveKeysInSync checks that the config schema linter knows every key pattern whose value the
// scrubber masks, so that the settings flares hide are also hidden by Fleet Automation (`sensitive: true`).
func TestSchemaLinterSensitiveKeysInSync(t *testing.T) {
	data, err := os.ReadFile(schemaSensitiveKeysFile)
	require.NoError(t, err)
	var linterPatterns []string
	require.NoError(t, yaml.Unmarshal(data, &linterPatterns))
	require.NotEmpty(t, linterPatterns)

	// Other tests add keys through AddStrippedKeys, which go to the package-level dynamic replacers: leave them out,
	// so that the result doesn't depend on the order the tests run in.
	dynamicReplacersMutex.Lock()
	savedDynamicReplacers := dynamicReplacers
	dynamicReplacers = []Replacer{}
	dynamicReplacersMutex.Unlock()
	t.Cleanup(func() {
		dynamicReplacersMutex.Lock()
		dynamicReplacers = savedDynamicReplacers
		dynamicReplacersMutex.Unlock()
	})

	var scrubberPatterns []string
	scrubber := New()
	AddDefaultReplacers(scrubber)
	for _, replacer := range slices.Concat(scrubber.singleLineReplacers, scrubber.multiLineReplacers) {
		if replacer.YAMLKeyRegex == nil {
			continue
		}
		pattern := replacer.YAMLKeyRegex.String()
		if !slices.Contains(structuralKeyPatterns, pattern) && !slices.Contains(scrubberPatterns, pattern) {
			scrubberPatterns = append(scrubberPatterns, pattern)
		}
	}

	slices.Sort(linterPatterns)
	slices.Sort(scrubberPatterns)
	require.Equal(t, scrubberPatterns, linterPatterns,
		"%s must list the YAML key patterns of the scrubber: add or remove the patterns that differ. "+
			"If a new replacer only walks into a value, add its pattern to structuralKeyPatterns instead.",
		schemaSensitiveKeysFile)
}
