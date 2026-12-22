// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build otlp

package ottl

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/go-json-experiment/json/jsontext"
	upstreamottl "github.com/open-telemetry/opentelemetry-collector-contrib/pkg/ottl"
	"github.com/valyala/fastjson"
	"go.opentelemetry.io/collector/component"
	"go.uber.org/zap"

	"github.com/DataDog/datadog-agent/comp/logs-library/processor/ottl/internal/ottlfuncs"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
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
// Reading never rewrites the message: Content returns the original bytes until a
// rule edits them, even when attributes had to parse a repaired copy.
type OTTLContext struct {
	parser          fastjson.Parser
	arena           fastjson.Arena
	content         []byte
	repaired        []byte // scratch copy of content for parsing, see attributes; never returned
	root            *fastjson.Value
	parseErr        error
	parsed          bool
	body            string
	bodySet         bool
	localTags       []string
	loadTags        func() []string
	source, service string

	// Scalar edits are shared by later conditions/statements. Serialization is deferred until bytes are needed.
	replacements      map[ottlJSONLocation]*fastjson.Value
	assigned          map[*fastjson.Value]string
	jsonDirty         bool
	revision          uint64
	canonical         bool
	duplicatesChecked bool
	duplicates        bool
	// duplicateKeys is reused by hasDuplicateNames across messages.
	duplicateKeys [][]byte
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
// The parser's allocation arena and the repair buffer's capacity are retained for
// reuse across messages.
func (c *OTTLContext) Reset(content []byte) {
	c.content = content
	c.repaired = c.repaired[:0]
	c.root = nil
	c.parseErr = nil
	c.parsed = false
	c.body = ""
	c.bodySet = false
	c.localTags = nil
	c.loadTags = nil
	c.source, c.service = "", ""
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
		// One strict pass instead of fastjson's lenient ParseBytes plus separate
		// checks: ParseBytes accepts malformed escapes and some non-JSON numbers,
		// and decodes unpaired surrogate escapes to U+FFFD, which merges distinct
		// keys on re-serialization. jsontext follows RFC 7493, so it rejects those
		// and invalid UTF-8 as well. Duplicate names are allowed here: reads use the
		// last value, and JSON-field masks normalize them.
		source := c.content
		valid := jsontext.Value(source).IsValid(jsontext.AllowDuplicateNames(true))
		if !valid && startsLikeObject(source) {
			// Two defects leave a log's fields readable, so evaluate a repaired
			// copy rather than drop a masked message: Latin-1 or truncated bytes,
			// which the encoder replaces with U+FFFD before intake anyway, and raw
			// control characters such as a tab inside a string, which strict JSON
			// forbids but lenient producers write (fastjson's check accepted them).
			// Only the copy changes: this runs before anyone knows whether an edit
			// will happen, so rewriting c.content would change what body rules and
			// the final output see. A field edit writes the output from the parsed
			// tree, which is where the repairs reach it. The next message reuses
			// the copy's capacity after Reset (fastjson copies what it parses, so
			// nothing points into it).
			var changed bool
			c.repaired, changed = appendRepairedJSON(c.repaired[:0], source)
			if changed {
				source = c.repaired
				valid = jsontext.Value(source).IsValid(jsontext.AllowDuplicateNames(true))
			}
		}
		// The errors below are constants. fastjson's and jsontext's error texts
		// quote message bytes (and jsontext adds the JSON pointer, which holds key
		// names), yet the error reaches the Agent log and API callers.
		if !valid {
			c.parseErr = config.ErrOTTLNotJSON
			return nil, c.parseErr
		}
		root, err := c.parser.ParseBytes(source)
		switch {
		case err != nil:
			// jsontext accepted the text, so only fastjson's nesting limit can fail here.
			c.parseErr = errOTTLTooDeep
		case root.Type() != fastjson.TypeObject:
			c.parseErr = config.ErrOTTLNotJSON
		default:
			c.root = root
		}
	}
	return c.root, c.parseErr
}

// errOTTLTooDeep reports a valid JSON object nested deeper than fastjson parses.
var errOTTLTooDeep = errors.New("OTTL attributes nest JSON deeper than the parser supports")

// startsLikeObject reports whether text begins, after JSON whitespace, with the
// brace that opens an object. Only then can a repair make it a JSON object, so
// plain-text lines skip the repair pass.
func startsLikeObject(text []byte) bool {
	for _, b := range text {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		}
		return b == '{'
	}
	return false
}

