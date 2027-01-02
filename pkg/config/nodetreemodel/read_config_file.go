// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package nodetreemodel

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v2" // not v3 due to lenient duplicate mapping-key handling

	"github.com/DataDog/datadog-agent/pkg/config/basic"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

func (c *ntmConfig) findConfigFile() {
	if c.configFile == "" {
		for _, path := range c.configPaths {
			configFilePath := filepath.Join(path, c.configName+".yaml")
			if _, err := os.Stat(configFilePath); err == nil {
				c.configFile = configFilePath
				return
			}
		}
	}
}

// ReadInConfig resets the file tree and reads the configuration from the file system.
func (c *ntmConfig) ReadInConfig() error {
	if !c.isReady() && !c.allowDynamicSchema.Load() {
		return log.Errorf("attempt to ReadInConfig before config is constructed")
	}

	c.maybeRebuild()

	c.Lock()
	defer c.Unlock()

	// Reset the file tree like Viper does, so previous config is cleared
	c.file = newInnerNode(nil)

	c.findConfigFile()
	if _, err := os.Stat(c.configFile); errors.Is(err, os.ErrNotExist) {
		return model.NewMissingConfigFileError(err)
	}
	if err := c.readInConfig(c.configFile); err != nil {
		// For compatibility with Viper, we wrap the error with ErrConfigFileNotFound. Note
		// that this case can be reached even if the config file *is* found. For example,
		// if the config file at the default location (/opt/datadog-agent/etc/datadog.yaml)
		// contains unparseable data, this branch is reached. This specific return value is
		// checked during the config.Component constructor here:
		// https://github.com/DataDog/datadog-agent/blob/31d06e70d70081d166b628efcf6c444b8aef5fbc/comp/core/config/setup.go#L53
		// Meaning parser errors *won't* prevent the config.Component from initializing.
		if !errors.Is(err, model.ErrConfigFileNotFound) {
			return model.NewConfigFileNotFoundError(err) // nolint: forbidigo // needed for compatibility
		}
		return err
	}

	for _, f := range c.extraConfigFilePaths {
		if err := c.readInConfig(f); err != nil {
			return err
		}
	}
	return c.mergeAllLayers()
}

// ReadConfig resets the file tree and reads the configuration from the provided reader.
func (c *ntmConfig) ReadConfig(in io.Reader) error {
	if !c.isReady() && !c.allowDynamicSchema.Load() {
		return log.Errorf("attempt to ReadConfig before config is constructed")
	}

	c.maybeRebuild()

	c.Lock()
	defer c.Unlock()

	// Reset the file tree like Viper does, so previous config is cleared
	c.file = newInnerNode(nil)

	content, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	if err := c.readConfigurationContent(c.file, model.SourceFile, content, ""); err != nil {
		return err
	}
	return c.mergeAllLayers()
}

func (c *ntmConfig) readInConfig(filePath string) error {
	content, err := os.ReadFile(filePath)
	if err != nil {
		return model.NewConfigFileNotFoundError(err) // nolint: forbidigo // constructing proper error
	}
	return c.readConfigurationContent(c.file, model.SourceFile, content, filePath)
}

func (c *ntmConfig) processDeprecation(tree *nodeImpl, deprecatedValues map[string]interface{}, source model.Source) {
	for newName, deprecation := range c.deprecations {
		alreadyFound := ""
		for _, oldName := range deprecation.oldNames {
			if val, ok := deprecatedValues[oldName]; ok {
				// deprecated names are sorted by priority, we stop backporting the value after finding one
				if alreadyFound == "" {
					// Coerce the value to the type of the new setting, as loadYamlInto does for
					// settings under their current name (e.g. a quoted "true" for a boolean). Maps are left
					// as they are.
					if val != nil {
						if defaultNode := c.leafAtPathFromNode(newName, c.defaults); defaultNode != missingLeaf {
							if converted, err := basic.ConvertToDefaultType(val, defaultNode.Get(), false); err == nil {
								val = converted
							}
						}
					}
					tree.setAt(newName, val, source, copyOnWrite) // nolint:errcheck
					alreadyFound = oldName
					c.warnings = append(c.warnings,
						fmt.Sprintf("setting '%s' is deprecated, use '%s' instead", oldName, newName),
					)
				} else {
					c.warnings = append(c.warnings,
						fmt.Sprintf(
							"setting '%s' is deprecated, use '%s' instead (value ignored in favor of '%s')",
							oldName, newName, alreadyFound),
					)
				}
			}
		}
	}
}

func (c *ntmConfig) readConfigurationContent(target *nodeImpl, source model.Source, content []byte, filePath string) error {
	var inData map[string]interface{}

	if strictErr := yaml.UnmarshalStrict(content, &inData); strictErr != nil {
		if err := yaml.Unmarshal(content, &inData); err != nil {
			// Unparseable: the whole file is dropped, so say so loudly.
			c.recordConfigFileError(fmt.Sprintf(
				"source: %s\ncould not parse %s: %v\n%s%s",
				c.configSourceLabel(source, filePath),
				describeConfigSource(filePath), err, c.configErrorConsequence(filePath),
				formatYAMLErrorContext(content, err),
			))
			return err
		}
		// Parsed leniently: values are applied, but duplicate keys silently resolve to the last one.
		c.recordConfigFileError(fmt.Sprintf(
			"source: %s\ninvalid YAML in %s: %v\nThe file was re-parsed leniently; duplicate keys resolve to the last value.%s",
			c.configSourceLabel(source, filePath),
			describeConfigSource(filePath), strictErr, formatYAMLErrorContext(content, strictErr),
		))
	}
	deprecatedValues := map[string]interface{}{}
	c.warnings = append(c.warnings, c.loadYamlInto(target, source, inData, "", c.defaults, deprecatedValues)...)
	c.processDeprecation(target, deprecatedValues, source)
	return nil
}

