// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver && test

package k8s

import (
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/benbjohnson/clock"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	batchv1beta1 "k8s.io/api/batch/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	model "github.com/DataDog/agent-payload/v5/process"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	wmutil "github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processorstest"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
)

type entityScope int

const (
	namespacedMetadata entityScope = iota
	clusterMetadata
	deploymentEntity
	nodeEntity
)

// TestModelHandlersWiring checks the ModelSpec of each kind: its tagger entity, YAML field, scrubbed pod template and
// message body, and that the generic handlers of the dedicated manifest pipeline give the same manifests.
// The shared behavior of the handlers is tested in the common package.
func TestModelHandlersWiring(t *testing.T) {
	deploymentTemplate := func(r metav1.Object) *corev1.PodTemplateSpec { return &r.(*appsv1.Deployment).Spec.Template }
	for _, tc := range []struct {
		name        string
		newHandlers func(tagger.Component) processors.Handlers
		resource    metav1.Object
		scope       entityScope
		hasYAML     bool
		podTemplate func(metav1.Object) *corev1.PodTemplateSpec
	}{
		{name: "clusterroles", newHandlers: handlersOf(NewClusterRoleHandlers), resource: createTestClusterRole("name", ""), scope: clusterMetadata, hasYAML: true},
		{name: "clusterrolebindings", newHandlers: handlersOf(NewClusterRoleBindingHandlers), resource: createTestClusterRoleBinding("name", ""), scope: clusterMetadata, hasYAML: true},
		{name: "cronjobs v1", newHandlers: handlersOf(NewCronJobV1Handlers), resource: createTestCronJobV1("name", "default"), hasYAML: true,
			podTemplate: func(r metav1.Object) *corev1.PodTemplateSpec {
				return &r.(*batchv1.CronJob).Spec.JobTemplate.Spec.Template
			}},
		{name: "cronjobs v1beta1", newHandlers: handlersOf(NewCronJobV1Beta1Handlers), resource: createTestCronJobV1Beta1("name", "default"), hasYAML: true,
			podTemplate: func(r metav1.Object) *corev1.PodTemplateSpec {
				return &r.(*batchv1beta1.CronJob).Spec.JobTemplate.Spec.Template
			}},
		{name: "daemonsets", newHandlers: handlersOf(NewDaemonSetHandlers), resource: createTestDaemonSet("name", "default"), hasYAML: true,
			podTemplate: func(r metav1.Object) *corev1.PodTemplateSpec { return &r.(*appsv1.DaemonSet).Spec.Template }},
		{name: "deployments", newHandlers: handlersOf(NewDeploymentHandlers), resource: createTestDeployment("name", "default"), scope: deploymentEntity, hasYAML: true,
			podTemplate: deploymentTemplate},
		{name: "horizontalpodautoscalers", newHandlers: handlersOf(NewHorizontalPodAutoscalerHandlers), resource: createTestHorizontalPodAutoscaler("name", "default"), hasYAML: true},
		{name: "ingresses", newHandlers: handlersOf(NewIngressHandlers), resource: createTestIngress("name", "default"), hasYAML: true},
		{name: "jobs", newHandlers: handlersOf(NewJobHandlers), resource: createTestJob("name", "default"), hasYAML: true,
			podTemplate: func(r metav1.Object) *corev1.PodTemplateSpec { return &r.(*batchv1.Job).Spec.Template }},
		{name: "limitranges", newHandlers: handlersOf(NewLimitRangeHandlers), resource: createTestLimitRange("name", "default")},
		{name: "namespaces", newHandlers: handlersOf(NewNamespaceHandlers), resource: createTestNamespace("name"), scope: clusterMetadata, hasYAML: true},
		{name: "networkpolicies", newHandlers: handlersOf(NewNetworkPolicyHandlers), resource: createTestNetworkPolicy("name", "default"), hasYAML: true},
		{name: "nodes", newHandlers: handlersOf(NewNodeHandlers), resource: createTestNode("name", ""), scope: nodeEntity, hasYAML: true},
		{name: "persistentvolumes", newHandlers: handlersOf(NewPersistentVolumeHandlers), resource: withoutNamespace(createTestPersistentVolume()), scope: clusterMetadata, hasYAML: true},
		{name: "persistentvolumeclaims", newHandlers: handlersOf(NewPersistentVolumeClaimHandlers), resource: createTestPersistentVolumeClaim(), hasYAML: true},
		{name: "poddisruptionbudgets", newHandlers: handlersOf(NewPodDisruptionBudgetHandlers), resource: createTestPodDisruptionBudget()},
		{name: "replicasets", newHandlers: handlersOf(NewReplicaSetHandlers), resource: createTestReplicaSet(), hasYAML: true,
			podTemplate: func(r metav1.Object) *corev1.PodTemplateSpec { return &r.(*appsv1.ReplicaSet).Spec.Template }},
		{name: "roles", newHandlers: handlersOf(NewRoleHandlers), resource: createTestRole(), hasYAML: true},
		{name: "rolebindings", newHandlers: handlersOf(NewRoleBindingHandlers), resource: createTestRoleBinding(), hasYAML: true},
		{name: "services", newHandlers: handlersOf(NewServiceHandlers), resource: createTestService(), hasYAML: true},
		{name: "serviceaccounts", newHandlers: handlersOf(NewServiceAccountHandlers), resource: createTestServiceAccount(), hasYAML: true},
		{name: "statefulsets", newHandlers: handlersOf(NewStatefulSetHandlers), resource: createTestStatefulSet(), hasYAML: true,
			podTemplate: func(r metav1.Object) *corev1.PodTemplateSpec { return &r.(*appsv1.StatefulSet).Spec.Template }},
		{name: "storageclasses", newHandlers: handlersOf(NewStorageClassHandlers), resource: createTestStorageClass(), scope: clusterMetadata},
		{name: "verticalpodautoscalers", newHandlers: handlersOf(NewVerticalPodAutoscalerHandlers), resource: createTestVerticalPodAutoscaler(), hasYAML: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.NewDefaultOrchestratorConfig([]string{"extra:tag"})
			cfg.KubeClusterName = "cluster"
			cfg.IsScrubbingEnabled = true
			cfg.IsManifestCollectionEnabled = true
			group, kind := groupAndKindOf(tc.scope)
			ctx := &processors.K8sProcessorContext{BaseProcessorContext: processors.BaseProcessorContext{
				Cfg: cfg, ClusterID: "cluster-id", MsgGroupID: 3, CollectorTags: []string{"collector:tag"},
				CollectorGroup: group, CollectorName: tc.name, Kind: kind, Clock: clock.New(), ManifestProducer: true,
				// The existing processing records cache statistics by node type.
				NodeType: orchestrator.K8sDeployment,
			}}
			if tc.podTemplate != nil {
				tc.podTemplate(tc.resource).Spec.Containers = []corev1.Container{{Name: "app", Env: []corev1.EnvVar{{Name: "DB_PASSWORD", Value: "secret"}}}}
			}
			// These labels give the unified service tags and the team tag, which some kinds leave out.
			labels := map[string]string{"tags.datadoghq.com/service": "service", "team": "team"}
			maps.Copy(labels, tc.resource.GetLabels())
			tc.resource.SetLabels(labels)
			fakeTagger := processorstest.NewFakeTagger(map[taggertypes.EntityID][]string{expectedEntity(tc.scope, ctx, tc.resource): {"tagger:tag"}})
			h := tc.newHandlers(fakeTagger)
			assertSameManifests(t, ctx, h, manifest.NewBuilder(nil, nil, fakeTagger), tc.resource)

			m := h.ExtractResource(ctx, tc.resource)
			extractedTags := slices.Clone(h.GetMetadataTags(ctx, m))
			h.EnrichModel(ctx, tc.resource, m)
			h.ScrubBeforeMarshalling(ctx, tc.resource)
			h.AfterMarshalling(ctx, tc.resource, m, []byte("yaml"))

			type wiring struct {
				Tags     []string
				YAML     []byte
				Scrubbed bool
				Message  model.MessageBody
			}
			want := wiring{Tags: append(extractedTags, "tagger:tag"), Scrubbed: tc.podTemplate != nil, Message: expectedMessage(h, m)}
			if tc.hasYAML {
				want.YAML = []byte("yaml")
			}
			got := wiring{Tags: h.GetMetadataTags(ctx, m), YAML: yamlOf(m), Message: h.BuildMessageBody(ctx, []interface{}{m}, 2)}
			if tc.podTemplate != nil {
				got.Scrubbed = tc.podTemplate(tc.resource).Spec.Containers[0].Env[0].Value != "secret"
			}
			assert.Equal(t, want, got)
		})
	}
}

