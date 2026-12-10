// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package workflowjsonschema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

var messagePrinter = message.NewPrinter(language.English)

func Validate(schema *jsonschema.Schema, data any) error {
	return FormatValidationError(schema.Validate(data))
}

func FormatValidationError(err error) error {
	if err == nil {
		return nil
	}
	var ve *jsonschema.ValidationError
	ok := errors.As(err, &ve)
	if !ok {
		return err
	}
	if _, ok := ve.ErrorKind.(*kind.Required); ok && len(ve.InstanceLocation) == 0 {
		return errors.New(ve.ErrorKind.LocalizedString(messagePrinter))
	}
	// [conditions comparator 0 foo] -> .conditions.comparator.0.foo
	loc := strings.Join(append([]string{""}, ve.InstanceLocation...), ".")
	if _, ok := ve.ErrorKind.(*kind.AnyOf); ok {
		return fmt.Errorf("%s: did not match any specified AnyOf schemas", loc)
	}
	if _, ok := ve.ErrorKind.(*kind.AdditionalProperties); ok {
		return errors.New(ve.ErrorKind.LocalizedString(messagePrinter))
	}
	if len(ve.Causes) == 0 {
		return fmt.Errorf("%s: %s", loc, ve.ErrorKind.LocalizedString(messagePrinter))
	}
	var errs []error
	for _, c := range ve.Causes {
		if cErr := FormatValidationError(c); cErr != nil {
			errs = append(errs, cErr)
		}
	}
	return errors.Join(errs...)
}

// ValidateParameters validates parameters against an action parameter schema. The
// whole schema is enforced, including root-level keywords such as
// additionalProperties, allOf/anyOf/oneOf, and if/then/else.
func ValidateParameters(parameterSchema map[string]interface{}, parameters any) error {
	schemaData := maps.Clone(parameterSchema)
	if schemaData == nil {
		schemaData = map[string]interface{}{}
	}
	// Compile under the default draft, as properties always were, so keywords beside a $ref still apply.
	delete(schemaData, "$schema")
	splitDependencies(schemaData)
	schemaData["type"] = "object"

	schemaJSON, err := json.Marshal(schemaData)
	if err != nil {
		return fmt.Errorf("failed to marshal schema to JSON: %w", err)
	}

	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaJSON))
	if err != nil {
		return fmt.Errorf("failed to parse schema: %w", err)
	}

	const loc = "mem://parameter-schema.json"
	c := jsonschema.NewCompiler()
	// Parameter schemas must be self-contained; never resolve $ref against the local filesystem.
	c.UseLoader(nil)
	if err := c.AddResource(loc, doc); err != nil {
		return fmt.Errorf("failed to add schema resource: %w", err)
	}

	schema, err := c.Compile(loc)
	if err != nil {
		return fmt.Errorf("failed to compile schema: %w", err)
	}

	if err := Validate(schema, parameters); err != nil {
		return fmt.Errorf("parameter validation failed: %w", err)
	}
	return nil
}

// splitDependencies carries a root draft-07 dependencies keyword, which the default draft
// no longer evaluates, over to its dependentRequired and dependentSchemas equivalents.
func splitDependencies(schemaData map[string]interface{}) {
	dependencies, ok := schemaData["dependencies"].(map[string]interface{})
	if !ok {
		return
	}
	allOf, ok := schemaData["allOf"].([]interface{})
	if _, found := schemaData["allOf"]; found && !ok {
		return
	}
	required := map[string]interface{}{}
	schemas := map[string]interface{}{}
	for name, dependency := range dependencies {
		if _, isList := dependency.([]interface{}); isList {
			required[name] = dependency
		} else {
			schemas[name] = dependency
		}
	}
	delete(schemaData, "dependencies")
	schemaData["allOf"] = append(slices.Clone(allOf), map[string]interface{}{
		"dependentRequired": required,
		"dependentSchemas":  schemas,
	})
}

const (
	outputSchemaLocation = "mem://output-schema.json"
	// maxReportedAdditionalProperties caps how many unexpected property names an
	// output validation error lists.
	maxReportedAdditionalProperties = 5
)

