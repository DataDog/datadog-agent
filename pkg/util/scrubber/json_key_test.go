// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scrubber

import (
	"bytes"
	"math/rand/v2"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The JSON key regexps the Go matchers replace, as main built them in c2093e95bff: the reference of the tests below
const (
	mainJSONKeyChars      = `[^"\\]*`
	mainJSONString        = `"(?:[^"\\]|\\.)*"`
	mainJSONEscapedString = `\\"(?:[^"\\]|\\\\\\\\|\\\\\\"|\\\\[^"\\]|\\[^"\\])*\\"`
	mainJSONValue         = `(?:` + mainJSONString + `|` + mainJSONEscapedString + `|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?|true|false)`
)

func mainJSONKeyRegexp(key string) *regexp.Regexp {
	return regexp.MustCompile(`(?:"(?:` + key + `)"|\\"(?:` + key + `)\\")\s*:\s*` + mainJSONValue)
}

// mainJSONKeyPatterns are the key patterns of the JSON replacers of main, in the order AddDefaultReplacers adds them
var mainJSONKeyPatterns = []string{
	`x-` + mainJSONKeyChars + `key`,
	`x-` + mainJSONKeyChars + `token`,
	`x-` + mainJSONKeyChars + `auth`,
	`x-` + mainJSONKeyChars + `secret`,
	`(?:(auth-tenantid|authority|cainzapp-api-key|cms-svc-api-key|dd-api-key|lodauth|sec-websocket-key|statuskey|cookie|private-token|kong-admin-token|accesstoken|session_token))`,
	mainJSONKeyChars + `(?:private_key)`,
	mainJSONKeyChars + `(?:(pass(word)?|pwd))` + mainJSONKeyChars,
	mainJSONKeyChars + `(?:_?(token|jwt))`,
	`(?:(consumer_key|token_id))`,
	mainJSONKeyChars + `(?:_secret(_id)?)`,
	mainJSONKeyChars + `(?:access_key)`,
	`(?:(community_string|auth_?[Kk]ey|priv_?[Kk]ey|community|authentication_key|privacy_key|Authorization|authorization))`,
}

// strippedTestKeys are keys AddStrippedKeys may get, including ones with characters the other rules never hold
var strippedTestKeys = []string{"foobar", `a"b`, `a\b`, "", "x\xffy", "pa.ss", "\uFFFDz"}

// manyStrippedTestKeys are enough keys for the matcher to index them. A key with a quote comes before the plain key it
// starts with, another after: the alternation order picks the first that matches.
var manyStrippedTestKeys = append([]string{`a": "b`, "a", "c", `c": "d`, "foobar", "foobar"}, strippedTestKeys...)

func init() {
	for i := range 20 {
		manyStrippedTestKeys = append(manyStrippedTestKeys, "key_"+strconv.Itoa(i))
	}
}

// jsonKeyRule pairs a Go matcher with the regexp of main it replaces
type jsonKeyRule struct {
	name    string
	matcher *jsonKeyMatcher
	regexp  *regexp.Regexp
}

// jsonKeyRules are the matchers of the default JSON replacers and of a stripped keys replacer, each with its regexp
func jsonKeyRules(t testing.TB) []jsonKeyRule {
	s := New()
	AddDefaultReplacers(s)
	var jsonReplacers []Replacer
	for _, r := range s.singleLineReplacers {
		if r.jsonOnly {
			jsonReplacers = append(jsonReplacers, r)
		}
	}
	// the JSON replacers of AddStrippedKeys come first, the default ones are the last
	require.GreaterOrEqual(t, len(jsonReplacers), len(mainJSONKeyPatterns))
	jsonReplacers = jsonReplacers[len(jsonReplacers)-len(mainJSONKeyPatterns):]
	var rules []jsonKeyRule
	for i, r := range jsonReplacers {
		require.NotNil(t, r.jsonMatcher, "JSON replacer %d has no Go matcher", i)
		rules = append(rules, jsonKeyRule{mainJSONKeyPatterns[i], r.jsonMatcher, mainJSONKeyRegexp(mainJSONKeyPatterns[i])})
	}
	few, many := strippedKeysRule("stripped keys", strippedTestKeys), strippedKeysRule("many stripped keys", manyStrippedTestKeys)
	require.Nil(t, few.matcher.plainKeyPositions, "a short list is tried key by key")
	require.NotNil(t, many.matcher.plainKeyPositions, "a long list is indexed")
	return append(rules, few, many)
}

// strippedKeysRule is the JSON key rule AddStrippedKeys builds for keys, with its regexp of main
func strippedKeysRule(name string, keys []string) jsonKeyRule {
	validKeys := make([]string, len(keys))
	quotedKeys := make([]string, len(keys))
	for i, key := range keys {
		validKeys[i] = strings.ToValidUTF8(key, "\uFFFD")
		quotedKeys[i] = regexp.QuoteMeta(validKeys[i])
	}
	return jsonKeyRule{
		name,
		newJSONKeyMatcher(jsonKeysAmong(validKeys...)),
		mainJSONKeyRegexp(`(?:(` + strings.Join(quotedKeys, "|") + `))`),
	}
}

// markMatch wraps a match, so that equal outputs mean equal match spans
func markMatch(match []byte) []byte {
	return append(append([]byte("[["), match...), "]]"...)
}

func assertSameAsRegexp(t testing.TB, rules []jsonKeyRule, in []byte) {
	for _, rule := range rules {
		want := rule.regexp.ReplaceAllFunc(in, markMatch)
		got := rule.matcher.ReplaceAllFunc(in, markMatch)
		if !bytes.Equal(want, got) {
			t.Fatalf("rule %s on %q:\nregexp:  %q\nmatcher: %q", rule.name, in, want, got)
		}
	}
}

func TestJSONKeyMatchersMatchLikeTheRegexps(t *testing.T) {
	rules := jsonKeyRules(t)
	for _, in := range []string{
		// keys of each rule, raw and escaped
		`{"x-api-key":"v","x-auth":"v","x-vault-token":1,"x-ibm-client-secret":true,"x-key":"v","x-ke":"v"}`,
		`{\"x-api-key\":\"v\",\"cookie\":\"c\",\"Cookie\":\"c\",\"private_key\":false,\"db_password\":\"p\"}`,
		`"auth_Key": "a", "authKey": 1, "auth_key": 2, "privkey": "p", "authorization": "b", "Authorization": "c"`,
		`"my_token": "t", "jwt": "j", "tokens": "t", "token_id": "i", "consumer_key": "c", "consumer_keys": "c"`,
		`"vault_secret_id": "s", "client_secret": "s", "secret": "s", "access_key": "k", "aws_access_key": "k"`,
		`"foobar": "f", "a\"b": "q", "a\b": "q", "": "e", "x\xffy": "u", "x\uFFFDy": "u", "pa.ss": "d", "paXss": "d"`,
		// values: strings with escapes, numbers, booleans, and broken ones
		`"password": "a\"b", "password": "a\\", "password": "a\` + "\n" + `b", "password": "unterminated`,
		`"password": 1.5e-3, "password": -2, "password": 1., "password": 1e, "password": -, "password": 0.5E+7x`,
		`"password": trueish, "password": tru, "password": false, "password": null, "password": [1], "password": {}`,
		`\"password\": \"a\\\"b\", \"password\": \"a\\\\b\", \"password\": \"a\\nb\", \"password\": \"a\\\x\"`,
		`\"password\": \"a\"b\", \"password\": \"a\\\\\\\"b\", \"password\": \"\", \"password\": \"a\\`,
		// separators: every \s, \v which is not one, no colon
		"\"password\"\t\n\f\r :\t\n\f\r \"v\", \"password\"\v: \"v\", \"password\" \"v\", \"password\":\v\"v\"",
		// keys around other quotes and backslashes
		`x"password": "v" "a" password": "v" \"password": "v" "password\": "v" ""password": "v"`,
		`{"value":"{\"password\":\"p\",\"k\":{\"token\":\"t\"}}"}`,
		`"password":"a""password":"b"\"password\":\"c\"`,
		"\"pass\xffword\": \"v\", \"password\": \"\xff\", \"password\": \"\\\xff\"",
		"\"x\xffy\": \"u\", \"x\uFFFDy\": \"u\", \"x\xff\xffy\": \"u\", \\\"x\xffy\\\": 1",
		// keys of the indexed list: the one with a quote wins over the plain key it starts with only when it comes first
		`"a": "b": 1, "c": "d": 1, "a": 1, "c": 2, "key_7": 1, "key_70": 2, \"key_19\": \"v\", "": 1, "foobar": 3`,
	} {
		assertSameAsRegexp(t, rules, []byte(in))
	}
}

func TestJSONKeyMatchersMaskLikeTheRegexps(t *testing.T) {
	// the same masks as the regexps on typical secrets
	s := New()
	AddDefaultReplacers(s)
	assert.Equal(t, `{"password":"********","port":5432}`, s.ScrubLine(`{"password":"hunter2","port":5432}`))
	assert.Equal(t, `{"env":"{\"api_token\":\"********\"}"}`, s.ScrubLine(`{"env":"{\"api_token\":\"t0k3n\"}"}`))
}

// jsonKeyTestTokens are the pieces of the generated inputs: JSON syntax, keys of the rules and near misses
var jsonKeyTestTokens = []string{
	`"`, `"`, `"`, `\"`, `\"`, `\\`, `\\\"`, `\\\\`, `\`, `:`, `:`, ` `, "\t", "\n", "\f", "\r", "\v", ",", "{", "}",
	"[", "0", "7", "-", ".", "e", "E", "+", "true", "tru", "false", "null", "\xff", "\uFFFD", "a", "x", "_",
	`":`, `": "`, `":"`, `\":`, `\": \"`, `\":\"`, "1e5", "2E+3", "4.5e-1", "6.", "\\\n",
	"password", "pass", "pwd", "pw", "my_token", "jwt", "tokens", "_secret", "_secret_id", "secret_ids",
	"access_key", "private_key", "consumer_key", "token_id", "auth_Key", "authKey", "community", "Authorization",
	"x-", "x-api-key", "x-key", "x-token", "x-auth", "x-secret", "cookie", "Cookie", "session_token", "foobar",
	`a"b`, `a\b`, "x\uFFFDy", "pa.ss", "c", `a": "b`, "key_7", "key_19",
}

func generateJSONKeyTestInput(rng *rand.Rand) []byte {
	var b bytes.Buffer
	for range 1 + rng.IntN(30) {
		b.WriteString(jsonKeyTestTokens[rng.IntN(len(jsonKeyTestTokens))])
	}
	return b.Bytes()
}

func TestJSONKeyMatchersOnGeneratedInputs(t *testing.T) {
	rules := jsonKeyRules(t)
	rng := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		assertSameAsRegexp(t, rules, generateJSONKeyTestInput(rng))
	}
}

func FuzzJSONKeyMatchers(f *testing.F) {
	rng := rand.New(rand.NewPCG(3, 4))
	for range 50 {
		f.Add(generateJSONKeyTestInput(rng))
	}
	rules := jsonKeyRules(f)
	f.Fuzz(func(t *testing.T, in []byte) {
		assertSameAsRegexp(t, rules, in)
	})
}
