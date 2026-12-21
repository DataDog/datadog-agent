// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scrubber

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/bits"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/DataDog/datadog-agent/pkg/util/secret"
)

var (
	// DefaultScrubber is the scrubber used by the package-level cleaning functions.
	//
	// It includes a set of agent-specific replacers.  It can scrub DataDog App
	// and API keys, passwords from URLs, and multi-line PEM-formatted TLS keys and
	// certificates.  It contains special handling for YAML-like content (with
	// lines of the form "key: value") and can scrub passwords, tokens, and SNMP
	// community strings in such content.
	//
	// See default.go for details of these replacers.
	DefaultScrubber = &Scrubber{}

	defaultReplacement = "********"

	// dynamicReplacers are replacers added at runtime. New Replacer can be added through configuration or by the
	// secrets package for example.
	dynamicReplacers      = []Replacer{}
	dynamicReplacersMutex = sync.Mutex{}

	// defaultVersion is the first version of the agent scrubber.
	// https://github.com/DataDog/datadog-agent/pull/9618
	defaultVersion = parseVersion("7.33.0")

	// sharedRegexps holds the regexps compiled by mustCompileShared, by pattern
	sharedRegexps sync.Map
)

func init() {
	AddDefaultReplacers(DefaultScrubber)
}

// mustCompileShared compiles pattern once per process. A Regexp is safe for concurrent use, so the scrubbers built
// with AddDefaultReplacers share the regexps of their replacers instead of each compiling its own.
func mustCompileShared(pattern string) *regexp.Regexp {
	if re, ok := sharedRegexps.Load(pattern); ok {
		return re.(*regexp.Regexp)
	}
	re, _ := sharedRegexps.LoadOrStore(pattern, regexp.MustCompile(pattern))
	return re.(*regexp.Regexp)
}

