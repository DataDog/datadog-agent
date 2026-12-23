// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package processors

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	taggercommon "github.com/DataDog/datadog-agent/comp/core/tagger/common"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	wmutil "github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processorstest"
)

// TestAppendObjectTags checks that the tagger tags of an object follow its tags, and that an object keeps its tags
// without a tagger.
func TestAppendObjectTags(t *testing.T) {
	ctx := processorstest.NewProcessorContext()
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "ns", UID: "app-uid"}}
	entity := taggercommon.BuildTaggerEntityID(wmutil.KubernetesObjectEntityID(ctx.GetCollectorGroup(), ctx.GetKind(),
		ctx.GetCollectorName(), "ns", "app", "app-uid"))
	fakeTagger := processorstest.NewFakeTagger(map[taggertypes.EntityID][]string{entity: {"tagger:tag"}})

	got := map[string][]string{
		"tagger":    AppendObjectTags(fakeTagger, ctx, deployment, []string{"content:tag"}),
		"no tagger": AppendObjectTags(nil, ctx, deployment, []string{"content:tag"}),
	}
	want := map[string][]string{
		"tagger":    {"content:tag", "tagger:tag"},
		"no tagger": {"content:tag"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("tags mismatch (-want +got):\n%s", diff)
	}
}
