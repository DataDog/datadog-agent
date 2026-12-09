// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build jmx

package standalone

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEscapedPrinter(t *testing.T) {
	var out strings.Builder
	escapedPrinter(&out)(`{"bean":"a` + "\x1b[2J\r" + `b"}`)

	assert.Equal(t, `{"bean":"a\u001b[2J\u000db"}`+"\n", out.String())
	var decoded map[string]string
	require.NoError(t, json.Unmarshal([]byte(out.String()), &decoded))
	assert.Equal(t, "a\x1b[2J\rb", decoded["bean"])
}
