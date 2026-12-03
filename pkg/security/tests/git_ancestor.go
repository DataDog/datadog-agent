// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package tests holds tests related files
package tests

import (
	"os"
	"strings"
)

const (
	// gitAncestorOnMainEnvVar overrides GitAncestorOnMain at runtime so the
	// functional test binary does not need to be rebuilt per commit with -ldflags -X.
	gitAncestorOnMainEnvVar = "DD_CWS_GIT_ANCESTOR_ON_MAIN"

	defaultGitAncestorOnMain = "main"
)

// GitAncestorOnMain is the git ref used as common ancestor between HEAD and main.
// It can be set at link time via -ldflags -X or overridden at runtime with
// DD_CWS_GIT_ANCESTOR_ON_MAIN.
var GitAncestorOnMain = defaultGitAncestorOnMain

func gitAncestorOnMain() string {
	if ref := strings.TrimSpace(os.Getenv(gitAncestorOnMainEnvVar)); ref != "" {
		return ref
	}
	if ref := strings.TrimSpace(GitAncestorOnMain); ref != "" {
		return ref
	}
	return defaultGitAncestorOnMain
}