// buildNestedMap converts keys with dots into a nested structure
// for example:
//
//	buildNestedMap(["a", "b", "c"], 123) => {"a": {"b": {"c": 123}}}
func buildNestedMap(keyParts []string, bottomValue interface{}) map[string]interface{} {
	res := map[string]interface{}{}
	nextKey := keyParts[0]
	if len(keyParts) == 1 {
		res[nextKey] = bottomValue
	} else {
		res[nextKey] = buildNestedMap(keyParts[1:], bottomValue)
	}
	return res
}

var valuelessLeaf = &nodeImpl{}

// loadYamlInto traverses input data parsed from YAML, checking if each node is defined by the schema.
// If found, the value from the YAML blob is imported into the 'dest' tree. Otherwise, a warning will be created.
func (c *ntmConfig) loadYamlInto(dest *nodeImpl, source model.Source, inData map[string]interface{}, atPath string, schema *nodeImpl, deprecatedValues map[string]interface{}) []string {
	warnings := []string{}
	for key, value := range inData {
		key = strings.ToLower(key)

		// If the key contains a dot, it represents a nested key
		if strings.Contains(key, ".") {
			parts := splitKeyFunc(key)
			key = parts[0]
			value = buildNestedMap(parts[1:], value)
		}
		currPath := joinKey(atPath, key)

		if _, ok := c.deprecatedNames[currPath]; ok {
			// deprecation are resolved after loading the entire YAML file. A setting can be deprecated
			// multiple times. When a configuration contains multiple old name we use the older.
			deprecatedValues[currPath] = value
			continue
		}

		// check if the key is defined in the schema
		schemaChild, err := schema.GetChild(key)
		if err != nil {
			isLeaf, isKnown := c.knownKeys[currPath]
			if isLeaf {
				// Not found but known, the leaf setting must be valueless. This should never happen
				schemaChild = valuelessLeaf
			} else {
				// if the key is not defined in the schema, we can still add it to the destination
				if value == nil || isScalar(value) || isSlice(value) {
					if !isKnown {
						warnings = append(warnings, "unknown key from YAML: "+currPath)
					}

					dest.InsertChildNode(key, newLeafNode(value, source))
					c.unknownKeys.Store(currPath, struct{}{})
					continue
				}

				// fallback to inner node if it's not a scalar or nil
				schemaChild = newInnerNode(nil)
			}
		}

		// if the node in the schema is a leaf, then we create a new leaf in dest
		if schemaChild.IsLeafNode() {
			// check that dest doesn't have a inner leaf under that name
			c, _ := dest.GetChild(key)
			if c != nil && c.IsInnerNode() {
				// Both default and dest have a child but they conflict in type. This should never happen.
				warnings = append(warnings, "invalid tree: default and dest tree don't have the same layout")
			} else {
				// If a setting is known and nil we mimic the behavior of viper and ignore the value
				// to keep the default one. We still insert nil value for unknown settings to keep
				// track of them and from inner node since this mechanism is used by OTEL to mark
				// entire section as "existing".
				//
				// 'nil' value in YAML file can easily be create by setting a key with no value.
				//
				// Example:
				//
				//    setting_name_1:      # no value -> nil in Go
				//    setting name_2: 1234
				if value != nil {
					if converted, err := basic.ConvertToDefaultType(value, schemaChild.Get(), true); err == nil {
						value = converted
					}
					// Only normalize maps left as YAML v2 map[interface{}]interface{}: maps already
					// coerced to their declared type above must keep it, otherwise Get() would
					// return a different type than the one declared in the schema.
					if _, ok := value.(map[interface{}]interface{}); ok {
						if normalized, err := ToMapStringInterface(value, currPath); err == nil {
							value = normalized
						}
					}
					dest.InsertChildNode(key, newLeafNode(value, source))
				}
			}
			continue
		}

		childValue, err := ToMapStringInterface(value, currPath)
		if err != nil {
			// a section with no value is valid: the nil leaf marks it as existing (see above)
			if value != nil {
				warnings = append(warnings, err.Error())
			}
			// Insert child node here as a leaf. It has the wrong type, but this maintains better
			// compatibility with how viper works.
			dest.InsertChildNode(key, newLeafNode(value, source))
			continue
		}

		if !dest.HasChild(key) {
			destChild := newInnerNode(nil)
			warnings = append(warnings, c.loadYamlInto(destChild, source, childValue, currPath, schemaChild, deprecatedValues)...)
			dest.InsertChildNode(key, destChild)
			continue
		}

		destChild, _ := dest.GetChild(key)
		if destChild.IsLeafNode() {
			// Both default and dest have a child but they conflict in type. This should never happen.
			warnings = append(warnings, "invalid tree: default and dest tree don't have the same layout")
			continue
		}
		warnings = append(warnings, c.loadYamlInto(destChild, source, childValue, currPath, schemaChild, deprecatedValues)...)
	}
	return warnings
}
