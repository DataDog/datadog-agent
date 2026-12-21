// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package secret defines the syntax of 'ENC[...]' secret handles, and only that: the secrets component resolves the
// values it accepts, and the scrubber preserves them, so both use this single definition. Secret resolution itself
// belongs to comp/core/secrets.
//
// It is imported by low-level packages such as pkg/util/scrubber, so it must keep depending on the standard library
// only.
package secret

import "strings"

// ParseEnc returns true and the secret handle if str is an 'ENC[...]' secret handle, after trimming spaces and tabs.
// The handle is everything between "ENC[" and the final "]", and can hold any character.
func ParseEnc(str string) (bool, string) {
	str = strings.Trim(str, " \t")
	if strings.HasPrefix(str, "ENC[") && strings.HasSuffix(str, "]") {
		return true, str[4 : len(str)-1]
	}
	return false, ""
}

// IsEnc returns true if str is an 'ENC[...]' secret handle, see ParseEnc.
func IsEnc(str string) bool {
	isEnc, _ := ParseEnc(str)
	return isEnc
}
