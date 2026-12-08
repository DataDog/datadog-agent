// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scrubber

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// scrubCallback is called on every map entry and on every string in a slice. key is the map key, or "" for slice
// elements, while path is the full dotted path to the entry, where slice elements use their index (ex:
// "instances.0.community_string"). path is "" for a top-level string.
type scrubCallback = func(key string, path string, value interface{}) (bool, interface{})

// joinPath appends elem to the dotted path prefix
func joinPath(prefix string, elem string) string {
	if prefix == "" {
		return elem
	}
	return prefix + "." + elem
}

func (c *Scrubber) walkSlice(data []interface{}, prefix string, callback scrubCallback) {
	for i, k := range data {
		path := joinPath(prefix, strconv.Itoa(i))
		switch v := k.(type) {
		case map[interface{}]interface{}:
			c.walkHash(v, path, callback)
		case []interface{}:
			c.walkSlice(v, path, callback)
		case map[string]interface{}:
			c.walkStringMap(v, path, callback)
		case string:
			if match, newValue := callback("", path, v); match {
				data[i] = newValue
			}
		}
	}
}

type keyRename struct {
	oldKey string
	newKey string
	val    interface{}
}

func uniqueScrubbedKey(base string, exists func(string) bool) string {
	if !exists(base) {
		return base
	}
	for i := 1; ; i++ {
		candidate := base + "_" + strconv.Itoa(i)
		if !exists(candidate) {
			return candidate
		}
	}
}

func (c *Scrubber) walkHash(data map[interface{}]interface{}, prefix string, callback scrubCallback) {
	var renames []keyRename
	for k, v := range data {
		keyString, isString := k.(string)
		scrubbedKey := ""
		if isString {
			scrubbedKey = keyString
			if !IsEnc(keyString) {
				scrubbedKey = c.scrubYamlText(keyString)
			}
		} else {
			scrubbedKey = c.scrubYamlText(fmt.Sprint(k))
		}
		path := joinPath(prefix, scrubbedKey)
		matched := false
		if isString {
			if match, newValue := callback(keyString, path, v); match {
				data[keyString] = newValue
				matched = true
			}
		}
		if !matched {
			switch v := data[k].(type) {
			case map[interface{}]interface{}:
				c.walkHash(v, path, callback)
			case map[string]interface{}:
				c.walkStringMap(v, path, callback)
			case []interface{}:
				c.walkSlice(v, path, callback)
			}
		}
		if isString && scrubbedKey != keyString {
			renames = append(renames, keyRename{oldKey: keyString, newKey: scrubbedKey, val: data[keyString]})
		}
	}
	slices.SortFunc(renames, func(a, b keyRename) int {
		return cmp.Compare(a.oldKey, b.oldKey)
	})
	for _, r := range renames {
		delete(data, r.oldKey)
	}
	for _, r := range renames {
		targetKey := uniqueScrubbedKey(r.newKey, func(k string) bool {
			_, ok := data[k]
			return ok
		})
		data[targetKey] = r.val
	}
}

func (c *Scrubber) walkStringMap(data map[string]interface{}, prefix string, callback scrubCallback) {
	var renames []keyRename
	for k, v := range data {
		scrubbedKey := k
		if !IsEnc(k) {
			scrubbedKey = c.scrubYamlText(k)
		}
		path := joinPath(prefix, scrubbedKey)
		if match, newValue := callback(k, path, v); match {
			data[k] = newValue
		} else {
			switch v := data[k].(type) {
			case map[string]interface{}:
				c.walkStringMap(v, path, callback)
			case map[interface{}]interface{}:
				c.walkHash(v, path, callback)
			case []interface{}:
				c.walkSlice(v, path, callback)
			}
		}
		if scrubbedKey != k {
			renames = append(renames, keyRename{oldKey: k, newKey: scrubbedKey, val: data[k]})
		}
	}
	slices.SortFunc(renames, func(a, b keyRename) int {
		return cmp.Compare(a.oldKey, b.oldKey)
	})
	for _, r := range renames {
		delete(data, r.oldKey)
	}
	for _, r := range renames {
		targetKey := uniqueScrubbedKey(r.newKey, func(k string) bool {
			_, ok := data[k]
			return ok
		})
		data[targetKey] = r.val
	}
}

// walk will go through loaded data and call callback on every strings allowing
// the callback to overwrite the string value. prefix is the path of data itself.
func (c *Scrubber) walk(data *interface{}, prefix string, callback scrubCallback) {
	if data == nil {
		return
	}

	switch v := (*data).(type) {
	case map[interface{}]interface{}:
		c.walkHash(v, prefix, callback)
	case []interface{}:
		c.walkSlice(v, prefix, callback)
	case map[string]interface{}:
		c.walkStringMap(v, prefix, callback)
	case string:
		if match, newValue := callback("", prefix, v); match {
			*data = newValue
		}
	}
}

// ScrubDataObj scrubs credentials from the data interface by recursively walking over all the nodes. The full paths of
// the settings whose values get scrubbed are recorded, see GetStrippedKeys.
func (c *Scrubber) ScrubDataObj(data *interface{}) {
	c.scrubDataObjAt(data, "")
}

