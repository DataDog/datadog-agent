// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package utils

import (
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestProcessingInfo(t *testing.T) {
	info := NewProcessingInfo()

	// Test initial state
	assert.Equal(t, "Processing Rules", info.InfoKey())
	assert.Equal(t, []string{"No rules applied"}, info.Info())
	assert.Equal(t, int64(0), info.GetCount("nonexistent"))

	// Test incrementing rules
	info.Inc("exclude_rule")
	assert.Equal(t, int64(1), info.GetCount("exclude_rule"))

	info.Inc("exclude_rule")
	assert.Equal(t, int64(2), info.GetCount("exclude_rule"))

	info.Inc("mask_rule")
	assert.Equal(t, int64(1), info.GetCount("mask_rule"))

	// Test Info() output
	infoStrings := info.Info()
	expected := []string{"Rule [exclude_rule] applied to 2 log(s)", "Rule [mask_rule] applied to 1 log(s)"}
	assert.Equal(t, expected, infoStrings)
}

func TestProcessingInfoFailures(t *testing.T) {
	info := NewProcessingInfo()
	const mask = "mask_sequences:mask_password"
	assert.Equal(t, int64(0), info.GetFailureCount(mask, "not JSON", "dropped"))

	// Failures alone replace the "No rules applied" line.
	assert.Equal(t, int64(1), info.IncFailure(mask, "not JSON", "dropped"))
	assert.Equal(t, []string{"Rule [mask_sequences:mask_password] could not run on 1 log(s): not JSON (dropped)"}, info.Info())
	assert.Equal(t, int64(2), info.IncFailure(mask, "not JSON", "dropped"))

	// Counts are kept apart by rule, reason and outcome, and do not touch the applied count.
	info.IncFailure(mask, "evaluation error", "dropped")
	info.IncFailure("include_at_match:keep_prod", "not JSON", "skipped")
	assert.Equal(t, int64(2), info.GetFailureCount(mask, "not JSON", "dropped"))
	assert.Equal(t, int64(1), info.GetFailureCount(mask, "evaluation error", "dropped"))
	assert.Equal(t, int64(0), info.GetFailureCount(mask, "not JSON", "skipped"))
	assert.Equal(t, int64(0), info.GetFailureCount("other", "not JSON", "dropped"))
	assert.Equal(t, int64(0), info.GetCount(mask))

	info.Inc(mask)
	assert.Equal(t, []string{
		"Rule [include_at_match:keep_prod] could not run on 1 log(s): not JSON (skipped)",
		"Rule [mask_sequences:mask_password] applied to 1 log(s)",
		"Rule [mask_sequences:mask_password] could not run on 1 log(s): evaluation error (dropped)",
		"Rule [mask_sequences:mask_password] could not run on 2 log(s): not JSON (dropped)",
	}, info.Info())
	assert.Equal(t, strings.Join(info.Info(), ", "), info.String())

	info.Reset()
	assert.Equal(t, []string{"No rules applied"}, info.Info())
	assert.Equal(t, int64(0), info.GetFailureCount(mask, "not JSON", "dropped"))
	assert.Equal(t, int64(0), info.GetCount(mask))
}

// The lines stay in the same order as the counts grow: a count comes before the
// reason in a line, so ordering the finished lines would put "on 10 ... not JSON"
// ahead of "on 9 ... evaluation error".
func TestProcessingInfoFailureOrderIgnoresCounts(t *testing.T) {
	info := NewProcessingInfo()
	for range 10 {
		info.IncFailure("mask_sequences:m", "not JSON", "dropped")
	}
	for range 9 {
		info.IncFailure("mask_sequences:m", "evaluation error", "dropped")
	}
	assert.Equal(t, []string{
		"Rule [mask_sequences:m] could not run on 9 log(s): evaluation error (dropped)",
		"Rule [mask_sequences:m] could not run on 10 log(s): not JSON (dropped)",
	}, info.Info())
}

func TestProcessingInfoFailuresConcurrent(t *testing.T) {
	info := NewProcessingInfo()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				info.IncFailure("mask_sequences:m", "not JSON", "dropped")
				info.Info()
			}
		})
	}
	wg.Wait()
	assert.Equal(t, int64(800), info.GetFailureCount("mask_sequences:m", "not JSON", "dropped"))
}
