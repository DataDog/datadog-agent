// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package telemetry

import "net/url"

// RedactURL returns u with any password in its user info replaced, so it can be
// recorded in telemetry. Empty input stays empty; unparseable input is reported
// as "invalid" rather than recorded verbatim.
func RedactURL(u string) string {
	if u == "" {
		return ""
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return "invalid"
	}
	return parsed.Redacted()
}