// AddDefaultReplacers to a scrubber. This is called automatically for
// DefaultScrubber, but can be used to initialize other, custom scrubbers with
// the default replacers. The replacers are built for each scrubber, as some of
// them call back into it, but their regexps are compiled once per process.
func AddDefaultReplacers(scrubber *Scrubber) {
	delaFallbackReplacer := Replacer{
		Regex:       mustCompileShared(`(?i)(\bfallback\s*=\s*)[^,\]]*`),
		Hints:       []string{"DELA["},
		Repl:        []byte(`${1}********`),
		LastUpdated: parseVersion("7.84.0"),
	}
	hintedAPIKeyReplacer := Replacer{
		// If hinted, mask the value regardless if it doesn't match 32-char hexadecimal string
		Regex: mustCompileShared(`(api_?key=)\b[a-zA-Z0-9]+([a-zA-Z0-9]{4})\b`),
		Hints: []string{"api_key", "apikey"},
		Repl:  []byte(`$1****************************$2`),

		LastUpdated: defaultVersion,
	}
	hintedAPPKeyReplacer := Replacer{
		// If hinted, mask the value regardless if it doesn't match 40-char hexadecimal string
		Regex: mustCompileShared(`(ap(?:p|plication)_?key=)\b[a-zA-Z0-9]+([a-zA-Z0-9]{4})\b`),
		Hints: []string{"app_key", "appkey", "application_key"},
		Repl:  []byte(`$1************************************$2`),

		LastUpdated: defaultVersion,
	}
	prefixedAPPKeyReplacer := Replacer{
		Regex: mustCompileShared(`ddapp_[a-zA-Z0-9_]{30}([a-zA-Z0-9_]{4})`),
		Hints: []string{"ddapp_"},
		Repl:  []byte(`************************************$1`),

		LastUpdated: parseVersion("7.78.5"),
	}

	// Custom OIDC delegated-auth proof: "oidc-" + a JWS compact token (RFC 7515). Hostnames such as
	// oidc-a.b.example.com share the shape, so only redact when the first part is a JWS header.
	oidcProofReplacer := Replacer{
		Regex:    mustCompileShared(`\boidc-[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]{16,}\.[A-Za-z0-9_-]*`),
		Hints:    []string{"oidc-"},
		ReplFunc: scrubOIDCProof,

		LastUpdated: parseVersion("7.87.0"),
	}

	// replacers are check one by one in order. We first try to scrub 64 bytes token, keeping the last 5 digit. If
	// the token has a different size we scrub it entirely.
	hintedBearerReplacer := Replacer{
		Regex: mustCompileShared(`\bBearer [a-fA-F0-9]{59}([a-fA-F0-9]{5})\b`),
		Hints: []string{"Bearer"},
		Repl:  []byte(`Bearer ***********************************************************$1`),

		// https://github.com/DataDog/datadog-agent/pull/12338
		LastUpdated: parseVersion("7.38.0"),
	}
	// For this one we match any characters
	hintedBearerInvalidReplacer := Replacer{
		Regex: mustCompileShared(`\bBearer\s+[^*]+\b`),
		Hints: []string{"Bearer"},
		Repl:  []byte("Bearer " + defaultReplacement),

		// https://github.com/DataDog/datadog-agent/pull/23448
		LastUpdated: parseVersion("7.53.0"),
	}

	apiKeyReplacerYAML := Replacer{
		Regex: mustCompileShared(`(\-|\:|,|\[|\{)(\s+)?\b[a-fA-F0-9]{28}([a-fA-F0-9]{4})\b`),
		Repl:  []byte(`$1$2"****************************$3"`),

		// https://github.com/DataDog/datadog-agent/pull/12605
		LastUpdated: parseVersion("7.39.0"),
	}
	apiKeyReplacer := Replacer{
		Regex: mustCompileShared(`\b[a-fA-F0-9]{28}([a-fA-F0-9]{4})\b`),
		Repl:  []byte(`****************************$1`),

		LastUpdated: defaultVersion,
	}
	appKeyReplacerYAML := Replacer{
		Regex: mustCompileShared(`(\-|\:|,|\[|\{)(\s+)?\b[a-fA-F0-9]{36}([a-fA-F0-9]{4})\b`),
		Repl:  []byte(`$1$2"************************************$3"`),

		// https://github.com/DataDog/datadog-agent/pull/12605
		LastUpdated: parseVersion("7.39.0"),
	}
	appKeyReplacer := Replacer{
		Regex: mustCompileShared(`\b[a-fA-F0-9]{36}([a-fA-F0-9]{4})\b`),
		Repl:  []byte(`************************************$1`),

		LastUpdated: defaultVersion,
	}
	rcAppKeyReplacer := Replacer{
		Regex: mustCompileShared(`\bDDRCM_[A-Z0-9]+([A-Z0-9]{5})\b`),
		Repl:  []byte(`***********************************$1`),

		// https://github.com/DataDog/datadog-agent/pull/14681
		LastUpdated: parseVersion("7.42.0"),
	}

	// URI Generic Syntax
	// https://tools.ietf.org/html/rfc3986
	uriPasswordReplacer := Replacer{
		Hints: []string{"@"}, // regex cannot match without it, so skipping spares a backtracking scan
		Regex: mustCompileShared(`(?i)([a-z][a-z0-9+-.]+://|\b)([^:\s]+):([^\s|"]+)@`),
		Repl:  []byte(`$1$2:********@`),

		// https://github.com/DataDog/datadog-agent/pull/32503
		LastUpdated: parseVersion("7.62.0"),
	}

	yamlPasswordReplacer := matchYAMLKeyPart(
		`(pass(word)?|pwd)`,
		[]string{"pass", "pwd"},
		[]byte(`$1 "********"`),
	)
	yamlPasswordReplacer.LastUpdated = parseVersion("7.70.2")
	passwordReplacer := Replacer{
		// this regex has three parts:
		// * key: case-insensitive, optionally quoted (pass | password | pswd | pwd), not anchored to match on args like --mysql_password= etc.
		// * separator: (= or :) with optional opening quote we don't want to match as part of the password
		// * password string: alphanum + special chars except quotes and semicolon
		Regex: mustCompileShared(`(?i)([\"\']?(?:pass(?:word)?|pswd|pwd)[\"\']?)((?:=| = |: )[\"\']?)([0-9A-Za-z#!$%&()*+,\-./:<=>?@[\\\]^_{|}~]+)`),
		// replace the 3rd capture group (password string) with ********
		Repl: []byte(`$1$2********`),

		// https://github.com/DataDog/datadog-agent/pull/43188
		LastUpdated: parseVersion("7.73.1"),
	}
	tokenReplacer := matchYAMLKeyEnding(
		`_?(token|jwt)`,
		[]string{"token", "jwt"},
		[]byte(`$1 "********"`),
	)
	tokenReplacer.LastUpdated = parseVersion("7.78.0") // https://github.com/DataDog/datadog-agent/pull/48017

	secretReplacer := matchYAMLKeyEnding(
		`_secret(_id)?`,
		[]string{"secret", "secret_id"},
		[]byte(`$1 "********"`),
	)
	secretReplacer.LastUpdated = parseVersion("7.78.0") // https://github.com/DataDog/datadog-agent/pull/48017

	accessKeyReplacer := matchYAMLKeyEnding(
		`access_key`,
		[]string{"access_key"},
		[]byte(`$1 "********"`),
	)
	accessKeyReplacer.LastUpdated = parseVersion("7.78.0") // https://github.com/DataDog/datadog-agent/pull/48017

	// OAuth credentials scrubbers for continuous_ai_netsuite and similar integrations
	consumerKeyAndTokenIDReplacer := matchYAMLKey(
		`(consumer_key|token_id)`,
		[]string{"consumer_key", "token_id"},
		[]byte(`$1 "********"`),
	)
	consumerKeyAndTokenIDReplacer.LastUpdated = parseVersion("7.70.0") // https://github.com/DataDog/datadog-agent/pull/40345

	snmpReplacer := matchYAMLKey(
		`(community_string|auth_?[Kk]ey|priv_?[Kk]ey|community|authentication_key|privacy_key|Authorization|authorization)`,
		[]string{"community_string", "authKey", "authkey", "auth_key", "privKey", "privkey", "priv_key", "community", "authentication_key", "privacy_key", "Authorization", "authorization"},
		[]byte(`$1 "********"`),
	)
	snmpReplacer.LastUpdated = parseVersion("7.64.0") // https://github.com/DataDog/datadog-agent/pull/33742
	snmpMultilineReplacer := matchYAMLKeyWithListValue(
		"(community_strings)",
		"community_strings",
		[]byte(`$1 "********"`),
	)
	snmpMultilineReplacer.LastUpdated = parseVersion("7.34.0") // https://github.com/DataDog/datadog-agent/pull/10305

	// Scoped to scanning_rules: every rule key is scrubbed unless explicitly allowed.
	scanningRulesYaml := matchYAMLOnly(`^scanning_rules$`, func(data any) any {
		scrubber.walk(&data, "", func(key string, _ string, _ any) (bool, any) {
			switch key {
			// ADD rule info that can be shown
			case "id", "license":
				return false, nil
			}
			return true, defaultReplacement
		})
		return data
	})
	scanningRulesYaml.LastUpdated = parseVersion("7.85.0") // https://github.com/DataDog/datadog-agent/pull/56761

	// Single-line YAML text, e.g. integration.Config.Dump in the scheduling trace log.
	scanningRulesPatternReplacer := Replacer{
		Regex:       mustCompileShared(`(\bpattern\s*:)\s+.+`),
		Hints:       []string{"scanning_rules"},
		Repl:        []byte(`$1 "********"`),
		LastUpdated: parseVersion("7.85.0"), // https://github.com/DataDog/datadog-agent/pull/56761
	}
	certReplacer := Replacer{
		/*
		   Try to match as accurately as possible. RFC 7468's ABNF
		   Backreferences are not available in go, so we cannot verify
		   here that the BEGIN label is the same as the END label.
		*/
		Regex: mustCompileShared(`-----BEGIN (?:.*)-----[A-Za-z0-9=\+\/\s]*-----END (?:.*)-----`),
		Hints: []string{"BEGIN"},
		Repl:  []byte(`********`),

		LastUpdated: defaultVersion,
	}

	// The following replacers works on YAML object only

	apiKeyYaml := matchYAMLOnly(
		`api[-_]?key`,
		func(data interface{}) interface{} {
			if apiKey, ok := data.(string); ok {
				apiKey := strings.TrimSpace(apiKey)
				if apiKey == "" {
					return ""
				}
				apiKey = scrubber.ScrubLine(apiKey)
				return HideKeyExceptLastChars(apiKey)
			}
			return defaultReplacement
		},
	)
	apiKeyYaml.LastUpdated = parseVersion("7.44.0") // https://github.com/DataDog/datadog-agent/pull/15707

	appKeyYaml := matchYAMLOnly(
		`ap(?:p|plication)[-_]?key`,
		func(data interface{}) interface{} {
			if appKey, ok := data.(string); ok {
				appKey := strings.TrimSpace(appKey)
				if appKey == "" {
					return ""
				}
				return HideKeyExceptLastChars(appKey)
			}
			return defaultReplacement
		},
	)
	appKeyYaml.LastUpdated = parseVersion("7.44.0") // https://github.com/DataDog/datadog-agent/pull/15707

	// additional_endpoints has two schemas in the codebase:
	//
	//   Format A: map[string][]string keyed by endpoint URL
	//     - Top-level  `additional_endpoints`, `process_config.additional_endpoints`, etc.
	//     - Sub-values are endpoint URLs
	//     - Each URL maps to an array of API keys
	//
	//   Format B: []map[string]interface{} a list of structured endpoints with well-defined fields
	//     - Fields include `api_key` which should be scrubbed, and `host`, `port`, etc. which shouldn't
	//     - Used by `logs_config.additional_endpoints`
	//
	// For A we scrub all leaf nodes aggressively. For B we re-enter the scrubber on the subtree so
	// the existing key-based replacers (apiKeyYaml, passwordReplacer, ...) handle the sensitive
	// fields (just api_key right now, maybe more in the future) while preserving host / port / etc.
	//
	// (We have to manually recurse in the case of Format B because otherwise matching the top-level
	//  additional-endpoints key would cause the YAML parser to skip all subnodes).
	additionalEndpointsYaml := Replacer{
		YAMLKeyRegex: mustCompileShared(`^(orchestrator_)?additional_endpoints$`),
		processValueAtPath: func(data any, path string) any {
			switch data.(type) {
			case map[string]interface{}, map[interface{}]interface{}:
				return scrubAllLeafValues(data)
			case []interface{}:
				wrapped := data
				scrubber.scrubDataObjAt(&wrapped, path)
				return wrapped
			}
			return data
		},
		LastUpdated: parseVersion("7.86.0"),
	}

	privateActionRunnerYaml := Replacer{
		YAMLKeyRegex: mustCompileShared(`^private_action_runner$`),
		processValueAtPath: func(data any, path string) any {
			wrapped := data
			scrubber.scrubDataObjAt(&wrapped, path)
			scrubPrivateActionRunnerCredentialValues(wrapped)
			return wrapped
		},
		LastUpdated: parseVersion("7.85.0"),
	}

	// HTTP header-style API keys with "key" suffix
	httpHeaderKeyReplacer := matchYAMLKeyPrefixSuffix(
		`x-`,
		`key`,
		[]string{"x-api-key", "x-dreamfactory-api-key", "x-functions-key", "x-lz-api-key", "x-octopus-apikey", "x-pm-partner-key", "x-rapidapi-key", "x-sungard-idp-api-key", "x-vtex-api-appkey", "x-seel-api-key", "x-goog-api-key", "x-sonar-passcode"},
		[]byte(`$1 "********"`),
	)
	httpHeaderKeyReplacer.LastUpdated = parseVersion("7.70.2")

	// HTTP header-style API keys with "token" suffix
	httpHeaderTokenReplacer := matchYAMLKeyPrefixSuffix(
		`x-`,
		`token`,
		[]string{"x-auth-token", "x-rundeck-auth-token", "x-consul-token", "x-datadog-monitor-token", "x-vault-token", "x-vtex-api-apptoken", "x-static-token"},
		[]byte(`$1 "********"`),
	)
	httpHeaderTokenReplacer.LastUpdated = parseVersion("7.70.2")

	// HTTP header-style API keys with "auth" suffix
	httpHeaderAuthReplacer := matchYAMLKeyPrefixSuffix(
		`x-`,
		`auth`,
		[]string{"x-auth", "x-stratum-auth"},
		[]byte(`$1 "********"`),
	)
	httpHeaderAuthReplacer.LastUpdated = parseVersion("7.70.2")

	// HTTP header-style API keys with "secret" suffix
	httpHeaderSecretReplacer := matchYAMLKeyPrefixSuffix(
		`x-`,
		`secret`,
		[]string{"x-api-secret", "x-ibm-client-secret", "x-chalk-client-secret"},
		[]byte(`$1 "********"`),
	)
	httpHeaderSecretReplacer.LastUpdated = parseVersion("7.70.2")

	// Exact key matches for specific API keys and auth tokens
	exactKeyReplacer := matchYAMLKey(
		`(auth-tenantid|authority|cainzapp-api-key|cms-svc-api-key|dd-api-key|lodauth|sec-websocket-key|statuskey|cookie|private-token|kong-admin-token|accesstoken|session_token)`,
		[]string{"auth-tenantid", "authority", "cainzapp-api-key", "cms-svc-api-key", "dd-api-key", "lodauth", "sec-websocket-key", "statuskey", "cookie", "private-token", "kong-admin-token", "accesstoken", "session_token"},
		[]byte(`$1 "********"`),
	)
	exactKeyReplacer.LastUpdated = parseVersion("7.70.2")

	// Private key replacer (for instance private action runner)
	privateKeyReplacer := matchYAMLKeyEnding(
		`private_key`,
		[]string{"private_key"},
		[]byte(`$1 "********"`),
	)
	privateKeyReplacer.LastUpdated = parseVersion("7.76.0")

	// AWS credentials. Based on the Kingfisher AWS rules the Datadog laptop secret scanner uses. They show up as
	// environment variables (`ENV AWS_SECRET_ACCESS_KEY=...`) in workload-list.log, on command lines
	// (`--conf spark.hadoop.fs.s3a.secret.key=...`) and in JSON or YAML.
	//
	// The value of a key that names an AWS secret is masked no matter what it looks like. At most one quote opens
	// it, so that the quotes of an empty value aren't taken for an opening quote and the syntax after them for the
	// value. An unquoted value ends at a closing bracket or an `&`, which then stay in place, unless it is a whole
	// ENC[] pattern, kept when ENC[] patterns are preserved.
	awsSecretKeyNameReplacer := Replacer{
		Regex: mustCompileShared(`(?i)(` + awsSecretKeyNames + `[\\"']*\s*(?::|=>|=)\s*(?:\\*["'])?)(?:ENC\[[^\]\n]*\]|[^\s"'\\,;&)\]}]+)`),
		// matched against the lowercased key of data objects, see compileYAMLKeyRegex
		YAMLKeyRegex: compileYAMLKeyRegex(awsSecretKeyNames),
		// the key names are matched in any case, so are the hints
		Hints:           []string{"secret", "session", "security"},
		hintsIgnoreCase: true,
		Repl:            []byte(`${1}` + defaultReplacement),
		LastUpdated:     parseVersion("7.88.0"),
	}
	// A key name can also be followed by its value after whitespace only, as in a legacy Dockerfile
	// `ENV AWS_SESSION_TOKEN <token>` or a `--aws-session-token <token>` flag, after which the value is masked no
	// matter what it looks like. Prose also follows key names with whitespace (`AWS_SECRET_ACCESS_KEY is not set`),
	// so after a bare key name only values that look like a credential are masked.
	awsSecretKeyNameSpaceReplacer := Replacer{
		Regex:           awsSecretKeyNameSpaceRegex,
		Hints:           awsSecretKeyNameReplacer.Hints,
		hintsIgnoreCase: true,
		ReplFunc:        scrubAWSSecretKeyNameSpace,
		LastUpdated:     parseVersion("7.88.0"),
	}
	// Access key IDs are not actually secret, but they make the secret next to them easy to find and use. The
	// prefix is retained to identify the key type, and the last 4 characters are kept to identify the key.
	awsAccessKeyIDReplacer := Replacer{
		Regex:       mustCompileShared(`\b(` + awsAccessKeyIDPrefixes + `)[A-Z2-7]{12}([A-Z2-7]{4})\b`),
		Hints:       awsAccessKeyIDPrefixHints,
		Repl:        []byte(`${1}************${2}`),
		LastUpdated: parseVersion("7.88.0"),
	}
	// A secret access key is 40 base64 characters. As such strings are common, only those shortly after an AWS
	// keyword or an access key ID are masked, like Kingfisher's kingfisher.aws.2 rule does. The regex matches from
	// the first keyword to the end of the line, so that one keyword can apply to several secrets.
	awsSecretAccessKeyReplacer := Replacer{
		Regex: awsSecretAccessKeyLineRegex,
		// the keywords are matched in any case, so are the hints. The access key ID prefixes are not, but their
		// hints in any case only make the regex run on a few more lines.
		Hints:           []string{"aws", "amazon", "amzn", "a3t", "akia", "agpa", "aida", "aroa", "aipa", "anpa", "anva", "asia"},
		hintsIgnoreCase: true,
		// a match runs to the end of the line, so an ENC[] pattern in it must not keep the secrets before it
		replFuncKeepingENC: scrubAWSSecretAccessKeys,
		LastUpdated:        parseVersion("7.88.0"),
	}

	imageHistoryCreatedByReplacer := Replacer{
		Regex:       imageHistoryBlockRegex,
		Hints:       []string{imageHistoryCreatedByPrefix},
		ReplFunc:    scrubImageHistoryBlocks,
		LastUpdated: parseVersion("7.88.0"),
	}

	singleLineReplacers := []Replacer{
		delaFallbackReplacer,
		hintedAPIKeyReplacer,
		hintedAPPKeyReplacer,
		prefixedAPPKeyReplacer,
		oidcProofReplacer,
		hintedBearerReplacer,
		hintedBearerInvalidReplacer,
		httpHeaderKeyReplacer,
		httpHeaderTokenReplacer,
		httpHeaderAuthReplacer,
		httpHeaderSecretReplacer,
		exactKeyReplacer,
		privateKeyReplacer,
		// before the other value replacers so they mask a whole secret, and the key name one first so the others
		// don't mask part of a value it masks whole
		awsSecretKeyNameReplacer,
		awsSecretKeyNameSpaceReplacer,
		awsAccessKeyIDReplacer,
		awsSecretAccessKeyReplacer,
		apiKeyReplacerYAML,
		apiKeyReplacer,
		appKeyReplacerYAML,
		appKeyReplacer,
		rcAppKeyReplacer,
		uriPasswordReplacer,
		yamlPasswordReplacer,
		passwordReplacer,
		tokenReplacer,
		consumerKeyAndTokenIDReplacer,
		secretReplacer,
		accessKeyReplacer,
		snmpReplacer,
		scanningRulesYaml,
		scanningRulesPatternReplacer,
		apiKeyYaml,
		appKeyYaml,
		additionalEndpointsYaml,
		privateActionRunnerYaml,
	}
	dynamicReplacersMutex.Lock()
	defer dynamicReplacersMutex.Unlock()

	// The JSON forms of the key replacers come first, so that they mask a whole JSON value before another
	// replacer rewrites a part of it, like the API key one adding quotes in an escaped JSON string. A key
	// replacer and its JSON form share a hint slot, so their hints are looked for once. The JSON forms of the
	// keys added by AddStrippedKeys come first too.
	for _, replacer := range dynamicReplacers {
		if replacer.jsonOnly {
			scrubber.AddReplacer(SingleLine, replacer)
		}
	}
	hintSlot := 0
	for i, replacer := range singleLineReplacers {
		if replacer.jsonKey != "" {
			hintSlot++
			singleLineReplacers[i].hintSlot = hintSlot
			jsonReplacer := matchJSONKey(replacer.jsonKey, replacer.Hints)
			jsonReplacer.hintSlot = hintSlot
			scrubber.AddReplacer(SingleLine, jsonReplacer)
		}
	}
	for _, replacer := range singleLineReplacers {
		scrubber.AddReplacer(SingleLine, replacer)
	}

	for _, replacer := range []Replacer{
		snmpMultilineReplacer,
		imageHistoryCreatedByReplacer,
		certReplacer,
	} {
		scrubber.AddReplacer(MultiLine, replacer)
	}

	for _, r := range dynamicReplacers {
		if !r.jsonOnly {
			scrubber.AddReplacer(SingleLine, r)
		}
	}
}

