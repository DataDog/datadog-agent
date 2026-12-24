// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build python

// Package python implements the layer to interact with the Python interpreter.
package python

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPythonFIPSMismatchWarning(t *testing.T) {
	assert.Empty(t, pythonFIPSMismatchWarning(false, 0), "non-FIPS agent: no warning whatever Python does")
	assert.Empty(t, pythonFIPSMismatchWarning(false, -1))
	assert.Empty(t, pythonFIPSMismatchWarning(true, 1), "both FIPS-enabled: no warning")

	assert.NotEmpty(t, pythonFIPSMismatchWarning(true, 0), "Go FIPS but Python not: warn")
	assert.Contains(t, pythonFIPSMismatchWarning(true, 0), "not FIPS-enabled")

	assert.NotEmpty(t, pythonFIPSMismatchWarning(true, -1), "Go FIPS but Python unknown: warn")
	assert.Contains(t, pythonFIPSMismatchWarning(true, -1), "could not be determined")

	assert.Empty(t, pythonFIPSMismatchWarning(true, 2), "unknown values are not warnings")
}
