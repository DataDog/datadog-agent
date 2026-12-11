// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package profiledefinition

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type ExampleStruct struct {
	Mapping ListMap[string] `json:"mapping"`
}

var example = ExampleStruct{
	Mapping: map[string]string{
		"1": "aaa",
		"2": "bbb",
	},
}

var exampleJSON = `{
	"mapping": [
		{"key": "2", "value": "bbb"},
		{"key": "1", "value": "aaa"}
	]
}`

func TestListMap_MarshalJSON(t *testing.T) {
	bytes, err := json.Marshal(example)
	require.NoError(t, err)

	var expectedExample ExampleStruct
	err = json.Unmarshal(bytes, &expectedExample)
	require.NoError(t, err)

	assert.Equal(t, example.Mapping, expectedExample.Mapping)
}

func TestListMap_UnmarshalJSON(t *testing.T) {
	var expectedExample ExampleStruct
	err := json.Unmarshal([]byte(exampleJSON), &expectedExample)
	require.NoError(t, err)

	assert.Equal(t, example.Mapping, expectedExample.Mapping)
}
