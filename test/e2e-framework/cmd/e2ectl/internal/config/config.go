// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package config parses the e2ectl envelope. The environment-specific section
// is kept raw here and strict-decoded by the driver that owns it, so a new
// environment base is a registration, not a change to this file.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"

	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/internal/envconfig/fixtures"
	"go.yaml.in/yaml/v3"
)

// SchemaVersion is the config schema this CLI understands.
const SchemaVersion = 1

// File is a parsed environment config.
type File struct {
	Schema      int
	Environment Environment
	// Path is the file the config was loaded from ("" when parsed inline).
	Path   string
	source []byte
}

// Environment is the common envelope, not a union of provider parameters:
// Base selects the driver, Fixtures holds the shared switches, and Section is
// the driver-owned mapping (its YAML key is the base name).
type Environment struct {
	Base     string
	Fixtures fixtures.Config
	Section  []byte
}

// Source returns the input that was parsed, not a later re-read of a file an
// operator may edit while a long-running operation is in progress.
func (f *File) Source() []byte { return bytes.Clone(f.source) }

// FakeIntakeEnabled reports whether the environment wants a fakeintake.
func (f *File) FakeIntakeEnabled() bool { return f.Environment.Fixtures.FakeIntake }

// Load reads and parses the config at path.
func Load(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	f, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	f.Path = path
	return f, nil
}

// LoadForTeardown reads the config copy a start stored, leniently. Teardown
// must stay possible after the envelope evolved — a stored file whose schema
// version or unknown fields today's parser rejects still has to name the
// base and section of the infrastructure it created, or the resources leak.
// What cannot be recovered (no environment mapping, no base) is still an
// error; the returned File carries no source (nothing re-stores it).
func LoadForTeardown(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	root := docRoot(&doc)
	if root == nil {
		return nil, fmt.Errorf("%s: empty document", path)
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value != "environment" {
			continue
		}
		env := root.Content[i+1]
		if env.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("%s: environment is not a mapping", path)
		}
		f := &File{Environment: Environment{Fixtures: fixtures.Default()}}
		for j := 0; j+1 < len(env.Content); j += 2 {
			key, value := env.Content[j], env.Content[j+1]
			switch key.Value {
			case "base":
				f.Environment.Base = value.Value
			case "fakeintake":
				_ = value.Decode(&f.Environment.Fixtures.FakeIntake)
			default:
				if f.Environment.Section == nil && value.Kind == yaml.MappingNode {
					if section, err := encodeNode(value); err == nil {
						f.Environment.Section = section
					}
				}
			}
		}
		if f.Environment.Base == "" {
			return nil, fmt.Errorf("%s: no environment.base to tear down", path)
		}
		return f, nil
	}
	return nil, fmt.Errorf("%s: no environment section", path)
}

// docRoot returns the top-level mapping of a document, or nil.
func docRoot(doc *yaml.Node) *yaml.Node {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	return doc.Content[0]
}

// Parse parses an environment config. All validation errors are reported
// together, so an operator fixes the file in one pass.
func Parse(data []byte) (*File, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, fmt.Errorf("config: empty document")
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("config: expected a mapping at the top level")
	}

	f := &File{Environment: Environment{Fixtures: fixtures.Default()}}
	var errs []error
	seen := map[string]bool{}
	for i := 0; i+1 < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		if seen[key.Value] {
			errs = append(errs, fieldErr(key.Value, "duplicate top-level field (yaml later-wins would silently ignore the first one)"))
			continue
		}
		seen[key.Value] = true
		switch key.Value {
		case "schema":
			if value.Tag != "!!int" || value.Decode(&f.Schema) != nil {
				errs = append(errs, fieldErr("schema", "expected an integer"))
				continue
			}
		case "environment":
			if err := f.parseEnvironment(value); err != nil {
				errs = append(errs, err)
			}
		case "agent", "workloads":
			errs = append(errs, fieldErr(key.Value, "not supported in this version of e2ectl: agent installation and workloads land with the follow-up PRs of #55936, which currently covers provisioning infrastructure and connecting to it"))
		default:
			errs = append(errs, fieldErr(key.Value, "unknown top-level field (supported: schema, environment)"))
		}
	}
	if f.Schema != SchemaVersion {
		errs = append(errs, fieldErr("schema", "must be %d", SchemaVersion))
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	f.source = data
	return f, nil
}

func (f *File) parseEnvironment(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fieldErr("environment", "expected a mapping")
	}
	var errs []error
	var sectionKey string
	seen := map[string]bool{}
	// The fixture switches are decoded by the fixtures package over the
	// original nodes, so their defaults and validation live in one place.
	fixtureNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for i := 0; i+1 < len(n.Content); i += 2 {
		key, value := n.Content[i], n.Content[i+1]
		if seen[key.Value] {
			errs = append(errs, fieldErr("environment."+key.Value, "duplicate field (yaml later-wins would silently ignore the first one)"))
			continue
		}
		seen[key.Value] = true
		switch key.Value {
		case "base":
			if value.Tag != "!!str" || value.Value == "" {
				errs = append(errs, fieldErr("environment.base", "expected a nonempty string"))
				continue
			}
			f.Environment.Base = value.Value
		case "fakeintake":
			fixtureNode.Content = append(fixtureNode.Content, key, value)
		default:
			if sectionKey != "" {
				errs = append(errs, fieldErr("environment."+key.Value, "a second driver section (already have %q)", sectionKey))
				continue
			}
			sectionKey = key.Value
			section, err := encodeNode(value)
			if err != nil {
				errs = append(errs, fieldErr("environment."+key.Value, "%v", err))
				continue
			}
			f.Environment.Section = section
		}
	}
	if f.Environment.Base == "" {
		errs = append(errs, fieldErr("environment.base", "missing"))
	}
	// The section key must be the base it belongs to (e.g. `kind:` under
	// `base: kind`): a section for another base is a copy-paste error.
	if sectionKey != "" && f.Environment.Base != "" && sectionKey != f.Environment.Base {
		errs = append(errs, fieldErr("environment."+sectionKey, "not supported for base %q (only the %q section is)", f.Environment.Base, f.Environment.Base))
	}
	fixturesSection, err := encodeNode(fixtureNode)
	if err != nil {
		errs = append(errs, err)
	} else if cfg, err := fixtures.Decode(fixturesSection, "environment"); err != nil {
		errs = append(errs, err)
	} else {
		f.Environment.Fixtures = cfg
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// encodeNode renders a YAML node back to bytes, preserving the operator's
// formatting and comments in the stored copy.
func encodeNode(n *yaml.Node) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	if err := enc.Encode(n); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func fieldErr(field, format string, args ...any) error {
	return fmt.Errorf("%s: %s", field, fmt.Sprintf(format, args...))
}
