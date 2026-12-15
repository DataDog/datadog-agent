// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package issues

import (
	"fmt"
	"hash/fnv"
)

// IDPrefixer is implemented by templates whose issues remote agents may report; the Core Agent scopes the prefix to the host.
type IDPrefixer interface {
	IDPrefix() string
}

// HostScopedIssueID suffixes prefix with a hash of the host, since the backend deduplicates issues by ID alone.
func HostScopedIssueID(prefix, host string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(host))
	return fmt.Sprintf("%s:%016x", prefix, h.Sum64())
}
