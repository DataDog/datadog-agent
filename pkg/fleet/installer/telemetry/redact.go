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

func hasSchemeOrAuthority(u string) bool {
	if strings.HasPrefix(u, "//") {
		return true
	}
	if i := strings.Index(u, "://"); i >= 0 {
		return !strings.ContainsAny(u[:i], "/?#")
	}
	return false
}

// RedactURL returns u with any user info replaced, so it can be recorded in
// telemetry. The whole user info is replaced, not only the password, because
// tokens are often passed as the user name. Empty input stays empty; input that
// cannot be parsed is reported as "invalid" rather than recorded verbatim.
func RedactURL(u string) string {
	if u == "" {
		return ""
	}
	// Without a scheme, url.Parse misparses or rejects valid authorities:
	// "10.0.0.1:3128" and "[::1]:3128" fail to parse, "user:pass@host:port"
	// parses as scheme "user", and "token@host/path" parses as a path.
	// Prepending "//" lets url.Parse treat the leading segment as an authority.
	toParse := u
	prepended := false
	if !hasSchemeOrAuthority(u) {
		toParse = "//" + u
		prepended = true
	}
	parsed, err := url.Parse(toParse)
	if err != nil {
		return "invalid"
	}
	if parsed.User != nil {
		parsed.User = url.User(redactedUserInfo)
		redacted := parsed.String()
		if prepended {
			return strings.TrimPrefix(redacted, "//")
		}
		return redacted
	}
	return u
}