// Yaml helpers produce replacers that work on both a yaml object (aka map[interface{}]interface{}) and on a serialized
// YAML string.

// compileYAMLKeyRegex lowercases pattern because data-object scrubbing matches YAMLKeyRegex against strings.ToLower(key).
// Patterns must not rely on uppercase regexp syntax such as \S or \W.
func compileYAMLKeyRegex(pattern string) *regexp.Regexp {
	return mustCompileShared(strings.ToLower(pattern))
}

func matchYAMLKeyPart(part string, hints []string, repl []byte) Replacer {
	return Replacer{
		Regex:        mustCompileShared(fmt.Sprintf(`(\s*(\w|_|-)*%s(\w|_|-)*\s*:)\s+.+`, part)),
		YAMLKeyRegex: compileYAMLKeyRegex(part),
		Hints:        hints,
		Repl:         repl,
		jsonKey:      jsonKeyChars + `(?:` + part + `)` + jsonKeyChars,
	}
}

func matchYAMLKey(key string, hints []string, repl []byte) Replacer {
	return Replacer{
		Regex:        mustCompileShared(fmt.Sprintf(`(\s*%s\s*:)\s+.+`, key)),
		YAMLKeyRegex: compileYAMLKeyRegex(fmt.Sprintf(`^%s$`, key)),
		Hints:        hints,
		Repl:         repl,
		jsonKey:      `(?:` + key + `)`,
	}
}

