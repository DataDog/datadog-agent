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

	// Matches from the first "- createdBy: " line to the end of the text so a
	// single linear pass can handle both single-line and multi-line createdBy
	// entries (such as inline/encrypted PEM blocks) without fragile lookaheads.
	imageHistoryBlockRegex = mustCompileShared(`(?m)^- createdBy: [\s\S]*$`)

	// Matches values already partially masked by awsAccessKeyIDReplacer (e.g. AKIA************MPLE).
	maskedAWSAccessKeyIDRegex = regexp.MustCompile(`^(?:` + awsAccessKeyIDPrefixes + `)\*{12}[A-Z2-7]{4}$`)

	// pairListPrefix matches the start of a KEY=value list in layer history:
	// "ARG K=V", "ENV K=V", "LABEL K=V" and "RUN |N K=V ... /bin/sh -c cmd",
	// where N is the number of build args.
	imageHistoryPairListPrefix = regexp.MustCompile(`^(?:/bin/sh -c #\(nop\)\s+)?(?:ARG|ENV|LABEL)\s|^(?:RUN )?\|(\d+)\s`)

	// pairKeyPattern matches a key in a KEY=value list. Values are unquoted and
	// can contain spaces, newlines or text that looks like a key.
	imageHistoryPairKeyPattern = regexp.MustCompile(`(?:^| )([^\s=]+)=`)

	// pemPattern matches PEM blocks (including encrypted PEM blocks), which are
	// redacted whatever their variable name.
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

func isAlreadyMaskedValue(value, token string) bool {
	return value == defaultReplacement || maskedAWSAccessKeyIDRegex.MatchString(token)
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

func scrubImageHistoryBlocks(content []byte) []byte {
	lines := strings.Split(string(content), "\n")
	var out strings.Builder
	out.Grow(len(content))

	for i := 0; i < len(lines); {
		if i > 0 {
			out.WriteByte('\n')
		}
		if !strings.HasPrefix(lines[i], imageHistoryCreatedByPrefix) {
			out.WriteString(lines[i])
			i++
			continue
		}

		// Accumulate multi-line createdBy entries (e.g. PEM blocks) until the
		// next workload-list History field or section delimiter. Keep blank
		// lines while inside a PEM block (encrypted PEMs have a blank line
		// between headers and base64 body).
		var block strings.Builder
		first := strings.TrimPrefix(lines[i], imageHistoryCreatedByPrefix)
		block.WriteString(first)
		inPEM := strings.LastIndex(first, "-----BEGIN ") > strings.LastIndex(first, "-----END ")
		i++
		for i < len(lines) && !isImageHistoryBoundaryLine(lines[i], inPEM) {
			block.WriteByte('\n')
			block.WriteString(lines[i])
			begin, end := strings.LastIndex(lines[i], "-----BEGIN "), strings.LastIndex(lines[i], "-----END ")
			if begin >= 0 || end >= 0 {
				inPEM = begin > end
			}
			i++
		}

		out.WriteString(imageHistoryCreatedByPrefix)
		out.WriteString(ScrubImageHistoryCreatedBy(block.String()))
	}

	return []byte(out.String())
}

func isImageHistoryBoundaryLine(line string, inPEM bool) bool {
	if line == "" {
		return !inPEM
	}
	return strings.HasPrefix(line, "- createdAt: ") ||
		strings.HasPrefix(line, "- author: ") ||
		strings.HasPrefix(line, "- createdBy: ") ||
		strings.HasPrefix(line, "- comment: ") ||
		strings.HasPrefix(line, "- emptyLayer: ") ||
		strings.HasPrefix(line, "=== ") ||
		strings.HasPrefix(line, "-----------")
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
	if pairs == 0 {
		trimmed := strings.TrimLeft(list, " \t")
		if sep := strings.IndexAny(trimmed, " \t="); sep > 0 && trimmed[sep] != '=' {
			return scrubSpaceSeparatedPair(list)
		}
	}
	keys := imageHistoryPairKeyPattern.FindAllStringSubmatchIndex(list, -1)
	ambiguous := len(keys) > 1 && len(keys) != pairs
	var sb strings.Builder
	last := 0
	for i, key := range keys {
		valueStart, valueEnd := key[1], len(list)
		tokenEnd := len(list)
		if i+1 < len(keys) {
			tokenEnd = keys[i+1][0]
			if !ambiguous {
				valueEnd = tokenEnd
			}
		}
		if valueStart == valueEnd || isAlreadyMaskedValue(list[valueStart:valueEnd], list[valueStart:tokenEnd]) || !isSensitiveImageHistoryEnvVarName(list[key[2]:key[3]]) {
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

// scrubSpaceSeparatedPair handles legacy Dockerfile "ENV KEY value" lines
// (without "=") recorded by classic Docker builders.
func scrubSpaceSeparatedPair(list string) string {
	trimmed := strings.TrimLeft(list, " \t")
	leading := list[:len(list)-len(trimmed)]
	sep := strings.IndexAny(trimmed, " \t")
	if sep <= 0 {
		return list
	}
	key := trimmed[:sep]
	rest := trimmed[sep:]
	value := strings.TrimLeft(rest, " \t")
	ws := rest[:len(rest)-len(value)]
	if value == "" || isAlreadyMaskedValue(value, value) || !isSensitiveImageHistoryEnvVarName(key) {
		return list
	}
	return leading + key + ws + defaultReplacement
}

func scrubImageHistoryCommand(command string) string {
	return imageHistoryCommandKeyValuePattern.ReplaceAllStringFunc(command, func(match string) string {
		groups := imageHistoryCommandKeyValuePattern.FindStringSubmatch(match)
		prefix, key, value := groups[1], groups[2], groups[3]
		if value == "" || isAlreadyMaskedValue(value, value) || !isSensitiveImageHistoryEnvVarName(key) {
			return match
		}
		return prefix + key + "=" + defaultReplacement
	})
}