// CompileOutputSchema compiles a JSON Schema that describes an action's output.
// Unlike parameter schemas the root type is not forced, so an output may be any
// JSON value the schema allows. The schema must be self-contained: $ref may only
// point inside the document (for example to $defs) and is never resolved against
// the filesystem or the network.
func CompileOutputSchema(outputSchema map[string]any) (*jsonschema.Schema, error) {
	schemaJSON, err := json.Marshal(outputSchema)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal output schema to JSON: %w", err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaJSON))
	if err != nil {
		return nil, fmt.Errorf("failed to parse output schema: %w", err)
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(nil)
	if err := c.AddResource(outputSchemaLocation, doc); err != nil {
		return nil, fmt.Errorf("failed to add output schema resource: %w", err)
	}
	schema, err := c.Compile(outputSchemaLocation)
	if err != nil {
		return nil, fmt.Errorf("failed to compile output schema: %w", err)
	}
	return schema, nil
}

// ValidateOutput validates an action output against a compiled output schema.
// Output may hold secrets, so unlike FormatValidationError the returned error
// names the instance path and the failed constraint but never echoes instance
// values (pattern, format and numeric-bound messages quote the value). Object
// keys may still appear, in paths and in capped additionalProperties lists.
func ValidateOutput(schema *jsonschema.Schema, output any) error {
	if err := formatOutputValidationError(schema.Validate(output)); err != nil {
		return fmt.Errorf("output validation failed: %w", err)
	}
	return nil
}

func formatOutputValidationError(err error) error {
	if err == nil {
		return nil
	}
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return err
	}
	if len(ve.Causes) > 0 {
		if _, ok := ve.ErrorKind.(*kind.AnyOf); !ok {
			var errs []error
			for _, c := range ve.Causes {
				if cErr := formatOutputValidationError(c); cErr != nil {
					errs = append(errs, cErr)
				}
			}
			return errors.Join(errs...)
		}
	}
	loc := "(root)"
	if len(ve.InstanceLocation) > 0 {
		loc = strings.Join(append([]string{""}, ve.InstanceLocation...), ".")
	}
	return fmt.Errorf("%s: %s", loc, redactedErrorReason(ve.ErrorKind))
}

// redactedErrorReason describes a failed keyword without the offending value.
func redactedErrorReason(errorKind jsonschema.ErrorKind) string {
	switch k := errorKind.(type) {
	case *kind.Type, *kind.Required, *kind.Const, *kind.Enum,
		*kind.MinProperties, *kind.MaxProperties, *kind.MinItems, *kind.MaxItems,
		*kind.AdditionalItems, *kind.MinLength, *kind.MaxLength, *kind.UniqueItems,
		*kind.Dependency, *kind.DependentRequired, *kind.FalseSchema, *kind.Not, *kind.OneOf:
		// These messages only contain schema values, counts, or indexes.
		return k.LocalizedString(messagePrinter)
	case *kind.AnyOf:
		return "did not match any specified anyOf schemas"
	case *kind.AdditionalProperties:
		// Property names are reported, as paths are, but capped so a large object
		// cannot flood the error.
		names := k.Properties
		suffix := ""
		if len(names) > maxReportedAdditionalProperties {
			suffix = messagePrinter.Sprintf(" and %d more", len(names)-maxReportedAdditionalProperties)
			names = names[:maxReportedAdditionalProperties]
		}
		quoted := make([]string, len(names))
		for i, name := range names {
			quoted[i] = strconv.Quote(name)
		}
		return messagePrinter.Sprintf("additional properties %s%s not allowed", strings.Join(quoted, ", "), suffix)
	case *kind.PropertyNames:
		return "invalid property name"
	case *kind.Pattern:
		return messagePrinter.Sprintf("value does not match pattern %q", k.Want)
	case *kind.Format:
		return messagePrinter.Sprintf("value is not valid %s", k.Want)
	default:
		return fmt.Sprintf("value does not satisfy %q", strings.Join(errorKind.KeywordPath(), "/"))
	}
}
