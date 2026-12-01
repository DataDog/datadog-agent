// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build otlp

package ottl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	upstreamottl "github.com/open-telemetry/opentelemetry-collector-contrib/pkg/ottl"
	"github.com/valyala/fastjson"
	"go.opentelemetry.io/collector/component"
	"go.uber.org/zap"

	"github.com/DataDog/datadog-agent/comp/logs-library/processor/ottl/internal/ottlfuncs"
)

// OTTLCondition is an upstream OTTL predicate compiled for the Agent log context.
// Conditions are immutable after compilation and may be shared across pipelines.
type OTTLCondition = upstreamottl.Condition[*OTTLContext]

// OTTLStatement is an upstream OTTL masking statement for the Agent log context.
// jsonTarget records at compile time that the statement writes a JSON field
// rather than the whole body.
type OTTLStatement struct {
	*upstreamottl.Statement[*OTTLContext]
	jsonTarget bool
}

// ottlPath is the Agent's GetSetter for body and attributes paths. It keeps the
// parsed path so masking functions can reject unwritable targets at setup.
type ottlPath struct {
	isBody bool
	keys   []ottlJSONKey
	get    func(context.Context, *OTTLContext) (any, error)
	set    func(context.Context, *OTTLContext, any) error
}

func (p *ottlPath) Get(ctx context.Context, c *OTTLContext) (any, error) { return p.get(ctx, c) }

func (p *ottlPath) Set(ctx context.Context, c *OTTLContext, value any) error {
	return p.set(ctx, c, value)
}

// OTTLContext exposes a message body and JSON attributes to filters and masking statements.
// It parses JSON lazily, once per content version, and materializes only the values
// requested by a condition. It must not be used concurrently or retained by a rule.
type OTTLContext struct {
	parser   fastjson.Parser
	arena    fastjson.Arena
	content  []byte
	root     *fastjson.Value
	parseErr error
	parsed   bool
	body     string
	bodySet  bool

	// Scalar edits are shared by later conditions/statements. Serialization is deferred until bytes are needed.
	replacements      map[ottlJSONLocation]*fastjson.Value
	assigned          map[*fastjson.Value]string
	jsonDirty         bool
	revision          uint64
	canonical         bool
	duplicatesChecked bool
	duplicates        bool
}

var ottlContexts = sync.Pool{New: func() any { return &OTTLContext{} }}

// AcquireOTTLContext borrows a context for one message. The caller must release it.
func AcquireOTTLContext(content []byte) *OTTLContext {
	c := ottlContexts.Get().(*OTTLContext)
	c.Reset(content)
	return c
}

// ReleaseOTTLContext returns a context without retaining the original message.
func ReleaseOTTLContext(c *OTTLContext) {
	c.Reset(nil)
	ottlContexts.Put(c)
}

// Reset invalidates parsed attributes after a preceding rule changes the content.
// The parser's allocation arena is retained for reuse across messages.
func (c *OTTLContext) Reset(content []byte) {
	c.content = content
	c.root = nil
	c.parseErr = nil
	c.parsed = false
	c.body = ""
	c.bodySet = false
	c.jsonDirty = false
	c.revision = 0
	c.canonical = false
	c.duplicatesChecked = false
	c.duplicates = false
	clear(c.replacements)
	clear(c.assigned)
	c.arena.Reset()
}

func (c *OTTLContext) attributes() (*fastjson.Value, error) {
	if !c.parsed {
		c.parsed = true
		if !utf8.Valid(c.content) {
			// Logs often carry Latin-1 or truncated bytes. The encoder replaces
			// them with U+FFFD before intake anyway, so do it here rather than
			// dropping a masked message. The parser keeps references into this
			// buffer, so it must stay the context's content.
			c.content = bytes.ToValidUTF8(c.content, []byte("\uFFFD"))
			c.body = ""
			c.bodySet = false
		}
		c.root, c.parseErr = c.parser.ParseBytes(c.content)
		if c.parseErr == nil {
			// ParseBytes deliberately accepts malformed escapes and some non-JSON
			// numbers. Validate before a predicate can decide to drop a message.
			c.parseErr = fastjson.ValidateBytes(c.content)
		}
		if c.parseErr == nil {
			// The grammar check accepts unpaired surrogate escapes. fastjson
			// decodes those to U+FFFD, which merges distinct keys and can drop
			// fields when the object is re-serialized.
			c.parseErr = ottlCheckUnicode(c.content)
		}
		if c.parseErr == nil && c.root.Type() != fastjson.TypeObject {
			c.parseErr = errors.New("OTTL attributes require a JSON object")
		}
	}
	return c.root, c.parseErr
}

