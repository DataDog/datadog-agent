// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build test

package tagenrichment

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
)

// These mirror the shapes the containers E2E suite deploys for TestNginx, so the
// tag expectations below can be kept word-for-word in sync with
// test/new-e2e/tests/containers/k8s_test.go.
const (
	nginxNamespace   = "workload-nginx"
	nginxDeployment  = "nginx"
	nginxPodName     = "nginx-6799fc88d8-abcde"
	nginxContainerID = "containerd://0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	nginxImageName   = "123456789.dkr.ecr.us-east-1.amazonaws.com/apps-nginx-server"
	nginxImageTag    = "v1.2.3"
	nginxImageSHA    = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
)

// nginxEntities returns the workloadmeta entities a kubelet collector would
// produce for the nginx workload: one pod owned by a Deployment, and its
// container.
func nginxEntities() []workloadmeta.Entity {
	image := workloadmeta.ContainerImage{
		ID:        nginxImageName + "@" + nginxImageSHA,
		RawName:   nginxImageName + ":" + nginxImageTag,
		Name:      nginxImageName,
		ShortName: "apps-nginx-server",
		Tag:       nginxImageTag,
	}

	container := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   nginxContainerID,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "nginx",
		},
		Image:   image,
		Runtime: workloadmeta.ContainerRuntimeContainerd,
	}

	pod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   "nginx-pod-uid",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      nginxPodName,
			Namespace: nginxNamespace,
		},
		Containers: []workloadmeta.OrchestratorContainer{
			{
				ID:    nginxContainerID,
				Name:  "nginx",
				Image: image,
			},
		},
		Owners: []workloadmeta.KubernetesPodOwner{
			{
				Kind: kubernetes.DeploymentKind,
				Name: nginxDeployment,
			},
		},
		Phase: "Running",
		Ready: true,
	}

	return []workloadmeta.Entity{container, pod}
}

// TestNginxTagsReachIntakeThroughRealPipeline is the Tier-B proof of concept: it
// seeds the nginx workload into workloadmeta, lets the real tagger build the
// tags, emits a metric the way the container check does, and asserts the metric
// and its tags arrive in the in-process fakeintake - the same end-state the
// containers E2E suite asserts, with no cluster.
func TestNginxTagsReachIntakeThroughRealPipeline(t *testing.T) {
	h := NewHarness(t)
	h.Seed(nginxEntities()...)

	containerEntityID := taggertypes.NewEntityID(taggertypes.ContainerID, nginxContainerID)
	tags := h.WaitForTags(containerEntityID)
	t.Logf("tagger produced %d tags for the nginx container:\n  %s", len(tags), strings.Join(tags, "\n  "))

	// Emit nginx.net.request_per_s tagged with the container's tags, exactly as
	// the nginx core check does.
	h.EmitGauge("nginx.net.request_per_s", 42, containerEntityID)

	// Tag expectations copied from the container entity half of TestNginx in
	// test/new-e2e/tests/containers/k8s_test.go. These are the assertions we want
	// to run pre-merge without a cluster.
	expectedTags := []string{
		`^container_id:` + regexp.QuoteMeta(nginxContainerID) + `$`,
		`^container_name:nginx$`,
		`^display_container_name:nginx`,
		`^image_id:.*/apps-nginx-server@sha256:`,
		`^image_name:.*/apps-nginx-server$`,
		`^image_tag:` + regexp.QuoteMeta(nginxImageTag) + `$`,
		`^kube_container_name:nginx$`,
		`^kube_deployment:nginx$`,
		`^kube_namespace:workload-nginx$`,
		`^kube_ownerref_kind:deployment$`,
		`^kube_ownerref_name:nginx$`,
		`^pod_name:` + regexp.QuoteMeta(nginxPodName) + `$`,
		`^short_image:apps-nginx-server$`,
	}

	assertMetricTags(t, h, "nginx.net.request_per_s",
		[]string{`^kube_namespace:workload-nginx$`}, expectedTags, nil)
}

