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

// OutputFormatJSON is the manifest outputFormat for scripts that print one JSON document.
const OutputFormatJSON = "json"

// ParseOutput parses stdout as exactly one JSON document. Numbers are kept as
// json.Number. Errors never include stdout content, which may contain secrets.
func ParseOutput(stdout string) (any, error) {
	decoder := json.NewDecoder(strings.NewReader(stdout))
	decoder.UseNumber()
	var result any
	if err := decoder.Decode(&result); err != nil {
		return nil, describeOutputDecodeError(err)
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return nil, errors.New("authored-script output must contain exactly one JSON document: found data after the JSON document")
	}
	return result, nil
}

// describeOutputDecodeError avoids json.SyntaxError messages, which quote the input.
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
