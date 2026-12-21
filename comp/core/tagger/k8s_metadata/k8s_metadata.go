// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package k8smetadata provides utilities to handle kubernetes metadata as tags
package k8smetadata

import (
	"strings"

	"github.com/DataDog/datadog-agent/comp/core/tagger/taglist"
	"github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/tmplvar"

	"github.com/gobwas/glob"
)

// Glob matches a string against a compiled glob pattern. It keeps this package's API independent of the concrete type
// returned by github.com/gobwas/glob, which changed from an interface to *glob.Pattern in v1.
type Glob interface {
	Match(s string) bool
}

// InitMetadataAsTags prepares labels and annotations as tags
// - It lower-case all the keys in metadataAsTags
// - It compiles all the patterns and stores them in a map of Glob objects
func InitMetadataAsTags(metadataAsTags map[string]string) (map[string]string, map[string]Glob) {
	// We lower-case the values collected by viper as well as the ones from inspecting the pod labels/annotations.
	globMap := map[string]Glob{}
	for metadataKey, value := range metadataAsTags {
		delete(metadataAsTags, metadataKey)
		pattern := strings.ToLower(metadataKey)
		metadataAsTags[pattern] = value
		if strings.Contains(pattern, "*") {
			g, err := compileGlob(pattern)
			if err != nil {
				log.Errorf("Failed to compile glob for [%s]: %v", pattern, err)
				continue
			}
			globMap[pattern] = g
		}
	}
	return metadataAsTags, globMap
}

// compileGlob compiles a metadata-as-tags pattern with github.com/gobwas/glob v1, keeping the matches of
// the v0.2.3 releases the Agent used before, so that existing configurations don't lose tags:
//   - A pattern made of literal text around a single run of '*' ("P*S") matches any key with prefix P and
//     suffix S, even when P and S overlap ("example.com/app*app" matches "example.com/app"). v1 requires
//     them not to overlap. For literal-and-'*' patterns this is the only difference between the versions.
//   - An unescaped trailing backslash is ignored, as v0.2.3 did. v1 rejects the pattern.
func compileGlob(pattern string) (Glob, error) {
	if trailing := len(pattern) - len(strings.TrimRight(pattern, `\`)); trailing%2 == 1 {
		pattern = pattern[:len(pattern)-1]
	}
	if first, last := strings.Index(pattern, "*"), strings.LastIndex(pattern, "*"); first >= 0 &&
		strings.Trim(pattern[first:last+1], "*") == "" && !strings.ContainsAny(pattern, `?[]{}\`) {
		return prefixSuffixGlob{prefix: pattern[:first], suffix: pattern[last+1:]}, nil
	}
	return glob.Compile(pattern)
}

// prefixSuffixGlob matches keys that start with prefix and end with suffix, allowing the two to overlap.
type prefixSuffixGlob struct {
	prefix, suffix string
}

func (g prefixSuffixGlob) Match(s string) bool {
	return strings.HasPrefix(s, g.prefix) && strings.HasSuffix(s, g.suffix)
}

// AddMetadataAsTags converts name and value into tags based on the metadata as tags configuration and patterns
func AddMetadataAsTags(name, value string, metadataAsTags map[string]string, glob map[string]Glob, tagList *taglist.TagList) {
	n := strings.ToLower(name)
	for pattern, tmplStr := range metadataAsTags {
		if g, ok := glob[pattern]; ok {
			if !g.Match(n) {
				continue
			}
		} else if pattern != n {
			continue
		}
		tagTmplList := splitTags(tmplStr)
		for _, tmpl := range tagTmplList {
			switch tagName := resolveTag(tmpl, name); tagName {
			case tags.Env, tags.Service, tags.Version:
				tagList.AddStandard(tagName, value)
			default:
				tagList.AddAuto(tagName, value)
			}
		}
	}
}

// splitTags splits tmplStr into tag slice using "," as delimiter. This can generate multiple tags from a label
func splitTags(tmplStr string) []string {
	tagTmpList := strings.Split(tmplStr, ",")
	for i := range tagTmpList {
		tagTmpList[i] = strings.TrimSpace(tagTmpList[i])
	}
	return tagTmpList
}

var templateVariables = map[string]struct{}{
	"label":      {},
	"annotation": {},
	"env":        {},
}

// resolveTag replaces %%label%%, %%annotation%% and %%env%% by their values
func resolveTag(tmpl, label string) string {
	vars := tmplvar.ParseString(tmpl)
	tagName := tmpl
	for _, v := range vars {
		if _, ok := templateVariables[string(v.Name)]; ok {
			tagName = strings.ReplaceAll(tagName, string(v.Raw), label)
			continue
		}
		tagName = strings.ReplaceAll(tagName, string(v.Raw), "")
	}
	return tagName
}