// ottlCheckUnicode rejects a \uD800-\uDFFF escape that is not part of a
// high+low pair. Raw bytes are already valid UTF-8 (see attributes).
// The content has already passed JSON validation, so a backslash always starts
// a valid escape; skipping two bytes steps over escaped backslashes.
func ottlCheckUnicode(content []byte) error {
	for i := 0; i < len(content); i++ {
		if content[i] != '\\' {
			continue
		}
		if i+1 < len(content) && content[i+1] != 'u' {
			i++
			continue
		}
		r, ok := ottlHexEscape(content, i)
		if !ok {
			continue
		}
		switch {
		case r >= 0xDC00 && r <= 0xDFFF:
			return errors.New("OTTL attributes contain an unpaired surrogate escape")
		case r >= 0xD800 && r <= 0xDBFF:
			low, ok := ottlHexEscape(content, i+6)
			if !ok || low < 0xDC00 || low > 0xDFFF {
				return errors.New("OTTL attributes contain an unpaired surrogate escape")
			}
			i += 11
		default:
			i += 5
		}
	}
	return nil
}

// ottlHexEscape decodes a \uXXXX escape at content[i:].
func ottlHexEscape(content []byte, i int) (rune, bool) {
	if i+6 > len(content) || content[i] != '\\' || content[i+1] != 'u' {
		return 0, false
	}
	n, err := strconv.ParseUint(string(content[i+2:i+6]), 16, 16)
	return rune(n), err == nil
}

// Register only the supported factories from the internal upstream subset.
// Importing upstream ottlfuncs would also retain unrelated package initializers.
func ottlFilterFunctions() map[string]upstreamottl.Factory[*OTTLContext] {
	return upstreamottl.CreateFactoryMap(
		ottlfuncs.NewIsMatchFactory[*OTTLContext](),
		ottlfuncs.NewHasPrefixFactory[*OTTLContext](),
		ottlfuncs.NewHasSuffixFactory[*OTTLContext](),
		ottlfuncs.NewIsStringFactory[*OTTLContext](),
		ottlfuncs.NewIsIntFactory[*OTTLContext](),
		ottlfuncs.NewIsDoubleFactory[*OTTLContext](),
		ottlfuncs.NewIsBoolFactory[*OTTLContext](),
		ottlfuncs.NewIsMapFactory[*OTTLContext](),
		ottlfuncs.NewIsListFactory[*OTTLContext](),
		ottlfuncs.NewLenFactory[*OTTLContext](),
		ottlfuncs.NewIntFactory[*OTTLContext](),
		ottlfuncs.NewDoubleFactory[*OTTLContext](),
		ottlfuncs.NewStringFactory[*OTTLContext](),
	)
}

func compileOTTLCondition(pattern string) (*OTTLCondition, error) {
	parser, err := upstreamottl.NewParser(ottlFilterFunctions(), parseOTTLPath, component.TelemetrySettings{Logger: zap.NewNop()})
	if err != nil {
		return nil, err
	}
	return parser.ParseCondition(pattern)
}

type ottlJSONKey struct {
	name    string
	index   int64
	isIndex bool
	dynamic upstreamottl.Getter[*OTTLContext]
}

// Locations distinguish shared fastjson boolean/null values in different fields.
type ottlJSONLocation struct {
	parent  *fastjson.Value
	name    string
	index   int64
	isIndex bool
}

func (key ottlJSONKey) location(parent *fastjson.Value) ottlJSONLocation {
	if key.isIndex {
		return ottlJSONLocation{parent: parent, index: key.index, isIndex: true}
	}
	return ottlJSONLocation{parent: parent, name: key.name}
}

