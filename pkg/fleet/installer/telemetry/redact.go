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
	// Without a scheme, "user:pass@host:port" parses as scheme "user" with an
	// opaque "pass@host:port", so the credentials are not in parsed.User.
	if at := strings.LastIndex(parsed.Opaque, "@"); at >= 0 {
		return redactedUserInfo + "@" + parsed.Opaque[at+1:]
	}
	return u
}
