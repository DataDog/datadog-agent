// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package authoredscripts

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/workflowjsonschema"
)

// maxCachedOutputSchemas bounds the compiled-schema cache. Package digests are
// immutable, so stale entries are only a memory concern; the cache is reset
// when full instead of tracking recency.
const maxCachedOutputSchemas = 128

// OutputSchema is a compiled authored-script output schema.
type OutputSchema struct {
	schema *jsonschema.Schema
}

// CompileOutputSchema compiles a manifest outputSchema.
func CompileOutputSchema(outputSchema map[string]any) (*OutputSchema, error) {
	schema, err := workflowjsonschema.CompileOutputSchema(outputSchema)
	if err != nil {
		return nil, fmt.Errorf("invalid authored-script output schema: %w", err)
	}
	return &OutputSchema{schema: schema}, nil
}

// OutputSchemaCache compiles each package's output schema once. Entries are keyed
// by the package content digest, so a cached schema always matches its manifest.
type OutputSchemaCache struct {
	mu      sync.Mutex
	entries map[string]*OutputSchema
}

// Get returns the compiled output schema for the package with the given digest,
// compiling outputSchema on a cache miss. Compilation failures are not cached.
func (c *OutputSchemaCache) Get(digest string, outputSchema map[string]any) (*OutputSchema, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if schema, ok := c.entries[digest]; ok {
		return schema, nil
	}
	schema, err := CompileOutputSchema(outputSchema)
	if err != nil {
		return nil, err
	}
	if c.entries == nil || len(c.entries) >= maxCachedOutputSchemas {
		c.entries = make(map[string]*OutputSchema)
	}
	c.entries[digest] = schema
	return schema, nil
}

// ParseOutput turns the stdout of an authored script into its structured result.
// A non-zero exit code yields a nil result without reading stdout. Otherwise
// stdout must hold exactly one JSON document that satisfies schema. Numbers are
// kept as json.Number so integers keep their precision. Errors never include
// stdout content, which may contain secrets.
func ParseOutput(schema *OutputSchema, exitCode int, stdout string) (any, error) {
	if exitCode != 0 {
		return nil, nil
	}
	if schema == nil {
		return nil, errors.New("authored-script output schema is not configured")
	}

	decoder := json.NewDecoder(strings.NewReader(stdout))
	decoder.UseNumber()
	var result any
	if err := decoder.Decode(&result); err != nil {
		return nil, describeOutputDecodeError(err)
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return nil, errors.New("authored-script output must contain exactly one JSON document: found data after the JSON document")
	}
	if err := workflowjsonschema.ValidateOutput(schema.schema, result); err != nil {
		return nil, fmt.Errorf("authored-script %w", err)
	}
	return result, nil
}

// describeOutputDecodeError reports where decoding failed without echoing input:
// json.SyntaxError messages quote the offending character.
func describeOutputDecodeError(err error) error {
	var syntaxErr *json.SyntaxError
	switch {
	case errors.Is(err, io.EOF):
		return errors.New("authored-script output is empty: expected a JSON document on stdout")
	case errors.Is(err, io.ErrUnexpectedEOF):
		return errors.New("authored-script output is not valid JSON: unexpected end of output")
	case errors.As(err, &syntaxErr):
		return fmt.Errorf("authored-script output is not valid JSON: syntax error at byte offset %d", syntaxErr.Offset)
	default:
		return errors.New("authored-script output is not valid JSON")
	}
}