// appendRepairedJSON appends src to dst with each run of invalid UTF-8 bytes
// replaced by one U+FFFD, as bytes.ToValidUTF8 does, and each raw control
// character inside a string escaped, into a caller-owned buffer so its capacity
// can be reused across messages. It reports whether it changed anything. Control
// characters outside strings stay as they are: tab, line feed and carriage return
// are whitespace there, and the others remain invalid.
func appendRepairedJSON(dst, src []byte) ([]byte, bool) {
	const hex = "0123456789abcdef"
	changed, inString, escaped, inInvalidRun := false, false, false, false
	for len(src) > 0 {
		r, size := utf8.DecodeRune(src)
		if r == utf8.RuneError && size == 1 {
			if !inInvalidRun {
				dst = utf8.AppendRune(dst, utf8.RuneError)
				inInvalidRun = true
			}
			changed, escaped = true, false
			src = src[1:]
			continue
		}
		inInvalidRun = false
		switch {
		case !inString:
			inString = r == '"'
		case escaped:
			escaped = false
		case r == '\\':
			escaped = true
		case r == '"':
			inString = false
		case r < ' ':
			switch r {
			case '\t':
				dst = append(dst, '\\', 't')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hex[r>>4], hex[r&0xf])
			}
			changed = true
			src = src[size:]
			continue
		}
		dst = append(dst, src[:size]...)
		src = src[size:]
	}
	return dst, changed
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
	return compileConditionWithPath(pattern, parseOTTLPath)
}

func compileConditionWithPath(pattern string, parsePath func(upstreamottl.Path[*OTTLContext]) (upstreamottl.GetSetter[*OTTLContext], error)) (*OTTLCondition, error) {
	parser, err := upstreamottl.NewParser(ottlFilterFunctions(), parsePath, component.TelemetrySettings{Logger: zap.NewNop()})
	if err != nil {
		return nil, err
	}
	return parser.ParseCondition(pattern)
}

// EndpointContext holds the read-only evaluation state for one record.
type EndpointContext = OTTLContext

// AcquireEndpointContext borrows content until ReleaseEndpointContext. Conditions do not change it.
func AcquireEndpointContext(content []byte, loadTags func() []string, source, service string) *EndpointContext {
	c := AcquireOTTLContext(content)
	c.loadTags, c.source, c.service = loadTags, source, service
	return c
}

// ReleaseEndpointContext clears the borrowed record and returns the context to its pool.
func ReleaseEndpointContext(c *EndpointContext) { ReleaseOTTLContext(c) }

// CompileEndpointCondition compiles a read-only condition for a Logs destination.
func CompileEndpointCondition(pattern string) (func(*EndpointContext) (bool, error), error) {
	condition, err := compileConditionWithPath(pattern, parseEndpointPath)
	if err != nil {
		return nil, err
	}
	return func(c *EndpointContext) (bool, error) { return condition.Eval(context.Background(), c) }, nil
}

func parseEndpointPath(path upstreamottl.Path[*OTTLContext]) (upstreamottl.GetSetter[*OTTLContext], error) {
	if path.Name() != "agent" {
		return parseOTTLPath(path)
	}
	keys := path.Keys()
	if path.Next() != nil || len(keys) == 0 || len(keys) > 2 {
		return nil, fmt.Errorf("invalid Agent metadata path")
	}
	field, err := keys[0].String(context.Background(), nil)
	if err != nil || field == nil {
		return nil, fmt.Errorf("expected a literal Agent metadata field")
	}
	var get func(context.Context, *OTTLContext) (any, error)
	switch {
	case *field == "source" && len(keys) == 1:
		get = func(_ context.Context, c *OTTLContext) (any, error) { return c.source, nil }
	case *field == "service" && len(keys) == 1:
		get = func(_ context.Context, c *OTTLContext) (any, error) { return c.service, nil }
	case *field == "tags" && len(keys) == 2:
		tag, err := keys[1].String(context.Background(), nil)
		if err != nil || tag == nil {
			return nil, fmt.Errorf("expected a literal Agent tag")
		}
		get = func(_ context.Context, c *OTTLContext) (any, error) {
			if c.loadTags != nil {
				c.localTags = c.loadTags()
				c.loadTags = nil
			}
			for _, local := range c.localTags {
				if local == *tag {
					return true, nil
				}
			}
			return false, nil
		}
	default:
		return nil, fmt.Errorf("unsupported Agent metadata field")
	}
	return &ottlPath{get: get, set: func(context.Context, *OTTLContext, any) error {
		return fmt.Errorf("Agent metadata is read-only")
	}}, nil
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