func parseOTTLPath(path upstreamottl.Path[*OTTLContext]) (upstreamottl.GetSetter[*OTTLContext], error) {
	return parseOTTLPathMode(path, false)
}

func parseOTTLMaskPath(path upstreamottl.Path[*OTTLContext]) (upstreamottl.GetSetter[*OTTLContext], error) {
	return parseOTTLPathMode(path, true)
}

func parseOTTLPathMode(path upstreamottl.Path[*OTTLContext], writable bool) (upstreamottl.GetSetter[*OTTLContext], error) {
	if path.Name() == "log" && len(path.Keys()) == 0 && path.Next() != nil {
		path = path.Next()
	}
	if path.Next() != nil {
		return nil, fmt.Errorf("unsupported OTTL path %q: use bracket notation for JSON fields", path.String())
	}
	readOnly := func(context.Context, *OTTLContext, any) error {
		return errors.New("Agent OTTL filter paths are read-only")
	}
	if path.Name() == "body" && len(path.Keys()) == 0 {
		return &ottlPath{isBody: true, get: func(_ context.Context, c *OTTLContext) (any, error) {
			if !c.bodySet {
				c.body, c.bodySet = string(c.Content()), true
			}
			return c.body, nil
		}, set: func(ctx context.Context, c *OTTLContext, value any) error {
			if !writable {
				return readOnly(ctx, c, value)
			}
			return c.setBody(value)
		}}, nil
	}
	if path.Name() != "attributes" {
		return nil, fmt.Errorf("unsupported OTTL path %q: expected body or attributes", path.String())
	}
	keys := make([]ottlJSONKey, 0, len(path.Keys()))
	for _, key := range path.Keys() {
		// Literal keys are resolved at compilation; dynamic keys retain their getter.
		getter, err := key.ExpressionGetter(context.Background(), nil)
		if err != nil {
			return nil, err
		}
		if getter != nil {
			keys = append(keys, ottlJSONKey{dynamic: getter})
			continue
		}
		name, err := key.String(context.Background(), nil)
		if err != nil {
			return nil, err
		}
		if name != nil {
			keys = append(keys, ottlJSONKey{name: *name})
			continue
		}
		index, err := key.Int(context.Background(), nil)
		if err != nil {
			return nil, err
		}
		if index == nil {
			return nil, fmt.Errorf("unsupported key in OTTL path %q", path.String())
		}
		keys = append(keys, ottlJSONKey{index: *index, isIndex: true})
	}
	return &ottlPath{keys: keys, get: func(ctx context.Context, c *OTTLContext) (any, error) {
		value, err := c.jsonPathValue(ctx, keys)
		if err != nil {
			return nil, err
		}
		return c.ottlJSONValue(value)
	}, set: func(ctx context.Context, c *OTTLContext, value any) error {
		if !writable {
			return readOnly(ctx, c, value)
		}
		return c.setJSONValue(ctx, keys, value)
	}}, nil
}

func (key ottlJSONKey) resolve(ctx context.Context, c *OTTLContext) (ottlJSONKey, error) {
	if key.dynamic == nil {
		return key, nil
	}
	resolved, err := key.dynamic.Get(ctx, c)
	if err != nil {
		return key, err
	}
	switch k := resolved.(type) {
	case string:
		key.name, key.isIndex = k, false
	case int64:
		key.index, key.isIndex = k, true
	default:
		return key, fmt.Errorf("OTTL index must be a string or integer, got %T", resolved)
	}
	return key, nil
}

// Resolve scalar replacements as paths traverse the original parsed tree.
func (c *OTTLContext) jsonPathValue(ctx context.Context, keys []ottlJSONKey) (*fastjson.Value, error) {
	value, err := c.attributes()
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		if value == nil || value.Type() == fastjson.TypeNull {
			return nil, nil
		}
		key, err = key.resolve(ctx, c)
		if err != nil {
			return nil, err
		}
		child, err := ottlJSONChild(value, key)
		if err != nil {
			return nil, err
		}
		value = c.replacedChild(value, key, child)
	}
	return value, nil
}

