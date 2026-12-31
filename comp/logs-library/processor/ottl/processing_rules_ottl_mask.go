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
	"slices"
	"strconv"
	"strings"

	"github.com/go-json-experiment/json/jsontext"
	upstreamottl "github.com/open-telemetry/opentelemetry-collector-contrib/pkg/ottl"
	"github.com/valyala/fastjson"
	"go.opentelemetry.io/collector/component"
	"go.uber.org/zap"

	"github.com/DataDog/datadog-agent/comp/logs-library/processor/ottl/internal/ottlfuncs"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
)

func compileOTTLMaskStatement(pattern string) (*OTTLStatement, error) {
	functions := ottlFilterFunctions()
	// The wrapped factories record the target kind and reject writes that can
	// never succeed while the rule is compiled, instead of dropping messages later.
	var target maskTarget
	for _, factory := range []upstreamottl.Factory[*OTTLContext]{
		ottlfuncs.NewReplacePatternFactory[*OTTLContext](),
		ottlfuncs.NewReplaceMatchFactory[*OTTLContext](),
		ottlfuncs.NewSetFactory[*OTTLContext](),
	} {
		functions[factory.Name()] = checkedMaskFactory(factory, &target)
	}
	parser, err := upstreamottl.NewParser(functions, parseOTTLMaskPath, component.TelemetrySettings{Logger: zap.NewNop()})
	if err != nil {
		return nil, err
	}
	statement, err := parser.ParseStatement(pattern)
	if err != nil {
		return nil, err
	}
	return &OTTLStatement{Statement: statement, jsonTarget: target.json}, nil
}

type maskTarget struct{ json bool }

// checkWritable rejects targets no record can ever satisfy. Record-dependent
// failures (missing parent, array bounds) stay runtime errors. Reads of the
// whole attributes object remain valid, so this is not part of path parsing.
func (p *ottlPath) checkWritable() error {
	if p.isBody {
		return nil
	}
	if len(p.keys) == 0 {
		return errors.New("attributes is the whole JSON object; address a field such as attributes[\"name\"]")
	}
	if first := p.keys[0]; first.dynamic == nil && first.isIndex {
		return errors.New("the attributes root is an object, so its first key must be a string")
	} else if first.dynamic != nil {
		if literal, ok := upstreamottl.GetLiteralValue[*OTTLContext, any](first.dynamic); ok {
			if _, isInt := literal.(int64); isInt {
				return errors.New("the attributes root is an object, so its first key must be a string")
			}
		}
	}
	for _, key := range p.keys {
		index, isIndex := key.index, key.isIndex
		if key.dynamic != nil {
			// A negative literal such as [-1] is parsed as an expression.
			literal, ok := upstreamottl.GetLiteralValue[*OTTLContext, any](key.dynamic)
			if i, isInt := literal.(int64); ok && isInt {
				index, isIndex = i, true
			}
		}
		if isIndex && index < 0 {
			return fmt.Errorf("array index %d is negative", index)
		}
	}
	return nil
}

// checkLiteral rejects an assigned literal the target can never store.
func (p *ottlPath) checkLiteral(value any) error {
	if p.isBody {
		if _, ok := value.(string); !ok {
			return fmt.Errorf("the body requires a string, got %T", value)
		}
		return nil
	}
	switch v := value.(type) {
	case nil, string, bool, int64:
		return nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return errors.New("a non-finite number cannot be written to JSON")
		}
		return nil
	default:
		return fmt.Errorf("only JSON scalars can be assigned, got %T", value)
	}
}

// checkedMaskFactory validates a masking function's arguments at setup. The
// argument structs are unexported by the upstream copies, so ottlfuncs exposes
// them through a typed accessor.
func checkedMaskFactory(factory upstreamottl.Factory[*OTTLContext], target *maskTarget) upstreamottl.Factory[*OTTLContext] {
	name := factory.Name()
	return upstreamottl.NewFactory(name, factory.CreateDefaultArguments(), func(fCtx upstreamottl.FunctionContext, args upstreamottl.Arguments) (upstreamottl.ExprFunc[*OTTLContext], error) {
		targetArg, value, replacement, optional, ok := ottlfuncs.MaskArguments[*OTTLContext](args)
		if !ok {
			return nil, fmt.Errorf("%s: unsupported arguments", name)
		}
		if optional {
			// No registered function can serve as the optional function: it either
			// panics on the first log or returns a non-string that drops every
			// message. The format only applies together with a function.
			return nil, fmt.Errorf("%s: the optional function and format arguments are not supported", name)
		}
		path, ok := targetArg.(*ottlPath)
		if !ok {
			return nil, fmt.Errorf("%s: unsupported target", name)
		}
		if err := path.checkWritable(); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if name == "set" {
			if value == nil {
				return nil, errors.New("set: unsupported arguments")
			}
			// Computed values are checked when set runs.
			if literal, ok := upstreamottl.GetLiteralValue[*OTTLContext, any](value); ok {
				if err := path.checkLiteral(literal); err != nil {
					return nil, fmt.Errorf("set: %w", err)
				}
			}
		} else {
			if replacement == nil {
				return nil, fmt.Errorf("%s: unsupported arguments", name)
			}
			if _, literal := upstreamottl.GetLiteralValue(replacement); !literal {
				return nil, fmt.Errorf("%s: the replacement must be a string literal", name)
			}
		}
		target.json = !path.isBody
		return factory.CreateFunction(fCtx, args)
	})
}