// scrubDataObjAt is like ScrubDataObj for data found at the given path, which prefixes the recorded paths
func (c *Scrubber) scrubDataObjAt(data *interface{}, prefix string) {
	c.walk(data, prefix, c.scrubDataValue)
}

func (c *Scrubber) scrubDataValue(key string, path string, value interface{}) (bool, interface{}) {
	str, isString := value.(string)
	if isString && IsEnc(str) {
		return false, ""
	}

	for _, replacer := range c.singleLineReplacers {
		if replacer.YAMLKeyRegex == nil {
			continue
		}

		if c.shouldApply != nil && !c.shouldApply(replacer) {
			continue
		}

		lowerKey := strings.ToLower(key)
		if replacer.YAMLKeyRegex.Match([]byte(lowerKey)) {
			if replacer.hasProcessValue() {
				result := replacer.processValue(value, path)
				// If ProcessValue returned a string, still apply the value-content pass
				// so embedded credentials (e.g. API keys in a JSON-encoded string) get scrubbed.
				if resultStr, ok := result.(string); ok {
					if mayHoldCredential(value) {
						c.addStrippedKey(path)
					}
					return true, c.scrubYamlText(resultStr)
				}
				// Structured results (ex: additional_endpoints, private_action_runner) are only recorded
				// if they contain a scrubbed leaf. Replacers that re-enter ScrubDataObj record nested keys.
				if containsReplacement(result) {
					c.addStrippedKey(path)
				}
				return true, result
			}
			if mayHoldCredential(value) {
				c.addStrippedKey(path)
			}
			return true, defaultReplacement
		}
	}

	if isString {
		scrubbed := c.scrubYamlText(str)
		if scrubbed != str {
			// the value itself looks like a credential (ex: a raw API key or a password in a URL)
			c.addStrippedKey(path)
			return true, scrubbed
		}
	}
	return false, ""
}

// mayHoldCredential returns false if value holds no data that could be a credential, such as an empty value or a
// boolean. This avoids recording keys like "pass_through: false" that only match a sensitive key pattern.
func mayHoldCredential(value interface{}) bool {
	switch v := value.(type) {
	case nil, bool:
		return false
	case string:
		return strings.TrimSpace(v) != ""
	case map[string]interface{}:
		return len(v) != 0
	case map[interface{}]interface{}:
		return len(v) != 0
	case []interface{}:
		return len(v) != 0
	}
	return true
}

// containsReplacement returns true if any leaf of data was replaced by defaultReplacement
func containsReplacement(data interface{}) bool {
	switch v := data.(type) {
	case string:
		return v == defaultReplacement
	case map[string]interface{}:
		for _, vv := range v {
			if containsReplacement(vv) {
				return true
			}
		}
	case map[interface{}]interface{}:
		for _, vv := range v {
			if containsReplacement(vv) {
				return true
			}
		}
	case []interface{}:
		for _, vv := range v {
			if containsReplacement(vv) {
				return true
			}
		}
	}
	return false
}

// ScrubYaml scrubs credentials from the given YAML by loading the data and scrubbing the object instead of the
// serialized string.
func (c *Scrubber) ScrubYaml(input []byte) ([]byte, error) {
	var data *interface{}
	err := yaml.Unmarshal(input, &data)

	// if we can't load the yaml run the default scrubber on the input
	if len(input) != 0 && err == nil {
		c.ScrubDataObj(data)

		var buffer bytes.Buffer
		encoder := yaml.NewEncoder(&buffer)
		encoder.SetIndent(2)
		if err := encoder.Encode(&data); err != nil {
			fmt.Fprintf(os.Stderr, "error scrubbing YAML, falling back on text scrubber: %s\n", err)
		} else {
			input = buffer.Bytes()
		}
		encoder.Close()
	}
	return c.ScrubBytes(input)
}

// ScrubYamlPreserveStructure scrubs credentials from YAML while preserving the
// document's key order and scalar styles. Unlike ScrubYaml, it walks
// the YAML node tree instead of unmarshalling into maps, which avoids turning a
// configuration file into an interpreted and reordered view of its contents.
// Comments are omitted because they are free-form text and YAML key-based
// replacers cannot safely identify secrets in them.
//
// Invalid YAML is rejected instead of falling back to the text scrubber. The
// fallback cannot apply YAML-only replacers and is therefore not safe for data
// that is sent automatically as metadata.
//
// Returned secret declarations belong only to this call. Raw declarations identify
// replaced fields, including whole containers; ENC declarations retain every
// original path and handle.
func (c *Scrubber) ScrubYamlPreserveStructure(input []byte) ([]byte, []ConfigSecret, error) {
	secrets := []ConfigSecret{}
	if len(input) == 0 {
		return []byte{}, secrets, nil
	}

	decoder := yaml.NewDecoder(bytes.NewReader(input))
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil {
		if err == io.EOF {
			return []byte{}, secrets, nil
		}
		return nil, nil, err
	}
	var trailing yaml.Node
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, nil, errors.New("multiple YAML documents are not supported")
		}
		return nil, nil, err
	}
	if len(document.Content) == 0 {
		return []byte{}, secrets, nil
	}
	if containsYamlAlias(&document) {
		return nil, nil, errors.New("YAML aliases are not supported")
	}
	var validation interface{}
	if err := document.Decode(&validation); err != nil {
		return nil, nil, err
	}
	c.collectYamlEncSecrets(&document, "", &secrets)

	if err := c.scrubYamlNode(&document, "", make(map[*yaml.Node]struct{}), &secrets); err != nil {
		return nil, nil, err
	}

	var buffer bytes.Buffer
	encoder := yaml.NewEncoder(&buffer)
	encoder.SetIndent(2)
	if err := encoder.Encode(&document); err != nil {
		return nil, nil, err
	}
	if err := encoder.Close(); err != nil {
		return nil, nil, err
	}
	return buffer.Bytes(), secrets, nil
}

