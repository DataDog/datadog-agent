// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package client

import (
	"strconv"
	"strings"

	gnmipb "github.com/openconfig/gnmi/proto/gnmi"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
)

// CompilePath compiles a profile selector into protocol-native ordered
// elements; see config.ParsePath for the accepted syntax.
func CompilePath(value string, bindings map[string]string) (*gnmipb.Path, error) {
	parsed, err := config.ParsePath(value, bindings)
	if err != nil {
		return nil, err
	}
	path := &gnmipb.Path{Origin: parsed.Origin, Elem: make([]*gnmipb.PathElem, 0, len(parsed.Elem))}
	for _, elem := range parsed.Elem {
		path.Elem = append(path.Elem, &gnmipb.PathElem{Name: elem.Name, Key: elem.Key})
	}
	return path, nil
}

type pathElement struct {
	name string
	keys map[string]string
}

type normalizedPath struct {
	origin   string
	target   string
	elements []pathElement
}

func normalizedPathFromGNMIPath(path *gnmipb.Path) normalizedPath {
	if path == nil {
		return normalizedPath{}
	}

	elements := make([]pathElement, 0, len(path.GetElem()))
	for _, elem := range path.GetElem() {
		elements = append(elements, pathElement{
			name: elem.GetName(),
			keys: cloneKeys(elem.GetKey()),
		})
	}
	return normalizedPath{
		origin:   path.GetOrigin(),
		target:   path.GetTarget(),
		elements: elements,
	}
}

func (p normalizedPath) id() string {
	if elements, ok := p.openConfigElements(); ok {
		p.elements = elements
	}
	var builder strings.Builder
	builder.WriteString("origin=")
	builder.WriteString(strconv.Quote(p.origin))
	builder.WriteString(",target=")
	builder.WriteString(strconv.Quote(p.target))
	for _, elem := range p.elements {
		builder.WriteByte('/')
		builder.WriteString(strconv.Quote(elem.name))
		builder.WriteByte('{')
		builder.WriteString(formatQuotedKeys(elem.keys))
		builder.WriteByte('}')
	}
	return builder.String()
}

func (p normalizedPath) cacheKey() CacheKey {
	segments := make([]string, 0, len(p.elements))
	for _, elem := range p.elements {
		segments = append(segments, elem.name)
	}
	keys := make(map[string]string)
	elements := p.elements
	if p.origin == "" && len(elements) > 0 && elements[0].name == "openconfig" && len(elements[0].keys) == 0 {
		elements = elements[1:]
	}
	var elementKeys []map[string]string
	for _, elem := range p.elements {
		for name, value := range elem.keys {
			keys[name] = value
		}
	}
	if len(keys) == 0 {
		keys = nil
	} else {
		elementKeys = make([]map[string]string, len(elements))
		for i, elem := range elements {
			elementKeys[i] = cloneKeys(elem.keys)
		}
	}
	if len(segments) == 0 && p.origin == "" {
		return CacheKey{Keys: keys}
	}
	path := "/" + strings.Join(segments, "/")
	if p.origin != "" {
		path = p.origin + ":" + path
	}
	return CacheKey{Path: path, Keys: keys, ElementKeys: elementKeys}
}

func (p normalizedPath) matchesPrefix(prefix normalizedPath) bool {
	if p.origin != prefix.origin {
		return false
	}
	if prefix.target != "" && p.target != prefix.target {
		return false
	}
	if elements, ok := p.openConfigElements(); ok {
		if prefixElements, prefixOK := prefix.openConfigElements(); prefixOK {
			p.elements, prefix.elements = elements, prefixElements
		}
	}
	if len(prefix.elements) > len(p.elements) {
		return false
	}
	for i, prefixElem := range prefix.elements {
		elem := p.elements[i]
		if elem.name != prefixElem.name {
			return false
		}
		for name, value := range prefixElem.keys {
			if elem.keys[name] != value {
				return false
			}
		}
	}
	return true
}

// openConfigElements is the same finite compatibility surface used by lookup,
// applied structurally for update identity and subtree deletion. Origins are
// deliberately not rewritten, so originless deletes remain origin-scoped.
func (p normalizedPath) openConfigElements() ([]pathElement, bool) {
	if p.origin != "" && p.origin != "openconfig" {
		return nil, false
	}
	elements := p.elements
	if p.origin == "" && len(elements) > 0 && elements[0].name == "openconfig" && len(elements[0].keys) == 0 {
		elements = elements[1:]
	}
	out := make([]pathElement, len(elements))
	for i, elem := range elements {
		if module, local, qualified := splitModuleQualifiedName(elem.name); qualified {
			if module != "openconfig" && !strings.HasPrefix(module, "openconfig-") {
				return nil, false
			}
			elem.name = local
		}
		out[i] = elem
	}
	if len(out) == 0 || !isOpenConfigRootSegment(out[0].name) {
		return nil, false
	}
	return out, true
}

func cacheKeyFromGNMIPath(path *gnmipb.Path) CacheKey {
	return normalizedPathFromGNMIPath(path).cacheKey()
}

func joinGNMIPaths(prefix, path *gnmipb.Path) *gnmipb.Path {
	joined := &gnmipb.Path{}
	if prefix != nil {
		joined.Origin = prefix.GetOrigin()
		joined.Target = prefix.GetTarget()
		joined.Elem = append(joined.Elem, prefix.GetElem()...)
	}
	if path != nil {
		if path.GetOrigin() != "" {
			joined.Origin = path.GetOrigin()
		}
		if path.GetTarget() != "" {
			joined.Target = path.GetTarget()
		}
		joined.Elem = append(joined.Elem, path.GetElem()...)
	}
	return joined
}

// SelectorKey compiles a configured selector to its cache path and predicates.
// Wildcard predicates remain wildcards; callers decide whether to require an
// exact key set (Get) or select matching samples (reporting).
func SelectorKey(value string) (CacheKey, error) {
	path, err := CompilePath(value, nil)
	if err != nil {
		return CacheKey{}, err
	}
	return cacheKeyFromGNMIPath(path), nil
}

// PathAliases retains the historical finite OpenConfig compatibility surface.
// Raw module-qualified names are always preserved. Native origins never acquire
// aliases, and only OpenConfig module qualifiers can be elided for compatibility.
func PathAliases(value string) []string {
	path, err := CompilePath(value, nil)
	if err != nil {
		return []string{value}
	}
	raw := cacheKeyFromGNMIPath(path).Path
	aliases := []string{raw}
	elements, ok := normalizedPathFromGNMIPath(path).openConfigElements()
	if !ok {
		return aliases
	}
	segments := make([]string, 0, len(elements))
	for _, elem := range elements {
		segments = append(segments, elem.name)
	}
	local := "/" + strings.Join(segments, "/")
	for _, alias := range []string{"openconfig:" + local, "/openconfig" + local, local} {
		if alias != raw {
			aliases = append(aliases, alias)
		}
	}
	return aliases
}

func subscribePathFromMetric(metric config.MetricConfig) (*gnmipb.Path, error) {
	return CompilePath(metric.Path, metric.SubscriptionKeys())
}
