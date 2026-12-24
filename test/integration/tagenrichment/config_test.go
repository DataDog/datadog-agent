// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build test

package tagenrichment

import (
	"regexp"
	"strings"
	"testing"

	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
)

// These tests prove the harness observes the impact of agent configuration on the
// tags that reach the intake: same workload, same metric, different config ->
// different tags. Each case builds its own harness so the config is applied
// before the pipeline is constructed.

// TestConfig_ChecksTagCardinality shows that `checks_tag_cardinality` changes
// which tags the agent emits: high cardinality includes per-container tags like
// container_id and display_container_name; low cardinality drops them.
func TestConfig_ChecksTagCardinality(t *testing.T) {
	containerEntityID := taggertypes.NewEntityID(taggertypes.ContainerID, nginxContainerID)

	// High-cardinality tags that must appear at `high` and must NOT at `low`.
	highCardTags := []string{
		`^container_id:`,
		`^display_container_name:`,
	}
	// A low-cardinality tag present regardless, used as the filter.
	filter := []string{`^kube_namespace:workload-nginx$`}

	for _, tc := range []struct {
		name        string
		cardinality string
		required    []string
		forbidden   []string
	}{
		{
			name:        "high cardinality keeps container_id",
			cardinality: "high",
			required:    highCardTags,
		},
		{
			name:        "low cardinality drops container_id",
			cardinality: "low",
			forbidden:   highCardTags,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewHarness(t, map[string]interface{}{
				"checks_tag_cardinality": tc.cardinality,
			})
			h.Seed(nginxEntities()...)
			h.WaitForTags(containerEntityID)

			// ChecksConfigCardinality makes the tagger honor checks_tag_cardinality,
			// exactly as a real check does.
			h.EmitGaugeWithCardinality("nginx.net.request_per_s", 42, containerEntityID, taggertypes.ChecksConfigCardinality)
			assertMetricTags(t, h, "nginx.net.request_per_s", filter, tc.required, tc.forbidden)

			// Logged after the assertion so the snapshot is stable.
			tags, _ := h.Tagger().Tag(containerEntityID, taggertypes.ChecksConfigCardinality)
			t.Logf("checks_tag_cardinality=%s -> %d tags:\n  %s", tc.cardinality, len(tags), strings.Join(tags, "\n  "))
		})
	}
}

// TestConfig_PodLabelsAsTags shows that `kubernetes_pod_labels_as_tags` makes a
// pod label surface as a tag on the workload's metrics: the tag appears only when
// the config maps it.
func TestConfig_PodLabelsAsTags(t *testing.T) {
	const (
		podLabel = "ownerteam"
		tagName  = "owner_team"
		tagValue = "contp"
	)
	containerEntityID := taggertypes.NewEntityID(taggertypes.ContainerID, nginxContainerID)
	filter := []string{`^kube_namespace:workload-nginx$`}
	labelTag := []string{`^` + tagName + `:` + tagValue + `$`}

	for _, tc := range []struct {
		name      string
		config    map[string]interface{}
		required  []string
		forbidden []string
	}{
		{
			name:      "label not mapped -> no tag",
			config:    nil,
			forbidden: labelTag,
		},
		{
			name:     "label mapped -> tag present",
			config:   map[string]interface{}{"kubernetes_pod_labels_as_tags": map[string]string{podLabel: tagName}},
			required: labelTag,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h *Harness
			if tc.config != nil {
				h = NewHarness(t, tc.config)
			} else {
				h = NewHarness(t)
			}
			h.Seed(nginxEntitiesWithPodLabels(map[string]string{podLabel: tagValue})...)
			h.WaitForTags(containerEntityID)

			h.EmitGauge("nginx.net.request_per_s", 42, containerEntityID)
			assertMetricTags(t, h, "nginx.net.request_per_s", filter, tc.required, tc.forbidden)

			// Logged after the assertion so the snapshot is stable.
			re := regexp.MustCompile(labelTag[0])
			tags, _ := h.Tagger().Tag(containerEntityID, taggertypes.HighCardinality)
			present := false
			for _, tag := range tags {
				if re.MatchString(tag) {
					present = true
					break
				}
			}
			t.Logf("kubernetes_pod_labels_as_tags=%v -> %q present on metric? %v\n  tags: %s",
				tc.config, tagName+":"+tagValue, present, strings.Join(tags, ", "))
		})
	}
}

// nginxEntitiesWithPodLabels is nginxEntities with pod labels set, for the
// labels-as-tags config test.
func nginxEntitiesWithPodLabels(labels map[string]string) []workloadmeta.Entity {
	image := workloadmeta.ContainerImage{
		ID:        nginxImageName + "@" + nginxImageSHA,
		RawName:   nginxImageName + ":" + nginxImageTag,
		Name:      nginxImageName,
		ShortName: "apps-nginx-server",
		Tag:       nginxImageTag,
	}
	container := &workloadmeta.Container{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: nginxContainerID},
		EntityMeta: workloadmeta.EntityMeta{Name: "nginx"},
		Image:      image,
		Runtime:    workloadmeta.ContainerRuntimeContainerd,
	}
	pod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "nginx-pod-uid"},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      nginxPodName,
			Namespace: nginxNamespace,
			Labels:    labels,
		},
		Containers: []workloadmeta.OrchestratorContainer{
			{ID: nginxContainerID, Name: "nginx", Image: image},
		},
		Owners: []workloadmeta.KubernetesPodOwner{
			{Kind: kubernetes.DeploymentKind, Name: nginxDeployment},
		},
		Phase: "Running",
		Ready: true,
	}
	return []workloadmeta.Entity{container, pod}
}