// scrubYamlNode scrubs node, whose dotted path is path (see scrubCallback)
func (c *Scrubber) scrubYamlNode(node *yaml.Node, path string, visited map[*yaml.Node]struct{}, secrets *[]ConfigSecret) error {
	if node == nil {
		return nil
	}
	if _, found := visited[node]; found {
		return nil
	}
	visited[node] = struct{}{}

	node.HeadComment = ""
	node.LineComment = ""
	node.FootComment = ""

	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			if err := c.scrubYamlNode(child, path, visited, secrets); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		for i, child := range node.Content {
			if err := c.scrubYamlNode(child, joinPath(path, strconv.Itoa(i)), visited, secrets); err != nil {
				return err
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			keyValue := key.Value
			var decodedKey interface{}
			if err := key.Decode(&decodedKey); err != nil {
				return err
			}
			if decodedKeyString, ok := decodedKey.(string); ok {
				keyValue = decodedKeyString
			}
			if err := c.scrubYamlNode(key, path, visited, nil); err != nil {
				return err
			}

			var decoded interface{}
			if err := value.Decode(&decoded); err != nil {
				return err
			}
			valuePath := joinPath(path, c.scrubYamlText(keyValue))
			if matched, replacement := c.scrubYamlDataValue(keyValue, valuePath, decoded); matched {
				childSecrets := secrets
				if secrets != nil {
					// Replacers may mutate decoded maps; read the original node
					// to check whether the field actually changed.
					var before interface{}
					if err := value.Decode(&before); err == nil && recordRawSecret(secrets, valuePath, before, replacement) {
						childSecrets = nil
					}
				}
				replaceYamlNode(value, replacement)
				if err := c.scrubYamlNode(value, valuePath, visited, childSecrets); err != nil {
					return err
				}
			} else if err := c.scrubYamlNode(value, valuePath, visited, secrets); err != nil {
				return err
			}
		}
	case yaml.ScalarNode:
		var decoded interface{}
		if err := node.Decode(&decoded); err != nil {
			return err
		}
		if str, ok := decoded.(string); ok {
			if matched, replacement := c.scrubDataValue("", path, str); matched {
				recordRawSecret(secrets, path, str, replacement)
				replaceYamlNode(node, replacement)
			}
		}
	case yaml.AliasNode:
		return errors.New("YAML aliases are not supported")
	}
	return nil
}

func (c *Scrubber) scrubYamlText(value string) string {
	lines := strings.Split(value, "\n")
	for i, line := range lines {
		lines[i] = string(c.scrub([]byte(line), c.singleLineReplacers, true))
	}
	joined := strings.Join(lines, "\n")
	return string(c.scrub([]byte(joined), c.multiLineReplacers, false))
}

func (c *Scrubber) scrubYamlDataValue(key string, path string, value interface{}) (bool, interface{}) {
	if matched, replacement := c.scrubDataValue(key, path, value); matched {
		return true, replacement
	}

	lowerKey := strings.ToLower(key)
	for _, replacer := range c.multiLineReplacers {
		if replacer.YAMLKeyRegex == nil || !replacer.YAMLKeyRegex.MatchString(lowerKey) {
			continue
		}
		if c.shouldApply != nil && !c.shouldApply(replacer) {
			continue
		}
		if replacer.hasProcessValue() {
			return true, replacer.processValue(value, path)
		}
		return true, defaultReplacement
	}
	return false, ""
}

func containsYamlAlias(node *yaml.Node) bool {
	if node == nil {
		return false
	}
	if node.Kind == yaml.AliasNode {
		return true
	}
	for _, child := range node.Content {
		if containsYamlAlias(child) {
			return true
		}
	}
	return false
}

func replaceYamlNode(node *yaml.Node, value interface{}) {
	anchor := node.Anchor
	style := node.Style
	originalKind := node.Kind

	var replacement yaml.Node
	if err := replacement.Encode(value); err != nil {
		replacement = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: defaultReplacement}
	}
	if originalKind == yaml.ScalarNode && replacement.Kind == yaml.ScalarNode {
		replacement.Style = style
		if strings.HasPrefix(node.Tag, "!") && !strings.HasPrefix(node.Tag, "!!") {
			replacement.Tag = node.Tag
		}
	}
	replacement.Anchor = anchor
	*node = replacement
}
