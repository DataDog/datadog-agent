// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package issues

import (
	"encoding/base64"
	"strings"
)

const remoteHealthNamespacePrefix = "remote-health:"

// RemoteHealthIdentityPrefix identifies the supported version of persisted remote health identities.
const RemoteHealthIdentityPrefix = remoteHealthNamespacePrefix + "v1:"

// IsRemoteHealthIssueID recognizes the reserved namespace, including unknown versions and malformed identities.
func IsRemoteHealthIssueID(id string) bool {
	return strings.HasPrefix(id, remoteHealthNamespacePrefix)
}

// RemoteHealthOwnerPrefix identifies remote health issues owned by a registered component flavor.
func RemoteHealthOwnerPrefix(component string) string {
	return RemoteHealthIdentityPrefix + base64.RawURLEncoding.EncodeToString([]byte(component)) + ":"
}

// RemoteHealthIssueID scopes an issue to its registered component flavor and store-provided discriminator.
func RemoteHealthIssueID(issueName, component, discriminator string) string {
	return RemoteHealthOwnerPrefix(component) + base64.RawURLEncoding.EncodeToString([]byte(issueName)) + ":" + base64.RawURLEncoding.EncodeToString([]byte(discriminator))
}

// ParseRemoteHealthIssueID recovers the fields of a canonical v1 remote health identity.
func ParseRemoteHealthIssueID(id string) (issueName, component, discriminator string, ok bool) {
	if !strings.HasPrefix(id, RemoteHealthIdentityPrefix) {
		return "", "", "", false
	}
	parts := strings.Split(strings.TrimPrefix(id, RemoteHealthIdentityPrefix), ":")
	if len(parts) != 3 {
		return "", "", "", false
	}
	decoded := make([]string, len(parts))
	for i, part := range parts {
		value, err := base64.RawURLEncoding.Strict().DecodeString(part)
		if err != nil {
			return "", "", "", false
		}
		decoded[i] = string(value)
	}
	component, issueName, discriminator = decoded[0], decoded[1], decoded[2]
	if RemoteHealthIssueID(issueName, component, discriminator) != id {
		return "", "", "", false
	}
	return issueName, component, discriminator, true
}
