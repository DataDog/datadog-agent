// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package strict holds the strict YAML decoding shared by the environment
// config packages: unknown fields are errors, and an empty document leaves the
// caller's defaults in place.
package strict

import (
	"bytes"
	"fmt"
	"io"

	"go.yaml.in/yaml/v3"
)

// Decode strict-decodes section into target, which the caller pre-seeded with
// defaults. Unknown fields fail with the section path in the error. io.EOF
// means the document is empty (or only comments): every default stands.
func Decode(section []byte, path string, target any) error {
	if len(section) == 0 {
		return nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(section))
	dec.KnownFields(true)
	if err := dec.Decode(target); err != nil {
		if err == io.EOF {
			return nil
		}
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
