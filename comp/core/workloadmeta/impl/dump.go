// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package workloadmetaimpl

import (
	"fmt"
	"regexp"

	wmdef "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/redact"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
)

const redactedValue = "********"

var (
	// imageHistoryScrubber decides which build arg and ENV names are sensitive.
	imageHistoryScrubber = redact.NewDefaultDataScrubber()

	// keyValuePattern matches the KEY=value pairs that image builders record
	// verbatim in layer history, e.g. "ARG GITHUB_TOKEN=...", "ENV K=V" or
	// "RUN |2 A=x B=y /bin/sh -c ...".
	keyValuePattern = regexp.MustCompile(`(^|\s)([^\s=]+)=("[^"]*"|'[^']*'|\S*)`)
)

// scrubImageHistory returns a copy of img with sensitive values redacted from
// its layer history. img is shared with the store and must not be modified.
func scrubImageHistory(img *wmdef.ContainerImageMetadata) *wmdef.ContainerImageMetadata {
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

// scrubCreatedBy redacts the values of sensitive build args and ENV variables,
// then applies the default scrubber, which also covers values whose name is not
// sensitive, such as credentials in PIP_INDEX_URL=https://user:pass@host.
func scrubCreatedBy(createdBy string) string {
	scrubbed := keyValuePattern.ReplaceAllStringFunc(createdBy, func(match string) string {
		groups := keyValuePattern.FindStringSubmatch(match)
		prefix, key, value := groups[1], groups[2], groups[3]
		if value == "" || !imageHistoryScrubber.IsSensitiveEnvVarName(key) {
			return match
		}
		return prefix + key + "=" + redactedValue
	})
	return scrubber.ScrubLine(scrubbed)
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