func matchYAMLKeyEnding(ending string, hints []string, repl []byte) Replacer {
	return Replacer{
		Regex:        mustCompileShared(fmt.Sprintf(`(^\s*(\w|_|-)*%s\s*:)\s+.+`, ending)),
		YAMLKeyRegex: compileYAMLKeyRegex(fmt.Sprintf(`^.*%s$`, ending)),
		Hints:        hints,
		Repl:         repl,
		jsonKey:      jsonKeyChars + `(?:` + ending + `)`,
	}
}

func matchYAMLKeyPrefixSuffix(prefix, suffix string, hints []string, repl []byte) Replacer {
	return Replacer{
		Regex:        mustCompileShared(fmt.Sprintf(`(\s*%s(\w|_|-)*%s\s*:)\s+.+`, prefix, suffix)),
		YAMLKeyRegex: compileYAMLKeyRegex(fmt.Sprintf(`^%s.*%s$`, prefix, suffix)),
		Hints:        hints,
		Repl:         repl,
		jsonKey:      prefix + jsonKeyChars + suffix,
	}
}

// JSON helpers produce the replacer of a YAML helper key written in JSON text, `"key": value`, or in JSON escaped
// inside a JSON string, `\"key\": value`, like an environment variable that holds a JSON object. The YAML line
// regexes don't match there, as the key is quoted. The key is matched as a whole, like YAMLKeyRegex does.