func ottlJSONChild(value *fastjson.Value, key ottlJSONKey) (*fastjson.Value, error) {
	if key.isIndex {
		array, err := value.Array()
		if err != nil {
			return nil, err
		}
		if key.index < 0 || key.index >= int64(len(array)) {
			return nil, errors.New("OTTL array index out of bounds")
		}
		return array[key.index], nil
	}
	object, err := value.Object()
	if err != nil {
		return nil, err
	}
	// Object.Get returns the first duplicate; Agent paths use the last one.
	var result *fastjson.Value
	object.Visit(func(name []byte, candidate *fastjson.Value) {
		if string(name) == key.name {
			result = candidate
		}
	})
	return result, nil
}

func (c *OTTLContext) replacedChild(parent *fastjson.Value, key ottlJSONKey, value *fastjson.Value) *fastjson.Value {
	if replacement := c.replacements[key.location(parent)]; replacement != nil {
		return replacement
	}
	return value
}

// ottlJSONValue converts the value at an OTTL path. An integer that does not
// fit int64 is an error, so IDs are never silently rounded.
func (c *OTTLContext) ottlJSONValue(value *fastjson.Value) (any, error) {
	return c.ottlJSONValueAt(value, false)
}

// ottlJSONValueAt converts a JSON value. Values nested inside a converted object
// or list read integers beyond int64 as float64: a container is typically
// read for its type or shape (IsMap, Len), and failing on an unrelated
// descendant would make masking guards drop the whole record. Masking rewrites
// only edited fields, so untouched integer tokens keep their original bytes.
func (c *OTTLContext) ottlJSONValueAt(value *fastjson.Value, nested bool) (any, error) {
	if value == nil {
		return nil, nil
	}
	switch value.Type() {
	case fastjson.TypeNull:
		return nil, nil
	case fastjson.TypeString:
		return c.jsonString(value)
	case fastjson.TypeTrue:
		return true, nil
	case fastjson.TypeFalse:
		return false, nil
	case fastjson.TypeNumber:
		if n, err := value.Int64(); err == nil {
			return n, nil
		}
		// Never round a directly addressed integer ID through float64 just because
		// it exceeds int64.
		if !nested && !strings.ContainsAny(value.String(), ".eE") {
			return nil, errors.New("JSON integer exceeds the OTTL int64 range")
		}
		// fastjson's Float64 uses an approximate parser (3e-1 != 0.3) and turns
		// overflow into +Inf. Parse the raw text exactly and reject overflow.
		f, err := strconv.ParseFloat(value.String(), 64)
		if math.IsInf(f, 0) && nested {
			// Inside a parent read as a whole, an unrelated huge number must
			// not fail the read; it reads as ±Inf, as integers read as doubles.
			return f, nil
		}
		if err != nil || math.IsInf(f, 0) {
			return nil, errors.New("JSON number is outside the OTTL double range")
		}
		return f, nil
	case fastjson.TypeArray:
		array, _ := value.Array()
		result := make([]any, len(array))
		for i, v := range array {
			var err error
			result[i], err = c.ottlJSONValueAt(c.replacedChild(value, ottlJSONKey{index: int64(i), isIndex: true}, v), true)
			if err != nil {
				return nil, err
			}
		}
		return result, nil
	case fastjson.TypeObject:
		object, _ := value.Object()
		// Duplicate keys use the last value, as direct field access does. Shadowed
		// values are skipped rather than converted, so they cannot fail conversion.
		members := make(map[string]*fastjson.Value, object.Len())
		object.Visit(func(key []byte, v *fastjson.Value) {
			members[string(key)] = v
		})
		result := make(map[string]any, len(members))
		for key, v := range members {
			converted, err := c.ottlJSONValueAt(c.replacedChild(value, ottlJSONKey{name: key}, v), true)
			if err != nil {
				return nil, err
			}
			result[key] = converted
		}
		return result, nil
	default:
		return nil, fmt.Errorf("unsupported JSON value type %s", value.Type())
	}
}
