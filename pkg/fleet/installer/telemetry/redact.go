// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package telemetry

import (
	"net/url"
	"strings"
)

const redactedUserInfo = "xxxxx"

// RedactURL returns u with any user info replaced, so it can be recorded in
// telemetry. The whole user info is replaced, not only the password, because
// tokens are often passed as the user name. Empty input stays empty; input that
// cannot be parsed is reported as "invalid" rather than recorded verbatim.
func RedactURL(u string) string {
	if u == "" {
		return ""
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return "invalid"
	}
	if parsed.User != nil {
		parsed.User = url.User(redactedUserInfo)
		return parsed.String()
	}
	// Without a scheme, url.Parse does not find the user info: "user:pass@host:port"
	// parses as scheme "user", and "token@host/path" parses as a path. The installer
	// accepts scheme-less values (for example registry overrides), so redact
	// anything before an "@" in the leading host part.
	if parsed.Host == "" {
		// The host part ends at the first path, query, or fragment delimiter.
		end := strings.IndexAny(u, "/?#")
		if end < 0 {
			end = len(u)
		}
		if at := strings.LastIndex(u[:end], "@"); at >= 0 {
			return redactedUserInfo + "@" + u[at+1:]
		}
	}
	return u
}
