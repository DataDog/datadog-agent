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
)

// OutputFormatJSON is the manifest outputFormat for scripts that print one JSON object.
const OutputFormatJSON = "json"

// ParseOutput parses stdout as exactly one JSON object. A decoder is used instead of
// json.Unmarshal to keep numbers as json.Number. Errors never include stdout content,
// which may contain secrets, so json errors (which quote the input) are not wrapped.
func ParseOutput(stdout string) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(stdout))
	decoder.UseNumber()
	var result any
	if err := decoder.Decode(&result); err != nil {
		return nil, outputError(describeDecodeError(err))
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return nil, outputError("found data after the JSON document")
	}
	object, ok := result.(map[string]any)
	if !ok {
		return nil, outputError("expected a JSON object")
	}
	return object, nil
}

func outputError(reason string) error {
	return fmt.Errorf("error parsing managed script output: %s", reason)
}

func describeDecodeError(err error) string {
	var syntaxErr *json.SyntaxError
	switch {
	case errors.Is(err, io.EOF):
		return "output is empty"
	case errors.As(err, &syntaxErr):
		return fmt.Sprintf("invalid JSON at byte offset %d", syntaxErr.Offset)
	default:
		return "invalid JSON"
	}
}