// TestFalsifiability_WrongTagFails proves the harness actually distinguishes a
// present tag from an absent one (i.e. the assertion is not a no-op that always
// passes). It asserts a tag the correct pipeline never produces, so it is
// EXPECTED TO FAIL. It is skipped in CI and run on demand:
//
//	RUN_TAGENRICHMENT_MUTATION=1 go test -run TestFalsifiability -tags test ./test/integration/tagenrichment/...
func TestFalsifiability_WrongTagFails(t *testing.T) {
	if os.Getenv("RUN_TAGENRICHMENT_MUTATION") == "" {
		t.Skip("mutation demo; set RUN_TAGENRICHMENT_MUTATION=1 to run and watch it fail")
	}

	h := NewHarness(t)
	h.Seed(nginxEntities()...)

	containerEntityID := taggertypes.NewEntityID(taggertypes.ContainerID, nginxContainerID)
	h.WaitForTags(containerEntityID)
	h.EmitGauge("nginx.net.request_per_s", 42, containerEntityID)

	// This deployment name is wrong on purpose: the pipeline emits
	// kube_deployment:nginx, so requiring kube_deployment:this-tag-does-not-exist
	// must make the test red. If this ever passes, the harness is broken.
	expectedTags := []string{
		`^kube_deployment:this-tag-does-not-exist$`,
	}
	assertMetricTags(t, h, "nginx.net.request_per_s",
		[]string{`^kube_namespace:workload-nginx$`}, expectedTags, nil)
}

// assertMetricTags polls fakeintake until a metric matching filterTags is present,
// then checks it carries every tag in requiredTags and none of the tags in
// forbiddenTags. It reuses the regex semantics of the E2E suite's assertTags so
// expectations can be shared verbatim.
func assertMetricTags(t *testing.T, h *Harness, name string, filterTags, requiredTags, forbiddenTags []string) {
	t.Helper()

	client := h.Intake()
	filterRegex := lo.Map(filterTags, func(s string, _ int) *regexp.Regexp { return regexp.MustCompile(s) })
	requiredRegex := lo.Map(requiredTags, func(s string, _ int) *regexp.Regexp { return regexp.MustCompile(s) })
	forbiddenRegex := lo.Map(forbiddenTags, func(s string, _ int) *regexp.Regexp { return regexp.MustCompile(s) })

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		// Re-flush each iteration: it closes the race between sender.Commit (async)
		// and the flush trigger, and is idempotent.
		h.Flush()

		metrics, err := client.FilterMetrics(name, fakeintakeclient.WithMatchingTags[*aggregator.MetricSeries](filterRegex))
		require.NoError(c, err)
		require.NotEmptyf(c, metrics, "no %q metric in fakeintake yet", name)

		actual := metrics[len(metrics)-1].GetTags()
		if len(requiredRegex) > 0 {
			err = assertTags(actual, requiredRegex, nil, true)
			assert.NoErrorf(c, err, "required tag missing on %q (got: %s)", name, strings.Join(actual, ", "))
		}
		for _, forbidden := range forbiddenRegex {
			for _, tag := range actual {
				assert.Falsef(c, forbidden.MatchString(tag),
					"forbidden tag %q present on %q (got: %s)", forbidden.String(), name, strings.Join(actual, ", "))
			}
		}
	}, 15*time.Second, 250*time.Millisecond, "metric %q never satisfied tag expectations in fakeintake", name)
}

// assertTags mirrors test/new-e2e/tests/containers/utils.go (that package lives
// in a separate Go module, so it cannot be imported here).
func assertTags(actualTags []string, expectedTags []*regexp.Regexp, optionalTags []*regexp.Regexp, acceptUnexpectedTags bool) error {
	missingTags := make([]*regexp.Regexp, len(expectedTags))
	copy(missingTags, expectedTags)
	unexpectedTags := []string{}

	for _, actualTag := range actualTags {
		found := false
		for i, expectedTag := range missingTags {
			if expectedTag.MatchString(actualTag) {
				found = true
				missingTags[i] = missingTags[len(missingTags)-1]
				missingTags = missingTags[:len(missingTags)-1]
				break
			}
		}
		if !found {
			for _, optionalTag := range optionalTags {
				if optionalTag.MatchString(actualTag) {
					found = true
					break
				}
			}
		}
		if !found {
			unexpectedTags = append(unexpectedTags, actualTag)
		}
	}

	if (len(unexpectedTags) > 0 && !acceptUnexpectedTags) || len(missingTags) > 0 {
		errs := make([]error, 0, 2)
		if len(unexpectedTags) > 0 {
			errs = append(errs, fmt.Errorf("unexpected tags: %s", strings.Join(unexpectedTags, ", ")))
		}
		if len(missingTags) > 0 {
			errs = append(errs, fmt.Errorf("missing tags: %s", strings.Join(lo.Map(missingTags, func(re *regexp.Regexp, _ int) string { return re.String() }), ", ")))
		}
		return errors.Join(errs...)
	}
	return nil
}

var _ = time.Second
