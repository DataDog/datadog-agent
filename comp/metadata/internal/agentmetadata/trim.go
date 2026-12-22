// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agentmetadata

import (
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/pkg/serializer/sizeguard"
)

var _ sizeguard.Trimmer = (*Payload)(nil)

// metricFilterSettings are the settings of the metric filtering and tag aggregation policies.
// Metric Control delivers them through Remote Config as lists of up to thousands of metric names,
// repeated in several configuration layers: they made agent metadata payloads exceed the intake
// limit.
var metricFilterSettings = []string{
	"metric_filterlist",
	"metric_filterlist_prefix",
	"metric_tag_filterlist",
}

// mergedLayers are the configuration layers that repeat the settings of the source layers.
var mergedLayers = []string{
	"full_configuration",
	"provided_configuration",
}

// sourceLayers are the configuration layers of each configuration source, see Data.getConfigs.
var sourceLayers = []string{
	"file_configuration",
	"environment_variable_configuration",
	"agent_runtime_configuration",
	"source_local_configuration",
	"remote_configuration",
	"fleet_policies_configuration",
	"cli_configuration",
}

// TrimLadder implements sizeguard.Trimmer. Steps go from the most redundant data to the least:
//
//   - metric_filters_merged_layers removes the metric filter settings from the merged layers,
//     which repeat them from the source layers;
//   - metric_filters_all_layers removes them from the source layers too;
//   - full_configuration removes the full configuration, defaults included;
//   - files_metadata removes the raw configuration files.
func (p *Payload) TrimLadder() []sizeguard.TrimStep {
	return []sizeguard.TrimStep{
		{
			Name:   "metric_filters_merged_layers",
			Action: sizeguard.ActionRemove,
			Apply:  func() (int, int, error) { return p.removeSettings(mergedLayers, metricFilterSettings) },
		},
		{
			Name:   "metric_filters_all_layers",
			Action: sizeguard.ActionRemove,
			Apply:  func() (int, int, error) { return p.removeSettings(sourceLayers, metricFilterSettings) },
		},
		{
			Name:   "full_configuration",
			Action: sizeguard.ActionRemove,
			Apply:  func() (int, int, error) { return p.removeMetadata("full_configuration") },
		},
		{
			Name:   "files_metadata",
			Action: sizeguard.ActionRemove,
			Apply:  p.removeFiles,
		},
	}
}

// removeSettings removes top-level settings from the YAML configuration layers of the metadata.
// It returns the bytes saved in the marshalled payload and the number of settings removed.
func (p *Payload) removeSettings(layers, settings []string) (int, int, error) {
	saved, items := 0, 0
	for _, layer := range layers {
		old, ok := p.Metadata[layer].(string)
		if !ok {
			continue
		}
		trimmed, removed, ok := removeTopLevelKeys(old, settings)
		if !ok {
			var err error
			if trimmed, removed, err = removeTopLevelKeysParsed(old, settings); err != nil {
				return saved, items, err
			}
		}
		if removed == 0 {
			continue
		}
		before, err := sizeguard.MemberSize(layer, old)
		if err != nil {
			return saved, items, err
		}
		after, err := sizeguard.MemberSize(layer, trimmed)
		if err != nil {
			return saved, items, err
		}
		// The metadata is a copy made for this payload (see Data.GetPayload): it can be changed.
		p.Metadata[layer] = trimmed
		saved += before - after
		items += removed
	}
	return saved, items, nil
}