// ApplyMask executes one statement and reports actual content changes. It
// returns evaluation errors to the processor for the rule's error policy.
func (c *OTTLContext) ApplyMask(ctx context.Context, statement *OTTLStatement) (bool, error) {
	before := c.revision
	_, _, err := statement.Execute(ctx, c)
	// A statement that targets a JSON field must not leave shadowed duplicate
	// values in the original bytes once the record parsed as JSON, whether or not
	// it ran. Reads use the last duplicate, so on {"password":"hunter2","password":null}
	// a guard such as where IsString(attributes["password"]) sees null, skips the
	// statement, and the unmasked first copy would be forwarded. When a mask
	// errors and processing continues, preserve this protection for any JSON
	// object already parsed. A body-only rule can use the original bytes when
	// no rule has parsed them as JSON.
	normalizeJSON := statement.jsonTarget
	if err != nil {
		normalizeJSON = statement.continueOnError
	}
	if normalizeJSON && c.parsed && c.parseErr == nil && !c.jsonDirty && !c.canonical {
		if !c.duplicatesChecked {
			c.duplicates = c.hasDuplicateNames(c.root)
			c.duplicatesChecked = true
		}
		if c.duplicates {
			c.jsonDirty = true
			// The cached body still holds the original bytes with duplicates;
			// a later body rule must see the normalized content.
			c.body = ""
			c.bodySet = false
			c.revision++
		}
	}
	return c.revision != before, err
}

// Content returns message-owned bytes. Adjacent JSON masks and conditions use
// the cached tree; bytes are materialized only for a body rule or output.
// Returned bytes remain valid after the context is released to the pool.
func (c *OTTLContext) Content() []byte {
	if c.jsonDirty {
		c.content = c.marshalJSON(make([]byte, 0, len(c.content)), c.root)
		c.jsonDirty = false
		c.canonical = true
		c.body = ""
		c.bodySet = false
	}
	return c.content
}

func (c *OTTLContext) setBody(value any) error {
	text, ok := value.(string)
	if !ok {
		return fmt.Errorf("OTTL body requires a string, got %T", value)
	}
	if string(c.Content()) == text {
		return nil
	}
	revision := c.revision
	c.Reset([]byte(text))
	c.revision = revision + 1
	return nil
}

func (c *OTTLContext) setJSONValue(ctx context.Context, keys []ottlJSONKey, value any) error {
	if len(keys) == 0 {
		return errors.New("OTTL masking requires a JSON field or array element")
	}
	parent, err := c.jsonPathValue(ctx, keys[:len(keys)-1])
	if err != nil {
		return err
	}
	if parent == nil || parent.Type() == fastjson.TypeNull {
		return config.ErrOTTLMaskMissingParent
	}
	key, err := keys[len(keys)-1].resolve(ctx, c)
	if err != nil {
		return err
	}
	original, err := ottlJSONChild(parent, key)
	if err != nil {
		return err
	}
	current := c.replacedChild(parent, key, original)
	// A double is always installed. ParseFloat rounds {"x":1.00000000000000001} to
	// 1.0, so comparing values would keep the original token and its extra digits
	// where the rule says the field is exactly 1.0. The other scalar types are
	// exact, so an equal value needs no write.
	_, isDouble := value.(float64)
	if !isDouble && current != nil && current.Type() != fastjson.TypeObject && current.Type() != fastjson.TypeArray {
		old, err := c.ottlJSONValue(current)
		// Current is scalar here, so equality never compares maps or slices.
		if err == nil && old == value {
			return nil
		}
	}
	replacement, err := c.jsonScalar(value)
	if err != nil {
		return err
	}
	if original == nil {
		// A missing final object field may be added; parents and array indexes
		// must already exist. The path resolver has checked the parent type.
		parent.Set(key.name, replacement)
	} else {
		if c.replacements == nil {
			c.replacements = make(map[ottlJSONLocation]*fastjson.Value)
		}
		c.replacements[key.location(parent)] = replacement
	}
	c.jsonDirty = true
	c.body = ""
	c.bodySet = false
	c.revision++
	return nil
}