// jsonKeyChars matches any part of a JSON key
const jsonKeyChars = `[^"\\]*`

// The JSON values matchJSONKey masks
const (
	jsonString = `"(?:[^"\\]|\\.)*"`
	// A JSON string escaped inside a JSON string, ended by `\"`. Inside it, `\\\"` is a quote, `\\\\` a backslash and
	// `\\n` another escape of the inner JSON, while `\n` or `\u0026` is an escape added by the outer JSON.
	jsonEscapedString = `\\"(?:[^"\\]|\\\\\\\\|\\\\\\"|\\\\[^"\\]|\\[^"\\])*\\"`
	// jsonValue is a string, raw or escaped, a number or a boolean. Arrays are not masked, as their elements have no
	// keys; the keys inside objects have their own replacers.
	jsonValue = `(?:` + jsonString + `|` + jsonEscapedString + `|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?|true|false)`
)

func matchJSONKey(key string, hints []string) Replacer {
	return Replacer{
		Regex:       mustCompileShared(`(?:"(?:` + key + `)"|\\"(?:` + key + `)\\")\s*:\s*` + jsonValue),
		Hints:       hints,
		ReplFunc:    maskJSONValue,
		LastUpdated: parseVersion("7.88.0"),
		jsonOnly:    true,
	}
}

// holdsJSONKey tells if text may hold a JSON key, a quote followed by a colon with maybe spaces between them, so
// that most log lines skip the replacers of JSON keys at the cost of one pass, often a single quote search
func holdsJSONKey(text []byte) bool {
	for i := bytes.IndexByte(text, '"'); i >= 0; {
		j := i + 1
		for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
			j++
		}
		if j < len(text) && text[j] == ':' {
			return true
		}
		// the bytes before j are spaces, the next quote can't be among them
		next := bytes.IndexByte(text[j:], '"')
		if next < 0 {
			return false
		}
		i = j + next
	}
	return false
}

// maskJSONValue keeps the key of a matchJSONKey match and replaces its value, quoted like the key
func maskJSONValue(match []byte) []byte {
	escaped := match[0] == '\\'
	start := 1
	if escaped {
		start = 2
	}
	// a key never holds a quote, so the next quote closes it
	end := start + bytes.IndexByte(match[start:], '"')
	value := end + bytes.IndexByte(match[end:], ':') + 1
	for value < len(match) && (match[value] == ' ' || match[value] == '\t') {
		value++
	}
	masked := append([]byte{}, match[:value]...)
	if escaped {
		return append(masked, `\"`+defaultReplacement+`\"`...)
	}
	return append(masked, `"`+defaultReplacement+`"`...)
}

