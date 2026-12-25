// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const goMod = `module github.com/DataDog/datadog-agent

go 1.26.0

require (
	github.com/DataDog/ddtrivy v0.0.0-20261210135904-afae5cfffcbf
	github.com/aquasecurity/trivy v0.67.2
	github.com/aquasecurity/trivy-db v0.0.0-20250929072116-5c0cfc6a6b2b
	github.com/knqyf263/go-rpmdb v0.1.2-0.20250519070707-7e39c901d1c4
)

replace github.com/aquasecurity/trivy => github.com/DataDog/trivy v0.76.3-0.20261210095933-9b4283f19a89
`

func TestPins(t *testing.T) {
	got, err := pins([]byte(goMod))
	require.NoError(t, err)
	assert.Equal(t, header+
		"github.com/DataDog/ddtrivy v0.0.0-20261210135904-afae5cfffcbf\n"+
		"github.com/aquasecurity/trivy => github.com/DataDog/trivy v0.76.3-0.20261210095933-9b4283f19a89\n"+
		"github.com/aquasecurity/trivy-db v0.0.0-20250929072116-5c0cfc6a6b2b\n"+
		"github.com/knqyf263/go-rpmdb v0.1.2-0.20250519070707-7e39c901d1c4\n", got)
}

// A bump of the require line of a replaced module builds the same code, so it
// leaves trivy_pins.txt alone.
func TestPinsRequireOfReplacedModule(t *testing.T) {
	want, err := pins([]byte(goMod))
	require.NoError(t, err)
	got, err := pins([]byte(edit(t, goMod, "trivy v0.67.2", "trivy v0.69.0")))
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

// A replace directive for a version applies to that version alone, and
// before one for every version.
func TestPinsVersionedReplace(t *testing.T) {
	stale := edit(t, goMod, "replace github.com/aquasecurity/trivy =>", "replace github.com/aquasecurity/trivy v0.66.0 =>")
	got, err := pins([]byte(stale))
	require.NoError(t, err)
	assert.Contains(t, got, "\ngithub.com/aquasecurity/trivy v0.67.2\n")

	exact := goMod + "replace github.com/aquasecurity/trivy v0.67.2 => github.com/DataDog/trivy v0.76.4\n"
	got, err = pins([]byte(exact))
	require.NoError(t, err)
	assert.Contains(t, got, "\ngithub.com/aquasecurity/trivy => github.com/DataDog/trivy v0.76.4\n")
}

func TestPinsMissingModule(t *testing.T) {
	_, err := pins([]byte(edit(t, goMod, "\tgithub.com/DataDog/ddtrivy v0.0.0-20261210135904-afae5cfffcbf\n", "")))
	assert.ErrorContains(t, err, "github.com/DataDog/ddtrivy")
}

// edit returns s with old replaced by new.
func edit(t *testing.T, s, old, new string) string {
	t.Helper()
	require.Contains(t, s, old)
	return strings.Replace(s, old, new, 1)
}
