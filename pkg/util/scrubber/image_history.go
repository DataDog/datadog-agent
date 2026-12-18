// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scrubber

import (
	"regexp"
	"strconv"
	"strings"
)

const imageHistoryCreatedByPrefix = "- createdBy: "

// Duplicated from pkg/redact/data_scrubber.go and comp/core/workloadmeta/impl/dump.go
// so pkg/util/scrubber stays dependency-free and server-side flare scrubbing
// (rapid-flare) can redact container image layer history for Agents < 7.86.2.
var (
	imageHistorySensitiveWords = []string{
		"password", "passwd", "mysql_pwd",
		"access_token", "auth_token",
		"api_key", "apikey", "pwd",
		"secret", "credentials", "stripetoken",
		"access_key", "private_key",
		"community_string", "authkey", "auth_key", "privkey", "priv_key", "authentication_key", "privacy_key",
	}

	imageHistoryKnownSafeEnvVars = map[string]struct{}{
		"DD_AUTH_TOKEN_FILE_PATH": {},
	}

	imageHistoryCreatedByLineRegex = mustCompileShared(`^- createdBy: .+$`)

	// pairListPrefix matches the start of a KEY=value list in layer history:
	// "ARG K=V", "ENV K=V", "LABEL K=V" and "RUN |N K=V ... /bin/sh -c cmd",
	// where N is the number of build args.
	imageHistoryPairListPrefix = regexp.MustCompile(`^(?:/bin/sh -c #\(nop\)\s+)?(?:ARG|ENV|LABEL)\s|^(?:RUN )?\|(\d+)\s`)

	// pairKeyPattern matches a key in a KEY=value list. Values are unquoted and
	// can contain spaces, newlines or text that looks like a key.
	imageHistoryPairKeyPattern = regexp.MustCompile(`(?:^| )([^\s=]+)=`)

	// pemPattern matches PEM blocks, which are redacted whatever their name.
	imageHistoryPEMPattern = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]+-----(?:.*?-----END [A-Z0-9 ]+-----|.*)`)

	// shellPattern matches the default shells, which end the build args of a RUN step.
	imageHistoryShellPattern = regexp.MustCompile(`\s(?:/bin/sh -c|cmd /S /C)\s`)

	// commandKeyValuePattern matches KEY=value words in a shell command.
	imageHistoryCommandKeyValuePattern = regexp.MustCompile(`(^|\s)([^\s=]+)=("[^"]*"|'[^']*'|\S*)`)
)

func isSensitiveImageHistoryEnvVarName(name string) bool {
	if _, ok := imageHistoryKnownSafeEnvVars[name]; ok {
		return false
	}
	lowerName := strings.ToLower(name)
	for _, word := range imageHistorySensitiveWords {
		if strings.Contains(lowerName, word) {
			return true
		}
	}
	return lowerName == "token" || strings.HasSuffix(lowerName, "_token")
}

// ScrubImageHistoryCreatedBy redacts PEM blocks and sensitive build argument /
// ENV values from a container image layer's createdBy string (as dumped in
// workload-list.log).
func ScrubImageHistoryCreatedBy(createdBy string) string {
	createdBy = imageHistoryPEMPattern.ReplaceAllString(createdBy, defaultReplacement)
	start, end, pairs := imageHistoryPairListBounds(createdBy)
	return scrubImageHistoryCommand(createdBy[:start]) +
		scrubImageHistoryPairList(createdBy[start:end], pairs) +
		scrubImageHistoryCommand(createdBy[end:])
}

func scrubImageHistoryCreatedByLine(line []byte) []byte {
	s := string(line)
	if !strings.HasPrefix(s, imageHistoryCreatedByPrefix) {
		return line
	}
	return []byte(imageHistoryCreatedByPrefix + ScrubImageHistoryCreatedBy(strings.TrimPrefix(s, imageHistoryCreatedByPrefix)))
}

func imageHistoryPairListBounds(createdBy string) (int, int, int) {
	loc := imageHistoryPairListPrefix.FindStringSubmatchIndex(createdBy)
	if loc == nil {
		return 0, 0, 0
	}
	start, end, pairs := loc[1], len(createdBy), 0
	if loc[2] >= 0 {
		pairs, _ = strconv.Atoi(createdBy[loc[2]:loc[3]])
		if shell := imageHistoryShellPattern.FindStringIndex(createdBy[start:]); shell != nil {
			end = start + shell[0]
		}
	}
	return start, end, pairs
}

func scrubImageHistoryPairList(list string, pairs int) string {
	keys := imageHistoryPairKeyPattern.FindAllStringSubmatchIndex(list, -1)
	ambiguous := len(keys) > 1 && len(keys) != pairs
	var sb strings.Builder
	last := 0
	for i, key := range keys {
		valueStart, valueEnd := key[1], len(list)
		if i+1 < len(keys) && !ambiguous {
			valueEnd = keys[i+1][0]
		}
		value := list[valueStart:valueEnd]
		// Preserve values already partially masked by an earlier replacer (e.g. AWS AKIA************XXXX).
		if valueStart == valueEnd || strings.Contains(value, "****") || !isSensitiveImageHistoryEnvVarName(list[key[2]:key[3]]) {
			continue
		}
		sb.WriteString(list[last:valueStart])
		sb.WriteString(defaultReplacement)
		last = valueEnd
		if ambiguous {
			break
		}
	}
	sb.WriteString(list[last:])
	return sb.String()
}

func scrubImageHistoryCommand(command string) string {
	return imageHistoryCommandKeyValuePattern.ReplaceAllStringFunc(command, func(match string) string {
		groups := imageHistoryCommandKeyValuePattern.FindStringSubmatch(match)
		prefix, key, value := groups[1], groups[2], groups[3]
		if value == "" || strings.Contains(value, "****") || !isSensitiveImageHistoryEnvVarName(key) {
			return match
		}
		return prefix + key + "=" + defaultReplacement
	})
}
