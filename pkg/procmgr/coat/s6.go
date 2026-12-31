// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package coat

import "strings"

// s6SvstatReportsUp parses s6-svstat output, such as "up (pid 453) 25 seconds" or
// "down (exitcode 0) 25 seconds, normally up". s6-svstat exits 0 in both cases.
func s6SvstatReportsUp(out string) bool {
	return strings.HasPrefix(strings.TrimSpace(out), "up ")
}