func handlersOf[H processors.Handlers](newHandlers func(tagger.Component) H) func(tagger.Component) processors.Handlers {
	return func(t tagger.Component) processors.Handlers { return newHandlers(t) }
}

// assertSameManifests checks that the builder of the dedicated manifest pipeline sends the manifest payloads of the
// handlers of a kind in the existing processing, without the envelope of the custom resource definitions, then nothing
// while the resource does not change. It returns the manifests.
func assertSameManifests(t *testing.T, ctx *processors.K8sProcessorContext, h processors.Handlers, b *manifest.Builder, resource metav1.Object) []interface{} {
	t.Helper()
	orchestrator.KubernetesResourceCache.Flush()
	orchestrator.KubernetesManifestCache().Flush()
	list := []interface{}{resource}
	existing, _, processed := processors.NewProcessor(h).Process(ctx, list)
	if processed != 1 {
		t.Fatalf("the existing processing processed %d resources", processed)
	}
	manifests, err := b.Build(ctx, []manifest.Object{resource})
	if err != nil {
		t.Fatal(err)
	}
	again, err := b.Build(ctx, []manifest.Object{resource})
	if err != nil {
		t.Fatal(err)
	}
	want := existing.ManifestMessages
	for i, m := range want {
		if crd, ok := m.(*model.CollectorManifestCRD); ok {
			want[i] = crd.Manifest
		}
	}
	if diff := cmp.Diff([][]model.MessageBody{want, {}}, [][]model.MessageBody{b.Messages(ctx, manifests), b.Messages(ctx, again)}, cmpopts.EquateEmpty()); diff != "" {
		t.Errorf("manifest payloads of two runs mismatch (-existing +dedicated pipeline):\n%s", diff)
	}
	return manifests
}