// This only works on a YAML object not on serialized YAML data
func matchYAMLOnly(key string, cb func(interface{}) interface{}) Replacer {
	return Replacer{
		YAMLKeyRegex: compileYAMLKeyRegex(key),
		ProcessValue: cb,
	}
}

// matchYAMLKeyWithListValue matches YAML keys with array values.
// caveat: doesn't work if the array contain nested arrays.
//
// Example:
//
//	key: [
//	 [a, b, c],
//	 def]
func matchYAMLKeyWithListValue(key string, hints string, repl []byte) Replacer {
	/*
		Example 1:
		  network_devices:
		  snmp_traps:
		  community_strings:
		  - 'pass1'
		  - 'pass2'

		Example 2:
		  network_devices:
		  snmp_traps:
		  community_strings: ['pass1', 'pass2']

		Example 3:
		  network_devices:
		  snmp_traps:
		  community_strings: [
		  'pass1',
		  'pass2']
	*/
	return Replacer{
		Regex: mustCompileShared(fmt.Sprintf(`(\s*%s\s*:)\s*(?:\n(?:\s+-\s+.*)*|\[(?:\n?.*?)*?\])`, key)),
		/*                                     -----------      ---------------  -------------
		                                       match key(s)     |                |
		                                                        match multiple   match anything
		                                                        lines starting   enclosed between `[` and `]`
		                                                        with `-`
		*/
		YAMLKeyRegex: compileYAMLKeyRegex(key),
		Hints:        []string{hints},
		Repl:         repl,
	}
}

// ScrubFile scrubs credentials from the given file, using the
// default scrubber.
func ScrubFile(filePath string) ([]byte, error) {
	return DefaultScrubber.ScrubFile(filePath)
}

// ScrubBytes scrubs credentials from the given slice of bytes,
// using the default scrubber.
func ScrubBytes(file []byte) ([]byte, error) {
	return DefaultScrubber.ScrubBytes(file)
}

// ScrubYaml scrubs credentials from the given YAML by loading the data and scrubbing the object instead of the
// serialized string, using the default scrubber.
func ScrubYaml(data []byte) ([]byte, error) {
	return DefaultScrubber.ScrubYaml(data)
}

// ScrubYamlPreserveStructure scrubs credentials from YAML while preserving
// key order and scalar styles, returning per-call secret declarations using the default scrubber.
// Some fields such as `additional_endpoints` may lose order. This is acceptable behavior,
// since this setting isn't really used too often, and already has some strange edge-cases
// we handle specially.
func ScrubYamlPreserveStructure(data []byte) ([]byte, []ConfigSecret, error) {
	return DefaultScrubber.ScrubYamlPreserveStructure(data)
}

// ScrubYamlString scrubs credentials from the given YAML string by loading the data and scrubbing the object instead of
// the serialized string, using the default scrubber.
func ScrubYamlString(data string) (string, error) {
	res, err := DefaultScrubber.ScrubYaml([]byte(data))
	if err != nil {
		return "", err
	}
	return string(res), nil
}

// ScrubJSON scrubs credentials from the given JSON by loading the data and scrubbing the object instead of the
// serialized string, using the default scrubber.
func ScrubJSON(data []byte) ([]byte, error) {
	return DefaultScrubber.ScrubJSON(data)
}

// ScrubJSONString scrubs credentials from the given JSON string by loading the data and scrubbing the object instead of
// the serialized string, using the default scrubber.
func ScrubJSONString(data string) (string, error) {
	res, err := ScrubJSON([]byte(data))
	if err != nil {
		return "", err
	}
	return string(res), nil
}

// ScrubString scrubs credentials from the given string, using the default scrubber.
func ScrubString(data string) (string, error) {
	res, err := DefaultScrubber.ScrubBytes([]byte(data))
	if err != nil {
		return "", err
	}
	return string(res), nil
}

// ScrubLine scrubs credentials from a single line of text, using the default
// scrubber.  It can be safely applied to URLs or to strings containing URLs.
// It does not run multi-line replacers, and should not be used on multi-line
// inputs.
func ScrubLine(url string) string {
	return DefaultScrubber.ScrubLine(url)
}

// ScrubDataObj scrubs credentials from the data interface by recursively walking over all the nodes
func ScrubDataObj(data *interface{}) {
	DefaultScrubber.ScrubDataObj(data)
}

// scrubAllLeafValues recursively walks data and replaces every leaf value with
// defaultReplacement while preserving the surrounding map and slice structure.
// Nil values are preserved so YAML round-trips don't materialize "********" in
// place of an absent value. ENC[] secret-backend placeholders are also preserved
// so they remain useful in flare output.
func scrubAllLeafValues(data interface{}) interface{} {
	switch v := data.(type) {
	case map[string]interface{}:
		for k, vv := range v {
			v[k] = scrubAllLeafValues(vv)
		}
		return v
	case map[interface{}]interface{}:
		for k, vv := range v {
			v[k] = scrubAllLeafValues(vv)
		}
		return v
	case []interface{}:
		for i, vv := range v {
			v[i] = scrubAllLeafValues(vv)
		}
		return v
	case nil:
		return nil
	case string:
		// Preserve ENC[] secret-backend placeholders, matching ScrubDataObj's
		// handling of ENC values elsewhere so flares keep useful diagnostics.
		if secret.IsEnc(v) {
			return v
		}
		return defaultReplacement
	default:
		return defaultReplacement
	}
}

func scrubPrivateActionRunnerCredentialValues(data interface{}) {
	updateMapValuesCaseInsensitive(data, "credentials", func(credentials interface{}) interface{} {
		updateMapValuesCaseInsensitive(credentials, "values", scrubAllLeafValues)
		return credentials
	})
}

