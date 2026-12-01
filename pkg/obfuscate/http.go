// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package obfuscate

import (
	"net/url"
	"strings"
)

// obfuscateUserInfo returns a URL string that obfuscates any userinfo by setting url.User to nil.
func obfuscateUserInfo(val string) string {
	u, err := url.Parse(val)
	if err != nil {
		return stripUserInfo(val)
	}
	u.User = nil
	return u.String()
}

// stripUserInfo removes the userinfo from val without parsing it, for strings
// that url.Parse rejects (for example an invalid port or a bad percent escape).
// The rest of the string is returned unchanged.
func stripUserInfo(val string) string {
	start := strings.Index(val, "//")
	if start < 0 {
		return val
	}
	// Only a scheme (or nothing) may precede the "//", otherwise it is
	// part of a path or query and there is no authority.
	if pre := val[:start]; pre != "" && (!strings.HasSuffix(pre, ":") || strings.ContainsAny(pre, "/?#")) {
		return val
	}
	start += 2
	rest := val[start:]
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	at := strings.LastIndexByte(rest[:end], '@')
	if at < 0 {
		return val
	}
	return val[:start] + rest[at+1:]
}

// ObfuscateURLString obfuscates the given URL. It must be a valid URL.
func (o *Obfuscator) ObfuscateURLString(val string) string {
	if !o.opts.HTTP.RemoveQueryString && !o.opts.HTTP.RemovePathDigits {
		// nothing to do
		return obfuscateUserInfo(val)
	}
	u, err := url.Parse(val)
	if err != nil {
		// should not happen for valid URLs, but better obfuscate everything
		// rather than expose sensitive information when this option is on.
		return "?"
	}
	u.User = nil
	if o.opts.HTTP.RemoveQueryString && u.RawQuery != "" {
		u.ForceQuery = true // add the '?'
		u.RawQuery = ""
	}
	if o.opts.HTTP.RemovePathDigits {
		segs := strings.Split(u.Path, "/")
		var changed bool
		for i, seg := range segs {
			for _, ch := range []byte(seg) {
				if ch >= '0' && ch <= '9' {
					// we can not set the question mark directly here because the url
					// package will escape it into %3F, so we use this placeholder and
					// replace it further down.
					segs[i] = "/REDACTED/"
					changed = true
					break
				}
			}
		}
		if changed {
			u.Path = strings.Join(segs, "/")
		}
	}
	return strings.ReplaceAll(u.String(), "/REDACTED/", "?")
}