// TestPlainHandlersManifests checks that the builder of the dedicated manifest pipeline gives the manifests of
// the kinds without a structured payload: no tags and no field-manager history.
func TestPlainHandlersManifests(t *testing.T) {
	helmRelease := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "sh.helm.release.v1.app.v1", Namespace: "default", UID: "helm-uid", ResourceVersion: "1"},
		Data:       map[string]string{"release": "payload"},
	}
	for _, tc := range []struct {
		name     string
		kind     string
		scope    entityScope
		nodeType pkgorchestratormodel.NodeType
		existing processors.Handlers
		resource metav1.Object
	}{
		{name: "customresourcedefinitions", kind: "CustomResourceDefinition", scope: clusterMetadata, nodeType: orchestrator.K8sCRD,
			existing: NewCRDHandlers(), resource: createTestCustomResourceDefinition("crd")},
		{name: "configmaps", kind: "ConfigMap", nodeType: orchestrator.K8sConfigMap, existing: NewConfigMapHandlers(), resource: createTestConfigMap("configmap")},
		{name: "secrets", kind: "Secret", nodeType: orchestrator.K8sSecret, existing: NewSecretHandlers(), resource: createTestSecret("secret")},
		{name: "helmreleases", kind: "ConfigMap", nodeType: orchestrator.K8sConfigMap, existing: NewHelmReleaseConfigMapHandlers(), resource: helmRelease},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.NewDefaultOrchestratorConfig([]string{"extra:tag"})
			cfg.IsScrubbingEnabled = true
			cfg.IsManifestCollectionEnabled = true
			ctx := &processors.K8sProcessorContext{BaseProcessorContext: processors.BaseProcessorContext{
				Cfg: cfg, ClusterID: "cluster-id", MsgGroupID: 3, CollectorTags: []string{"collector:tag"},
				CollectorGroup: "group", CollectorName: tc.name, Kind: tc.kind, Clock: clock.New(), ManifestProducer: true,
				NodeType: tc.nodeType,
			}}
			// The labels, the tagger tags and the field-manager history that the manifests of these kinds leave out.
			tc.resource.SetLabels(map[string]string{"tags.datadoghq.com/service": "service", "team": "team"})
			tc.resource.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: "kubectl"}})
			fakeTagger := processorstest.NewFakeTagger(map[taggertypes.EntityID][]string{expectedEntity(tc.scope, ctx, tc.resource): {"tagger:tag"}})
			manifests := assertSameManifests(t, ctx, tc.existing, manifest.NewBuilder(nil, nil, fakeTagger), tc.resource)
			// The comparison only proves the metadata mark while the existing processing sets it.
			_, isMetadata := tc.resource.(*metav1.PartialObjectMetadata)
			for _, m := range manifests {
				assert.Equal(t, isMetadata, m.(*model.Manifest).IsMetadata, "metadata mark")
			}
		})
	}
}