// Update every matching key in place, preserving its spelling. Multiple case
// variants may coexist in the original config, and all must be scrubbed.
func updateMapValuesCaseInsensitive(data interface{}, key string, update func(interface{}) interface{}) {
	switch target := data.(type) {
	case map[string]interface{}:
		for k, value := range target {
			if strings.EqualFold(k, key) {
				target[k] = update(value)
			}
		}
	case map[interface{}]interface{}:
		for k, value := range target {
			if name, ok := k.(string); ok && strings.EqualFold(name, key) {
				target[k] = update(value)
			}
		}
	}
}

// HideKeyExceptLastChars replaces all characters in the key with "*", except
// for the last N characters, where N scales logarithmically with key length:
//   - ≤ 4 chars: fully replaced with defaultReplacement
//   - 5–7 chars: show last 1 char
//   - 8–15 chars: show last 2 chars
//   - 16–31 chars: show last 3 chars
//   - 32+ chars: show last 4 chars
//
// This avoids exposing a disproportionate share of shorter keys (e.g. 8–10 char
// third-party keys) while preserving enough suffix for identification on longer ones.
func HideKeyExceptLastChars(key string) string {
	n := visibleKeyChars(len(key))
	if n == 0 {
		return defaultReplacement
	}
	return strings.Repeat("*", len(key)-n) + key[len(key)-n:]
}

// visibleKeyChars returns how many trailing characters of a key of the given
// length should remain visible, clamped to [1, 4].
func visibleKeyChars(keyLen int) int {
	if keyLen <= 4 {
		return 0
	}
	// bits.Len(n) == floor(log2(n)) + 1 for n > 0
	n := bits.Len(uint(keyLen)) - 2
	return min(max(n, 1), 4)
}

// AddStrippedKeys adds to the set of YAML keys that will be recognized and have their values stripped. This modifies
// the DefaultScrubber directly and be added to any created scrubbers.
func AddStrippedKeys(strippedKeys []string) {
	// API and APP keys are already handled by default rules
	strippedKeys = slices.Clone(strippedKeys)
	strippedKeys = slices.DeleteFunc(strippedKeys, func(s string) bool {
		return s == "api_key" || s == "app_key"
	})

	if len(strippedKeys) > 0 {
		quotedKeys := make([]string, len(strippedKeys))
		for i, key := range strippedKeys {
			// regexp rejects patterns that are not valid UTF-8.
			quotedKeys[i] = regexp.QuoteMeta(strings.ToValidUTF8(key, "\uFFFD"))
		}
		replacer := matchYAMLKey(
			fmt.Sprintf("(%s)", strings.Join(quotedKeys, "|")),
			strippedKeys,
			[]byte(`$1 "********"`),
		)
		jsonReplacer := matchJSONKey(replacer.jsonKey, replacer.Hints)
		// We add the new replacers to the default scrubber and to the list of dynamicReplacers so any new
		// scubber will inherit them. The JSON replacer goes first, see AddDefaultReplacers. A new slice leaves the
		// replacers of a running scrub as they were.
		DefaultScrubber.singleLineReplacers = slices.Concat(
			[]Replacer{jsonReplacer}, DefaultScrubber.singleLineReplacers, []Replacer{replacer})
		dynamicReplacersMutex.Lock()
		dynamicReplacers = append(dynamicReplacers, replacer, jsonReplacer)
		dynamicReplacersMutex.Unlock()
	}
}

// GetStrippedKeys returns the paths of the settings whose values were scrubbed by ScrubDataObj (and so ScrubYaml and
// ScrubJSON) on the default scrubber.
func GetStrippedKeys() []string {
	return DefaultScrubber.GetStrippedKeys()
}

// ClearStrippedKeys forgets the keys recorded by the default scrubber.
func ClearStrippedKeys() {
	DefaultScrubber.ClearStrippedKeys()
}

const (
	// awsSecretKeyNames matches the names of the keys and variables that hold an AWS secret: AWS_SECRET_ACCESS_KEY,
	// aws_secret_key, secretAccessKey, AWS_SESSION_TOKEN, SessionToken, AWS_SECURITY_TOKEN, fs.s3a.secret.key, ... A
	// session token may have no AWS prefix, as in the SessionToken field of STS and SDK credentials. It is lowercase
	// so that it can also match the lowercased keys of data objects.
	awsSecretKeyNames = `(?:aws[_.-]?secret[_.-]?(?:access[_.-]?)?key|secret[_.-]?access[_.-]?key|(?:aws[_.-]?)?session[_.-]?token|aws[_.-]?security[_.-]?token|s3a[_.-]secret[_.-]key)`

	// awsAccessKeyIDPrefixes are the prefixes of AWS access key IDs: AKIA for long-term keys, ASIA for temporary ones,
	// and the prefixes of other IAM unique IDs Kingfisher also matches
	awsAccessKeyIDPrefixes = `A3T[A-Z0-9]|AKIA|AGPA|AIDA|AROA|AIPA|ANPA|ANVA|ASIA`

	// awsSecretKeywords matches an AWS keyword or an access key ID, after which a secret access key is masked
	awsSecretKeywords = `\b(?i:aws|amazon|amzn)|\b(?:` + awsAccessKeyIDPrefixes + `)`

	// awsSecretMaxDistance is the most characters between an awsSecretKeywords match and the delimiter before a
	// secret access key, from Kingfisher
	awsSecretMaxDistance = 64

	// awsSecretMaxDistanceBytes is the most bytes awsSecretMaxDistance characters take in UTF-8
	awsSecretMaxDistanceBytes = awsSecretMaxDistance * utf8.UTFMax

	// awsSecretNonDelimiters are the characters that can't be the delimiter before or after a secret access key, from
	// Kingfisher: the base64 characters of a secret, and characters that would make it part of a longer word
	awsSecretNonDelimiters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_+!@#$%^&*()]./"
)