func (c *OTTLContext) jsonScalar(value any) (*fastjson.Value, error) {
	switch v := value.(type) {
	case nil:
		return c.arena.NewNull(), nil
	case string:
		// Arena strings store Go-quoted text that StringBytes later decodes with
		// JSON rules, so \v or \x01 would come back as a literal backslash.
		// Keep the real text on the side and read it through jsonStringBytes.
		str := c.arena.NewString("")
		if c.assigned == nil {
			c.assigned = make(map[*fastjson.Value]string)
		}
		c.assigned[str] = v
		return str, nil
	case bool:
		if v {
			return c.arena.NewTrue(), nil
		}
		return c.arena.NewFalse(), nil
	case int64:
		return c.arena.NewNumberString(strconv.FormatInt(v, 10)), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, errors.New("OTTL masking cannot write a non-finite JSON number")
		}
		number := strconv.FormatFloat(v, 'g', -1, 64)
		if !strings.ContainsAny(number, ".eE") {
			number += ".0"
		}
		return c.arena.NewNumberString(number), nil
	default:
		return nil, fmt.Errorf("OTTL masking can assign only JSON scalars, got %T", value)
	}
}

// Emit the last occurrence of duplicate keys, matching attribute reads. This
// prevents shadowed, unmasked copies from surviving a transformed document.
// Untouched numbers are serialized directly, without a float64 round trip.
func (c *OTTLContext) marshalJSON(dst []byte, value *fastjson.Value) []byte {
	switch value.Type() {
	case fastjson.TypeArray:
		array, _ := value.Array()
		dst = append(dst, '[')
		for i, child := range array {
			if i != 0 {
				dst = append(dst, ',')
			}
			dst = c.marshalJSON(dst, c.replacedChild(value, ottlJSONKey{index: int64(i), isIndex: true}, child))
		}
		return append(dst, ']')
	case fastjson.TypeObject:
		object, _ := value.Object()
		last := make(map[string]*fastjson.Value, object.Len())
		object.Visit(func(key []byte, child *fastjson.Value) {
			last[string(key)] = child
		})
		dst = append(dst, '{')
		first := true
		object.Visit(func(key []byte, child *fastjson.Value) {
			if last[string(key)] != child {
				return
			}
			delete(last, string(key))
			if !first {
				dst = append(dst, ',')
			}
			first = false
			dst = appendJSONString(dst, string(key))
			dst = append(dst, ':')
			dst = c.marshalJSON(dst, c.replacedChild(value, ottlJSONKey{name: string(key)}, child))
		})
		return append(dst, '}')
	case fastjson.TypeString:
		text, _ := c.jsonString(value)
		return appendJSONString(dst, text)
	default:
		return value.MarshalTo(dst)
	}
}

// jsonString returns the text of a string value, preferring the text stored by
// an assignment over the arena's re-decoded copy.
func (c *OTTLContext) jsonString(value *fastjson.Value) (string, error) {
	if text, ok := c.assigned[value]; ok {
		return text, nil
	}
	b, err := value.StringBytes()
	return string(b), err
}

// appendJSONString appends s as a JSON string literal. fastjson falls back to
// strconv.AppendQuote, whose Go escapes (\v, \a, \x01, \x7f) are not JSON.
// Valid UTF-8 is kept as-is; invalid bytes are written as U+FFFD.
func appendJSONString(dst []byte, s string) []byte {
	// Minimal RFC 8785 escaping, as encoding/json/jsontext; invalid UTF-8
	// becomes U+FFFD, so the error carries no information for callers.
	dst, _ = jsontext.AppendQuote(dst, s)
	return dst
}

// hasDuplicateNames reports whether any object in value repeats a member name.
// A guarded mask runs it even when its where clause is false, so it must stay
// cheap: each object's names are sorted in a buffer reused across messages, and
// once that buffer has grown the scan doesn't allocate.
func (c *OTTLContext) hasDuplicateNames(value *fastjson.Value) bool {
	switch value.Type() {
	case fastjson.TypeArray:
		array, _ := value.Array()
		if slices.ContainsFunc(array, c.hasDuplicateNames) {
			return true
		}
	case fastjson.TypeObject:
		object, _ := value.Object()
		keys := c.duplicateKeys[:0]
		object.Visit(func(key []byte, _ *fastjson.Value) {
			keys = append(keys, key)
		})
		c.duplicateKeys = keys
		slices.SortFunc(keys, bytes.Compare)
		for i := 1; i < len(keys); i++ {
			if bytes.Equal(keys[i-1], keys[i]) {
				return true
			}
		}
		// The names are checked, so the children may reuse the buffer.
		duplicate := false
		object.Visit(func(_ []byte, child *fastjson.Value) {
			if !duplicate {
				duplicate = c.hasDuplicateNames(child)
			}
		})
		return duplicate
	}
	return false
}