// withoutNamespace clears the namespace of a cluster-scoped fixture, as the API server never sets one.
func withoutNamespace[T metav1.Object](r T) T {
	r.SetNamespace("")
	return r
}

// groupAndKindOf returns the API group and kind of the resources that have their own tagger entity, and placeholders
// for the others.
func groupAndKindOf(scope entityScope) (group, kind string) {
	switch scope {
	case deploymentEntity:
		return "apps", "Deployment"
	case nodeEntity:
		return "", "Node"
	default:
		return "group", "Kind"
	}
}

func expectedEntity(scope entityScope, ctx processors.ProcessorContext, r metav1.Object) taggertypes.EntityID {
	switch scope {
	case deploymentEntity:
		return taggertypes.NewEntityID(taggertypes.KubernetesDeployment, r.GetNamespace()+"/"+r.GetName())
	case nodeEntity:
		return taggertypes.NewEntityID(taggertypes.KubernetesNode, r.GetName())
	case clusterMetadata:
		return taggertypes.NewEntityID(taggertypes.KubernetesMetadata,
			string(wmutil.GenerateKubeMetadataEntityID(ctx.GetCollectorGroup(), ctx.GetCollectorName(), "", r.GetName())))
	default:
		return taggertypes.NewEntityID(taggertypes.KubernetesMetadata,
			string(wmutil.GenerateKubeMetadataEntityID(ctx.GetCollectorGroup(), ctx.GetCollectorName(), r.GetNamespace(), r.GetName())))
	}
}

// expectedMessage builds the message body that the handlers must return for one model, from the type of message that
// they return: the shared header fields and a list that holds the model.
func expectedMessage(h processors.Handlers, m interface{}) model.MessageBody {
	cfg := config.NewDefaultOrchestratorConfig(nil)
	sample := h.BuildMessageBody(&processors.K8sProcessorContext{BaseProcessorContext: processors.BaseProcessorContext{Cfg: cfg}}, []interface{}{m}, 0)
	message := reflect.New(reflect.TypeOf(sample).Elem())
	fields := message.Elem()
	fields.FieldByName("ClusterName").SetString("cluster")
	fields.FieldByName("ClusterId").SetString("cluster-id")
	fields.FieldByName("GroupId").SetInt(3)
	fields.FieldByName("GroupSize").SetInt(2)
	fields.FieldByName("Tags").Set(reflect.ValueOf([]string{"extra:tag", "collector:tag"}))
	models := reflect.Append(reflect.MakeSlice(reflect.SliceOf(reflect.TypeOf(m)), 0, 1), reflect.ValueOf(m))
	for i := range fields.NumField() {
		if fields.Field(i).Type() == models.Type() {
			fields.Field(i).Set(models)
		}
	}
	return message.Interface().(model.MessageBody)
}

// yamlOf returns the YAML field of a model, or nil for a model without one.
func yamlOf(m interface{}) []byte {
	field := reflect.ValueOf(m).Elem().FieldByName("Yaml")
	if !field.IsValid() || field.Len() == 0 {
		return nil
	}
	return field.Bytes()
}
