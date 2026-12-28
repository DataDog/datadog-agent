// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package workloadmetaimpl

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	wmdef "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	redactscrubber "github.com/DataDog/datadog-agent/pkg/redact/scrubber"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
)

const redactedValue = "********"

var (
	// imageHistoryScrubber decides which build arg and ENV names are sensitive.
	imageHistoryScrubber = redactscrubber.NewDefaultDataScrubber()

	// pairListPrefix matches the start of a KEY=value list in layer history:
	// "ARG K=V", "ENV K=V", "LABEL K=V" and "RUN |N K=V ... /bin/sh -c cmd",
	// where N is the number of build args.
	pairListPrefix = regexp.MustCompile(`^(?:/bin/sh -c #\(nop\)\s+)?(?:ARG|ENV|LABEL)\s|^(?:RUN )?\|(\d+)\s`)

	// pairKeyPattern matches a key in a KEY=value list. Values are unquoted and
	// can contain spaces, newlines or text that looks like a key.
	pairKeyPattern = regexp.MustCompile(`(?:^| )([^\s=]+)=`)

	// pemPattern matches PEM blocks, which are redacted whatever their name.
	pemPattern = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]+-----(?:.*?-----END [A-Z0-9 ]+-----|.*)`)

	// shellPattern matches the default shells, which end the build args of a RUN step.
	shellPattern = regexp.MustCompile(`\s(?:/bin/sh -c|cmd /S /C)\s`)

	// commandKeyValuePattern matches KEY=value words in a shell command.
	commandKeyValuePattern = regexp.MustCompile(`(^|\s)([^\s=]+)=("[^"]*"|'[^']*'|\S*)`)
)

// scrubImageHistory returns a copy of img with its layer history scrubbed.
// img is shared with the store and must not be modified.
func scrubImageHistory(img *wmdef.ContainerImageMetadata) *wmdef.ContainerImageMetadata {
	if len(img.Layers) == 0 {
		return img
	}
	scrubbed := *img
	scrubbed.Layers = make([]wmdef.ContainerImageLayer, len(img.Layers))
	for i, layer := range img.Layers {
		if layer.History != nil {
			history := *layer.History
			history.CreatedBy = scrubCreatedBy(history.CreatedBy)
			layer.History = &history
		}
		scrubbed.Layers[i] = layer
	}
	return &scrubbed
}

// scrubCreatedBy redacts PEM blocks and sensitive values, then applies the
// default scrubber for secrets under other names, such as URL credentials.
func scrubCreatedBy(createdBy string) string {
	createdBy = pemPattern.ReplaceAllString(createdBy, redactedValue)
	start, end, pairs := pairListBounds(createdBy)
	scrubbed := scrubCommand(createdBy[:start]) + scrubPairList(createdBy[start:end], pairs) + scrubCommand(createdBy[end:])
	return scrubber.ScrubLine(scrubbed)
}

// pairListBounds returns the bounds of the KEY=value list in createdBy and its
// number of pairs (0 if unknown). Without a known shell, the list runs to the end.
func pairListBounds(createdBy string) (int, int, int) {
	loc := pairListPrefix.FindStringSubmatchIndex(createdBy)
	if loc == nil {
		return 0, 0, 0
	}
	start, end, pairs := loc[1], len(createdBy), 0
	if loc[2] >= 0 {
		pairs, _ = strconv.Atoi(createdBy[loc[2]:loc[3]])
		if shell := shellPattern.FindStringIndex(createdBy[start:]); shell != nil {
			end = start + shell[0]
		}
	}
	return start, end, pairs
}

// scrubPairList redacts sensitive values in a KEY=value list. If the keys found
// don't match the number of pairs, everything after the first sensitive key is
// redacted.
func scrubPairList(list string, pairs int) string {
	keys := pairKeyPattern.FindAllStringSubmatchIndex(list, -1)
	ambiguous := len(keys) > 1 && len(keys) != pairs
	var sb strings.Builder
	last := 0
	for i, key := range keys {
		valueStart, valueEnd := key[1], len(list)
		if i+1 < len(keys) && !ambiguous {
			valueEnd = keys[i+1][0]
		}
		if valueStart == valueEnd || !imageHistoryScrubber.IsSensitiveEnvVarName(list[key[2]:key[3]]) {
			continue
		}
		sb.WriteString(list[last:valueStart])
		sb.WriteString(redactedValue)
		last = valueEnd
		if ambiguous {
			break
		}
	}
	sb.WriteString(list[last:])
	return sb.String()
}

