// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package utils

import (
	"slices"
	"strings"
	"sync"

	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// GetConfiguredTags returns list of tags from a configuration, based on
// `tags` (DD_TAGS) and `extra_tags“ (DD_EXTRA_TAGS), with `dogstatsd_tags` (DD_DOGSTATSD_TAGS)
// if includeDogdstatsd is true.
func GetConfiguredTags(c pkgconfigmodel.Reader, includeDogstatsd bool) []string {
	tags := GetTagsSetting(c, "tags")
	extraTags := GetTagsSetting(c, "extra_tags")

	var dsdTags []string
	if includeDogstatsd {
		dsdTags = GetTagsSetting(c, "dogstatsd_tags")
	}

	combined := make([]string, 0, len(tags)+len(extraTags)+len(dsdTags))
	combined = append(combined, tags...)
	combined = append(combined, extraTags...)
	combined = append(combined, dsdTags...)

	return combined
}

// tagsUseCommaSeparatorKey opts in to splitting tags set by environment variables on commas.
const tagsUseCommaSeparatorKey = "tags_use_comma_separator"

// commaTagsWarned records the settings for which the "set tags_use_comma_separator" hint was
// already logged, so it is logged once per environment variable.
var commaTagsWarned sync.Map

// GetTagsSetting returns the tag list stored under key. When the value comes from an
// environment variable (e.g. DD_TAGS) and tags_use_comma_separator is enabled, entries are
// also split on commas, since other Datadog products use comma-separated DD_TAGS. Values from
// datadog.yaml and other sources are returned as-is, so a comma inside a YAML list item stays
// part of that tag.
func GetTagsSetting(c pkgconfigmodel.Reader, key string) []string {
	tags := c.GetStringSlice(key)
	if c.GetSource(key) != pkgconfigmodel.SourceEnvVar {
		return tags
	}
	if !c.GetBool(tagsUseCommaSeparatorKey) {
		if slices.ContainsFunc(tags, func(tag string) bool { return strings.Contains(tag, ",") }) {
			if _, warned := commaTagsWarned.LoadOrStore(key, struct{}{}); !warned {
				log.Warnf("The %s environment variable contains a comma, which is kept as part of the tag. To use commas as tag separators, set %s to true (DD_%s=true).",
					"DD_"+strings.ToUpper(key), tagsUseCommaSeparatorKey, strings.ToUpper(tagsUseCommaSeparatorKey))
			}
		}
		return tags
	}
	return splitCommaSeparatedTags(tags)
}

// splitCommaSeparatedTags splits every entry on commas, trimming whitespace and dropping
// empty results.
func splitCommaSeparatedTags(tags []string) []string {
	res := make([]string, 0, len(tags))
	for _, tag := range tags {
		for part := range strings.SplitSeq(tag, ",") {
			if part = strings.TrimSpace(part); part != "" {
				res = append(res, part)
			}
		}
	}
	return res
}

// GetConfiguredDCATags returns list of tags from a configuration, based on
// `cluster_checks.extra_tags` (DD_CLUSTER_CHECKS_EXTRA_TAGS) and
// `orchestrator_explorer.extra_tags (DD_ORCHESTRATOR_EXPLORER_EXTRA_TAGS).
func GetConfiguredDCATags(c pkgconfigmodel.Reader) []string {
	clusterCheckTags := c.GetStringSlice("cluster_checks.extra_tags")
	orchestratorTags := c.GetStringSlice("orchestrator_explorer.extra_tags")

	combined := make([]string, 0, len(clusterCheckTags)+len(orchestratorTags))
	combined = append(combined, clusterCheckTags...)
	combined = append(combined, orchestratorTags...)

	return combined
}
