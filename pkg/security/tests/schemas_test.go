// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package tests holds tests related files
package tests

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGitAncestorOnMain(t *testing.T) {
	orig := GitAncestorOnMain
	t.Cleanup(func() {
		GitAncestorOnMain = orig
	})

	testCases := []struct {
		name     string
		env      string
		compiled string
		want     string
	}{
		{
			name:     "env overrides compiled variable",
			env:      "1111111111111111111111111111111111111111",
			compiled: "2222222222222222222222222222222222222222",
			want:     "1111111111111111111111111111111111111111",
		},
		{
			name:     "env overrides default main",
			env:      "1111111111111111111111111111111111111111",
			compiled: defaultGitAncestorOnMain,
			want:     "1111111111111111111111111111111111111111",
		},
		{
			name:     "empty env falls back to compiled variable",
			env:      "",
			compiled: "2222222222222222222222222222222222222222",
			want:     "2222222222222222222222222222222222222222",
		},
		{
			name:     "whitespace env falls back to compiled variable",
			env:      "   ",
			compiled: "2222222222222222222222222222222222222222",
			want:     "2222222222222222222222222222222222222222",
		},
		{
			name:     "default is main when env is empty",
			env:      "",
			compiled: defaultGitAncestorOnMain,
			want:     "main",
		},
		{
			name:     "falls back to main when both env and compiled variable are empty",
			env:      "",
			compiled: "",
			want:     "main",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			GitAncestorOnMain = tc.compiled
			t.Setenv(gitAncestorOnMainEnvVar, tc.env)
			assert.Equal(t, tc.want, gitAncestorOnMain())
		})
	}
}