// scrubCommand redacts the values of sensitive KEY=value words in a shell
// command, such as "GITHUB_TOKEN=abc make".
func scrubCommand(command string) string {
	return commandKeyValuePattern.ReplaceAllStringFunc(command, func(match string) string {
		groups := commandKeyValuePattern.FindStringSubmatch(match)
		prefix, key, value := groups[1], groups[2], groups[3]
		if value == "" || !imageHistoryScrubber.IsSensitiveEnvVarName(key) {
			return match
		}
		return prefix + key + "=" + redactedValue
	})
}

// Dump implements Store#Dump
func (w *workloadmeta) Dump(verbose bool) wmdef.WorkloadDumpResponse {
	workloadList := wmdef.WorkloadDumpResponse{
		Entities: make(map[string]wmdef.WorkloadEntity),
	}

	entityToString := func(entity wmdef.Entity) (string, error) {
		var info string
		switch e := entity.(type) {
		case *wmdef.Container:
			info = e.String(verbose)
		case *wmdef.KubernetesPod:
			info = e.String(verbose)
		case *wmdef.ECSTask:
			info = e.String(verbose)
		case *wmdef.ContainerImageMetadata:
			// Layer history is only printed in verbose mode.
			if verbose {
				e = scrubImageHistory(e)
			}
			info = e.String(verbose)
		case *wmdef.Process:
			info = e.String(verbose)
		case *wmdef.KubernetesDeployment:
			info = e.String(verbose)
		case *wmdef.KubernetesMetadata:
			info = e.String(verbose)
		case *wmdef.KubernetesNode:
			info = e.String(verbose)
		case *wmdef.GPU:
			info = e.String(verbose)
		case *wmdef.Kubelet:
			info = e.String(verbose)
		case *wmdef.CRD:
			info = e.String(verbose)
		case *wmdef.KubeCapabilities:
			info = e.String(verbose)
		case *wmdef.KubernetesKueueWorkload:
			info = e.String(verbose)
		case *wmdef.KubernetesKAIPodGroup:
			info = e.String(verbose)
		case *wmdef.KubernetesAutoscaler:
			info = e.String(verbose)
		default:
			return "", fmt.Errorf("unsupported type %T", e)
		}

		return info, nil
	}

	w.storeMut.RLock()
	defer w.storeMut.RUnlock()

	for kind, store := range w.store {
		entities := wmdef.WorkloadEntity{Infos: make(map[string]string)}
		for id, cachedEntity := range store {

			if verbose && len(cachedEntity.sources) > 1 {
				for source, entity := range cachedEntity.sources {
					info, err := entityToString(entity)
					if err != nil {
						log.Debugf("Ignoring entity %s: %v", entity.GetID().ID, err)
						continue
					}

					entities.Infos["source:"+string(source)+" id: "+id] = info
				}
			}

			e := cachedEntity.cached
			info, err := entityToString(e)
			if err != nil {
				log.Debugf("Ignoring entity %s: %v", e.GetID().ID, err)
				continue
			}

			entities.Infos[fmt.Sprintf("sources(merged):%v", cachedEntity.sortedSources)+" id: "+id] = info
		}

		workloadList.Entities[string(kind)] = entities
	}

	return workloadList
}

// DumpStructured implements Store#DumpStructured.
// Always returns only merged entities to avoid unlabeled duplicates in JSON output.
// The merged entity contains all data from all sources.
// Use Dump(verbose=true) for per-source breakdowns in text format.
func (w *workloadmeta) DumpStructured() wmdef.WorkloadDumpStructuredResponse {
	workloadList := wmdef.WorkloadDumpStructuredResponse{
		Entities: make(map[string][]wmdef.Entity),
	}

	w.storeMut.RLock()
	defer w.storeMut.RUnlock()

	for kind, store := range w.store {
		entities := make([]wmdef.Entity, 0, len(store))
		for _, cachedEntity := range store {
			// Always return only the merged entity
			entity := cachedEntity.cached
			if img, ok := entity.(*wmdef.ContainerImageMetadata); ok {
				entity = scrubImageHistory(img)
			}
			entities = append(entities, entity)
		}

		workloadList.Entities[string(kind)] = entities
	}

	return workloadList
}
