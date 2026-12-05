// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package tests holds tests related files
package tests

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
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

func upstreamEventSchemaURL(ref string) string {
	return fmt.Sprintf("https://raw.githubusercontent.com/DataDog/datadog-agent/%s/docs/cloud-workload-security/backend_linux.schema.json", ref)
}

func resolveUpstreamEventSchemaWithClient(client *http.Client) string {
	ref := gitAncestorOnMain()
	pinned := upstreamEventSchemaURL(ref)
	if ref == defaultGitAncestorOnMain {
		return pinned
	}

	// retry the probe so that a transient network error doesn't pin us to a URL that may not exist
	for attempt := 0; attempt < 5; attempt++ {
		resp, err := client.Head(pinned)
		if err != nil {
			time.Sleep(time.Duration(attempt+1) * time.Second)
			continue
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			return pinned
		}
		fallback := upstreamEventSchemaURL(defaultGitAncestorOnMain)
		fmt.Printf("Upstream schema not found at %s, falling back to %s\n", pinned, fallback)
		return fallback
	}
	return pinned // still unreachable: let validateURLSchema retry and report the error
}