var (
	awsAccessKeyIDPrefixHints = []string{"A3T", "AKIA", "AGPA", "AIDA", "AROA", "AIPA", "ANPA", "ANVA", "ASIA"}

	// awsSecretKeywordRegex finds the AWS keywords and access key IDs of a line
	awsSecretKeywordRegex = regexp.MustCompile(awsSecretKeywords)

	// awsSecretAccessKeyLineRegex matches a line from its first AWS keyword or access key ID, see
	// scrubAWSSecretAccessKeys
	awsSecretAccessKeyLineRegex = regexp.MustCompile(`(?:` + awsSecretKeywords + `)[^\n]*`)

	// awsSecretKeyNameSpaceRegex matches a key name that names an AWS secret, possibly after `--` or `ENV `
	// (captured), whitespace, and a value, optionally quoted, possibly with an escaped quote as in JSON. The value runs to the next whitespace, quote,
	// separator or bracket, so a secret is masked whole even when it has characters outside of base64. It doesn't
	// start with `-`, so that the next flag after a flag without a value is not taken for its value. A whole ENC[]
	// pattern is a value too, kept when ENC[] patterns are preserved.
	awsSecretKeyNameSpaceRegex = regexp.MustCompile(
		`((--|\b(?i:ENV)\s+)?(?i:` + awsSecretKeyNames + `)\s+(?:\\*["'])?)` +
			`(ENC\[[^\]\n]*\]|[^\s"'\\,;&()\[\]{}<>-][^\s"'\\,;&()\[\]{}<>]*)`)
)

// scrubAWSSecretKeyNameSpace masks the value of an awsSecretKeyNameSpaceRegex match. After a flag or an ENV
// instruction, any value is masked. After a bare key name, only a value that looks like a credential is: at least
// 16 characters (session tokens are hundreds of characters long, secret access keys 40), with upper and lower case
// letters, and a digit, `/` or `+`. Words like `RefreshCredentialsFailed` are left as is.
func scrubAWSSecretKeyNameSpace(match []byte) []byte {
	sub := awsSecretKeyNameSpaceRegex.FindSubmatchIndex(match)
	if sub == nil {
		return match
	}
	afterFlagOrENV := sub[4] >= 0
	value := match[sub[6]:sub[7]]
	if !afterFlagOrENV && (len(value) < 16 || !bytes.ContainsFunc(value, isASCIIUpper) ||
		!bytes.ContainsFunc(value, isASCIILower) || !bytes.ContainsAny(value, "0123456789/+")) {
		return match
	}
	masked := append([]byte{}, match[:sub[6]]...)
	masked = append(masked, defaultReplacement...)
	return append(masked, match[sub[7]:]...)
}

// scrubAWSSecretAccessKeys masks the secret access keys of a line that starts with an AWS keyword or an access key
// ID: runs of exactly 40 base64 characters between delimiters, at most awsSecretMaxDistance characters after one of
// the keywords of the line. Random secrets mix upper and lower case letters, so a run without both, like a
// lowercase path or a hexadecimal hash, is left as is. With keepENC, so is a run in an ENC[] pattern, a secret
// backend handle. The keywords and ENC[] patterns are visited in order along with the runs, in linear time.
func scrubAWSSecretAccessKeys(line []byte, keepENC bool) []byte {
	keywords := awsSecretKeywordRegex.FindAllIndex(line, -1)
	var encs [][]int
	if keepENC {
		encs = encPattern.FindAllIndex(line, -1)
	}
	nextKeyword, nextENC := 0, 0 // the first keyword and ENC[] pattern not before the current run
	lastKeywordEnd := -1         // the end of the last keyword before the current run, -1 if none
	var masked []byte
	copied := 0 // line[:copied] is in masked
	for i := 0; i < len(line); {
		if !isBase64Char(line[i]) {
			i++
			continue
		}
		start := i
		for i < len(line) && isBase64Char(line[i]) {
			i++
		}
		if start == 0 {
			continue
		}
		// the delimiter is a character, of one byte or more
		_, delimiterSize := utf8.DecodeLastRune(line[:start])
		delimiter := start - delimiterSize
		for nextKeyword < len(keywords) && keywords[nextKeyword][1] <= delimiter {
			lastKeywordEnd = keywords[nextKeyword][1]
			nextKeyword++
		}
		for nextENC < len(encs) && encs[nextENC][1] <= start {
			nextENC++
		}
		secret := line[start:i]
		if len(secret) != 40 || !isAWSSecretDelimiter(line[start-1]) ||
			(i < len(line) && !isAWSSecretDelimiter(line[i])) ||
			lastKeywordEnd < 0 || !withinAWSSecretDistance(line[lastKeywordEnd:delimiter]) ||
			(nextENC < len(encs) && encs[nextENC][0] <= start) ||
			!bytes.ContainsFunc(secret, isASCIIUpper) || !bytes.ContainsFunc(secret, isASCIILower) {
			continue
		}
		masked = append(masked, line[copied:start]...)
		masked = append(masked, defaultReplacement...)
		copied = i
	}
	if masked == nil {
		return line
	}
	return append(masked, line[copied:]...)
}

// withinAWSSecretDistance tells if between, the text between a keyword and the delimiter before a secret, is at most
// awsSecretMaxDistance characters long. It counts at most awsSecretMaxDistanceBytes bytes, so that it takes constant
// time per secret.
func withinAWSSecretDistance(between []byte) bool {
	if len(between) <= awsSecretMaxDistance {
		return true
	}
	return len(between) <= awsSecretMaxDistanceBytes && utf8.RuneCount(between) <= awsSecretMaxDistance
}

func isBase64Char(c byte) bool {
	return 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '+' || c == '/'
}

func isAWSSecretDelimiter(c byte) bool { return strings.IndexByte(awsSecretNonDelimiters, c) < 0 }

func isASCIIUpper(r rune) bool { return 'A' <= r && r <= 'Z' }
func isASCIILower(r rune) bool { return 'a' <= r && r <= 'z' }

func scrubOIDCProof(match []byte) []byte {
	header, _, _ := bytes.Cut(bytes.TrimPrefix(match, []byte("oidc-")), []byte("."))
	raw, err := base64.RawURLEncoding.DecodeString(string(header))
	if err != nil {
		return match
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields["alg"] == nil {
		return match
	}
	return []byte("oidc-" + defaultReplacement)
}