// removeTopLevelKeys removes top-level keys from a YAML mapping written by the YAML encoder in
// block style, as the configuration layers are (see Data.marshalAndScrub), without parsing it: in
// that style, a top-level key starts a line, and its value is on that line and on the following
// lines that are indented or are items of a block sequence ("-"). It returns false when doc has a
// line it doesn't recognize, so that the caller parses doc instead.
func removeTopLevelKeys(doc string, keys []string) (string, int, bool) {
	var out strings.Builder
	removed := 0
	skipping := false
	for rest := doc; rest != ""; {
		line := rest
		if i := strings.IndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[:i+1], rest[i+1:]
		} else {
			rest = ""
		}
		switch {
		case line[0] == ' ' || line[0] == '\n' || line[0] == '-' && (len(line) == 1 || line[1] == ' ' || line[1] == '\n'):
			// The value of the current key goes on. The encoder doesn't indent the empty lines of
			// a block scalar.
		case line[0] == '"' || line[0] == '\'':
			// The encoder quotes keys that would read as another type, such as "null". The keys
			// to remove are plain, but parse doc to tell for sure when the quoted key looks like
			// one of them.
			if hasAnyPrefix(line[1:], keys) {
				return "", 0, false
			}
			skipping = false
		case !isPlainKeyLine(line):
			return "", 0, false
		case hasAnyKey(line, keys):
			skipping = true
			removed++
			continue
		default:
			skipping = false
		}
		if !skipping {
			if out.Cap() == 0 {
				out.Grow(len(doc))
			}
			out.WriteString(line)
		}
	}
	if removed == 0 {
		return doc, 0, true
	}
	if out.Len() == 0 {
		// Every setting was removed: keep the layer an empty mapping, as the encoder writes it.
		return "{}\n", removed, true
	}
	return out.String(), removed, true
}

// isPlainKeyLine tells whether line starts with a key the encoder writes unquoted, followed by its
// colon.
func isPlainKeyLine(line string) bool {
	switch line[0] {
	case '\t', '#', '?', '{', '[', '&', '*', '!', '|', '>', '%', '@', '`', ',', ':':
		return false
	}
	return !strings.HasPrefix(line, "---") && !strings.HasPrefix(line, "...") && strings.Contains(line, ":")
}

// hasAnyKey tells whether line is the line of one of keys.
func hasAnyKey(line string, keys []string) bool {
	for _, k := range keys {
		if len(line) > len(k) && strings.HasPrefix(line, k) && line[len(k)] == ':' {
			if r := line[len(k)+1:]; r == "" || r[0] == ' ' || r[0] == '\n' {
				return true
			}
		}
	}
	return false
}

// hasAnyPrefix tells whether s starts with one of prefixes.
func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// removeTopLevelKeysParsed removes top-level keys from a YAML mapping by parsing it, for documents
// removeTopLevelKeys doesn't recognize.
func removeTopLevelKeysParsed(doc string, keys []string) (string, int, error) {
	var conf map[string]interface{}
	if err := yaml.Unmarshal([]byte(doc), &conf); err != nil {
		return "", 0, err
	}
	removed := 0
	for _, k := range keys {
		if _, ok := conf[k]; ok {
			delete(conf, k)
			removed++
		}
	}
	if removed == 0 {
		return doc, 0, nil
	}
	b, err := yaml.Marshal(conf)
	if err != nil {
		return "", 0, err
	}
	return string(b), removed, nil
}

// removeMetadata removes a field of the metadata.
func (p *Payload) removeMetadata(key string) (int, int, error) {
	v, ok := p.Metadata[key]
	if !ok {
		return 0, 0, nil
	}
	saved, err := sizeguard.MemberSize(key, v)
	if err != nil {
		return 0, 0, err
	}
	if len(p.Metadata) > 1 {
		saved++ // and a comma
	}
	delete(p.Metadata, key)
	return saved, 1, nil
}

// removeFiles removes the raw configuration files.
func (p *Payload) removeFiles() (int, int, error) {
	if len(p.FilesMetadata) == 0 {
		return 0, 0, nil
	}
	saved, err := sizeguard.MemberSize("agent_files_metadata", p.FilesMetadata)
	if err != nil {
		return 0, 0, err
	}
	items := len(p.FilesMetadata)
	p.FilesMetadata = nil
	// The payload always has other fields: removing a member also removes a comma.
	return saved + 1, items, nil
}
