// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package issues

import (
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"strings"
)

// IDPrefixer is implemented by templates whose issues remote agents may report; the Core Agent scopes the prefix to the host.
type IDPrefixer interface {
	IDPrefix() string
}

// HostScopedIssueID suffixes prefix with a hash of the host, since the backend deduplicates issues by ID alone.
func HostScopedIssueID(prefix, host string) string {
	return fmt.Sprintf("%s:%016x", prefix, hostHash(host))
}

// RemoteIssueID scopes a remote report to its flavor and host, independently of local reports.
func RemoteIssueID(prefix, flavor, host string) string {
	return fmt.Sprintf("%s:remote-%s:%016x", prefix, flavor, hostHash(host))
}

// ParseRemoteIssueID returns the flavor from an ID ending in :remote-<flavor>:<16 hex characters>.
func ParseRemoteIssueID(id string) (flavor string, ok bool) {
	hashStart := strings.LastIndexByte(id, ':')
	if hashStart < 0 || len(id[hashStart+1:]) != 16 {
		return "", false
	}
	if _, err := hex.DecodeString(id[hashStart+1:]); err != nil {
		return "", false
	}
	flavorStart := strings.LastIndexByte(id[:hashStart], ':')
	if flavorStart < 0 {
		return "", false
	}
	flavor, ok = strings.CutPrefix(id[flavorStart+1:hashStart], "remote-")
	if !ok || flavor == "" {
		return "", false
	}
	return flavor, true
}

func hostHash(host string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(host))
	return h.Sum64()
}
