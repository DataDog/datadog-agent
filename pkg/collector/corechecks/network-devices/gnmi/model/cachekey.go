// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package model holds the plain data types shared between the gNMI client, the
// gNMI component interface and the check. It has no gRPC or protobuf
// dependency, so importing it does not pull the client into every build.
package model

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// CacheKey identifies a cached value by normalized path and gNMI path keys.
type CacheKey struct {
	Path string
	// Keys is the legacy last-occurrence projection, used for metric tags.
	Keys map[string]string
	// ElementKeys preserves ordered, segment-scoped identity. Positions follow
	// CompilePath elements (the legacy synthetic OpenConfig wrapper is omitted).
	// Nil remains supported for older snapshots with unambiguous flat keys.
	ElementKeys []map[string]string
}

// Identity returns a stable string that uniquely identifies the key: the path,
// the legacy key projection and the ordered, segment-scoped element keys. Use it
// where a comparable value is needed, for example as a map key.
func (k CacheKey) Identity() string {
	return k.cacheKey()
}

func (k CacheKey) cacheKey() string {
	return strconv.Quote(k.Path) + "{" + FormatQuotedKeys(k.Keys) + "}" + k.elementKeysID()
}

// String returns a stable string representation for logging and debugging.
func (k CacheKey) String() string {
	return fmt.Sprintf("%s{%s}", k.Path, k.KeysIdentity())
}

// KeysIdentity distinguishes repeated same-named keys without changing legacy
// identities for the common case where each key name occurs only once.
func (k CacheKey) KeysIdentity() string {
	seen := make(map[string]bool)
	for _, keys := range k.ElementKeys {
		for name := range keys {
			if seen[name] {
				return "scoped:" + k.elementKeysID()
			}
			seen[name] = true
		}
	}
	return FormatKeys(k.Keys)
}

func (k CacheKey) elementKeysID() string {
	var id strings.Builder
	for i, keys := range k.ElementKeys {
		if len(keys) > 0 {
			fmt.Fprintf(&id, "[%d{%s}]", i, FormatQuotedKeys(keys))
		}
	}
	return id.String()
}

// MatchesSelectorKeys applies predicates at their ordered schema elements.
// An older flat snapshot cannot prove a selector with repeated key names.
func (k CacheKey) MatchesSelectorKeys(selector CacheKey) bool {
	seen := make(map[string]bool)
	for i, predicates := range selector.ElementKeys {
		for name, value := range predicates {
			actual, exists := k.Keys[name]
			if len(k.ElementKeys) > 0 {
				exists = false
				if i < len(k.ElementKeys) {
					actual, exists = k.ElementKeys[i][name]
				}
			} else if seen[name] {
				return false
			}
			seen[name] = true
			if !exists || (value != "*" && actual != value) {
				return false
			}
		}
	}
	return true
}

// MatchesLookupKeys merges caller keys with selector predicates. Caller keys
// retain their legacy meaning (the last occurrence); predicates bind parents
// at their own positions. Every sample key must be accounted for, and callers
// cannot override a conflicting literal predicate.
func (k CacheKey) MatchesLookupKeys(selector CacheKey, caller map[string]string) bool {
	if !k.MatchesSelectorKeys(selector) {
		return false
	}
	for name, value := range caller {
		if actual, exists := k.Keys[name]; !exists || actual != value {
			return false
		}
	}
	if len(k.ElementKeys) == 0 {
		for name := range k.Keys {
			if _, supplied := caller[name]; !supplied {
				if _, bound := selector.Keys[name]; !bound {
					return false
				}
			}
		}
		return true
	}
	last := make(map[string]int)
	for i, keys := range k.ElementKeys {
		for name := range keys {
			last[name] = i
		}
	}
	for i, keys := range k.ElementKeys {
		for name := range keys {
			if i < len(selector.ElementKeys) {
				if _, bound := selector.ElementKeys[i][name]; bound {
					continue
				}
			}
			if _, supplied := caller[name]; !supplied || last[name] != i {
				return false
			}
		}
	}
	return true
}

func FormatKeys(keys map[string]string) string {
	return formatKeysWith(keys, false)
}

func FormatQuotedKeys(keys map[string]string) string {
	return formatKeysWith(keys, true)
}

func formatKeysWith(keys map[string]string, quoted bool) string {
	if len(keys) == 0 {
		return ""
	}

	names := make([]string, 0, len(keys))
	for name := range keys {
		names = append(names, name)
	}
	sort.Strings(names)

	parts := make([]string, 0, len(names))
	for _, name := range names {
		value := keys[name]
		if quoted {
			name = strconv.Quote(name)
			value = strconv.Quote(value)
		}
		parts = append(parts, name+"="+value)
	}
	return strings.Join(parts, ",")
}
