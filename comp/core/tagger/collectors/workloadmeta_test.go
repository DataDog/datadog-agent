// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package collectors

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/comp/core/tagger/taglist"
	"github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	tracermetadata "github.com/DataDog/datadog-agent/pkg/discovery/tracermetadata/model"
	"github.com/DataDog/datadog-agent/pkg/util/cache"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
)

func TestHandleKubePod(t *testing.T) {
	const (
		fullyFleshedContainerID = "foobarquux"
		otelEnvContainerID      = "otelcontainer"
		noEnvContainerID        = "foobarbaz"
		containerName           = "agent"
		runtimeContainerName    = "k8s_datadog-agent_agent"
		podName                 = "datadog-agent-foobar"
		podNamespace            = "default"
		env                     = "production"
		svc                     = "datadog-agent"
		version                 = "7.32.0"
	)

	standardTags := []string{
		"env:" + env,
		"service:" + svc,
		"version:" + version,
	}

	podEntityID := workloadmeta.EntityID{
		Kind: workloadmeta.KindKubernetesPod,
		ID:   "foobar",
	}

	podTaggerEntityID := types.NewEntityID(types.KubernetesPodUID, podEntityID.ID)
	fullyFleshedContainerTaggerEntityID := types.NewEntityID(types.ContainerID, fullyFleshedContainerID)
	noEnvContainerTaggerEntityID := types.NewEntityID(types.ContainerID, noEnvContainerID)

	image := workloadmeta.ContainerImage{
		ID:        "datadog/agent@sha256:a63d3f66fb2f69d955d4f2ca0b229385537a77872ffc04290acae65aed5317d2",
		RawName:   "datadog/agent@sha256:a63d3f66fb2f69d955d4f2ca0b229385537a77872ffc04290acae65aed5317d2",
		Name:      "datadog/agent",
		ShortName: "agent",
		Tag:       "latest",
	}

	t.Setenv("test_envvar", "test_value")

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	store.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   fullyFleshedContainerID,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: runtimeContainerName,
		},
		Image: image,
		EnvVars: map[string]string{
			"DD_ENV":     env,
			"DD_SERVICE": svc,
			"DD_VERSION": version,
		},
		NetworkIPs: map[string]string{
			"bridge": "172.17.0.2",
		},
		PID: 1234,
	})
	store.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   otelEnvContainerID,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: runtimeContainerName,
		},
		Image: image,
		EnvVars: map[string]string{
			"OTEL_SERVICE_NAME":        svc,
			"OTEL_RESOURCE_ATTRIBUTES": fmt.Sprintf("service.name=%s,service.version=%s,deployment.environment=%s", svc, version, env),
		},
	})
	store.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   noEnvContainerID,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: runtimeContainerName,
		},
	})

	tests := []struct {
		name                          string
		staticTags                    map[string][]string
		k8sResourcesAnnotationsAsTags map[string]map[string]string
		k8sResourcesLabelsAsTags      map[string]map[string]string
		pod                           workloadmeta.KubernetesPod
		expected                      []*types.TagInfo
	}{
		{
			name: "fully formed pod (no containers)",
			k8sResourcesAnnotationsAsTags: map[string]map[string]string{
				"pods": {
					"ns_tier":   "ns_tier",
					"ns_custom": "custom_generic_annotation",
					"gitcommit": "+gitcommit",
					"component": "component",
				},
				"namespaces": {
					"ns_tier":            "ns_tier",
					"namespace_security": "ns_security",
				},
			},
			k8sResourcesLabelsAsTags: map[string]map[string]string{
				"pods": {
					"ns_env":    "ns_env",
					"ns_custom": "custom_generic_label",
					"ownerteam": "team",
					"tier":      "tier",
				},
				"namespaces": {
					"ns_env":       "ns_env",
					"ns_ownerteam": "ns_team",
				},
			},
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
					Annotations: map[string]string{
						// Annotations as tags
						"GitCommit": "foobar",
						"ignoreme":  "ignore",
						"component": "agent",
						"ns_custom": "gee",

						// Custom tags from map
						"ad.datadoghq.com/tags": `{"pod_template_version":"1.0.0"}`,
					},
					Labels: map[string]string{
						// Labels as tags
						"OwnerTeam":         "container-integrations",
						"tier":              "node",
						"pod-template-hash": "490794276",
						"ns_custom":         "zoo",

						// Standard tags
						"tags.datadoghq.com/env":     env,
						"tags.datadoghq.com/service": svc,
						"tags.datadoghq.com/version": version,

						// K8s recommended tags
						"app.kubernetes.io/name":       svc,
						"app.kubernetes.io/instance":   podName,
						"app.kubernetes.io/version":    version,
						"app.kubernetes.io/component":  "agent",
						"app.kubernetes.io/part-of":    "datadog",
						"app.kubernetes.io/managed-by": "helm",
						"kueue.x-k8s.io/queue-name":    "batch",
					},
				},

				// NS labels as tags
				NamespaceLabels: map[string]string{
					"ns_env":       "dev",
					"ns_ownerteam": "containers",
					"foo":          "bar",
				},

				// NS annotations as tags
				NamespaceAnnotations: map[string]string{
					"ns_tier":            "some_tier",
					"namespace_security": "critical",
				},

				// kube_service tags
				KubeServices: []string{"service1", "service2"},

				// Owner tags
				Owners: []workloadmeta.KubernetesPodOwner{
					{
						Kind: kubernetes.DeploymentKind,
						Name: svc,
					},
				},

				// PVC tags
				PersistentVolumeClaimNames: []string{"pvc-0"},

				// QOS tags
				QOSClass: "guaranteed",

				// Runtime Class tag
				RuntimeClass: "myclass",

				// Phase tags
				Phase: "Running",

				PriorityClass: "high-priority",
			},
			expected: []*types.TagInfo{
				{
					Source:   podSource,
					EntityID: podTaggerEntityID,
					HighCardTags: []string{
						"gitcommit:foobar",
					},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
						"kube_ownerref_name:datadog-agent",
					},
					LowCardTags: append([]string{
						"kube_app_instance:" + podName,
						"kube_app_name:" + svc,
						"kube_app_version:" + version,
						"kube_deployment:" + svc,
						"kube_namespace:" + podNamespace,
						"component:agent",
						"kube_app_component:agent",
						"kube_app_managed_by:helm",
						"kube_app_part_of:datadog",
						"kube_ownerref_kind:deployment",
						"kube_priority_class:high-priority",
						"kube_service:service1",
						"kube_service:service2",
						"kueue_local_queue:batch",
						"job_scheduler:kueue",
						"kube_qos:guaranteed",
						"kube_runtime_class:myclass",
						"ns_team:containers",
						"ns_env:dev",
						"ns_tier:some_tier",
						"ns_security:critical",
						"pod_phase:running",
						"pod_template_version:1.0.0",
						"team:container-integrations",
						"tier:node",
						"custom_generic_label:zoo",
						"custom_generic_annotation:gee",
					}, standardTags...),
					StandardTags: standardTags,
				},
			},
		},
		{
			name: "persistent volume claim tags activated",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
				},
				Containers: []workloadmeta.OrchestratorContainer{
					{
						ID:    noEnvContainerID,
						Name:  containerName,
						Image: image,
					},
				},
				Owners: []workloadmeta.KubernetesPodOwner{
					{
						Kind: kubernetes.StatefulSetKind,
					},
				},
				// PVC tags
				PersistentVolumeClaimNames: []string{"pvc-0"},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"kube_ownerref_kind:statefulset",
						"persistentvolumeclaim:pvc-0",
					},
					StandardTags: []string{},
				},
				{
					Source:   podSource,
					EntityID: noEnvContainerTaggerEntityID,
					HighCardTags: []string{
						"container_id:" + noEnvContainerID,
						fmt.Sprintf("display_container_name:%s_%s", runtimeContainerName, podName),
					},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"kube_container_name:" + containerName,
						"image_id:datadog/agent@sha256:a63d3f66fb2f69d955d4f2ca0b229385537a77872ffc04290acae65aed5317d2",
						"image_name:datadog/agent",
						"image_tag:latest",
						"short_image:agent",
						"kube_ownerref_kind:statefulset",
						"persistentvolumeclaim:pvc-0",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "pod with fully formed container, standard tags from env",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
				},
				Containers: []workloadmeta.OrchestratorContainer{
					{
						ID:    fullyFleshedContainerID,
						Name:  containerName,
						Image: image,
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
					},
					StandardTags: []string{},
				},
				{
					Source:   podSource,
					EntityID: fullyFleshedContainerTaggerEntityID,
					HighCardTags: []string{
						"container_id:" + fullyFleshedContainerID,
						fmt.Sprintf("display_container_name:%s_%s", runtimeContainerName, podName),
					},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: append([]string{
						"kube_namespace:" + podNamespace,
						"kube_container_name:" + containerName,
						"image_id:datadog/agent@sha256:a63d3f66fb2f69d955d4f2ca0b229385537a77872ffc04290acae65aed5317d2",
						"image_name:datadog/agent",
						"image_tag:latest",
						"short_image:agent",
					}, standardTags...),
					StandardTags: standardTags,
				},
			},
		},
		{
			name: "pod with fully formed container, standard tags from env with opentelemetry sdk",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
				},
				Containers: []workloadmeta.OrchestratorContainer{
					{
						ID:    otelEnvContainerID,
						Name:  containerName,
						Image: image,
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
					},
					StandardTags: []string{},
				},
				{
					Source:   podSource,
					EntityID: types.NewEntityID(types.ContainerID, otelEnvContainerID),
					HighCardTags: []string{
						"container_id:" + otelEnvContainerID,
						fmt.Sprintf("display_container_name:%s_%s", runtimeContainerName, podName),
					},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: append([]string{
						"kube_namespace:" + podNamespace,
						"kube_container_name:" + containerName,
						"image_id:datadog/agent@sha256:a63d3f66fb2f69d955d4f2ca0b229385537a77872ffc04290acae65aed5317d2",
						"image_name:datadog/agent",
						"image_tag:latest",
						"short_image:agent",
					}, standardTags...),
					StandardTags: standardTags,
				},
			},
		},
		{
			name: "pod with container, standard tags from labels",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
					Labels: map[string]string{
						"tags.datadoghq.com/agent.env":     env,
						"tags.datadoghq.com/agent.service": svc,
						"tags.datadoghq.com/agent.version": version,
					},
				},
				Containers: []workloadmeta.OrchestratorContainer{
					{
						ID:   noEnvContainerID,
						Name: containerName,
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
					},
					StandardTags: []string{},
				},
				{
					Source:   podSource,
					EntityID: noEnvContainerTaggerEntityID,
					HighCardTags: []string{
						"container_id:" + noEnvContainerID,
						fmt.Sprintf("display_container_name:%s_%s", runtimeContainerName, podName),
					},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: append([]string{
						"kube_namespace:" + podNamespace,
						"kube_container_name:" + containerName,
					}, standardTags...),
					StandardTags: standardTags,
				},
			},
		},
		{
			name: "pod from openshift deployment",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
					Annotations: map[string]string{
						"openshift.io/deployment-config.latest-version": "1",
						"openshift.io/deployment-config.name":           "gitlab-ce",
						"openshift.io/deployment.name":                  "gitlab-ce-1",
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
						"oshift_deployment:gitlab-ce-1",
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"oshift_deployment_config:gitlab-ce",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "pod with admission + remote config annotations",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
					Annotations: map[string]string{
						"admission.datadoghq.com/rc.id":  "id",
						"admission.datadoghq.com/rc.rev": "123",
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"dd_remote_config_id:id",
						"dd_remote_config_rev:123",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "pod owned by daemonset",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
				},
				Owners: []workloadmeta.KubernetesPodOwner{
					{
						Kind: kubernetes.DaemonSetKind,
						Name: "owner_name",
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
						"kube_ownerref_name:owner_name",
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"kube_ownerref_kind:daemonset",
						"kube_daemon_set:owner_name",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "pod owned by replication controller",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
				},
				Owners: []workloadmeta.KubernetesPodOwner{
					{
						Kind: kubernetes.ReplicationControllerKind,
						Name: "owner_name",
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
						"kube_ownerref_name:owner_name",
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"kube_ownerref_kind:replicationcontroller",
						"kube_replication_controller:owner_name",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "pod owned by statefulset with persistent volume claim",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
				},
				Owners: []workloadmeta.KubernetesPodOwner{
					{
						Kind: kubernetes.StatefulSetKind,
						Name: "owner_name",
					},
				},
				PersistentVolumeClaimNames: []string{
					"pvc-0",
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
						"kube_ownerref_name:owner_name",
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"kube_ownerref_kind:statefulset",
						"kube_stateful_set:owner_name",
						"persistentvolumeclaim:pvc-0",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "pod owned by job",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
				},
				Owners: []workloadmeta.KubernetesPodOwner{
					{
						Kind: kubernetes.JobKind,
						Name: "owner_name",
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
						"kube_ownerref_name:owner_name",
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"kube_ownerref_kind:job",
						"kube_job:owner_name",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "pod owned by cronjob",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
				},
				Owners: []workloadmeta.KubernetesPodOwner{
					{
						Kind: kubernetes.JobKind,
						// job owned by "some_cronjob".
						// Notice that, to make this test work, the job name
						// included after the "-" separator needs to be valid
						// according to the ParseCronJobForJob function.
						Name: "some_cronjob-123",
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
						"kube_ownerref_name:some_cronjob-123",
						"kube_job:some_cronjob-123",
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"kube_ownerref_kind:job",
						"kube_cronjob:some_cronjob",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "pod owned by replicaset without deployment",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
				},
				Owners: []workloadmeta.KubernetesPodOwner{
					{
						Kind: kubernetes.ReplicaSetKind,
						Name: "owner_name",
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
						"kube_ownerref_name:owner_name",
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"kube_ownerref_kind:replicaset",
						"kube_replica_set:owner_name",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "pod owned by replicaset that belongs to a deployment",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
					Labels: map[string]string{
						// Argo Rollout tags
						"rollouts-pod-template-hash": "490794276",
					},
				},
				Owners: []workloadmeta.KubernetesPodOwner{
					{
						Kind: kubernetes.ReplicaSetKind,
						// replicaset owned by "some_deployment"
						// Notice that, to make this test work, the replicaset
						// name included after the "-" separator needs to be
						// valid according to the ParseDeploymentForReplicaSet
						// function.
						Name: "some_deployment-bcd2",
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
						"kube_ownerref_name:some_deployment-bcd2",
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"kube_ownerref_kind:replicaset",
						"kube_replica_set:some_deployment-bcd2",
						"kube_deployment:some_deployment",
						"kube_argo_rollout:some_deployment",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "static tags",
			staticTags: map[string][]string{
				"eks_fargate_node": {"foobar"},
			},
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"eks_fargate_node:foobar",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "datadog autoscaling tag",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
					Annotations: map[string]string{
						datadogAutoscalingIDAnnotation: "datadogpodautoscaler",
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"kube_autoscaler_kind:datadogpodautoscaler",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "disable kube_service",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
					Annotations: map[string]string{
						"tags.datadoghq.com/disable": "kube_service",
					},
				},
				// kube_service tags
				KubeServices: []string{"service1", "service2"},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "pod with containers requesting gpu resources",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
				},
				GPUVendorList: []string{"nvidia"},
				Containers: []workloadmeta.OrchestratorContainer{
					{
						ID:    fullyFleshedContainerID,
						Name:  containerName,
						Image: image,
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"gpu_vendor:nvidia",
					},
					StandardTags: []string{},
				},
				{
					Source:   podSource,
					EntityID: fullyFleshedContainerTaggerEntityID,
					HighCardTags: []string{
						"container_id:" + fullyFleshedContainerID,
						fmt.Sprintf("display_container_name:%s_%s", runtimeContainerName, podName),
					},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: append([]string{
						"kube_namespace:" + podNamespace,
						"kube_container_name:" + containerName,
						"image_id:datadog/agent@sha256:a63d3f66fb2f69d955d4f2ca0b229385537a77872ffc04290acae65aed5317d2",
						"image_name:datadog/agent",
						"image_tag:latest",
						"short_image:agent",
						"gpu_vendor:nvidia",
					}, standardTags...),
					StandardTags: standardTags,
				},
			},
		},
		{
			name: "pod with template variables in AD annotation",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
					Annotations: map[string]string{
						"ad.datadoghq.com/tags": `{
							"pod_namespace":"%%kube_namespace%%",
							"pod_name":"%%kube_pod_name%%",
							"+pod_uid": "%%kube_pod_uid%%",
							"static":"value"
						}`,
					},
				},
				IP: "10.244.0.15",
			},
			expected: []*types.TagInfo{
				{
					Source:   podSource,
					EntityID: podTaggerEntityID,
					HighCardTags: []string{
						"pod_uid:" + podEntityID.ID,
					},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"pod_name:" + podName,
						"pod_namespace:" + podNamespace,
						"static:value",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "pod with container tag template variables in AD annotation",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
					Annotations: map[string]string{
						"ad.datadoghq.com/agent.tags": `{
							"container_host":"%%host%%",
							"pod_ref":"%%kube_pod_name%%",
							"namespace":"%%kube_namespace%%",
							"container_pid":"%%pid%%"
						}`,
					},
				},
				Containers: []workloadmeta.OrchestratorContainer{
					{
						ID:    fullyFleshedContainerID,
						Name:  containerName,
						Image: image,
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
					},
					StandardTags: []string{},
				},
				{
					Source:   podSource,
					EntityID: fullyFleshedContainerTaggerEntityID,
					HighCardTags: []string{
						"container_id:" + fullyFleshedContainerID,
						fmt.Sprintf("display_container_name:%s_%s", runtimeContainerName, podName),
					},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: append([]string{
						"kube_namespace:" + podNamespace,
						"kube_container_name:" + containerName,
						"container_host:172.17.0.2",
						"container_pid:1234",
						"image_id:datadog/agent@sha256:a63d3f66fb2f69d955d4f2ca0b229385537a77872ffc04290acae65aed5317d2",
						"image_name:datadog/agent",
						"image_tag:latest",
						"namespace:" + podNamespace,
						"pod_ref:" + podName,
						"short_image:agent",
					}, standardTags...),
					StandardTags: standardTags,
				},
			},
		},
		{
			name: "pod with environment variable in AD annotation is not resolved",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
					Annotations: map[string]string{
						"ad.datadoghq.com/tags": `{
							"test":"%%env_test_envvar%%",
							"static":"value"
						}`,
					},
				},
				IP: "10.244.0.15",
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"test:%%env_test_envvar%%",
						"static:value",
					},
					StandardTags: []string{},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := configmock.New(t)
			collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)
			collector.staticTags = tt.staticTags
			collector.initK8sResourcesMetaAsTags(tt.k8sResourcesLabelsAsTags, tt.k8sResourcesAnnotationsAsTags)

			actual := collector.handleKubePod(workloadmeta.Event{
				Type:   workloadmeta.EventTypeSet,
				Entity: &tt.pod,
			})

			assertTagInfoListEqual(t, tt.expected, actual)
		})
	}
}

func TestHandleKubePodWithoutPvcAsTags(t *testing.T) {
	const (
		noEnvContainerID     = "foobarbaz"
		containerName        = "agent"
		runtimeContainerName = "k8s_datadog-agent_agent"
		podName              = "datadog-agent-foobar"
		podNamespace         = "default"
	)

	podEntityID := workloadmeta.EntityID{
		Kind: workloadmeta.KindKubernetesPod,
		ID:   "foobar",
	}

	podTaggerEntityID := types.NewEntityID(types.KubernetesPodUID, podEntityID.ID)

	image := workloadmeta.ContainerImage{
		ID:        "datadog/agent@sha256:a63d3f66fb2f69d955d4f2ca0b229385537a77872ffc04290acae65aed5317d2",
		RawName:   "datadog/agent@sha256:a63d3f66fb2f69d955d4f2ca0b229385537a77872ffc04290acae65aed5317d2",
		Name:      "datadog/agent",
		ShortName: "agent",
		Tag:       "latest",
	}

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component {
			return config.NewMockWithOverrides(t, map[string]any{
				"kubernetes_persistent_volume_claims_as_tags": false,
			})
		}),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	store.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   noEnvContainerID,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: runtimeContainerName,
		},
	})

	tests := []struct {
		name                string
		staticTags          map[string][]string
		labelsAsTags        map[string]string
		annotationsAsTags   map[string]string
		nsLabelsAsTags      map[string]string
		nsAnnotationsAsTags map[string]string
		pod                 workloadmeta.KubernetesPod
		expected            []*types.TagInfo
	}{
		{
			name: "persistent volume claim tags deactivated",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
				},
				Containers: []workloadmeta.OrchestratorContainer{
					{
						ID:    noEnvContainerID,
						Name:  containerName,
						Image: image,
					},
				},
				Owners: []workloadmeta.KubernetesPodOwner{
					{
						Kind: kubernetes.StatefulSetKind,
					},
				},
				// PVC tags
				PersistentVolumeClaimNames: []string{"pvc-0"},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"kube_ownerref_kind:statefulset",
					},
					StandardTags: []string{},
				},
				{
					Source:   podSource,
					EntityID: types.NewEntityID(types.ContainerID, noEnvContainerID),
					HighCardTags: []string{
						"container_id:" + noEnvContainerID,
						fmt.Sprintf("display_container_name:%s_%s", runtimeContainerName, podName),
					},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
						"kube_container_name:" + containerName,
						"image_id:datadog/agent@sha256:a63d3f66fb2f69d955d4f2ca0b229385537a77872ffc04290acae65aed5317d2",
						"image_name:datadog/agent",
						"image_tag:latest",
						"short_image:agent",
						"kube_ownerref_kind:statefulset",
					},
					StandardTags: []string{},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := configmock.New(t)
			cfg.SetInTest("kubernetes_persistent_volume_claims_as_tags", false)
			collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)
			collector.staticTags = tt.staticTags

			actual := collector.handleKubePod(workloadmeta.Event{
				Type:   workloadmeta.EventTypeSet,
				Entity: &tt.pod,
			})

			assertTagInfoListEqual(t, tt.expected, actual)
		})
	}
}

func TestHandleKubePodNoContainerName(t *testing.T) {
	const (
		fullyFleshedContainerID = "foobarquux"
		noEnvContainerID        = "foobarbaz"
		containerName           = "agent"
		runtimeContainerName    = "k8s_datadog-agent_agent"
		podName                 = "datadog-agent-foobar"
		podNamespace            = "default"
		env                     = "production"
		svc                     = "datadog-agent"
		version                 = "7.32.0"
	)

	standardTags := []string{
		"env:" + env,
		"service:" + svc,
		"version:" + version,
	}

	podEntityID := workloadmeta.EntityID{
		Kind: workloadmeta.KindKubernetesPod,
		ID:   "foobar",
	}

	podTaggerEntityID := types.NewEntityID(types.KubernetesPodUID, podEntityID.ID)
	fullyFleshedContainerTaggerEntityID := types.NewEntityID(types.ContainerID, fullyFleshedContainerID)

	image := workloadmeta.ContainerImage{
		ID:        "datadog/agent@sha256:a63d3f66fb2f69d955d4f2ca0b229385537a77872ffc04290acae65aed5317d2",
		RawName:   "datadog/agent@sha256:a63d3f66fb2f69d955d4f2ca0b229385537a77872ffc04290acae65aed5317d2",
		Name:      "datadog/agent",
		ShortName: "agent",
		Tag:       "latest",
	}

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	store.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   fullyFleshedContainerID,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "",
		},
		Image: image,
		EnvVars: map[string]string{
			"DD_ENV":     env,
			"DD_SERVICE": svc,
			"DD_VERSION": version,
		},
	})
	store.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   noEnvContainerID,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: runtimeContainerName,
		},
	})

	tests := []struct {
		name                string
		staticTags          map[string][]string
		labelsAsTags        map[string]string
		annotationsAsTags   map[string]string
		nsLabelsAsTags      map[string]string
		nsAnnotationsAsTags map[string]string
		pod                 workloadmeta.KubernetesPod
		expected            []*types.TagInfo
	}{
		{
			name: "pod with no container name",
			pod: workloadmeta.KubernetesPod{
				EntityID: podEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      podName,
					Namespace: podNamespace,
				},
				Containers: []workloadmeta.OrchestratorContainer{
					{
						ID:    fullyFleshedContainerID,
						Name:  containerName,
						Image: image,
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:       podSource,
					EntityID:     podTaggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: []string{
						"kube_namespace:" + podNamespace,
					},
					StandardTags: []string{},
				},
				{
					Source:   podSource,
					EntityID: fullyFleshedContainerTaggerEntityID,
					HighCardTags: []string{
						"container_id:" + fullyFleshedContainerID,
						fmt.Sprintf("display_container_name:%s_%s", containerName, podName),
					},
					OrchestratorCardTags: []string{
						"pod_name:" + podName,
					},
					LowCardTags: append([]string{
						"kube_namespace:" + podNamespace,
						"kube_container_name:" + containerName,
						"image_id:datadog/agent@sha256:a63d3f66fb2f69d955d4f2ca0b229385537a77872ffc04290acae65aed5317d2",
						"image_name:datadog/agent",
						"image_tag:latest",
						"short_image:agent",
					}, standardTags...),
					StandardTags: standardTags,
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := configmock.New(t)
			collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)
			collector.staticTags = tt.staticTags

			actual := collector.handleKubePod(workloadmeta.Event{
				Type:   workloadmeta.EventTypeSet,
				Entity: &tt.pod,
			})

			assertTagInfoListEqual(t, tt.expected, actual)
		})
	}
}

func TestHandleKubeMetadata(t *testing.T) {
	const namespace = "foobar"

	kubeMetadataEntityID := workloadmeta.EntityID{
		Kind: workloadmeta.KindKubernetesMetadata,
		ID:   "namespaces//" + namespace,
	}

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	store.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesMetadata,
			ID:   "namespaces//" + namespace,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: namespace,
		},
	})

	tests := []struct {
		name                          string
		k8sResourcesAnnotationsAsTags map[string]map[string]string
		k8sResourcesLabelsAsTags      map[string]map[string]string
		kubeMetadata                  workloadmeta.KubernetesMetadata
		expected                      []*types.TagInfo
	}{
		{
			name: "namespace with labels and annotations as tags",
			k8sResourcesAnnotationsAsTags: map[string]map[string]string{
				"namespaces": {
					"ns_tier":            "ns_tier",
					"ns_custom":          "custom_generic_annotation",
					"namespace_security": "ns_security",
				},
			},
			k8sResourcesLabelsAsTags: map[string]map[string]string{
				"namespaces": {
					"ns_env":       "ns_env",
					"ns_custom":    "custom_generic_label",
					"ns_ownerteam": "ns_team",
				},
			},
			kubeMetadata: workloadmeta.KubernetesMetadata{
				EntityID: kubeMetadataEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: namespace,
					Labels: map[string]string{
						"a": "dev",
					},
					Annotations: map[string]string{
						"b": "some_tier",
					},
				},
				GVR: &schema.GroupVersionResource{
					Version:  "v1",
					Resource: "namespaces",
				},
			},
			expected: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(tt *testing.T) {
			cfg := configmock.New(t)
			collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

			collector.initK8sResourcesMetaAsTags(test.k8sResourcesLabelsAsTags, test.k8sResourcesAnnotationsAsTags)

			actual := collector.handleKubeMetadata(workloadmeta.Event{
				Type:   workloadmeta.EventTypeSet,
				Entity: &test.kubeMetadata,
			})

			assertTagInfoListEqual(tt, test.expected, actual)
		})
	}
}

func TestHandleKubeKueueQueue(t *testing.T) {
	queueID := workloadmeta.EntityID{
		Kind: workloadmeta.KindKubernetesKueueQueue,
		ID:   "localqueue/default/batch",
	}

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	cfg := configmock.New(t)
	cfg.SetInTest("kubernetes_resources_labels_as_tags", `{"localqueues.kueue.x-k8s.io": {"team": "team"}}`)
	cfg.SetInTest("kubernetes_resources_annotations_as_tags", `{"localqueues.kueue.x-k8s.io": {"owner": "+owner"}}`)
	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

	actual := collector.handleKubeKueueQueue(workloadmeta.Event{
		Type: workloadmeta.EventTypeSet,
		Entity: &workloadmeta.KubernetesKueueQueue{
			EntityID: queueID,
			EntityMeta: workloadmeta.EntityMeta{
				Name:        "batch",
				Namespace:   "default",
				Labels:      map[string]string{"team": "eng"},
				Annotations: map[string]string{"owner": "alice"},
			},
			QueueType:        workloadmeta.KueueLocalQueue,
			ClusterQueueName: "cluster-batch",
		},
		IsComplete: true,
	})

	expected := []*types.TagInfo{
		{
			Source:               kueueQueueSource,
			EntityID:             types.NewEntityID(types.KubernetesKueueQueue, queueID.ID),
			IsComplete:           true,
			HighCardTags:         []string{"owner:alice"},
			OrchestratorCardTags: []string{},
			LowCardTags: []string{
				"kube_namespace:default",
				"kueue_cluster_queue:cluster-batch",
				"kueue_local_queue:batch",
				"team:eng",
			},
			StandardTags: []string{},
		},
	}
	assertTagInfoListEqual(t, expected, actual)
}

func TestHandleKubeKueueQueueMetadataAsTags(t *testing.T) {
	queueID := workloadmeta.EntityID{
		Kind: workloadmeta.KindKubernetesKueueQueue,
		ID:   "localqueue/default/batch",
	}

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	cfg := configmock.New(t)
	cfg.SetInTest("kubernetes_resources_labels_as_tags", `{"localqueues.kueue.x-k8s.io": {"team": "team"}}`)
	cfg.SetInTest("kubernetes_resources_annotations_as_tags", `{"localqueues.kueue.x-k8s.io": {"owner": "+owner"}}`)
	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

	actual := collector.handleKubeKueueQueue(workloadmeta.Event{
		Type: workloadmeta.EventTypeSet,
		Entity: &workloadmeta.KubernetesKueueQueue{
			EntityID: queueID,
			EntityMeta: workloadmeta.EntityMeta{
				Name:        "batch",
				Namespace:   "default",
				Labels:      map[string]string{"team": "batch"},
				Annotations: map[string]string{"owner": "team-a"},
			},
			QueueType:        workloadmeta.KueueLocalQueue,
			ClusterQueueName: "cluster-batch",
		},
		IsComplete: true,
	})

	expected := []*types.TagInfo{
		{
			Source:               kueueQueueSource,
			EntityID:             types.NewEntityID(types.KubernetesKueueQueue, queueID.ID),
			IsComplete:           true,
			HighCardTags:         []string{"owner:team-a"},
			OrchestratorCardTags: []string{},
			LowCardTags: []string{
				"kube_namespace:default",
				"kueue_cluster_queue:cluster-batch",
				"kueue_local_queue:batch",
				"team:batch",
			},
			StandardTags: []string{},
		},
	}
	assertTagInfoListEqual(t, expected, actual)
}

func TestHandleKubeKueueResourceFlavor(t *testing.T) {
	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	cfg := configmock.New(t)
	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

	tests := []struct {
		name               string
		nodeAffinityLabels map[string]string
		expectedLowCard    []string
		expectedFlavorID   string
	}{
		{
			name:             "a100 sxm4",
			expectedFlavorID: "a100",
			nodeAffinityLabels: map[string]string{
				"nvidia.com/gpu.product":              "NVIDIA-A100-SXM4-40GB",
				"nvidia.com/gpu.family":               "Ampere",
				"nvidia.com/gpu.compute.major":        "8",
				"nvidia.com/cuda.driver-version.full": "535.104.12",
				"feature.node.kubernetes.io/gpu":      "true",
			},
			expectedLowCard: []string{
				"gpu_architecture:ampere",
				"gpu_compute_major:8",
				"gpu_device:nvidia_a100-sxm4-40gb",
				"gpu_driver_version:535.104.12",
				"gpu_type:a100",
				"gpu_vendor:nvidia",
				"kueue_resource_flavor:a100",
			},
		},
		{
			name:             "a100 pcie mig shared",
			expectedFlavorID: "a100-pcie-mig",
			nodeAffinityLabels: map[string]string{
				"nvidia.com/gpu.product": "NVIDIA-A100-80GB-PCIe-MIG-3g.40gb-SHARED",
			},
			expectedLowCard: []string{
				"gpu_device:nvidia_a100_80gb_pcie_mig_3g.40gb_shared",
				"gpu_type:a100",
				"gpu_vendor:nvidia",
				"kueue_resource_flavor:a100-pcie-mig",
			},
		},
		{
			name:             "tesla t4",
			expectedFlavorID: "t4",
			nodeAffinityLabels: map[string]string{
				"nvidia.com/gpu.product": "Tesla-T4",
			},
			expectedLowCard: []string{
				"gpu_device:tesla_t4",
				"gpu_type:t4",
				"gpu_vendor:nvidia",
				"kueue_resource_flavor:t4",
			},
		},
		{
			name:             "h100 nvl",
			expectedFlavorID: "h100-nvl",
			nodeAffinityLabels: map[string]string{
				"nvidia.com/gpu.product": "NVIDIA-H100-NVL-MIG-3g.47gb",
			},
			expectedLowCard: []string{
				"gpu_device:nvidia_h100_nvl_mig_3g.47gb",
				"gpu_type:h100",
				"gpu_vendor:nvidia",
				"kueue_resource_flavor:h100-nvl",
			},
		},
		{
			name:             "rtx ada",
			expectedFlavorID: "rtx-6000",
			nodeAffinityLabels: map[string]string{
				"nvidia.com/gpu.product": "NVIDIA-RTX-6000-Ada-Generation",
			},
			expectedLowCard: []string{
				"gpu_device:nvidia_rtx_6000_ada_generation",
				"gpu_type:rtx_6000",
				"gpu_vendor:nvidia",
				"kueue_resource_flavor:rtx-6000",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flavorID := workloadmeta.EntityID{
				Kind: workloadmeta.KindKubernetesKueueResourceFlavor,
				ID:   tt.expectedFlavorID,
			}

			actual := collector.handleKubeKueueResourceFlavor(workloadmeta.Event{
				Type: workloadmeta.EventTypeSet,
				Entity: &workloadmeta.KubernetesKueueResourceFlavor{
					EntityID: flavorID,
					EntityMeta: workloadmeta.EntityMeta{
						Name: tt.expectedFlavorID,
					},
					NodeAffinityLabels: tt.nodeAffinityLabels,
				},
				IsComplete: true,
			})

			expected := []*types.TagInfo{
				{
					Source:               kueueResourceFlavorSource,
					EntityID:             types.NewEntityID(types.KueueResourceFlavor, flavorID.ID),
					IsComplete:           true,
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags:          tt.expectedLowCard,
					StandardTags:         []string{},
				},
			}
			assertTagInfoListEqual(t, expected, actual)
		})
	}
}

func TestHandleKubeKueueWorkload(t *testing.T) {
	workloadID := workloadmeta.EntityID{
		Kind: workloadmeta.KindKubernetesKueueWorkload,
		ID:   "default/job-sample",
	}

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	store.Set(&workloadmeta.KubernetesKueueQueue{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesKueueQueue,
			ID:   "localqueue/default/batch",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "batch",
			Namespace: "default",
		},
		QueueType:        workloadmeta.KueueLocalQueue,
		ClusterQueueName: "cluster-batch",
	})
	store.Set(&workloadmeta.KubernetesKueueQueue{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesKueueQueue,
			ID:   "clusterqueue//cluster-batch",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "cluster-batch",
		},
		QueueType:        workloadmeta.KueueClusterQueue,
		ClusterQueueName: "cluster-batch",
	})
	store.Set(&workloadmeta.KubernetesKueueResourceFlavor{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesKueueResourceFlavor,
			ID:   "a100",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "a100",
		},
		NodeAffinityLabels: map[string]string{
			"nvidia.com/gpu.product": "NVIDIA-A100-SXM4-40GB",
		},
	})

	cfg := configmock.New(t)
	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)
	collector.initK8sResourcesMetaAsTags(
		map[string]map[string]string{
			"pods": {
				"team": "team",
			},
			kubernetes.KueueWorkloadResourceName + "." + kubernetes.KueueGroupName: {
				"team": "workload_team",
			},
		},
		map[string]map[string]string{
			"pods": {
				"workload-owner": "workload_owner",
			},
			kubernetes.KueueWorkloadResourceName + "." + kubernetes.KueueGroupName: {
				"owner": "workload_owner",
			},
		},
	)

	actual := collector.handleKubeKueueWorkload(workloadmeta.Event{
		Type: workloadmeta.EventTypeSet,
		Entity: &workloadmeta.KubernetesKueueWorkload{
			EntityID: workloadID,
			EntityMeta: workloadmeta.EntityMeta{
				Name:      "job-sample",
				Namespace: "default",
				UID:       "uid-job-sample",
				Labels: map[string]string{
					"team": "ml",
				},
				Annotations: map[string]string{
					"owner": "team-a",
				},
			},
			QueueName:        "batch",
			ClusterQueueName: "cluster-batch",
			PodTemplateLabels: map[string]string{
				"team":       "ccm-allocation",
				"spark-role": "driver",
			},
			PodTemplateAnnotations: map[string]string{
				"workload-owner": "gpu-monitoring",
			},
			PodSetAssignments: []workloadmeta.KueuePodSetAssignment{
				{Name: "main", Flavors: map[string]string{"cpu": "default", "nvidia.com/gpu": "a100"}},
				{Name: "sidecar", Flavors: map[string]string{"cpu": "default"}},
			},
		},
		IsComplete: true,
	})

	expected := []*types.TagInfo{
		{
			Source:       kueueWorkloadSource,
			EntityID:     types.NewEntityID(types.KueueWorkload, workloadID.ID),
			IsComplete:   true,
			HighCardTags: []string{},
			OrchestratorCardTags: []string{
				"kueue_workload:job-sample",
				"kueue_workload_uid:uid-job-sample",
			},
			LowCardTags: []string{
				"gpu_device:nvidia_a100-sxm4-40gb",
				"gpu_type:a100",
				"gpu_vendor:nvidia",
				"kube_namespace:default",
				"kueue_cluster_queue:cluster-batch",
				"kueue_local_queue:batch",
				"kueue_resource_flavor:a100",
				"kueue_resource_flavor:default",
				"team:ccm-allocation",
				"workload_owner:gpu-monitoring",
				"workload_owner:team-a",
				"workload_team:ml",
			},
			StandardTags: []string{},
		},
	}
	assertTagInfoListEqual(t, expected, actual)
}

func TestHandleKubeKueueWorkloadClusterQueueFromLocalQueue(t *testing.T) {
	workloadID := workloadmeta.EntityID{
		Kind: workloadmeta.KindKubernetesKueueWorkload,
		ID:   "default/job-sample",
	}

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	// Local queue carries the cluster queue association; the workload itself
	// has no ClusterQueueName, so it must be resolved from the local queue.
	store.Set(&workloadmeta.KubernetesKueueQueue{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesKueueQueue,
			ID:   "localqueue/default/batch",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "batch",
			Namespace: "default",
		},
		QueueType:        workloadmeta.KueueLocalQueue,
		ClusterQueueName: "cluster-batch",
	})

	cfg := configmock.New(t)
	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

	actual := collector.handleKubeKueueWorkload(workloadmeta.Event{
		Type: workloadmeta.EventTypeSet,
		Entity: &workloadmeta.KubernetesKueueWorkload{
			EntityID: workloadID,
			EntityMeta: workloadmeta.EntityMeta{
				Name:      "job-sample",
				Namespace: "default",
			},
			QueueName: "batch",
			// ClusterQueueName intentionally empty.
		},
		IsComplete: true,
	})

	require.Len(t, actual, 1)
	assert.Subset(t, actual[0].LowCardTags, []string{
		"kueue_local_queue:batch",
		"kueue_cluster_queue:cluster-batch",
	})
}

func TestKueueWorkloadResourceFlavorTagsPropagateToPodContainers(t *testing.T) {
	tests := []struct {
		name        string
		podLabels   map[string]string
		annotations map[string]string
	}{
		{
			name: "job or single pod workload annotation",
			podLabels: map[string]string{
				kubernetes.KueuePodSetLabelKey: "main",
			},
			annotations: map[string]string{
				kubernetes.KueueWorkloadAnnotationKey: "job-sample",
			},
		},
		{
			name: "pod group label",
			podLabels: map[string]string{
				kubernetes.KueuePodGroupNameLabelKey: "job-sample",
				kubernetes.KueuePodSetLabelKey:       "main",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			const (
				podUID      = "pod-uid"
				containerID = "container-id"
			)

			store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() config.Component { return config.NewMock(t) }),
				fx.Supply(context.Background()),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))
			store.Set(&workloadmeta.Container{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindContainer,
					ID:   containerID,
				},
			})
			store.Set(&workloadmeta.KubernetesKueueWorkload{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubernetesKueueWorkload,
					ID:   "default/job-sample",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name:      "job-sample",
					Namespace: "default",
				},
				QueueName:        "batch",
				ClusterQueueName: "cluster-batch",
				PodTemplateLabels: map[string]string{
					"team": "ccm-allocation",
				},
				PodTemplateAnnotations: map[string]string{
					"workload-owner": "gpu-monitoring",
				},
				PodSetAssignments: []workloadmeta.KueuePodSetAssignment{
					{Name: "main", Flavors: map[string]string{"nvidia.com/gpu": "a100"}},
					{Name: "other", Flavors: map[string]string{"nvidia.com/gpu": "h100"}},
				},
			})
			store.Set(&workloadmeta.KubernetesKueueResourceFlavor{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubernetesKueueResourceFlavor,
					ID:   "a100",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name: "a100",
				},
				NodeAffinityLabels: map[string]string{
					"nvidia.com/gpu.product": "NVIDIA-A100-SXM4-40GB",
					"nvidia.com/gpu.family":  "Ampere",
				},
			})
			store.Set(&workloadmeta.KubernetesKueueResourceFlavor{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubernetesKueueResourceFlavor,
					ID:   "h100",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name: "h100",
				},
				NodeAffinityLabels: map[string]string{
					"nvidia.com/gpu.product": "NVIDIA-H100-80GB-HBM3",
					"nvidia.com/gpu.family":  "Hopper",
				},
			})

			cfg := configmock.New(t)
			collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)
			collector.initK8sResourcesMetaAsTags(
				map[string]map[string]string{
					"pods": {"team": "team"},
				},
				nil,
			)

			actual := collector.handleKubePod(workloadmeta.Event{
				Type: workloadmeta.EventTypeSet,
				Entity: &workloadmeta.KubernetesPod{
					EntityID: workloadmeta.EntityID{
						Kind: workloadmeta.KindKubernetesPod,
						ID:   podUID,
					},
					EntityMeta: workloadmeta.EntityMeta{
						Name:        "pod",
						Namespace:   "default",
						Labels:      test.podLabels,
						Annotations: test.annotations,
					},
					Containers: []workloadmeta.OrchestratorContainer{
						{
							ID:   containerID,
							Name: "app",
						},
					},
				},
				IsComplete: true,
			})

			assert.Len(t, actual, 2)
			for _, tagInfo := range actual {
				if tagInfo.EntityID != types.NewEntityID(types.ContainerID, containerID) {
					continue
				}
				assert.Subset(t, tagInfo.LowCardTags, []string{
					"gpu_architecture:ampere",
					"gpu_device:nvidia_a100-sxm4-40gb",
					"gpu_type:a100",
					"gpu_vendor:nvidia",
					"kueue_cluster_queue:cluster-batch",
					"kueue_local_queue:batch",
					"kueue_resource_flavor:a100",
					"team:ccm-allocation",
				})
				assert.NotContains(t, tagInfo.LowCardTags, "workload-owner:gpu-monitoring")
				assert.Subset(t, tagInfo.OrchestratorCardTags, []string{
					"kueue_workload:job-sample",
				})
				assert.NotContains(t, tagInfo.LowCardTags, "gpu_architecture:hopper")
				assert.NotContains(t, tagInfo.LowCardTags, "gpu_device:nvidia_h100-80gb-hbm3")
				assert.NotContains(t, tagInfo.LowCardTags, "gpu_type:h100")
				assert.NotContains(t, tagInfo.LowCardTags, "kueue_resource_flavor:h100")
				return
			}
			t.Fatal("container tag info not found")
		})
	}
}

func TestKueueWorkloadResourceFlavorTagsWithoutPodSetPropagateAllFlavors(t *testing.T) {
	const (
		podUID      = "pod-uid"
		containerID = "container-id"
	)

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	store.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   containerID,
		},
	})
	store.Set(&workloadmeta.KubernetesKueueWorkload{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesKueueWorkload,
			ID:   "default/job-sample",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "job-sample",
			Namespace: "default",
		},
		QueueName:        "batch",
		ClusterQueueName: "cluster-batch",
		PodSetAssignments: []workloadmeta.KueuePodSetAssignment{
			{Name: "main", Flavors: map[string]string{"nvidia.com/gpu": "a100"}},
			{Name: "other", Flavors: map[string]string{"nvidia.com/gpu": "h100"}},
		},
	})

	cfg := configmock.New(t)
	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

	actual := collector.handleKubePod(workloadmeta.Event{
		Type: workloadmeta.EventTypeSet,
		Entity: &workloadmeta.KubernetesPod{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindKubernetesPod,
				ID:   podUID,
			},
			EntityMeta: workloadmeta.EntityMeta{
				Name:      "pod",
				Namespace: "default",
				Annotations: map[string]string{
					kubernetes.KueueWorkloadAnnotationKey: "job-sample",
				},
			},
			Containers: []workloadmeta.OrchestratorContainer{
				{
					ID:   containerID,
					Name: "app",
				},
			},
		},
		IsComplete: true,
	})

	assert.Len(t, actual, 2)
	for _, tagInfo := range actual {
		if tagInfo.EntityID != types.NewEntityID(types.ContainerID, containerID) {
			continue
		}
		assert.Subset(t, tagInfo.LowCardTags, []string{
			"kueue_cluster_queue:cluster-batch",
			"kueue_local_queue:batch",
			"kueue_resource_flavor:a100",
			"kueue_resource_flavor:h100",
		})
		assert.Subset(t, tagInfo.OrchestratorCardTags, []string{
			"kueue_workload:job-sample",
		})
		return
	}
	t.Fatal("container tag info not found")
}

func TestKueueWorkloadFallbackToPodQueueLabels(t *testing.T) {
	const (
		podUID      = "pod-uid"
		containerID = "container-id"
	)

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	store.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   containerID,
		},
	})

	cfg := configmock.New(t)
	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

	actual := collector.handleKubePod(workloadmeta.Event{
		Type: workloadmeta.EventTypeSet,
		Entity: &workloadmeta.KubernetesPod{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindKubernetesPod,
				ID:   podUID,
			},
			EntityMeta: workloadmeta.EntityMeta{
				Name:      "pod",
				Namespace: "default",
				Labels: map[string]string{
					kubernetes.KueueLocalQueueNameLabelKey:   "batch",
					kubernetes.KueueClusterQueueNameLabelKey: "cluster-batch",
					kubernetes.KueuePodSetLabelKey:           "main",
				},
				Annotations: map[string]string{
					kubernetes.KueueWorkloadAnnotationKey: "missing-workload",
				},
			},
			Containers: []workloadmeta.OrchestratorContainer{
				{
					ID:   containerID,
					Name: "app",
				},
			},
		},
		IsComplete: true,
	})

	assert.Len(t, actual, 2)
	for _, tagInfo := range actual {
		if tagInfo.EntityID != types.NewEntityID(types.ContainerID, containerID) {
			continue
		}
		assert.Subset(t, tagInfo.LowCardTags, []string{
			"kueue_cluster_queue:cluster-batch",
			"kueue_local_queue:batch",
		})
		assert.NotContains(t, tagInfo.LowCardTags, "kueue_workload:missing-workload")
		return
	}
	t.Fatal("container tag info not found")
}

func TestKueueWorkloadMissingPodSetAssignmentSkipsResourceFlavorTags(t *testing.T) {
	const (
		podUID      = "pod-uid"
		containerID = "container-id"
	)

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	store.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   containerID,
		},
	})
	store.Set(&workloadmeta.KubernetesKueueWorkload{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesKueueWorkload,
			ID:   "default/job-sample",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "job-sample",
			Namespace: "default",
		},
		QueueName:        "batch",
		ClusterQueueName: "cluster-batch",
		PodSetAssignments: []workloadmeta.KueuePodSetAssignment{
			{Name: "other", Flavors: map[string]string{"nvidia.com/gpu": "a100"}},
		},
	})

	cfg := configmock.New(t)
	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

	actual := collector.handleKubePod(workloadmeta.Event{
		Type: workloadmeta.EventTypeSet,
		Entity: &workloadmeta.KubernetesPod{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindKubernetesPod,
				ID:   podUID,
			},
			EntityMeta: workloadmeta.EntityMeta{
				Name:      "pod",
				Namespace: "default",
				Labels: map[string]string{
					kubernetes.KueueLocalQueueNameLabelKey:   "batch",
					kubernetes.KueueClusterQueueNameLabelKey: "cluster-batch",
					kubernetes.KueuePodSetLabelKey:           "main",
				},
				Annotations: map[string]string{
					kubernetes.KueueWorkloadAnnotationKey: "job-sample",
				},
			},
			Containers: []workloadmeta.OrchestratorContainer{
				{
					ID:   containerID,
					Name: "app",
				},
			},
		},
		IsComplete: true,
	})

	assert.Len(t, actual, 2)
	for _, tagInfo := range actual {
		if tagInfo.EntityID != types.NewEntityID(types.ContainerID, containerID) {
			continue
		}
		assert.Subset(t, tagInfo.LowCardTags, []string{
			"kueue_cluster_queue:cluster-batch",
			"kueue_local_queue:batch",
		})
		assert.Subset(t, tagInfo.OrchestratorCardTags, []string{
			"kueue_workload:job-sample",
		})
		assert.NotContains(t, tagInfo.LowCardTags, "kueue_resource_flavor:a100")
		return
	}
	t.Fatal("container tag info not found")
}

func TestKueueQueueEntityTagsPropagateToPodContainers(t *testing.T) {
	const (
		podUID      = "pod-uid"
		containerID = "container-id"
	)

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	store.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   containerID,
		},
	})

	cfg := configmock.New(t)
	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)
	store.Set(&workloadmeta.KubernetesKueueQueue{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesKueueQueue,
			ID:   "localqueue/default/batch",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "batch",
			Namespace: "default",
		},
		QueueType:        workloadmeta.KueueLocalQueue,
		ClusterQueueName: "cluster-batch",
	})

	actual := collector.handleKubePod(workloadmeta.Event{
		Type: workloadmeta.EventTypeSet,
		Entity: &workloadmeta.KubernetesPod{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindKubernetesPod,
				ID:   podUID,
			},
			EntityMeta: workloadmeta.EntityMeta{
				Name:      "pod",
				Namespace: "default",
				Labels: map[string]string{
					kubernetes.KueueLocalQueueNameLabelKey: "batch",
				},
			},
			Containers: []workloadmeta.OrchestratorContainer{
				{
					ID:   containerID,
					Name: "app",
				},
			},
		},
		IsComplete: true,
	})

	assert.Len(t, actual, 2)
	for _, tagInfo := range actual {
		if tagInfo.EntityID != types.NewEntityID(types.ContainerID, containerID) {
			continue
		}
		assert.Subset(t, tagInfo.LowCardTags, []string{
			"kube_namespace:default",
			"kueue_cluster_queue:cluster-batch",
			"kueue_local_queue:batch",
		})
		return
	}
	t.Fatal("container tag info not found")
}

func TestKueuePodLabelTagsPropagateWhenQueueEntityIsMissing(t *testing.T) {
	const (
		podUID      = "pod-uid"
		containerID = "container-id"
	)

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	store.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   containerID,
		},
	})

	cfg := configmock.New(t)
	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

	actual := collector.handleKubePod(workloadmeta.Event{
		Type: workloadmeta.EventTypeSet,
		Entity: &workloadmeta.KubernetesPod{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindKubernetesPod,
				ID:   podUID,
			},
			EntityMeta: workloadmeta.EntityMeta{
				Name:      "pod",
				Namespace: "default",
				Labels: map[string]string{
					kubernetes.KueueLocalQueueNameLabelKey:   "batch",
					kubernetes.KueueClusterQueueNameLabelKey: "cluster-batch",
				},
			},
			Containers: []workloadmeta.OrchestratorContainer{
				{
					ID:   containerID,
					Name: "app",
				},
			},
		},
		IsComplete: true,
	})

	assert.Len(t, actual, 2)
	for _, tagInfo := range actual {
		if tagInfo.EntityID != types.NewEntityID(types.ContainerID, containerID) {
			continue
		}
		assert.Subset(t, tagInfo.LowCardTags, []string{
			"kueue_cluster_queue:cluster-batch",
			"kueue_local_queue:batch",
		})
		return
	}
	t.Fatal("container tag info not found")
}

func TestKueueSchedulerTags(t *testing.T) {
	const containerID = "container-id"
	workload := &workloadmeta.KubernetesKueueWorkload{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesKueueWorkload,
			ID:   workloadmeta.GenerateKueueWorkloadEntityID("default", "job-sample"),
		},
		EntityMeta: workloadmeta.EntityMeta{Name: "job-sample", Namespace: "default"},
		QueueName:  "batch",
	}
	localQueue := &workloadmeta.KubernetesKueueQueue{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesKueueQueue,
			ID:   "localqueue/default/batch",
		},
		EntityMeta:       workloadmeta.EntityMeta{Name: "batch", Namespace: "default"},
		QueueType:        workloadmeta.KueueLocalQueue,
		ClusterQueueName: "cluster-batch",
	}

	for _, tt := range []struct {
		name        string
		entities    []workloadmeta.Entity
		labels      map[string]string
		annotations map[string]string
		expected    []string
	}{
		{
			name:        "from the Workload and its LocalQueue",
			entities:    []workloadmeta.Entity{workload, localQueue},
			annotations: map[string]string{kubernetes.KueueWorkloadAnnotationKey: "job-sample"},
			expected: []string{
				"job_scheduler:kueue",
				"job_scheduler_queue:cluster-batch",
				"job_scheduler_workload:job-sample",
			},
		},
		{
			name:   "from the pod labels when the Workload is missing",
			labels: map[string]string{kubernetes.KueueLocalQueueNameLabelKey: "batch", kubernetes.KueueClusterQueueNameLabelKey: "cluster-batch"},
			annotations: map[string]string{
				kubernetes.KueueWorkloadAnnotationKey: "missing-workload",
			},
			expected: []string{"job_scheduler:kueue", "job_scheduler_queue:cluster-batch"},
		},
		{
			name:     "with the ClusterQueue of the LocalQueue entity",
			entities: []workloadmeta.Entity{localQueue},
			labels:   map[string]string{kubernetes.KueueQueueNameLabelKey: "batch"},
			expected: []string{"job_scheduler:kueue", "job_scheduler_queue:cluster-batch"},
		},
		{
			name:     "with only a LocalQueue name",
			labels:   map[string]string{kubernetes.KueueQueueNameLabelKey: "batch"},
			expected: []string{"job_scheduler:kueue"},
		},
		{
			name:   "not for pods without Kueue information",
			labels: map[string]string{"app": "web"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() config.Component { return config.NewMock(t) }),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))
			store.Set(&workloadmeta.Container{EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID}})
			for _, entity := range tt.entities {
				store.Set(entity)
			}
			collector := NewWorkloadMetaCollector(context.Background(), configmock.New(t), store, nil)

			tagInfos := collector.handleKubePod(workloadmeta.Event{
				Type: workloadmeta.EventTypeSet,
				Entity: &workloadmeta.KubernetesPod{
					EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "pod-uid"},
					EntityMeta: workloadmeta.EntityMeta{
						Name:        "pod",
						Namespace:   "default",
						Labels:      tt.labels,
						Annotations: tt.annotations,
					},
					Containers: []workloadmeta.OrchestratorContainer{{ID: containerID, Name: "app"}},
				},
				IsComplete: true,
			})

			require.Len(t, tagInfos, 2)
			for _, tagInfo := range tagInfos {
				var schedulerTags []string
				for _, tag := range append(tagInfo.LowCardTags, tagInfo.OrchestratorCardTags...) {
					if strings.HasPrefix(tag, "job_scheduler") {
						schedulerTags = append(schedulerTags, tag)
					}
				}
				assert.ElementsMatch(t, tt.expected, schedulerTags, "tags of %s", tagInfo.EntityID)
			}
		})
	}
}

func TestKAIPodGroupTagsPropagateToPodAndContainer(t *testing.T) {
	const (
		namespace    = "team-a"
		podGroupName = "pg-train"
		containerID  = "container-id"
	)
	podTaggerID := types.NewEntityID(types.KubernetesPodUID, "pod-uid")
	containerTaggerID := types.NewEntityID(types.ContainerID, containerID)

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	cfg := configmock.New(t)
	cfg.SetInTest("kubernetes_resources_labels_as_tags", `{"podgroups.scheduling.run.ai": {"team": "kai_team"}}`)
	collectorCh := make(chan []*types.TagInfo, 10)
	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, &fakeProcessor{collectorCh})

	process := func(ev workloadmeta.Event) map[types.EntityID]*types.TagInfo {
		collector.processEvents(workloadmeta.EventBundle{Events: []workloadmeta.Event{ev}, Ch: make(chan struct{})})
		tagInfos := make(map[types.EntityID]*types.TagInfo)
		for len(collectorCh) > 0 {
			for _, tagInfo := range <-collectorCh {
				tagInfos[tagInfo.EntityID] = tagInfo
			}
		}
		return tagInfos
	}
	setPodGroup := func(podGroupNamespace, queue string) map[types.EntityID]*types.TagInfo {
		podGroup := &workloadmeta.KubernetesKAIPodGroup{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindKubernetesKAIPodGroup,
				ID:   workloadmeta.GenerateKAIPodGroupEntityID(podGroupNamespace, podGroupName),
			},
			EntityMeta: workloadmeta.EntityMeta{
				Name:      podGroupName,
				Namespace: podGroupNamespace,
				Labels:    map[string]string{"team": "ml"},
			},
			QueueName: queue,
		}
		store.Set(podGroup)
		return process(workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: podGroup})
	}
	assertKAITags := func(tagInfos map[types.EntityID]*types.TagInfo, expected []string) {
		t.Helper()
		for _, entityID := range []types.EntityID{podTaggerID, containerTaggerID} {
			require.Contains(t, tagInfos, entityID)
			var kaiTags []string
			for _, tag := range append(tagInfos[entityID].LowCardTags, tagInfos[entityID].OrchestratorCardTags...) {
				if strings.HasPrefix(tag, "job_scheduler") || strings.HasPrefix(tag, "kai_") {
					kaiTags = append(kaiTags, tag)
				}
			}
			assert.ElementsMatch(t, expected, kaiTags, "tags of %s", entityID)
		}
	}
	podLabelTags := []string{"job_scheduler:kai", "job_scheduler_queue:label-queue", "kai_queue:label-queue"}
	podGroupTags := func(queue string) []string {
		return []string{
			"job_scheduler:kai", "job_scheduler_queue:" + queue, "kai_queue:" + queue,
			"job_scheduler_workload:" + podGroupName, "kai_pod_group:" + podGroupName, "kai_team:ml",
		}
	}

	pod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: podTaggerID.GetID()},
		EntityMeta: workloadmeta.EntityMeta{
			Name:        "pod",
			Namespace:   namespace,
			Labels:      map[string]string{kubernetes.KAIQueueLabelKey: "label-queue"},
			Annotations: map[string]string{kubernetes.KAIPodGroupAnnotationKey: podGroupName},
		},
		Containers: []workloadmeta.OrchestratorContainer{{ID: containerID, Name: "main"}},
	}
	store.Set(&workloadmeta.Container{EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID}})
	store.Set(pod)
	podEvent := workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: pod}

	// The pod arrives before its PodGroup.
	assertKAITags(process(podEvent), podLabelTags)

	// A PodGroup with the same name in another namespace is not the pod's.
	assert.Empty(t, setPodGroup("team-b", "other-queue"))

	assertKAITags(setPodGroup(namespace, "queue-a"), podGroupTags("queue-a"))
	assertKAITags(setPodGroup(namespace, "queue-b"), podGroupTags("queue-b"))

	// The pod arrives after its PodGroup.
	assertKAITags(process(podEvent), podGroupTags("queue-b"))

	podGroup, err := store.GetKubernetesKAIPodGroup(workloadmeta.GenerateKAIPodGroupEntityID(namespace, podGroupName))
	require.NoError(t, err)
	store.Unset(podGroup)
	assertKAITags(process(workloadmeta.Event{Type: workloadmeta.EventTypeUnset, Entity: podGroup}), podLabelTags)
}

func TestDynamoInferenceTagsPropagateToPodAndContainer(t *testing.T) {
	for _, tt := range []struct {
		name          string
		componentType string
		subType       string
		wantComponent string
	}{
		{name: "deployment only"},
		{name: "frontend", componentType: "frontend", wantComponent: "frontend"},
		{name: "decode", componentType: "decode", wantComponent: "decode"},
		{name: "prefill", componentType: "prefill", wantComponent: "prefill"},
		{name: "worker", componentType: "worker", wantComponent: "worker"},
		{name: "planner", componentType: "planner", wantComponent: "planner"},
		{name: "decode subtype", componentType: "worker", subType: "decode", wantComponent: "decode"},
		{name: "prefill subtype", componentType: "worker", subType: "prefill", wantComponent: "prefill"},
		{name: "subtype only", subType: "decode", wantComponent: "decode"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const containerID = "dynamo-worker-container"

			store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() config.Component { return config.NewMock(t) }),
				fx.Supply(context.Background()),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))
			store.Set(&workloadmeta.Container{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindContainer,
					ID:   containerID,
				},
			})

			collector := NewWorkloadMetaCollector(context.Background(), configmock.New(t), store, nil)
			labels := map[string]string{kubernetes.DynamoGraphDeploymentNameLabelKey: "my-model"}
			if tt.componentType != "" {
				labels[kubernetes.DynamoComponentTypeLabelKey] = tt.componentType
			}
			if tt.subType != "" {
				labels[kubernetes.DynamoSubComponentTypeLabelKey] = tt.subType
			}
			tagInfos := collector.handleKubePod(workloadmeta.Event{
				Type: workloadmeta.EventTypeSet,
				Entity: &workloadmeta.KubernetesPod{
					EntityID: workloadmeta.EntityID{
						Kind: workloadmeta.KindKubernetesPod,
						ID:   "dynamo-worker-pod",
					},
					EntityMeta: workloadmeta.EntityMeta{
						Name:      "dynamo-worker",
						Namespace: "inference",
						Labels:    labels,
					},
					Containers: []workloadmeta.OrchestratorContainer{
						{ID: containerID, Name: "worker"},
					},
				},
				IsComplete: true,
			})

			require.Len(t, tagInfos, 2)
			for _, tagInfo := range tagInfos {
				assert.Contains(t, tagInfo.LowCardTags, "dynamo_graph_deployment:my-model")
				assert.NotContains(t, tagInfo.HighCardTags, "dynamo_graph_deployment:my-model")
				assert.Contains(t, tagInfo.LowCardTags, "inference_workload:my-model")
				assert.NotContains(t, tagInfo.HighCardTags, "inference_workload:my-model")
				var components []string
				for _, tag := range tagInfo.LowCardTags {
					if strings.HasPrefix(tag, "inference_workload_component:") {
						components = append(components, tag)
					}
				}
				if tt.wantComponent == "" {
					assert.Empty(t, components)
				} else {
					assert.Equal(t, []string{"inference_workload_component:" + tt.wantComponent}, components)
				}
				for _, tag := range tagInfo.HighCardTags {
					assert.False(t, strings.HasPrefix(tag, "inference_workload_component:"))
				}
			}
		})
	}
}

func TestKubeAIInferenceTagsPropagateToPodAndContainer(t *testing.T) {
	for _, tt := range []struct {
		name         string
		owners       []workloadmeta.KubernetesPodOwner
		labels       map[string]string
		wantWorkload string
	}{
		{
			name: "KubeAI Model owner without labels",
			owners: []workloadmeta.KubernetesPodOwner{
				{Kind: "Model", Group: "kubeai.org", Name: "my-model"},
			},
			wantWorkload: "my-model",
		},
		{
			name: "owner name takes priority over labels",
			owners: []workloadmeta.KubernetesPodOwner{
				{Kind: "Model", Group: "kubeai.org", Name: "my-model"},
			},
			labels: map[string]string{
				"kubeai.org/model":                  "other-model",
				"model":                             "legacy-model",
				kubernetes.KubeAppManagedByLabelKey: "kubeai",
				kubernetes.KubeAppComponentLabelKey: "server",
			},
			wantWorkload: "my-model",
		},
		{
			name: "KubeAI Model among other owners",
			owners: []workloadmeta.KubernetesPodOwner{
				{Kind: "ReplicaSet", Group: "apps", Name: "model-1234"},
				{Kind: "Model", Group: "other.example.com", Name: "other-model"},
				{Kind: "Model", Group: "kubeai.org", Name: "my-model"},
			},
			wantWorkload: "my-model",
		},
		{
			name: "Model from another API group",
			owners: []workloadmeta.KubernetesPodOwner{
				{Kind: "Model", Group: "other.example.com", Name: "other-model"},
			},
		},
		{
			name:   "Model without API group",
			owners: []workloadmeta.KubernetesPodOwner{{Kind: "Model", Name: "other-model"}},
		},
		{
			name: "other kind in KubeAI API group",
			owners: []workloadmeta.KubernetesPodOwner{
				{Kind: "Other", Group: "kubeai.org", Name: "other-model"},
			},
		},
		{
			name:   "empty Model owner name",
			owners: []workloadmeta.KubernetesPodOwner{{Kind: "Model", Group: "kubeai.org"}},
		},
		{
			name:   "blank Model owner name",
			owners: []workloadmeta.KubernetesPodOwner{{Kind: "Model", Group: "kubeai.org", Name: " "}},
		},
		{
			name: "labels without Model owner",
			labels: map[string]string{
				"kubeai.org/model":                  "my-model",
				"model":                             "my-model",
				kubernetes.KubeAppManagedByLabelKey: "kubeai",
			},
		},
		{name: "no owners or labels"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const containerID = "kubeai-server-container"
			const podID = "kubeai-model-pod"

			store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() config.Component { return config.NewMock(t) }),
				fx.Supply(t.Context()),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))
			store.Set(&workloadmeta.Container{
				EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
			})

			collector := NewWorkloadMetaCollector(t.Context(), configmock.New(t), store, nil)
			tagInfos := collector.handleKubePod(workloadmeta.Event{
				Type: workloadmeta.EventTypeSet,
				Entity: &workloadmeta.KubernetesPod{
					EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: podID},
					EntityMeta: workloadmeta.EntityMeta{
						Name: "model-my-model", Namespace: "inference", Labels: tt.labels,
					},
					Owners:     tt.owners,
					Containers: []workloadmeta.OrchestratorContainer{{ID: containerID, Name: "server"}},
				},
				IsComplete: true,
			})

			require.Len(t, tagInfos, 2)
			assert.Equal(t, types.NewEntityID(types.KubernetesPodUID, podID), tagInfos[0].EntityID)
			assert.Equal(t, types.NewEntityID(types.ContainerID, containerID), tagInfos[1].EntityID)
			for _, tagInfo := range tagInfos {
				var inferenceTags []string
				for _, tag := range tagInfo.LowCardTags {
					if strings.HasPrefix(tag, "inference_workload:") || strings.HasPrefix(tag, "inference_workload_component:") {
						inferenceTags = append(inferenceTags, tag)
					}
				}
				var expected []string
				if tt.wantWorkload != "" {
					expected = []string{"inference_workload:" + tt.wantWorkload, "inference_workload_component:inference"}
				}
				assert.ElementsMatch(t, expected, inferenceTags)
				for _, tag := range append(tagInfo.HighCardTags, tagInfo.OrchestratorCardTags...) {
					assert.False(t, strings.HasPrefix(tag, "inference_workload:") || strings.HasPrefix(tag, "inference_workload_component:"))
				}
			}
		})
	}
}

func TestKServeInferenceTagsPropagateToPodAndContainer(t *testing.T) {
	for _, tt := range []struct {
		name            string
		partOf          string
		workload        string
		component       string
		dynamoWorkload  string
		dynamoComponent string
		wantWorkload    string
		wantComponent   string
	}{
		{name: "aggregated", partOf: "llminferenceservice", workload: "my-model", component: "llminferenceservice-workload", wantWorkload: "my-model", wantComponent: "llminferenceservice-workload"},
		{name: "prefill", partOf: "llminferenceservice", workload: "my-model", component: "llminferenceservice-workload-prefill", wantWorkload: "my-model", wantComponent: "llminferenceservice-workload-prefill"},
		{name: "router", partOf: "llminferenceservice", workload: "my-model", component: "llminferenceservice-router", wantWorkload: "my-model", wantComponent: "llminferenceservice-router"},
		{name: "scheduler", partOf: "llminferenceservice", workload: "my-model", component: "llminferenceservice-router-scheduler", wantWorkload: "my-model", wantComponent: "llminferenceservice-router-scheduler"},
		{name: "missing component", partOf: "llminferenceservice", workload: "my-model", wantWorkload: "my-model"},
		{name: "missing name", partOf: "llminferenceservice", component: "llminferenceservice-workload", wantComponent: "llminferenceservice-workload"},
		{name: "missing part-of", workload: "other-app", component: "llminferenceservice-workload"},
		{name: "other application", partOf: "other-app", workload: "my-model", component: "llminferenceservice-workload"},
		{name: "no labels"},
		{name: "Dynamo labels take priority", partOf: "llminferenceservice", workload: "kserve-model", component: "llminferenceservice-workload", dynamoWorkload: "dynamo-model", dynamoComponent: "decode", wantWorkload: "dynamo-model", wantComponent: "decode"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const containerID = "kserve-worker-container"

			store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() config.Component { return config.NewMock(t) }),
				fx.Supply(t.Context()),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))
			store.Set(&workloadmeta.Container{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindContainer,
					ID:   containerID,
				},
			})

			collector := NewWorkloadMetaCollector(t.Context(), configmock.New(t), store, nil)
			labels := map[string]string{
				kubernetes.KubeAppPartOfLabelKey:             tt.partOf,
				kubernetes.KubeAppNameLabelKey:               tt.workload,
				kubernetes.KubeAppComponentLabelKey:          tt.component,
				kubernetes.DynamoGraphDeploymentNameLabelKey: tt.dynamoWorkload,
				kubernetes.DynamoComponentTypeLabelKey:       tt.dynamoComponent,
			}
			tagInfos := collector.handleKubePod(workloadmeta.Event{
				Type: workloadmeta.EventTypeSet,
				Entity: &workloadmeta.KubernetesPod{
					EntityID: workloadmeta.EntityID{
						Kind: workloadmeta.KindKubernetesPod,
						ID:   "kserve-worker-pod",
					},
					EntityMeta: workloadmeta.EntityMeta{
						Name:      "kserve-worker",
						Namespace: "inference",
						Labels:    labels,
					},
					Containers: []workloadmeta.OrchestratorContainer{
						{ID: containerID, Name: "worker"},
					},
				},
				IsComplete: true,
			})

			require.Len(t, tagInfos, 2)
			assert.Equal(t, types.NewEntityID(types.KubernetesPodUID, "kserve-worker-pod"), tagInfos[0].EntityID)
			assert.Equal(t, types.NewEntityID(types.ContainerID, containerID), tagInfos[1].EntityID)
			for _, tagInfo := range tagInfos {
				var inferenceTags []string
				for _, tag := range tagInfo.LowCardTags {
					if strings.HasPrefix(tag, "inference_workload:") || strings.HasPrefix(tag, "inference_workload_component:") {
						inferenceTags = append(inferenceTags, tag)
					}
				}
				var expected []string
				if tt.wantWorkload != "" {
					expected = append(expected, "inference_workload:"+tt.wantWorkload)
				}
				if tt.wantComponent != "" {
					expected = append(expected, "inference_workload_component:"+tt.wantComponent)
				}
				assert.ElementsMatch(t, expected, inferenceTags)
				for _, tag := range append(tagInfo.HighCardTags, tagInfo.OrchestratorCardTags...) {
					assert.False(t, strings.HasPrefix(tag, "inference_workload:") || strings.HasPrefix(tag, "inference_workload_component:"))
				}
			}
		})
	}
}

func TestRayInferenceTagsPropagateToPodAndContainer(t *testing.T) {
	for _, tt := range []struct {
		name          string
		cluster       string
		serve         string
		nodeType      string
		group         string
		image         string
		wantWorkload  string
		wantComponent string
	}{
		{image: "rayproject/ray-llm:2.59.0-py312-cu130-aarch64", name: "head", cluster: "ray-aggregated-4spzc", serve: "true", nodeType: "head", group: "headgroup", wantWorkload: "ray-aggregated", wantComponent: "head"},
		{image: "rayproject/ray-llm:2.59.0-py312-cu130-aarch64", name: "aggregated", cluster: "ray-aggregated-4spzc", serve: "true", nodeType: "worker", group: "aggregated", wantWorkload: "ray-aggregated", wantComponent: "aggregated"},
		{image: "rayproject/ray-llm:2.59.0-py312-cu130-aarch64", name: "decode", cluster: "ray-disaggregated-hc686", serve: "true", nodeType: "worker", group: "decode", wantWorkload: "ray-disaggregated", wantComponent: "decode"},
		{image: "rayproject/ray-llm:2.59.0-py312-cu130-aarch64", name: "prefill", cluster: "ray-disaggregated-hc686", serve: "true", nodeType: "worker", group: "prefill", wantWorkload: "ray-disaggregated", wantComponent: "prefill"},
		{image: "rayproject/ray-llm:2.59.0-py312-cu130-aarch64", name: "custom group", cluster: "serve", serve: "true", nodeType: "worker", group: "gpu-workers", wantWorkload: "serve", wantComponent: "gpu-workers"},
		{image: "rayproject/ray-llm:2.59.0-py312-cu130-aarch64", name: "no group", cluster: "serve", serve: "true", nodeType: "worker", wantWorkload: "serve", wantComponent: "worker"},
		{image: "rayproject/ray-llm:2.59.0-py312-cu130-aarch64", name: "no node type", cluster: "serve", serve: "true", group: "decode", wantWorkload: "serve"},
		{image: "rayproject/ray-llm:2.59.0-py312-cu130-aarch64", name: "batch", cluster: "batch", nodeType: "worker", group: "decode"},
		{image: "rayproject/ray-llm:2.59.0-py312-cu130-aarch64", name: "head excluded from traffic", cluster: "serve", serve: "false", nodeType: "head", wantWorkload: "serve", wantComponent: "head"},
		{image: "rayproject/ray-llm:2.59.0-py312-cu130-aarch64", name: "no cluster", serve: "true", nodeType: "worker", group: "decode"},
		{image: "rayproject/ray-llm:2.59.0-py312-cu130-aarch64", name: "unrelated pod"},
		{name: "generic Ray Serve", image: "rayproject/ray:2.59.0", cluster: "serve", serve: "true", nodeType: "worker", group: "decode"},
		{name: "Ray ML", image: "rayproject/ray-ml:2.59.0", cluster: "serve", serve: "true", nodeType: "worker"},
		{name: "custom registry", image: "example.com/rayproject/ray-llm:2.59.0", cluster: "serve", serve: "true", nodeType: "worker", wantWorkload: "serve", wantComponent: "worker"},
		{name: "custom namespace", image: "docker.io/example/ray-llm:2.59.0", cluster: "serve", serve: "true", nodeType: "worker", wantWorkload: "serve", wantComponent: "worker"},
		{name: "custom Ray LLM image", image: "rayproject/ray-llm-custom:2.59.0", cluster: "serve", serve: "true", nodeType: "worker", wantWorkload: "serve", wantComponent: "worker"},
		{name: "private Ray LLM service", image: "example.com/team/llm/apps/ray-llm-service:vllm-stable-nydus@sha256:0123456789abcdef", cluster: "nlq-mixed-nqlnx", serve: "true", nodeType: "worker", group: "a10", wantWorkload: "nlq-mixed", wantComponent: "a10"},
		{name: "vLLM image", image: "vllm/vllm-openai:latest", cluster: "serve", serve: "true", nodeType: "worker", wantWorkload: "serve", wantComponent: "worker"},
		{name: "custom vLLM image", image: "example.com/team/custom-vllm-server:latest", cluster: "serve", serve: "true", nodeType: "worker", wantWorkload: "serve", wantComponent: "worker"},
		{name: "LLM registry only", image: "ray-llm.example.com/team/ray:latest", cluster: "serve", serve: "true", nodeType: "worker"},
		{name: "LLM namespace only", image: "example.com/vllm/ray:latest", cluster: "serve", serve: "true", nodeType: "worker"},
		{name: "LLM tag only", image: "example.com/team/ray:vllm-stable-nydus", cluster: "serve", serve: "true", nodeType: "worker"},
		{name: "generic LLM image", image: "example.com/team/llm-training:latest", cluster: "serve", serve: "true", nodeType: "worker"},
		{name: "vLLM without Serve", image: "vllm/vllm-openai:latest", cluster: "batch", nodeType: "worker"},
		{name: "missing image", cluster: "serve", serve: "true", nodeType: "worker"},
		{name: "explicit Docker Hub", image: "docker.io/rayproject/ray-llm:2.59.0", cluster: "serve", serve: "true", nodeType: "worker", wantWorkload: "serve", wantComponent: "worker"},
		{name: "Docker Hub index", image: "index.docker.io/rayproject/ray-llm:2.59.0", cluster: "serve", serve: "true", nodeType: "worker", wantWorkload: "serve", wantComponent: "worker"},
		{name: "Docker Hub registry", image: "registry-1.docker.io/rayproject/ray-llm:2.59.0", cluster: "serve", serve: "true", nodeType: "worker", wantWorkload: "serve", wantComponent: "worker"},
		{name: "digest", image: "rayproject/ray-llm@sha256:0123456789abcdef", cluster: "serve", serve: "true", nodeType: "worker", wantWorkload: "serve", wantComponent: "worker"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const containerID = "ray-container"
			store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() config.Component { return config.NewMock(t) }),
				fx.Supply(t.Context()),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))
			store.Set(&workloadmeta.Container{
				EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
			})
			var image workloadmeta.ContainerImage
			if tt.image != "" {
				var err error
				image, err = workloadmeta.NewContainerImage("", tt.image)
				require.NoError(t, err)
			}
			collector := NewWorkloadMetaCollector(t.Context(), configmock.New(t), store, nil)
			pod := &workloadmeta.KubernetesPod{
				EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "ray-pod"},
				EntityMeta: workloadmeta.EntityMeta{
					Name: "ray-pod", Namespace: "ray",
					Labels: map[string]string{
						kubernetes.RayClusterLabelKey:   tt.cluster,
						kubernetes.RayServeLabelKey:     tt.serve,
						kubernetes.RayNodeTypeLabelKey:  tt.nodeType,
						kubernetes.RayNodeGroupLabelKey: tt.group,
					},
				},
				Containers: []workloadmeta.OrchestratorContainer{{ID: containerID, Name: "ray-worker", Image: image}},
			}
			check := func(wantWorkload, wantComponent string) {
				tagInfos := collector.handleKubePod(workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: pod, IsComplete: true})
				require.Len(t, tagInfos, 2)
				for _, tagInfo := range tagInfos {
					var inferenceTags []string
					for _, tag := range tagInfo.LowCardTags {
						if strings.HasPrefix(tag, "inference_workload:") || strings.HasPrefix(tag, "inference_workload_component:") {
							inferenceTags = append(inferenceTags, tag)
						}
					}
					var expected []string
					if wantWorkload != "" {
						expected = append(expected, "inference_workload:"+wantWorkload)
					}
					if wantComponent != "" {
						expected = append(expected, "inference_workload_component:"+wantComponent)
					}
					assert.ElementsMatch(t, expected, inferenceTags)
					for _, tag := range append(tagInfo.HighCardTags, tagInfo.OrchestratorCardTags...) {
						assert.False(t, strings.HasPrefix(tag, "inference_workload:") || strings.HasPrefix(tag, "inference_workload_component:"))
					}
				}
			}
			if tt.serve == "" {
				delete(pod.Labels, kubernetes.RayServeLabelKey)
			}
			check(tt.wantWorkload, tt.wantComponent)
			// Changes to traffic readiness must not change workload identity.
			if tt.serve != "" {
				pod.Labels[kubernetes.RayServeLabelKey] = "false"
				check(tt.wantWorkload, tt.wantComponent)
				pod.Labels[kubernetes.RayServeLabelKey] = "true"
				check(tt.wantWorkload, tt.wantComponent)
			}
			// A change to a generic Ray image must remove the inference tags.
			pod.Containers[0].Image = workloadmeta.ContainerImage{Name: "rayproject/ray"}
			check("", "")
			pod.Containers[0].Image = image
			// Removing RayService identity must remove the inference tags.
			delete(pod.Labels, kubernetes.RayServeLabelKey)
			check("", "")
		})
	}
}

func TestRayLLMContainerIdentification(t *testing.T) {
	assert.False(t, isRayLLMPod(&workloadmeta.KubernetesPod{}))
	assert.False(t, isRayLLMPod(&workloadmeta.KubernetesPod{
		Containers: []workloadmeta.OrchestratorContainer{
			{Name: "ray-worker", Image: workloadmeta.ContainerImage{Name: "rayproject/ray"}},
			{Name: "sidecar", Image: workloadmeta.ContainerImage{Name: "vllm/vllm-openai"}},
		},
	}))
	for _, name := range []string{"ray-head", "ray-worker", "llm", "custom-ray"} {
		assert.True(t, isRayLLMPod(&workloadmeta.KubernetesPod{
			Containers: []workloadmeta.OrchestratorContainer{
				{Name: name, Image: workloadmeta.ContainerImage{Name: "rayproject/ray-llm"}},
				{Name: "autoscaler", Image: workloadmeta.ContainerImage{Name: "rayproject/ray"}},
			},
		}))
	}
}

func TestKServeInferenceServiceTagsPropagateToPodAndContainer(t *testing.T) {
	for _, tt := range []struct {
		name           string
		service        string
		component      string
		image          string
		dynamoWorkload string
		wantWorkload   string
		wantComponent  string
	}{
		{name: "vllm predictor", service: "faq-assistant", component: "predictor", image: "nvcr.io/nvidia/ai-dynamo/vllm-runtime", wantWorkload: "faq-assistant", wantComponent: "predictor"},
		{name: "huggingface server", service: "llama", component: "predictor", image: "kserve/huggingfaceserver", wantWorkload: "llama", wantComponent: "predictor"},
		{name: "missing component", service: "llama", image: "vllm/vllm-openai", wantWorkload: "llama"},
		{name: "sklearn predictor", service: "iris", component: "predictor", image: "kserve/sklearnserver"},
		{name: "custom transformer", service: "llama", component: "transformer", image: "example.com/tokenizer"},
		{name: "missing service label", component: "predictor", image: "vllm/vllm-openai"},
		{name: "Dynamo labels take priority", service: "kserve-model", component: "predictor", image: "vllm/vllm-openai", dynamoWorkload: "dynamo-model", wantWorkload: "dynamo-model"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const containerID = "kserve-predictor-container"

			store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() config.Component { return config.NewMock(t) }),
				fx.Supply(t.Context()),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))
			store.Set(&workloadmeta.Container{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindContainer,
					ID:   containerID,
				},
			})

			collector := NewWorkloadMetaCollector(t.Context(), configmock.New(t), store, nil)
			labels := map[string]string{
				kubernetes.KServeInferenceServiceLabelKey:    tt.service,
				kubernetes.KServeComponentLabelKey:           tt.component,
				kubernetes.DynamoGraphDeploymentNameLabelKey: tt.dynamoWorkload,
			}
			tagInfos := collector.handleKubePod(workloadmeta.Event{
				Type: workloadmeta.EventTypeSet,
				Entity: &workloadmeta.KubernetesPod{
					EntityID: workloadmeta.EntityID{
						Kind: workloadmeta.KindKubernetesPod,
						ID:   "kserve-predictor-pod",
					},
					EntityMeta: workloadmeta.EntityMeta{
						Name:      "kserve-predictor",
						Namespace: "inference",
						Labels:    labels,
					},
					Containers: []workloadmeta.OrchestratorContainer{
						{ID: containerID, Name: kubernetes.KServeContainerName, Image: workloadmeta.ContainerImage{Name: tt.image}},
					},
				},
				IsComplete: true,
			})

			require.Len(t, tagInfos, 2)
			for _, tagInfo := range tagInfos {
				var inferenceTags []string
				for _, tag := range tagInfo.LowCardTags {
					if strings.HasPrefix(tag, "inference_workload:") || strings.HasPrefix(tag, "inference_workload_component:") {
						inferenceTags = append(inferenceTags, tag)
					}
				}
				var expected []string
				if tt.wantWorkload != "" {
					expected = append(expected, "inference_workload:"+tt.wantWorkload)
				}
				if tt.wantComponent != "" {
					expected = append(expected, "inference_workload_component:"+tt.wantComponent)
				}
				assert.ElementsMatch(t, expected, inferenceTags)
			}
		})
	}
}

func TestIsKServeLLMPod(t *testing.T) {
	for _, tt := range []struct {
		image, tag string
		want       bool
	}{
		{image: "vllm/vllm-openai", want: true},
		{image: "lmsysorg/sglang", want: true},
		{image: "ghcr.io/huggingface/text-generation-inference", want: true},
		{image: "nvcr.io/nvidia/tensorrt-llm/release", want: true},
		{image: "nvcr.io/nvidia/tritonserver", tag: "25.01-trtllm-python-py3", want: true},
		{image: "nvcr.io/nvidia/tritonserver", tag: "25.01-py3"},
		{image: "ghcr.io/ggml-org/llama.cpp", want: true},
		{image: "openmmlab/lmdeploy", want: true},
		{image: "kserve/huggingfaceserver", want: true},
		{image: "kserve/sklearnserver"},
		{image: "vllm.example.com:5000/app"},
	} {
		t.Run(tt.image+":"+tt.tag, func(t *testing.T) {
			assert.Equal(t, tt.want, isKServeLLMPod(&workloadmeta.KubernetesPod{
				Containers: []workloadmeta.OrchestratorContainer{
					{Name: "queue-proxy", Image: workloadmeta.ContainerImage{Name: "knative-releases/knative.dev/serving/cmd/queue"}},
					{Name: kubernetes.KServeContainerName, Image: workloadmeta.ContainerImage{Name: tt.image, Tag: tt.tag}},
				},
			}))
		})
	}
	assert.False(t, isKServeLLMPod(&workloadmeta.KubernetesPod{}))
	// Without a serving container name, the first container is used.
	assert.True(t, isKServeLLMPod(&workloadmeta.KubernetesPod{
		Containers: []workloadmeta.OrchestratorContainer{
			{Name: "server", Image: workloadmeta.ContainerImage{Name: "vllm/vllm-openai"}},
			{Name: "sidecar", Image: workloadmeta.ContainerImage{Name: "busybox"}},
		},
	}))
}

func TestHandleKubeCRD(t *testing.T) {
	const (
		crdNamespace = "datadog"
		crdName      = "datadogagent.datadoghq.com"
		crdGroup     = "datadoghq.com"
		crdKind      = "DatadogAgent"
		crdVersion   = "v1alpha1"
	)

	kubeCRDID := string(util.GenerateKubeMetadataEntityID(crdGroup, crdKind, crdNamespace, crdName))

	kubeCRDEntityID := workloadmeta.EntityID{
		Kind: workloadmeta.KindCRD,
		ID:   kubeCRDID,
	}

	taggerEntityID := types.NewEntityID(types.Crd, kubeCRDEntityID.ID)

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	store.Set(&workloadmeta.CRD{
		EntityID: kubeCRDEntityID,
		EntityMeta: workloadmeta.EntityMeta{
			Name:      crdName,
			Namespace: crdNamespace,
		},
		Group:   crdGroup,
		Kind:    crdKind,
		Version: crdVersion,
	})

	tests := []struct {
		name     string
		kubeCRD  workloadmeta.CRD
		expected []*types.TagInfo
	}{
		{
			name: "CRD entity",
			kubeCRD: workloadmeta.CRD{
				EntityID: kubeCRDEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name:      crdName,
					Namespace: crdNamespace,
				},
				Version: crdVersion,
				Group:   crdGroup,
				Kind:    crdKind,
			},
			expected: []*types.TagInfo{
				{
					Source:               crdSource,
					EntityID:             taggerEntityID,
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					StandardTags:         []string{},
					LowCardTags: []string{
						"crd_group:" + crdGroup,
						"crd_kind:" + crdKind,
						"crd_version:" + crdVersion,
						"crd_namespace:" + crdNamespace,
						"crd_name:" + crdName,
					},
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(tt *testing.T) {
			cfg := configmock.New(t)
			collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

			actual := collector.handleCRD(workloadmeta.Event{
				Type:   workloadmeta.EventTypeSet,
				Entity: &test.kubeCRD,
			})

			assertTagInfoListEqual(tt, test.expected, actual)
		})
	}
}

func TestHandleKubeDeployment(t *testing.T) {
	const deploymentName = "fooapp"

	kubeMetadataID := string(util.GenerateKubeMetadataEntityID("apps", "deployments", "default", deploymentName))

	kubeMetadataEntityID := workloadmeta.EntityID{
		Kind: workloadmeta.KindKubernetesMetadata,
		ID:   kubeMetadataID,
	}

	taggerEntityID := types.NewEntityID(types.KubernetesMetadata, kubeMetadataEntityID.ID)

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	store.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesMetadata,
			ID:   kubeMetadataID,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      deploymentName,
			Namespace: "default",
		},
	})

	tests := []struct {
		name                          string
		k8sResourcesAnnotationsAsTags map[string]map[string]string
		k8sResourcesLabelsAsTags      map[string]map[string]string
		kubeMetadata                  workloadmeta.KubernetesMetadata
		expected                      []*types.TagInfo
	}{
		{
			name: "deployment with no matching labels/annotations for annotations/labels as tags. should return nil to avoid empty tagger entity",
			k8sResourcesAnnotationsAsTags: map[string]map[string]string{
				"deployments.apps": {
					"depl_tier":   "depl_tier",
					"depl_custom": "custom_generic_annotation",
				},
			},
			k8sResourcesLabelsAsTags: map[string]map[string]string{
				"deployments.apps": {
					"depl_env":    "depl_env",
					"depl_custom": "custom_generic_label",
				},
			},
			kubeMetadata: workloadmeta.KubernetesMetadata{
				EntityID: kubeMetadataEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: deploymentName,
					Labels: map[string]string{
						"a": "dev",
					},
					Annotations: map[string]string{
						"b": "some_tier",
					},
				},
				GVR: &schema.GroupVersionResource{
					Version:  "v1",
					Group:    "apps",
					Resource: "deployments",
				},
			},
			expected: nil,
		},
		{
			name: "deployment with generic annotations/labels as tags",
			k8sResourcesAnnotationsAsTags: map[string]map[string]string{
				"deployments.apps": {
					"depl_tier":   "depl_tier",
					"depl_custom": "custom_generic_annotation",
				},
			},
			k8sResourcesLabelsAsTags: map[string]map[string]string{
				"deployments.apps": {
					"depl_env":    "depl_env",
					"depl_custom": "custom_generic_label",
				},
			},
			kubeMetadata: workloadmeta.KubernetesMetadata{
				EntityID: kubeMetadataEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: deploymentName,
					Labels: map[string]string{
						"depl_env":       "dev",
						"depl_ownerteam": "containers",
						"foo":            "bar",
						"depl_custom":    "zoo",
					},
					Annotations: map[string]string{
						"depl_tier":     "some_tier",
						"depl_security": "critical",
						"depl_custom":   "gee",
					},
				},
				GVR: &schema.GroupVersionResource{
					Version:  "v1",
					Group:    "apps",
					Resource: "deployments",
				},
			},
			expected: []*types.TagInfo{
				{
					Source:               kubeMetadataSource,
					EntityID:             taggerEntityID,
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"depl_env:dev",
						"depl_tier:some_tier",
						"custom_generic_label:zoo",
						"custom_generic_annotation:gee",
					},
					StandardTags: []string{},
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(tt *testing.T) {
			cfg := configmock.New(t)
			collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

			collector.initK8sResourcesMetaAsTags(test.k8sResourcesLabelsAsTags, test.k8sResourcesAnnotationsAsTags)

			actual := collector.handleKubeMetadata(workloadmeta.Event{
				Type:   workloadmeta.EventTypeSet,
				Entity: &test.kubeMetadata,
			})

			assertTagInfoListEqual(tt, test.expected, actual)
		})
	}
}

func TestHandleECSTask(t *testing.T) {
	const (
		containerID   = "foobarquux"
		containerName = "agent"
	)

	entityID := workloadmeta.EntityID{
		Kind: workloadmeta.KindECSTask,
		ID:   "foobar",
	}

	taggerEntityID := types.NewEntityID(types.ContainerID, containerID)

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component {
			return config.NewMockWithOverrides(t, map[string]any{
				"ecs_collect_resource_tags_ec2": true,
			})
		}),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	store.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   containerID,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: containerName,
		},
	})

	tests := []struct {
		name     string
		task     workloadmeta.ECSTask
		expected []*types.TagInfo
	}{
		{
			name: "basic ECS EC2 task",
			task: workloadmeta.ECSTask{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: "foobar",
				},
				Tags: map[string]string{
					"aws:ecs:clusterName": "ecs-cluster",
					"aws:ecs:serviceName": "datadog-agent",
					"owner_team":          "container-integrations",
				},
				ContainerInstanceTags: map[string]string{
					"instance_type": "g4dn.xlarge",
				},
				ClusterName:  "ecs-cluster",
				Family:       "datadog-agent",
				Version:      "1",
				AWSAccountID: "1234567891234",
				LaunchType:   workloadmeta.ECSLaunchTypeEC2,
				Containers: []workloadmeta.OrchestratorContainer{
					{
						ID:   containerID,
						Name: containerName,
					},
				},
				ServiceName:       "datadog-agent-service",
				Region:            "us-east-1",
				ClusterARN:        "arn:aws:ecs:us-east-1:1234567891234:cluster/ecs-cluster",
				ServiceARN:        "arn:aws:ecs:us-east-1:1234567891234:service/ecs-cluster/datadog-agent-service",
				TaskDefinitionARN: "arn:aws:ecs:us-east-1:1234567891234:task-definition/datadog-agent:1",
			},
			expected: []*types.TagInfo{
				{
					Source:       taskSource,
					EntityID:     taggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"task_arn:foobar",
						"task_definition_arn:arn:aws:ecs:us-east-1:1234567891234:task-definition/datadog-agent:1",
					},
					LowCardTags: []string{
						"cluster_name:ecs-cluster",
						"ecs_cluster_name:ecs-cluster",
						"ecs_container_name:agent",
						"instance_type:g4dn.xlarge",
						"owner_team:container-integrations",
						"task_family:datadog-agent",
						"task_name:datadog-agent",
						"task_version:1",
						"ecs_service:datadog-agent-service",
						"aws_account:1234567891234",
						"region:us-east-1",
						"cluster_arn:arn:aws:ecs:us-east-1:1234567891234:cluster/ecs-cluster",
						"service_arn:arn:aws:ecs:us-east-1:1234567891234:service/ecs-cluster/datadog-agent-service",
					},
					StandardTags: []string{},
				},
				{
					Source:               taskSource,
					EntityID:             types.GetGlobalEntityID(),
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"ecs_cluster_name:ecs-cluster",
						"cluster_arn:arn:aws:ecs:us-east-1:1234567891234:cluster/ecs-cluster",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "basic ECS Fargate task",
			task: workloadmeta.ECSTask{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: "foobar",
				},
				ClusterName: "ecs-cluster",
				Family:      "datadog-agent",
				Version:     "1",
				LaunchType:  workloadmeta.ECSLaunchTypeFargate,
				Containers: []workloadmeta.OrchestratorContainer{
					{
						ID:   containerID,
						Name: containerName,
					},
				},
				AvailabilityZone:  "us-east-1c",
				Region:            "us-east-1",
				AWSAccountID:      "1234567891234",
				ClusterARN:        "arn:aws:ecs:us-east-1:1234567891234:cluster/ecs-cluster",
				ServiceARN:        "arn:aws:ecs:us-east-1:1234567891234:service/ecs-cluster/datadog-agent-service",
				TaskDefinitionARN: "arn:aws:ecs:us-east-1:1234567891234:task-definition/datadog-agent:1",
			},
			expected: []*types.TagInfo{
				{
					Source:       taskSource,
					EntityID:     taggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"task_arn:foobar",
						"task_definition_arn:arn:aws:ecs:us-east-1:1234567891234:task-definition/datadog-agent:1",
					},
					LowCardTags: []string{
						"cluster_name:ecs-cluster",
						"ecs_cluster_name:ecs-cluster",
						"ecs_container_name:agent",
						"task_family:datadog-agent",
						"task_name:datadog-agent",
						"task_version:1",
						"availability_zone:us-east-1c",
						"availability-zone:us-east-1c",
						"region:us-east-1",
						"aws_account:1234567891234",
						"cluster_arn:arn:aws:ecs:us-east-1:1234567891234:cluster/ecs-cluster",
						"service_arn:arn:aws:ecs:us-east-1:1234567891234:service/ecs-cluster/datadog-agent-service",
					},
					StandardTags: []string{},
				},
				{
					Source:       taskSource,
					EntityID:     types.GetGlobalEntityID(),
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"task_arn:foobar",
						"task_definition_arn:arn:aws:ecs:us-east-1:1234567891234:task-definition/datadog-agent:1",
					},
					LowCardTags: []string{
						"cluster_name:ecs-cluster",
						"ecs_cluster_name:ecs-cluster",
						"task_family:datadog-agent",
						"task_name:datadog-agent",
						"task_version:1",
						"availability_zone:us-east-1c",
						"availability-zone:us-east-1c",
						"region:us-east-1",
						"aws_account:1234567891234",
						"cluster_arn:arn:aws:ecs:us-east-1:1234567891234:cluster/ecs-cluster",
						"service_arn:arn:aws:ecs:us-east-1:1234567891234:service/ecs-cluster/datadog-agent-service",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "ECS Managed Instances daemon task",
			task: workloadmeta.ECSTask{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: "foobar",
				},
				ClusterName:  "ecs-cluster",
				Family:       "datadog-agent-daemon",
				Version:      "1",
				AWSAccountID: "1234567891234",
				LaunchType:   workloadmeta.ECSLaunchTypeManagedInstances,
				Containers: []workloadmeta.OrchestratorContainer{
					{
						ID:   containerID,
						Name: containerName,
					},
				},
				DaemonName:        "datadog-agent-daemon-daemon-o9hflg",
				Region:            "us-east-1",
				ClusterARN:        "arn:aws:ecs:us-east-1:1234567891234:cluster/ecs-cluster",
				DaemonARN:         "arn:aws:ecs:us-east-1:1234567891234:daemon/ecs-cluster/datadog-agent-daemon-daemon-o9hflg",
				TaskDefinitionARN: "arn:aws:ecs:us-east-1:1234567891234:daemon-task-definition/datadog-agent-daemon:1",
			},
			expected: []*types.TagInfo{
				{
					Source:       taskSource,
					EntityID:     taggerEntityID,
					HighCardTags: []string{},
					OrchestratorCardTags: []string{
						"task_arn:foobar",
						"daemon_task_definition_arn:arn:aws:ecs:us-east-1:1234567891234:daemon-task-definition/datadog-agent-daemon:1",
					},
					LowCardTags: []string{
						"cluster_name:ecs-cluster",
						"ecs_cluster_name:ecs-cluster",
						"ecs_container_name:agent",
						"task_family:datadog-agent-daemon",
						"task_name:datadog-agent-daemon",
						"task_version:1",
						"ecs_daemon:datadog-agent-daemon-daemon-o9hflg",
						"aws_account:1234567891234",
						"region:us-east-1",
						"cluster_arn:arn:aws:ecs:us-east-1:1234567891234:cluster/ecs-cluster",
						"daemon_arn:arn:aws:ecs:us-east-1:1234567891234:daemon/ecs-cluster/datadog-agent-daemon-daemon-o9hflg",
					},
					StandardTags: []string{},
				},
				{
					Source:               taskSource,
					EntityID:             types.GetGlobalEntityID(),
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"ecs_cluster_name:ecs-cluster",
						"cluster_arn:arn:aws:ecs:us-east-1:1234567891234:cluster/ecs-cluster",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			// Tasks can be emitted from metadata API that are still pending
			// and thus only contain constant task-definition level metadata
			// It should not trigger an update to the global-entity
			name: "partially empty ECS EC2 task",
			task: workloadmeta.ECSTask{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: "foobar",
				},
				Tags:                  map[string]string{},
				ContainerInstanceTags: map[string]string{},
				ClusterName:           "",
				Family:                "datadog-agent",
				Version:               "1",
				AWSAccountID:          "1234567891234",
				KnownStatus:           "PENDING",
				DesiredStatus:         "RUNNING",
				LaunchType:            workloadmeta.ECSLaunchTypeEC2,
				Containers:            []workloadmeta.OrchestratorContainer{},
				ServiceName:           "",
				Region:                "us-east-1",
				ClusterARN:            "",
				ServiceARN:            "",
				TaskDefinitionARN:     "arn:aws:ecs:us-east-1:1234567891234:task-definition/datadog-agent:1",
			},
			expected: []*types.TagInfo{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := configmock.New(t)
			cfg.SetInTest("ecs_collect_resource_tags_ec2", true)
			collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

			actual := collector.handleECSTask(workloadmeta.Event{
				Type:   workloadmeta.EventTypeSet,
				Entity: &tt.task,
			})

			assertTagInfoListEqual(t, tt.expected, actual)
		})
	}
}

func TestHandleContainer(t *testing.T) {
	const (
		containerName = "foobar"
		podNamespace  = "default"
		env           = "production"
		svc           = "datadog-agent"
		version       = "7.32.0"
		repositoryURL = "https://github.com/DataDog/datadog-agent"
		commitSHA     = "ce12f4c957dc5083c390205da435ebf54b9f7dac"
	)

	standardTags := []string{
		"env:" + env,
		"service:" + svc,
		"version:" + version,
	}

	entityID := workloadmeta.EntityID{
		Kind: workloadmeta.KindContainer,
		ID:   "foobar",
	}

	taggerEntityID := types.NewEntityID(types.ContainerID, entityID.ID)

	tests := []struct {
		name                   string
		staticTags             map[string][]string
		labelsAsTags           map[string]string
		envAsTags              map[string]string
		imageAnnotationsAsTags map[string]string
		// images seeds workloadmeta so the forward path (handleContainer
		// looking up its image to inherit annotation tags) can be exercised.
		images    []*workloadmeta.ContainerImageMetadata
		container workloadmeta.Container
		expected  []*types.TagInfo
	}{
		{
			name: "fully formed container",
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
					Labels: map[string]string{
						"com.datadoghq.tags.env":     env,
						"com.datadoghq.tags.service": svc,
						"com.datadoghq.tags.version": version,
					},
				},
				Runtime: workloadmeta.ContainerRuntimeDocker,
				Image: workloadmeta.ContainerImage{
					ID:        "datadog/agent@sha256:a63d3f66fb2f69d955d4f2ca0b229385537a77872ffc04290acae65aed5317d2",
					RawName:   "datadog/agent@sha256:a63d3f66fb2f69d955d4f2ca0b229385537a77872ffc04290acae65aed5317d2",
					Name:      "datadog/agent",
					ShortName: "agent",
					Tag:       "latest",
				},
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
					},
					OrchestratorCardTags: []string{},
					LowCardTags: append([]string{
						"docker_image:datadog/agent:latest",
						"image_name:datadog/agent",
						"image_tag:latest",
						"short_image:agent",
						"image_id:datadog/agent@sha256:a63d3f66fb2f69d955d4f2ca0b229385537a77872ffc04290acae65aed5317d2",
					}, standardTags...),
					StandardTags: standardTags,
				},
			},
		},
		{
			name: "tags from environment",
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
				},
				EnvVars: map[string]string{
					// env as tags
					"TEAM": "container-integrations",
					"TIER": "node",

					// standard tags
					"DD_ENV":     env,
					"DD_SERVICE": svc,
					"DD_VERSION": version,

					// source code integration
					"DD_GIT_REPOSITORY_URL": repositoryURL,
					"DD_GIT_COMMIT_SHA":     commitSHA,
				},
			},
			envAsTags: map[string]string{
				"team": "owner_team",
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
					},
					OrchestratorCardTags: []string{},
					LowCardTags: append([]string{
						"owner_team:container-integrations",
						"git.repository_url:" + repositoryURL,
						"git.commit.sha:" + commitSHA,
					}, standardTags...),
					StandardTags: standardTags,
				},
			},
		},
		{
			name: "tags from environment with opentelemetry sdk",
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
				},
				EnvVars: map[string]string{
					// env as tags
					"TEAM": "container-integrations",
					"TIER": "node",

					// otel standard tags
					"OTEL_SERVICE_NAME":        svc,
					"OTEL_RESOURCE_ATTRIBUTES": fmt.Sprintf("service.name=%s,service.version=%s,deployment.environment=%s", svc, version, env),
				},
			},
			envAsTags: map[string]string{
				"team": "owner_team",
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
					},
					OrchestratorCardTags: []string{},
					LowCardTags: append([]string{
						"owner_team:container-integrations",
					}, standardTags...),
					StandardTags: standardTags,
				},
			},
		},
		{
			name: "OTel new env convention",
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
				},
				EnvVars: map[string]string{
					// env as tags
					"TEAM": "container-integrations",
					"TIER": "node",

					// otel standard tags
					"OTEL_SERVICE_NAME":        svc,
					"OTEL_RESOURCE_ATTRIBUTES": fmt.Sprintf("service.name=%s,service.version=%s,deployment.environment.name=%s", svc, version, env),
				},
			},
			envAsTags: map[string]string{
				"team": "owner_team",
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
					},
					OrchestratorCardTags: []string{},
					LowCardTags: append([]string{
						"owner_team:container-integrations",
					}, standardTags...),
					StandardTags: standardTags,
				},
			},
		},
		{
			name: "tags from environment with opentelemetry sdk with whitespace",
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
				},
				EnvVars: map[string]string{
					// env as tags
					"TEAM": "container-integrations",
					"TIER": "node",

					// otel standard tags
					"OTEL_SERVICE_NAME":        svc,
					"OTEL_RESOURCE_ATTRIBUTES": fmt.Sprintf("service.name= %s, service.version = %s , deployment.environment =%s", svc, version, env),
				},
			},
			envAsTags: map[string]string{
				"team": "owner_team",
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
					},
					OrchestratorCardTags: []string{},
					LowCardTags: append([]string{
						"owner_team:container-integrations",
					}, standardTags...),
					StandardTags: standardTags,
				},
			},
		},
		{
			name: "tags from environment with malformed OTEL_RESOURCE_ATTRIBUTES",
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
				},
				EnvVars: map[string]string{
					// env as tags
					"TEAM": "container-integrations",
					"TIER": "node",

					// otel standard tags
					"OTEL_RESOURCE_ATTRIBUTES": "service.name=,  =  , =" + env,
				},
			},
			envAsTags: map[string]string{
				"team": "owner_team",
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
					},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"owner_team:container-integrations",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "tags from labels",
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
					Labels: map[string]string{
						// labels as tags
						"team": "container-integrations",
						"tier": "node",

						// custom tags from label
						"com.datadoghq.ad.tags": `["app_name:datadog-agent"]`,
					},
				},
			},
			labelsAsTags: map[string]string{
				"team": "owner_team",
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
						"app_name:datadog-agent",
					},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"owner_team:container-integrations",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "tags from labels and envs with prefix (using *)",
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
					Labels: map[string]string{
						"team": "container-integrations",
					},
				},
				EnvVars: map[string]string{
					"some_env": "some_env_val",
				},
			},
			labelsAsTags: map[string]string{
				"*": "custom_label_prefix_%%label%%",
			},
			envAsTags: map[string]string{
				"*": "custom_env_prefix_%%env%%",
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
					},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						// Notice that the names include the custom prefixes
						// added in labelsAsTags and envAsTags.
						"custom_label_prefix_team:container-integrations",
						"custom_env_prefix_some_env:some_env_val",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "docker container with image that has no tag",
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
				},
				Runtime: workloadmeta.ContainerRuntimeDocker,
				Image: workloadmeta.ContainerImage{
					RawName:   "redis",
					Name:      "redis",
					ShortName: "redis",
					Tag:       "",
				},
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
					},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"docker_image:redis", // Notice that there's no tag
						"image_name:redis",
						"short_image:redis",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "nomad container",
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
				},
				EnvVars: map[string]string{
					"NOMAD_TASK_NAME":  "test-task",
					"NOMAD_JOB_NAME":   "test-job",
					"NOMAD_GROUP_NAME": "test-group",
					"NOMAD_NAMESPACE":  "test-namespace",
					"NOMAD_DC":         "test-dc",
				},
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
					},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"nomad_task:test-task",
						"nomad_job:test-job",
						"nomad_group:test-group",
						"nomad_namespace:test-namespace",
						"nomad_dc:test-dc",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "mesos dc/os container",
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
				},
				EnvVars: map[string]string{
					"MARATHON_APP_ID":   "/system/dd-agent",
					"CHRONOS_JOB_NAME":  "app1_process-orders",
					"CHRONOS_JOB_OWNER": "qa",
					"MESOS_TASK_ID":     "system_dd-agent.dcc75b42-4b87-11e7-9a62-70b3d5800001",
				},
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
					},
					OrchestratorCardTags: []string{
						"mesos_task:system_dd-agent.dcc75b42-4b87-11e7-9a62-70b3d5800001",
					},
					LowCardTags: []string{
						"chronos_job:app1_process-orders",
						"chronos_job_owner:qa",
						"marathon_app:/system/dd-agent",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "rancher container",
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
					Labels: map[string]string{
						"io.rancher.cni.network":             "ipsec",
						"io.rancher.cni.wait":                "true",
						"io.rancher.container.ip":            "10.42.234.7/16",
						"io.rancher.container.mac_address":   "02:f1:dd:48:4c:d9",
						"io.rancher.container.name":          "testAD-redis-1",
						"io.rancher.container.pull_image":    "always",
						"io.rancher.container.uuid":          "8e969193-2bc7-4a58-9a54-9eed44b01bb2",
						"io.rancher.environment.uuid":        "adminProject",
						"io.rancher.project.name":            "testAD",
						"io.rancher.project_service.name":    "testAD/redis",
						"io.rancher.service.deployment.unit": "06c082fc-4b66-4b6c-b098-30dbf29ed204",
						"io.rancher.service.launch.config":   "io.rancher.service.primary.launch.config",
						"io.rancher.stack.name":              "testAD",
						"io.rancher.stack_service.name":      "testAD/redis",
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
						"rancher_container:testAD-redis-1",
					},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"rancher_service:testAD/redis",
						"rancher_stack:testAD",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "docker swarm container",
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
					Labels: map[string]string{
						"com.docker.swarm.node.id":      "zdtab51ei97djzrpa1y2tz8li",
						"com.docker.swarm.service.id":   "tef96xrdmlj82c7nt57jdntl8",
						"com.docker.swarm.service.name": "helloworld",
						"com.docker.swarm.task":         "",
						"com.docker.swarm.task.id":      "knk1rz1szius7pvyznn9zolld",
						"com.docker.swarm.task.name":    "helloworld.1.knk1rz1szius7pvyznn9zolld",
						"com.docker.stack.namespace":    "default",
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
					},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"swarm_namespace:default",
						"swarm_service:helloworld",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "opencontainers image revision and source",
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
					Labels: map[string]string{
						"org.opencontainers.image.revision": "758691a28aa920070651d360814c559bc26af907",
						"org.opencontainers.image.source":   "https://github.com/my-company/repo",
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
					},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"git.commit.sha:758691a28aa920070651d360814c559bc26af907",
						"git.repository_url:https://github.com/my-company/repo",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "static tags",
			staticTags: map[string][]string{
				"eks_fargate_node": {"foobar"},
			},
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
				},
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
					},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"eks_fargate_node:foobar",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "gpu tags",
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
				},
				Resources: workloadmeta.ContainerResources{
					GPUVendorList: []string{"nvidia"},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
					},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"gpu_vendor:nvidia",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "resize policy",
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
				},
				ResizePolicy: workloadmeta.ContainerResizePolicy{
					CPURestartPolicy:    "NotRequired",
					MemoryRestartPolicy: "RestartContainer",
				},
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
					},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"cpu_restart_policy:NotRequired",
						"memory_restart_policy:RestartContainer",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			// Forward path: a container inherits its image's OCI annotation
			// tags (mapped via container_image_annotations_as_tags) so they
			// land on container.* metrics.
			name: "container inherits image annotation tags",
			imageAnnotationsAsTags: map[string]string{
				"containerd.io/snapshot/nydus-builder-version": "nydus_builder_version",
			},
			images: []*workloadmeta.ContainerImageMetadata{
				{
					EntityID: workloadmeta.EntityID{
						Kind: workloadmeta.KindContainerImageMetadata,
						ID:   "sha256:imageconfigdigest",
					},
					EntityMeta: workloadmeta.EntityMeta{
						Annotations: map[string]string{
							"containerd.io/snapshot/nydus-builder-version": "v2.3.7",
						},
					},
				},
			},
			container: workloadmeta.Container{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: containerName,
				},
				Image: workloadmeta.ContainerImage{
					ID: "sha256:imageconfigdigest",
				},
			},
			expected: []*types.TagInfo{
				{
					Source:   containerSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"container_name:" + containerName,
						"container_id:" + entityID.ID,
					},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"image_id:sha256:imageconfigdigest",
					},
					StandardTags: []string{},
				},
				{
					Source:               containerImageSource,
					EntityID:             taggerEntityID,
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"nydus_builder_version:v2.3.7",
					},
					StandardTags: []string{},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := configmock.New(t)
			// A store is always needed: handleContainer always looks up the
			// container image to turn its annotations into tags.
			store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() config.Component { return cfg }),
				fx.Supply(context.Background()),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))
			for _, image := range tt.images {
				store.Set(image)
			}

			collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)
			collector.staticTags = tt.staticTags

			collector.initContainerMetaAsTags(tt.labelsAsTags, tt.envAsTags, tt.imageAnnotationsAsTags)

			actual := collector.handleContainer(workloadmeta.Event{
				Type:   workloadmeta.EventTypeSet,
				Entity: &tt.container,
			})

			assertTagInfoListEqual(t, tt.expected, actual)
		})
	}
}

func TestHandleContainer_IsComplete(t *testing.T) {
	podID := "test-pod"
	taskARN := "test-task-arn"

	kubeContainer := workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   "test-container",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "agent",
		},
		Owner: &workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   podID,
		},
	}

	ecsContainer := workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   "test-container",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "agent",
		},
		Owner: &workloadmeta.EntityID{
			Kind: workloadmeta.KindECSTask,
			ID:   taskARN,
		},
	}

	pod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   podID,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "test-pod",
			Namespace: "default",
		},
	}

	ecsTask := &workloadmeta.ECSTask{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindECSTask,
			ID:   taskARN,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "test-task",
		},
		ClusterName: "test-cluster",
	}

	// ecsTaskWithoutClusterName simulates the v1 fallback case, where the ECS
	// collector reports a task without ClusterName because the v4 metadata
	// endpoint was not yet available.
	ecsTaskWithoutClusterName := &workloadmeta.ECSTask{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindECSTask,
			ID:   taskARN,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "test-task",
		},
	}

	tests := []struct {
		name                string
		features            []env.Feature
		container           workloadmeta.Container
		ecsTask             *workloadmeta.ECSTask
		parentInStore       bool // "parent" means pod or ECS task
		parentIsComplete    bool
		containerIsComplete bool
		expectedIsComplete  bool
	}{
		{
			name:                "no orchestrator: container complete",
			features:            []env.Feature{}, // No kubernetes, no ECS
			container:           kubeContainer,
			containerIsComplete: true,
			expectedIsComplete:  true,
		},
		{
			name:                "no orchestrator: container incomplete",
			features:            []env.Feature{}, // No kubernetes, no ECS
			container:           kubeContainer,
			containerIsComplete: false,
			expectedIsComplete:  false,
		},
		{
			name:                "kubernetes: container incomplete",
			features:            []env.Feature{env.Kubernetes},
			container:           kubeContainer,
			parentInStore:       true,
			parentIsComplete:    true,
			containerIsComplete: false,
			expectedIsComplete:  false,
		},
		{
			name:                "kubernetes: container complete but pod incomplete",
			features:            []env.Feature{env.Kubernetes},
			container:           kubeContainer,
			parentInStore:       true,
			parentIsComplete:    false,
			containerIsComplete: true,
			expectedIsComplete:  false,
		},
		{
			name:                "kubernetes: both container and pod complete",
			features:            []env.Feature{env.Kubernetes},
			container:           kubeContainer,
			parentInStore:       true,
			parentIsComplete:    true,
			containerIsComplete: true,
			expectedIsComplete:  true,
		},
		{
			name:                "kubernetes: pod not found in store",
			features:            []env.Feature{env.Kubernetes},
			container:           kubeContainer,
			parentInStore:       false,
			containerIsComplete: true,
			expectedIsComplete:  false,
		},
		{
			name:                "ECS EC2: container incomplete",
			features:            []env.Feature{env.ECSEC2},
			container:           ecsContainer,
			ecsTask:             ecsTask,
			parentInStore:       true,
			parentIsComplete:    true,
			containerIsComplete: false,
			expectedIsComplete:  false,
		},
		{
			name:                "ECS EC2: task without cluster name is incomplete",
			features:            []env.Feature{env.ECSEC2},
			container:           ecsContainer,
			ecsTask:             ecsTaskWithoutClusterName,
			parentInStore:       true,
			parentIsComplete:    true,
			containerIsComplete: true,
			expectedIsComplete:  false,
		},
		{
			name:                "ECS EC2: both container and task complete",
			features:            []env.Feature{env.ECSEC2},
			container:           ecsContainer,
			ecsTask:             ecsTask,
			parentInStore:       true,
			parentIsComplete:    true,
			containerIsComplete: true,
			expectedIsComplete:  true,
		},
		{
			name:                "ECS EC2: task not found in store",
			features:            []env.Feature{env.ECSEC2},
			container:           ecsContainer,
			parentInStore:       false,
			containerIsComplete: true,
			expectedIsComplete:  false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if len(test.features) > 0 {
				env.SetFeatures(t, test.features...)
			}

			cfg := configmock.New(t)

			wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() config.Component { return cfg }),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))

			wmeta.Set(&test.container)

			collector := NewWorkloadMetaCollector(context.TODO(), cfg, wmeta, nil)

			if test.container.Owner != nil && test.parentInStore {
				switch test.container.Owner.Kind {
				case workloadmeta.KindKubernetesPod:
					wmeta.Set(pod)
					collector.handleKubePod(workloadmeta.Event{
						Type:       workloadmeta.EventTypeSet,
						Entity:     pod,
						IsComplete: test.parentIsComplete,
					})
				case workloadmeta.KindECSTask:
					wmeta.Set(test.ecsTask)
					collector.handleECSTask(workloadmeta.Event{
						Type:       workloadmeta.EventTypeSet,
						Entity:     test.ecsTask,
						IsComplete: test.parentIsComplete,
					})
				}
			}

			actual := collector.handleContainer(workloadmeta.Event{
				Type:       workloadmeta.EventTypeSet,
				Entity:     &test.container,
				IsComplete: test.containerIsComplete,
			})

			require.Len(t, actual, 1)
			assert.Equal(t, test.expectedIsComplete, actual[0].IsComplete)
		})
	}
}

// TestHandleContainer_ImageAnnotationTags_IsComplete verifies that the image
// annotation TagInfo appended to a container (published under
// containerImageSource) carries the same effective, parent-aware completeness
// as the base container TagInfo. Without this, the later-processed image
// TagInfo could overwrite the entity's completeness in the tag store with true
// before the pod/task tags have arrived. It covers both the forward path
// (handleContainer, image already in the store) and the re-apply path
// (handleContainerImage, image metadata arriving after the container).
func TestHandleContainer_ImageAnnotationTags_IsComplete(t *testing.T) {
	const (
		imageID       = "sha256:imageconfigdigest"
		annotationKey = "com.datadoghq.test.imageformat"
		podID         = "test-pod"
		taskARN       = "test-task-arn"
	)

	imageAnnotationsAsTags := map[string]string{annotationKey: "image_format"}

	image := &workloadmeta.ContainerImageMetadata{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainerImageMetadata,
			ID:   imageID,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Annotations: map[string]string{annotationKey: "nydus-demo"},
		},
	}

	kubeContainer := workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   "test-container",
		},
		EntityMeta: workloadmeta.EntityMeta{Name: "agent"},
		Image:      workloadmeta.ContainerImage{ID: imageID},
		Owner: &workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   podID,
		},
	}

	ecsContainer := workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   "test-container",
		},
		EntityMeta: workloadmeta.EntityMeta{Name: "agent"},
		Image:      workloadmeta.ContainerImage{ID: imageID},
		Owner: &workloadmeta.EntityID{
			Kind: workloadmeta.KindECSTask,
			ID:   taskARN,
		},
	}

	pod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   podID,
		},
		EntityMeta: workloadmeta.EntityMeta{Name: "test-pod", Namespace: "default"},
	}

	ecsTask := &workloadmeta.ECSTask{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindECSTask,
			ID:   taskARN,
		},
		EntityMeta:  workloadmeta.EntityMeta{Name: "test-task"},
		ClusterName: "test-cluster",
	}

	tests := []struct {
		name                string
		features            []env.Feature
		container           workloadmeta.Container
		pod                 *workloadmeta.KubernetesPod
		ecsTask             *workloadmeta.ECSTask
		parentIsComplete    bool
		containerIsComplete bool
		reapply             bool // exercise the handleContainerImage re-apply path
		expectedIsComplete  bool
	}{
		{
			name:                "no orchestrator: follows container completeness",
			container:           kubeContainer,
			containerIsComplete: true,
			expectedIsComplete:  true,
		},
		{
			name:                "kubernetes: container complete but pod incomplete -> incomplete",
			features:            []env.Feature{env.Kubernetes},
			container:           kubeContainer,
			pod:                 pod,
			parentIsComplete:    false,
			containerIsComplete: true,
			expectedIsComplete:  false,
		},
		{
			name:                "kubernetes: both complete -> complete",
			features:            []env.Feature{env.Kubernetes},
			container:           kubeContainer,
			pod:                 pod,
			parentIsComplete:    true,
			containerIsComplete: true,
			expectedIsComplete:  true,
		},
		{
			name:                "ECS EC2: container complete but task incomplete -> incomplete",
			features:            []env.Feature{env.ECSEC2},
			container:           ecsContainer,
			ecsTask:             ecsTask,
			parentIsComplete:    false,
			containerIsComplete: true,
			expectedIsComplete:  false,
		},
		{
			name:                "re-apply path, kubernetes: container complete but pod incomplete -> incomplete",
			features:            []env.Feature{env.Kubernetes},
			container:           kubeContainer,
			pod:                 pod,
			parentIsComplete:    false,
			containerIsComplete: true,
			reapply:             true,
			expectedIsComplete:  false,
		},
		{
			name:                "re-apply path, kubernetes: both complete -> complete",
			features:            []env.Feature{env.Kubernetes},
			container:           kubeContainer,
			pod:                 pod,
			parentIsComplete:    true,
			containerIsComplete: true,
			reapply:             true,
			expectedIsComplete:  true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if len(test.features) > 0 {
				env.SetFeatures(t, test.features...)
			}

			cfg := configmock.New(t)
			wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() config.Component { return cfg }),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))
			wmeta.Set(image)
			wmeta.Set(&test.container)

			collector := NewWorkloadMetaCollector(context.TODO(), cfg, wmeta, nil)
			collector.initContainerMetaAsTags(nil, nil, imageAnnotationsAsTags)

			// Register the parent's completeness in the collector.
			switch test.container.Owner.Kind {
			case workloadmeta.KindKubernetesPod:
				if test.pod != nil {
					wmeta.Set(test.pod)
					collector.handleKubePod(workloadmeta.Event{
						Type:       workloadmeta.EventTypeSet,
						Entity:     test.pod,
						IsComplete: test.parentIsComplete,
					})
				}
			case workloadmeta.KindECSTask:
				if test.ecsTask != nil {
					wmeta.Set(test.ecsTask)
					collector.handleECSTask(workloadmeta.Event{
						Type:       workloadmeta.EventTypeSet,
						Entity:     test.ecsTask,
						IsComplete: test.parentIsComplete,
					})
				}
			}

			var actual []*types.TagInfo
			if test.reapply {
				// First tag the container (records its raw completeness), then
				// deliver the image event that re-applies annotation tags.
				collector.handleContainer(workloadmeta.Event{
					Type:       workloadmeta.EventTypeSet,
					Entity:     &test.container,
					IsComplete: test.containerIsComplete,
				})
				actual = collector.handleContainerImage(workloadmeta.Event{
					Type:       workloadmeta.EventTypeSet,
					Entity:     image,
					IsComplete: true,
				})
			} else {
				actual = collector.handleContainer(workloadmeta.Event{
					Type:       workloadmeta.EventTypeSet,
					Entity:     &test.container,
					IsComplete: test.containerIsComplete,
				})
			}

			// Locate the image annotation TagInfo: published under
			// containerImageSource and scoped to the container entity.
			containerEntityID := types.NewEntityID(types.ContainerID, test.container.EntityID.ID)
			var imageTagInfo *types.TagInfo
			for _, ti := range actual {
				if ti.Source == containerImageSource && ti.EntityID == containerEntityID {
					imageTagInfo = ti
					break
				}
			}

			require.NotNil(t, imageTagInfo, "expected an image annotation TagInfo for the container")
			assert.Contains(t, imageTagInfo.LowCardTags, "image_format:nydus-demo")
			assert.Equal(t, test.expectedIsComplete, imageTagInfo.IsComplete)
		})
	}
}

func TestHandleContainerImage(t *testing.T) {
	entityID := workloadmeta.EntityID{
		Kind: workloadmeta.KindContainerImageMetadata,
		ID:   "sha256:651c55002cd5deb06bde7258f6ec6e0ff7f4f17a648ce6e2ec01917da9ae5104",
	}

	taggerEntityID := types.NewEntityID(types.ContainerImageMetadata, entityID.ID)

	tests := []struct {
		name         string
		configValues map[string]interface{}
		image        workloadmeta.ContainerImageMetadata
		// containers are stored in workloadmeta so the reverse path
		// (handleContainerImage re-tagging containers using the image) can be
		// exercised.
		containers []*workloadmeta.Container
		expected   []*types.TagInfo
	}{
		{
			name: "basic",
			image: workloadmeta.ContainerImageMetadata{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: entityID.ID,
					Labels: map[string]string{
						"com.datadoghq.tags.env":     "production",
						"com.datadoghq.tags.service": "datadog-agent",
						"com.datadoghq.tags.version": "8.0.0",
					},
				},
				RepoTags: []string{
					"datadog/agent:7.41.1-rc.1",
					"gcr.io/datadoghq/agent:7-rc",
					"gcr.io/datadoghq/agent:7.41.1-rc.1",
					"public.ecr.aws/datadog/agent:7-rc",
					"public.ecr.aws/datadog/agent:7.41.1-rc.1",
				},
				RepoDigests: []string{
					"datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
					"gcr.io/datadoghq/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
					"public.ecr.aws/datadog/agent@sha256:052f1fdf4f9a7117d36a1838ab60782829947683007c34b69d4991576375c409",
				},
				OS:           "DOS",
				OSVersion:    "6.22",
				Architecture: "80486DX",
			},
			expected: []*types.TagInfo{
				{
					Source:               containerImageSource,
					EntityID:             taggerEntityID,
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"architecture:80486DX",
						"env:production",
						"image_name:sha256:651c55002cd5deb06bde7258f6ec6e0ff7f4f17a648ce6e2ec01917da9ae5104",
						"image_tag:7-rc",
						"image_tag:7.41.1-rc.1",
						"os_name:DOS",
						"os_version:6.22",
						"service:datadog-agent",
						"short_image:agent",
						"version:8.0.0",
					},
					StandardTags: []string{
						"env:production",
						"service:datadog-agent",
						"version:8.0.0",
					},
				},
			},
		},
		{
			// Registry hosts that include a port (e.g. `artifactory.local:443/...`)
			// must not be split on the first colon, otherwise the image_tag value
			// would incorrectly contain the port followed by the image path.
			name: "registry with port",
			image: workloadmeta.ContainerImageMetadata{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: entityID.ID,
				},
				RepoTags: []string{
					"artifactory.local:443/team/service:2.54.3",
				},
				RepoDigests: []string{
					"artifactory.local:443/team/service@sha256:ff5c1c9a1d939df9ef782c329eb88db50f3c5a80e7c9f90a30e549da6000adb6",
				},
				OS:           "linux",
				OSVersion:    "1",
				Architecture: "amd64",
			},
			expected: []*types.TagInfo{
				{
					Source:               containerImageSource,
					EntityID:             taggerEntityID,
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"architecture:amd64",
						"image_name:sha256:651c55002cd5deb06bde7258f6ec6e0ff7f4f17a648ce6e2ec01917da9ae5104",
						"image_tag:2.54.3",
						"os_name:linux",
						"os_version:1",
						"short_image:service",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			// OCI source code annotations are always turned into tags. Other
			// image annotations are turned into tags when they match the
			// container_image_annotations_as_tags mapping, and ignored otherwise.
			name: "annotations as tags",
			configValues: map[string]interface{}{
				"container_image_annotations_as_tags": map[string]string{
					"containerd.io/snapshot/nydus-builder-version": "nydus_builder_version",
					"target": "+image_target",
				},
			},
			image: workloadmeta.ContainerImageMetadata{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: entityID.ID,
					Annotations: map[string]string{
						"containerd.io/snapshot/nydus-builder-version": "v2.3.7",
						"target":                            "staging",
						"org.opencontainers.image.revision": "758691a28aa920070651d360814c559bc26af907",
						"org.opencontainers.image.source":   "https://github.com/DataDog/images",
					},
				},
				RepoTags: []string{
					"datadog/agent:main-nydus",
				},
				OS:           "linux",
				OSVersion:    "1",
				Architecture: "amd64",
			},
			containers: []*workloadmeta.Container{
				{
					EntityID: workloadmeta.EntityID{
						Kind: workloadmeta.KindContainer,
						ID:   "container-using-nydus-image",
					},
					Image: workloadmeta.ContainerImage{
						ID: entityID.ID,
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:   containerImageSource,
					EntityID: taggerEntityID,
					HighCardTags: []string{
						"image_target:staging",
					},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"architecture:amd64",
						"git.commit.sha:758691a28aa920070651d360814c559bc26af907",
						"git.repository_url:https://github.com/DataDog/images",
						"image_name:sha256:651c55002cd5deb06bde7258f6ec6e0ff7f4f17a648ce6e2ec01917da9ae5104",
						"image_tag:main-nydus",
						"nydus_builder_version:v2.3.7",
						"os_name:linux",
						"os_version:1",
						"short_image:agent",
					},
					StandardTags: []string{},
				},
				{
					// Reverse path: the container using this image inherits the
					// annotation tags under containerImageSource.
					Source:   containerImageSource,
					EntityID: types.NewEntityID(types.ContainerID, "container-using-nydus-image"),
					HighCardTags: []string{
						"image_target:staging",
					},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"git.commit.sha:758691a28aa920070651d360814c559bc26af907",
						"git.repository_url:https://github.com/DataDog/images",
						"nydus_builder_version:v2.3.7",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			// With no container_image_annotations_as_tags configured, the OCI
			// source code annotations are still turned into tags, on the image
			// and on the containers using it.
			name: "OCI source annotations without configuration",
			image: workloadmeta.ContainerImageMetadata{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: entityID.ID,
					Annotations: map[string]string{
						"org.opencontainers.image.revision": "758691a28aa920070651d360814c559bc26af907",
						"org.opencontainers.image.source":   "https://github.com/DataDog/images",
						"target":                            "staging",
					},
				},
			},
			containers: []*workloadmeta.Container{
				{
					EntityID: workloadmeta.EntityID{
						Kind: workloadmeta.KindContainer,
						ID:   "container-using-image",
					},
					Image: workloadmeta.ContainerImage{
						ID: entityID.ID,
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:               containerImageSource,
					EntityID:             taggerEntityID,
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"git.commit.sha:758691a28aa920070651d360814c559bc26af907",
						"git.repository_url:https://github.com/DataDog/images",
						"image_name:sha256:651c55002cd5deb06bde7258f6ec6e0ff7f4f17a648ce6e2ec01917da9ae5104",
					},
					StandardTags: []string{},
				},
				{
					Source:               containerImageSource,
					EntityID:             types.NewEntityID(types.ContainerID, "container-using-image"),
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"git.commit.sha:758691a28aa920070651d360814c559bc26af907",
						"git.repository_url:https://github.com/DataDog/images",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			// A user mapping for an OCI source code annotation adds a tag on top
			// of the default one, as for the matching container labels.
			name: "user mapping for an OCI source code annotation",
			configValues: map[string]interface{}{
				"container_image_annotations_as_tags": map[string]string{
					"org.opencontainers.image.source": "image_source",
				},
			},
			image: workloadmeta.ContainerImageMetadata{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: entityID.ID,
					Annotations: map[string]string{
						"org.opencontainers.image.revision": "758691a28aa920070651d360814c559bc26af907",
						"org.opencontainers.image.source":   "https://github.com/DataDog/images",
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:               containerImageSource,
					EntityID:             taggerEntityID,
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"git.commit.sha:758691a28aa920070651d360814c559bc26af907",
						"git.repository_url:https://github.com/DataDog/images",
						"image_name:sha256:651c55002cd5deb06bde7258f6ec6e0ff7f4f17a648ce6e2ec01917da9ae5104",
						"image_source:https://github.com/DataDog/images",
					},
					StandardTags: []string{},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := configmock.New(t)
			for k, v := range tt.configValues {
				cfg.SetInTest(k, v)
			}

			store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() config.Component { return cfg }),
				fx.Supply(context.Background()),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))
			store.Set(&tt.image)
			for _, container := range tt.containers {
				store.Set(container)
			}

			collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

			actual := collector.handleContainerImage(workloadmeta.Event{
				Type:   workloadmeta.EventTypeSet,
				Entity: &tt.image,
			})

			assertTagInfoListEqual(t, tt.expected, actual)
		})
	}
}

type containerListCountingStore struct {
	workloadmeta.Component
	listContainersWithFilterCalls int
}

func (s *containerListCountingStore) ListContainersWithFilter(filter workloadmeta.EntityFilterFunc[*workloadmeta.Container]) []*workloadmeta.Container {
	s.listContainersWithFilterCalls++
	return s.Component.ListContainersWithFilter(filter)
}

func TestHandleContainerImageWithoutAnnotationsSkipsContainerScan(t *testing.T) {
	const (
		imageID     = "sha256:image-without-annotations"
		containerID = "container-using-image-without-annotations"
	)

	cfg := configmock.New(t)
	baseStore := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return cfg }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	// Leave Annotations unset to exercise the no-annotation fast path.
	image := &workloadmeta.ContainerImageMetadata{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: imageID},
		EntityMeta: workloadmeta.EntityMeta{
			Name: imageID,
		},
	}
	baseStore.Set(image)
	// Keep a matching container in the store so any container scan is observable.
	baseStore.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
		Image:    workloadmeta.ContainerImage{ID: imageID},
	})

	store := &containerListCountingStore{Component: baseStore}
	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

	actual := collector.handleContainerImage(workloadmeta.Event{
		Type:   workloadmeta.EventTypeSet,
		Entity: image,
	})

	// The image is still tagged, but its containers are not scanned.
	require.Zero(t, store.listContainersWithFilterCalls)
	require.Len(t, actual, 1)
	assert.Equal(t, types.NewEntityID(types.ContainerImageMetadata, imageID), actual[0].EntityID)
}

func TestProcessEventsCleansContainerImageAnnotationTagsWhenAnnotationsRemoved(t *testing.T) {
	const (
		imageID     = "sha256:image-with-annotations"
		containerID = "container-using-image-with-annotations"
		commitSHA   = "758691a28aa920070651d360814c559bc26af907"
	)

	cfg := configmock.New(t)
	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return cfg }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	image := &workloadmeta.ContainerImageMetadata{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: imageID},
		EntityMeta: workloadmeta.EntityMeta{
			Name: imageID,
			Annotations: map[string]string{
				"org.opencontainers.image.revision": commitSHA,
			},
		},
	}
	container := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
		Image:    workloadmeta.ContainerImage{ID: imageID},
	}
	store.Set(image)
	store.Set(container)

	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)
	collectorCh := make(chan []*types.TagInfo, 2)
	collector.tagProcessor = &fakeProcessor{collectorCh}

	// Propagate the annotation and record the container as a child of the image.
	collector.processEvents(workloadmeta.EventBundle{
		Events: []workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: image}},
		Ch:     make(chan struct{}),
	})
	firstTagInfos := <-collectorCh
	var propagated *types.TagInfo
	for _, tagInfo := range firstTagInfos {
		if tagInfo.Source == containerImageSource && tagInfo.EntityID == types.NewEntityID(types.ContainerID, containerID) {
			propagated = tagInfo
			break
		}
	}
	require.NotNil(t, propagated)
	assert.Contains(t, propagated.LowCardTags, tags.GitCommitSha+":"+commitSHA)

	// Removing all annotations must clean up the tags propagated by the first event.
	imageWithoutAnnotations := *image
	imageWithoutAnnotations.Annotations = nil
	store.Set(&imageWithoutAnnotations)
	collector.processEvents(workloadmeta.EventBundle{
		Events: []workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: &imageWithoutAnnotations}},
		Ch:     make(chan struct{}),
	})
	secondTagInfos := <-collectorCh
	var deleted bool
	for _, tagInfo := range secondTagInfos {
		if tagInfo.Source == containerImageSource && tagInfo.EntityID == types.NewEntityID(types.ContainerID, containerID) && tagInfo.DeleteEntity {
			deleted = true
			break
		}
	}
	require.True(t, deleted, "expected image annotation tags to be deleted from the container")
}

func TestExtractGPUMIGProfileTag(t *testing.T) {
	for _, tt := range []struct {
		name       string
		deviceType workloadmeta.GPUDeviceType
		profile    string
		want       string
	}{
		{name: "plain", deviceType: workloadmeta.GPUDeviceTypeMIG, profile: "1g.35gb", want: "1g.35gb"},
		{name: "media extension", deviceType: workloadmeta.GPUDeviceTypeMIG, profile: "1g.24gb+me", want: "1g.24gb_me"},
		// Must stay distinct from "+me": the two are different profiles on the
		// same card.
		{name: "media engines excluded", deviceType: workloadmeta.GPUDeviceTypeMIG, profile: "1g.24gb-me", want: "1g.24gb-me"},
		{name: "all media engines", deviceType: workloadmeta.GPUDeviceTypeMIG, profile: "1g.24gb+me.all", want: "1g.24gb_me.all"},
		{name: "graphics", deviceType: workloadmeta.GPUDeviceTypeMIG, profile: "1g.24gb+gfx", want: "1g.24gb_gfx"},
		{name: "case normalization", deviceType: workloadmeta.GPUDeviceTypeMIG, profile: "1G.35GB+ME", want: "1g.35gb_me"},
		{name: "MIG instance with unresolved profile", deviceType: workloadmeta.GPUDeviceTypeMIG, want: "unknown"},
		// Physical cards, MIG parents included, still carry the tag so a
		// group-by never has an untagged bucket.
		{name: "physical device", deviceType: workloadmeta.GPUDeviceTypePhysical, want: "none"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tagList := taglist.NewTagList()
			ExtractGPUTags(&workloadmeta.GPU{DeviceType: tt.deviceType, MIGProfile: tt.profile}, tagList)
			low, _, _, _ := tagList.Compute()
			var profileTags []string
			for _, tag := range low {
				if strings.HasPrefix(tag, tags.GPUMIGProfile+":") {
					profileTags = append(profileTags, tag)
				}
			}
			require.Equal(t, []string{tags.GPUMIGProfile + ":" + tt.want}, profileTags)
		})
	}
}

func TestHandleGPU(t *testing.T) {
	entityID := workloadmeta.EntityID{
		Kind: workloadmeta.KindGPU,
		ID:   "gpu-1234",
	}

	taggerEntityID := types.NewEntityID(types.GPU, entityID.ID)
	numaNode := 0

	tests := []struct {
		name     string
		gpu      workloadmeta.GPU
		expected []*types.TagInfo
	}{
		{
			name: "basic",
			gpu: workloadmeta.GPU{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: entityID.ID,
				},
				Vendor:            "nvidia",
				Device:            "tesla-v100",
				GPUType:           "v100",
				PCIBusID:          "0000:00:1e.0",
				FabricClusterUUID: "00112233-4455-6677-8899-aabbccddeeff",
				FabricCliqueID:    7,
				ChassisSerial:     "1821825880999",
				SlotNumber:        20,
				TrayIndex:         10,
				ModuleID:          2,
				BoardSerial:       "1650825051135",
				NUMANode:          &numaNode,
				FabricGUID:        "0x8505c454f59170d4",
				NVLinkVersion:     "3.0",
			},
			expected: []*types.TagInfo{
				{
					Source:               gpuSource,
					EntityID:             taggerEntityID,
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"gpu_vendor:nvidia",
						"gpu_device:tesla-v100",
						"gpu_type:v100",
						"gpu_uuid:gpu-1234",
						"gpu_slicing_mode:none",
						"gpu_sharing_mode:none",
						"gpu_mig_profile:none",
						"gpu_parent_uuid:gpu-1234",
						"gpu_pci_bus_id:0000:00:1e.0",
						"gpu_nvlink_version:3.0",
						"gpu_nvlink_capable:true",
						"gpu_fabric_cluster_uuid:00112233-4455-6677-8899-aabbccddeeff",
						"gpu_fabric_clique_id:7",
						"gpu_chassis_serial:1821825880999",
						"gpu_slot_number:20",
						"gpu_tray_index:10",
						"gpu_module_id:2",
						"gpu_board_serial:1650825051135",
						"gpu_numa_node:0",
						"gpu_fabric_guid:0x8505c454f59170d4",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "tags normalization",
			gpu: workloadmeta.GPU{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindGPU,
					ID:   "GPU-1234",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name: "GPU-1234",
				},
				Vendor:        "Nvidia",
				Device:        "Tesla v100",
				GPUType:       "V100",
				PCIBusID:      "0000:00:1E.0",
				NVLinkVersion: "not_nvlink_capable",
			},
			expected: []*types.TagInfo{
				{
					Source:               gpuSource,
					EntityID:             types.NewEntityID(types.GPU, "GPU-1234"),
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"gpu_vendor:nvidia",
						"gpu_device:tesla_v100",
						"gpu_type:v100",
						"gpu_uuid:gpu-1234",
						"gpu_slicing_mode:none",
						"gpu_sharing_mode:none",
						"gpu_mig_profile:none",
						"gpu_parent_uuid:gpu-1234",
						"gpu_pci_bus_id:0000:00:1e.0",
						"gpu_nvlink_version:not_nvlink_capable",
						"gpu_nvlink_capable:false",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "AMD device",
			gpu: workloadmeta.GPU{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindGPU,
					ID:   "ab0074a1-0000-1000-80cd-ef0123456789",
				},
				Vendor:     "amd",
				Index:      8,
				Device:     "AMD Instinct MI300X",
				GPUType:    "mi300x",
				PCIBusID:   "0000:26:00.0",
				DeviceType: workloadmeta.GPUDeviceTypePhysical,
			},
			expected: []*types.TagInfo{
				{
					Source:               gpuSource,
					EntityID:             types.NewEntityID(types.GPU, "ab0074a1-0000-1000-80cd-ef0123456789"),
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"gpu_index:8",
						"gpu_vendor:amd",
						"gpu_device:amd_instinct_mi300x",
						"gpu_type:mi300x",
						"gpu_uuid:ab0074a1-0000-1000-80cd-ef0123456789",
						"gpu_slicing_mode:none",
						"gpu_sharing_mode:none",
						"gpu_mig_profile:none",
						"gpu_parent_uuid:ab0074a1-0000-1000-80cd-ef0123456789",
						"gpu_pci_bus_id:0000:26:00.0",
						"gpu_nvlink_capable:false",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "AMD device of unknown index",
			gpu: workloadmeta.GPU{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindGPU,
					ID:   "ab0074a1-0000-1000-80cd-ef0123456789",
				},
				Vendor:     "amd",
				Index:      -1,
				Device:     "AMD Instinct MI300X",
				GPUType:    "mi300x",
				PCIBusID:   "0000:26:00.0",
				DeviceType: workloadmeta.GPUDeviceTypePhysical,
			},
			expected: []*types.TagInfo{
				{
					Source:               gpuSource,
					EntityID:             types.NewEntityID(types.GPU, "ab0074a1-0000-1000-80cd-ef0123456789"),
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"gpu_vendor:amd",
						"gpu_device:amd_instinct_mi300x",
						"gpu_type:mi300x",
						"gpu_uuid:ab0074a1-0000-1000-80cd-ef0123456789",
						"gpu_slicing_mode:none",
						"gpu_sharing_mode:none",
						"gpu_mig_profile:none",
						"gpu_parent_uuid:ab0074a1-0000-1000-80cd-ef0123456789",
						"gpu_pci_bus_id:0000:26:00.0",
						"gpu_nvlink_capable:false",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "NVIDIA device: no index tag",
			gpu: workloadmeta.GPU{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindGPU,
					ID:   "ab0074a1-0000-1000-80cd-ef0123456789",
				},
				Vendor:     "nvidia",
				Index:      3,
				Device:     "AMD Instinct MI300X",
				GPUType:    "mi300x",
				PCIBusID:   "0000:26:00.0",
				DeviceType: workloadmeta.GPUDeviceTypePhysical,
			},
			expected: []*types.TagInfo{
				{
					Source:               gpuSource,
					EntityID:             types.NewEntityID(types.GPU, "ab0074a1-0000-1000-80cd-ef0123456789"),
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"gpu_vendor:nvidia",
						"gpu_device:amd_instinct_mi300x",
						"gpu_type:mi300x",
						"gpu_uuid:ab0074a1-0000-1000-80cd-ef0123456789",
						"gpu_slicing_mode:none",
						"gpu_sharing_mode:none",
						"gpu_mig_profile:none",
						"gpu_parent_uuid:ab0074a1-0000-1000-80cd-ef0123456789",
						"gpu_pci_bus_id:0000:26:00.0",
						"gpu_nvlink_capable:false",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "MIG device",
			gpu: workloadmeta.GPU{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindGPU,
					ID:   "MIG-432",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name: "MIG-432",
				},
				Vendor:             "nvidia",
				Device:             "A100-SXM4-40GB MIG 3g.20gb",
				GPUType:            "a100",
				DriverVersion:      "525.60.13",
				DeviceType:         workloadmeta.GPUDeviceTypeMIG,
				MIGProfile:         "3g.20gb",
				ParentGPUUUID:      "GPU-1234",
				VirtualizationMode: "none",
				Architecture:       "ampere",
				PCIBusID:           "0000:00:1e.0",
				NVLinkVersion:      "not_nvlink_capable",
			},
			expected: []*types.TagInfo{
				{
					Source:               gpuSource,
					EntityID:             types.NewEntityID(types.GPU, "MIG-432"),
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"gpu_architecture:ampere",
						"gpu_device:a100-sxm4-40gb_mig_3g.20gb",
						"gpu_driver_version:525.60.13",
						"gpu_mig_profile:3g.20gb",
						"gpu_parent_uuid:gpu-1234",
						"gpu_slicing_mode:mig",
						"gpu_sharing_mode:none",
						"gpu_type:a100",
						"gpu_uuid:mig-432",
						"gpu_pci_bus_id:0000:00:1e.0",
						"gpu_nvlink_version:not_nvlink_capable",
						"gpu_nvlink_capable:false",
						"gpu_vendor:nvidia",
						"gpu_virtualization_mode:none",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "MIG parent",
			gpu: workloadmeta.GPU{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindGPU,
					ID:   "GPU-1234",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name: "GPU-1234",
				},
				Vendor:             "nvidia",
				Device:             "A100-SXM4-40GB",
				GPUType:            "a100",
				DriverVersion:      "525.60.13",
				DeviceType:         workloadmeta.GPUDeviceTypePhysical,
				ParentGPUUUID:      "GPU-1234",
				VirtualizationMode: "none",
				Architecture:       "ampere",
				ChildrenGPUUUIDs:   []string{"MIG-432", "MIG-543"},
				PCIBusID:           "0000:00:1e.0",
				NVLinkVersion:      "not_nvlink_capable",
			},
			expected: []*types.TagInfo{
				{
					Source:               gpuSource,
					EntityID:             types.NewEntityID(types.GPU, "GPU-1234"),
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"gpu_architecture:ampere",
						"gpu_device:a100-sxm4-40gb",
						"gpu_driver_version:525.60.13",
						"gpu_parent_uuid:gpu-1234",
						"gpu_slicing_mode:mig-parent",
						"gpu_sharing_mode:none",
						"gpu_mig_profile:none",
						"gpu_type:a100",
						"gpu_uuid:gpu-1234",
						"gpu_pci_bus_id:0000:00:1e.0",
						"gpu_nvlink_version:not_nvlink_capable",
						"gpu_nvlink_capable:false",
						"gpu_vendor:nvidia",
						"gpu_virtualization_mode:none",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "MIG mode enabled without MIG devices",
			gpu: workloadmeta.GPU{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindGPU,
					ID:   "GPU-1234",
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name: "GPU-1234",
				},
				Vendor:             "nvidia",
				Device:             "A100-SXM4-40GB",
				GPUType:            "a100",
				DriverVersion:      "525.60.13",
				DeviceType:         workloadmeta.GPUDeviceTypePhysical,
				ParentGPUUUID:      "GPU-1234",
				VirtualizationMode: "none",
				Architecture:       "ampere",
				MIGModeEnabled:     true,
				PCIBusID:           "0000:00:1e.0",
				NVLinkVersion:      "not_nvlink_capable",
			},
			expected: []*types.TagInfo{
				{
					Source:               gpuSource,
					EntityID:             types.NewEntityID(types.GPU, "GPU-1234"),
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"gpu_architecture:ampere",
						"gpu_device:a100-sxm4-40gb",
						"gpu_driver_version:525.60.13",
						"gpu_parent_uuid:gpu-1234",
						"gpu_slicing_mode:mig-parent",
						"gpu_sharing_mode:none",
						"gpu_mig_profile:none",
						"gpu_type:a100",
						"gpu_uuid:gpu-1234",
						"gpu_pci_bus_id:0000:00:1e.0",
						"gpu_nvlink_version:not_nvlink_capable",
						"gpu_nvlink_capable:false",
						"gpu_vendor:nvidia",
						"gpu_virtualization_mode:none",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "shared by KAI fractions",
			gpu: workloadmeta.GPU{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: entityID.ID,
				},
				Vendor:        "nvidia",
				Device:        "tesla-t4",
				NVLinkVersion: "not_nvlink_capable",
				SharingMode:   workloadmeta.GPUSharingModeKAIFraction,
			},
			expected: []*types.TagInfo{
				{
					Source:               gpuSource,
					EntityID:             taggerEntityID,
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"gpu_vendor:nvidia",
						"gpu_device:tesla-t4",
						"gpu_uuid:gpu-1234",
						"gpu_slicing_mode:none",
						"gpu_sharing_mode:kai-fraction",
						"gpu_mig_profile:none",
						"gpu_parent_uuid:gpu-1234",
						"gpu_nvlink_version:not_nvlink_capable",
						"gpu_nvlink_capable:false",
					},
					StandardTags: []string{},
				},
			},
		},
		{
			name: "shared by time-slicing",
			gpu: workloadmeta.GPU{
				EntityID: entityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: entityID.ID,
				},
				Vendor:          "nvidia",
				Device:          "NVIDIA A10G",
				NVLinkVersion:   "not_nvlink_capable",
				SharingMode:     workloadmeta.GPUSharingModeTimeSlicing,
				SharingReplicas: 4,
			},
			expected: []*types.TagInfo{
				{
					Source:               gpuSource,
					EntityID:             taggerEntityID,
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"gpu_vendor:nvidia",
						"gpu_device:nvidia_a10g",
						"gpu_uuid:gpu-1234",
						"gpu_slicing_mode:none",
						"gpu_sharing_mode:time-slicing",
						"gpu_mig_profile:none",
						"gpu_parent_uuid:gpu-1234",
						"gpu_nvlink_version:not_nvlink_capable",
						"gpu_nvlink_capable:false",
					},
					StandardTags: []string{},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := configmock.New(t)
			collector := NewWorkloadMetaCollector(context.Background(), cfg, nil, nil)

			actual := collector.handleGPU(workloadmeta.Event{
				Type:   workloadmeta.EventTypeSet,
				Entity: &tt.gpu,
			})

			assertTagInfoListEqual(t, tt.expected, actual)
		})
	}
}
func TestHandleDelete(t *testing.T) {
	const (
		podName       = "datadog-agent-foobar"
		podNamespace  = "default"
		containerID   = "foobarquux"
		containerName = "agent"
	)

	podEntityID := workloadmeta.EntityID{
		Kind: workloadmeta.KindKubernetesPod,
		ID:   "foobar",
	}
	pod := &workloadmeta.KubernetesPod{
		EntityID: podEntityID,
		EntityMeta: workloadmeta.EntityMeta{
			Name:      podName,
			Namespace: podNamespace,
		},
		Containers: []workloadmeta.OrchestratorContainer{
			{
				ID:   containerID,
				Name: containerName,
			},
		},
	}

	podTaggerEntityID := types.NewEntityID(types.KubernetesPodUID, podEntityID.ID)
	containerTaggerEntityID := types.NewEntityID(types.ContainerID, containerID)

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	store.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   containerID,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: containerName,
		},
	})

	cfg := configmock.New(t)
	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

	collector.handleKubePod(workloadmeta.Event{
		Type:   workloadmeta.EventTypeSet,
		Entity: pod,
	})

	expected := []*types.TagInfo{
		{
			Source:       podSource,
			EntityID:     podTaggerEntityID,
			DeleteEntity: true,
		},
		{
			Source:       podSource,
			EntityID:     containerTaggerEntityID,
			DeleteEntity: true,
		},
	}

	actual := collector.handleDelete(workloadmeta.Event{
		Type:   workloadmeta.EventTypeUnset,
		Entity: pod,
	})

	assertTagInfoListEqual(t, expected, actual)
	assert.Empty(t, collector.children)
}

// Deleting a container must also expire the tags published for it under
// containerImageSource, otherwise image annotation tags would leak until the
// next image event. This applies without configuration because OCI source
// code annotations are always turned into tags.
func TestHandleDeleteContainerImageAnnotations(t *testing.T) {
	const containerID = "foobarquux"

	containerEntityID := workloadmeta.EntityID{
		Kind: workloadmeta.KindContainer,
		ID:   containerID,
	}
	container := &workloadmeta.Container{
		EntityID: containerEntityID,
	}
	containerTaggerEntityID := types.NewEntityID(types.ContainerID, containerID)

	// No custom mapping is configured: built-in OCI annotations still require cleanup.
	cfg := configmock.New(t)
	collector := NewWorkloadMetaCollector(context.Background(), cfg, nil, nil)

	expected := []*types.TagInfo{
		{
			Source:       containerSource,
			EntityID:     containerTaggerEntityID,
			DeleteEntity: true,
		},
		{
			Source:       containerImageSource,
			EntityID:     containerTaggerEntityID,
			DeleteEntity: true,
		},
	}

	actual := collector.handleDelete(workloadmeta.Event{
		Type:   workloadmeta.EventTypeUnset,
		Entity: container,
	})

	assertTagInfoListEqual(t, expected, actual)
}

func TestHandleDeleteKubernetesNode(t *testing.T) {
	nodeEntityID := workloadmeta.EntityID{
		Kind: workloadmeta.KindKubernetesNode,
		ID:   "node-foobar",
	}
	node := &workloadmeta.KubernetesNode{
		EntityID: nodeEntityID,
		EntityMeta: workloadmeta.EntityMeta{
			Name: "node-foobar",
		},
	}

	nodeTaggerEntityID := types.NewEntityID(types.KubernetesNode, nodeEntityID.ID)

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	cfg := configmock.New(t)
	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

	expected := []*types.TagInfo{
		{
			Source:       nodeSource,
			EntityID:     nodeTaggerEntityID,
			DeleteEntity: true,
		},
	}

	actual := collector.handleDelete(workloadmeta.Event{
		Type:   workloadmeta.EventTypeUnset,
		Entity: node,
	})

	assertTagInfoListEqual(t, expected, actual)
}

func TestHandleKubeNode(t *testing.T) {
	const nodeName = "node-foobar"

	nodeEntityID := workloadmeta.EntityID{
		Kind: workloadmeta.KindKubernetesNode,
		ID:   nodeName,
	}

	nodeTaggerEntityID := types.NewEntityID(types.KubernetesNode, nodeEntityID.ID)

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	tests := []struct {
		name                          string
		k8sResourcesAnnotationsAsTags map[string]map[string]string
		k8sResourcesLabelsAsTags      map[string]map[string]string
		node                          workloadmeta.KubernetesNode
		expected                      []*types.TagInfo
	}{
		{
			name: "node with no matching labels/annotations for annotations/labels as tags. should return nil to avoid empty tagger entity",
			k8sResourcesAnnotationsAsTags: map[string]map[string]string{
				"nodes": {
					"node_tier": "node_tier",
				},
			},
			k8sResourcesLabelsAsTags: map[string]map[string]string{
				"nodes": {
					"node_env": "node_env",
				},
			},
			node: workloadmeta.KubernetesNode{
				EntityID: nodeEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: nodeName,
					Labels: map[string]string{
						"a": "dev",
					},
					Annotations: map[string]string{
						"b": "some_tier",
					},
				},
			},
			expected: nil,
		},
		{
			name: "node with generic labels/annotations as tags",
			k8sResourcesAnnotationsAsTags: map[string]map[string]string{
				"nodes": {
					"node_tier": "node_tier",
				},
			},
			k8sResourcesLabelsAsTags: map[string]map[string]string{
				"nodes": {
					"node_env": "node_env",
				},
			},
			node: workloadmeta.KubernetesNode{
				EntityID: nodeEntityID,
				EntityMeta: workloadmeta.EntityMeta{
					Name: nodeName,
					Labels: map[string]string{
						"node_env": "dev",
						"foo":      "bar",
					},
					Annotations: map[string]string{
						"node_tier":     "some_tier",
						"node_security": "critical",
					},
				},
			},
			expected: []*types.TagInfo{
				{
					Source:               nodeSource,
					EntityID:             nodeTaggerEntityID,
					HighCardTags:         []string{},
					OrchestratorCardTags: []string{},
					LowCardTags: []string{
						"node_env:dev",
						"node_tier:some_tier",
					},
					StandardTags: []string{},
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(tt *testing.T) {
			cfg := configmock.New(t)
			collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

			collector.initK8sResourcesMetaAsTags(test.k8sResourcesLabelsAsTags, test.k8sResourcesAnnotationsAsTags)

			actual := collector.handleKubeNode(workloadmeta.Event{
				Type:   workloadmeta.EventTypeSet,
				Entity: &test.node,
			})

			assertTagInfoListEqual(tt, test.expected, actual)
		})
	}
}

type fakeProcessor struct {
	ch chan []*types.TagInfo
}

func (p *fakeProcessor) ProcessTagInfo(tagInfos []*types.TagInfo) {
	p.ch <- tagInfos
}

func TestHandleContainerPromotesProcessTags(t *testing.T) {
	const containerID = "container-id"

	tests := []struct {
		name              string
		gpuTracingEnabled bool
		processTags       []string
		expected          []string
	}{
		{
			name:              "processes agree",
			gpuTracingEnabled: true,
			processTags: []string{
				"training_run_id:run-1,training_group_id:group-1",
				"training_run_id:run-1,training_group_id:group-1",
			},
			expected: []string{"training_run_id:run-1", "training_group_id:group-1"},
		},
		{
			name:              "gpu tracing disabled",
			gpuTracingEnabled: false,
			processTags:       []string{"training_run_id:run-1,training_group_id:group-1"},
		},
		{
			name:              "conflicting values block only that tag",
			gpuTracingEnabled: true,
			processTags: []string{
				"training_run_id:run-1,training_group_id:group-1",
				"training_run_id:run-2,training_group_id:group-1",
			},
			expected: []string{"training_group_id:group-1"},
		},
		{
			name:              "process without tags does not block promotion",
			gpuTracingEnabled: true,
			processTags:       []string{"training_run_id:run-1,training_group_id:group-1", ""},
			expected:          []string{"training_run_id:run-1", "training_group_id:group-1"},
		},
		{
			name:              "process with only unrelated tags does not block promotion",
			gpuTracingEnabled: true,
			processTags:       []string{"training_run_id:run-1,training_group_id:group-1", "foo:bar"},
			expected:          []string{"training_run_id:run-1", "training_group_id:group-1"},
		},
		{
			name:              "tags outside the allowlist are not promoted",
			gpuTracingEnabled: true,
			processTags:       []string{"foo:bar"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := newProcessTagPromotionStore(t)
			for i, processTags := range test.processTags {
				store.Set(newProcessWithTags(int32(i+1), containerID, processTags))
			}
			store.Set(newProcessWithTags(100, "other-container", "training_run_id:other"))

			cfg := configmock.New(t)
			cfg.SetInTest("gpu.tracing.enabled", test.gpuTracingEnabled)
			collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

			actual := collector.handleContainer(workloadmeta.Event{
				Type: workloadmeta.EventTypeSet,
				Entity: &workloadmeta.Container{
					EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
				},
			})

			require.Len(t, actual, 1)
			assert.ElementsMatch(t, test.expected, actual[0].LowCardTags)
		})
	}
}

func TestProcessEventsRetagsProcessContainer(t *testing.T) {
	const containerID = "container-id"

	store := newProcessTagPromotionStore(t)
	store.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
	})

	cfg := configmock.New(t)
	cfg.SetInTest("gpu.tracing.enabled", true)
	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)
	collectorCh := make(chan []*types.TagInfo, 10)
	collector.tagProcessor = &fakeProcessor{collectorCh}

	process := newProcessWithTags(1, containerID, "training_run_id:run-1")
	store.Set(process)
	collector.processEvents(workloadmeta.EventBundle{
		Events: []workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: process}},
		Ch:     make(chan struct{}),
	})
	assert.Contains(t, containerLowCardTags(t, <-collectorCh, containerID), "training_run_id:run-1")

	store.Unset(process)
	collector.processEvents(workloadmeta.EventBundle{
		Events: []workloadmeta.Event{{Type: workloadmeta.EventTypeUnset, Entity: process}},
		Ch:     make(chan struct{}),
	})
	assert.NotContains(t, containerLowCardTags(t, <-collectorCh, containerID), "training_run_id:run-1")
}

func TestProcessEventsRetagsOnlyAffectedContainers(t *testing.T) {
	const (
		containerID      = "container-id"
		otherContainerID = "other-container-id"
	)

	tests := []struct {
		name             string
		process          *workloadmeta.Process
		expectedRetagged []string
	}{
		{
			name:             "process with promotable tags",
			process:          newProcessWithTags(1, containerID, "training_run_id:run-1"),
			expectedRetagged: []string{containerID},
		},
		{
			name:    "process without promotable tags",
			process: newProcessWithTags(1, containerID, "foo:bar"),
		},
		{
			name:             "process in another container",
			process:          newProcessWithTags(1, otherContainerID, "training_run_id:run-1"),
			expectedRetagged: []string{otherContainerID},
		},
		{
			name:    "process in a container missing from the store",
			process: newProcessWithTags(1, "missing-container-id", "training_run_id:run-1"),
		},
		{
			name:    "process outside a container",
			process: newProcessWithTags(1, "", "training_run_id:run-1"),
		},
	}

	for _, test := range tests {
		for eventName, eventType := range map[string]workloadmeta.EventType{"set": workloadmeta.EventTypeSet, "unset": workloadmeta.EventTypeUnset} {
			t.Run(test.name+"/"+eventName, func(t *testing.T) {
				store := newProcessTagPromotionStore(t)
				for _, id := range []string{containerID, otherContainerID} {
					store.Set(&workloadmeta.Container{
						EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: id},
					})
				}

				cfg := configmock.New(t)
				cfg.SetInTest("gpu.tracing.enabled", true)
				collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)
				collectorCh := make(chan []*types.TagInfo, 1)
				collector.tagProcessor = &fakeProcessor{collectorCh}

				collector.processEvents(workloadmeta.EventBundle{
					Events: []workloadmeta.Event{{Type: eventType, Entity: test.process}},
					Ch:     make(chan struct{}),
				})
				close(collectorCh)

				var retagged []string
				for tagInfos := range collectorCh {
					for _, tagInfo := range tagInfos {
						if tagInfo.Source == containerSource {
							retagged = append(retagged, tagInfo.EntityID.GetID())
						}
					}
				}
				assert.ElementsMatch(t, test.expectedRetagged, retagged)
			})
		}
	}
}

func newProcessTagPromotionStore(t *testing.T) workloadmetamock.Mock {
	return fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
}

func newProcessWithTags(pid int32, containerID string, processTags string) *workloadmeta.Process {
	process := &workloadmeta.Process{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindProcess, ID: strconv.Itoa(int(pid))},
		Pid:      pid,
	}
	if containerID != "" {
		process.Owner = &workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID}
	}
	if processTags != "" {
		process.Service = &workloadmeta.Service{
			TracerMetadata: []tracermetadata.TracerMetadata{{ProcessTags: processTags}},
		}
	}
	return process
}

func containerLowCardTags(t *testing.T, tagInfos []*types.TagInfo, containerID string) []string {
	for _, tagInfo := range tagInfos {
		if tagInfo.Source == containerSource && tagInfo.EntityID == types.NewEntityID(types.ContainerID, containerID) {
			return tagInfo.LowCardTags
		}
	}
	t.Fatalf("no tag info for container %s", containerID)
	return nil
}

func TestHandlePodWithDeletedContainer(t *testing.T) {
	// This test checks that we get events to delete a container that no longer
	// exists even if it belonged to a pod that still exists.

	containerToBeDeletedID := "delete"
	containerToBeDeletedTaggerEntityID := types.NewEntityID(types.ContainerID, containerToBeDeletedID)

	pod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   "123",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      "datadog-agent",
			Namespace: "default",
		},
		Containers: []workloadmeta.OrchestratorContainer{},
	}
	podTaggerEntityID := types.NewEntityID(types.KubernetesPodUID, pod.ID)

	collectorCh := make(chan []*types.TagInfo, 10)

	fakeStore := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	collector := NewWorkloadMetaCollector(context.Background(), configmock.New(t), fakeStore, &fakeProcessor{collectorCh})
	collector.children = map[types.EntityID]map[types.EntityID]struct{}{
		// Notice that here we set the container that belonged to the pod
		// but that no longer exists
		podTaggerEntityID: {containerToBeDeletedTaggerEntityID: struct{}{}},
	}

	eventBundle := workloadmeta.EventBundle{
		Events: []workloadmeta.Event{
			{
				Type:   workloadmeta.EventTypeSet,
				Entity: pod,
			},
		},
		Ch: make(chan struct{}),
	}

	collector.processEvents(eventBundle)
	close(collectorCh)

	expected := &types.TagInfo{
		Source:       podSource,
		EntityID:     containerToBeDeletedTaggerEntityID,
		DeleteEntity: true,
	}

	// We should receive an event to set the pod and another to delete the
	// container. Here we're only interested in the latter, because the former
	// is already checked in other tests.
	found := false
	for evBundle := range collectorCh {
		for _, event := range evBundle {
			if reflect.DeepEqual(event, expected) {
				found = true
				break
			}
		}
	}

	assert.True(t, found, "TagInfo of deleted container not returned")
}

func TestNoGlobalTags(t *testing.T) {
	// This test checks that the tagger doesn't set any global entity tags on node agent

	mockConfig := configmock.New(t)
	collectorCh := make(chan []*types.TagInfo, 10)
	fakeProcessor := &fakeProcessor{ch: collectorCh}

	// Global tags that SHOULD NOT be stored in the tagger's global entity
	mockConfig.SetInTest("tags", []string{"some:tag"})
	mockConfig.SetInTest("extra_tags", []string{"extra:tag"})
	mockConfig.SetInTest("cluster_checks.extra_tags", []string{"cluster:tag"})
	mockConfig.SetInTest("orchestrator_explorer.extra_tags", []string{"orch:tag"})

	wmetaCollector := NewWorkloadMetaCollector(context.Background(), mockConfig, nil, fakeProcessor)
	wmetaCollector.collectStaticGlobalTags(context.Background(), mockConfig)

	close(collectorCh)

	expectedEmptyEvent := &types.TagInfo{
		Source:               staticSource,
		EntityID:             types.GetGlobalEntityID(),
		HighCardTags:         []string{},
		OrchestratorCardTags: []string{},
		LowCardTags:          []string{},
		StandardTags:         []string{},
		IsComplete:           true,
	}

	var actualStaticSourceEvent *types.TagInfo
	for evBundle := range collectorCh {
		for _, event := range evBundle {
			if event.Source == staticSource {
				actualStaticSourceEvent = event
				break
			}
		}
	}
	assert.True(t, reflect.DeepEqual(actualStaticSourceEvent, expectedEmptyEvent),
		"Global Entity should be set with no tags:\nexpected: %v\nfound: %v ",
		expectedEmptyEvent, actualStaticSourceEvent,
	)
}

func TestCollectStaticGlobalTags_SetsIsComplete(t *testing.T) {
	mockConfig := configmock.New(t)
	tagInfosCh := make(chan []*types.TagInfo, 10)

	wmetaCollector := NewWorkloadMetaCollector(context.TODO(), mockConfig, nil, &fakeProcessor{tagInfosCh})
	wmetaCollector.collectStaticGlobalTags(context.TODO(), mockConfig)

	tagInfos := <-tagInfosCh

	var actualStaticSourceEvent *types.TagInfo
	for _, event := range tagInfos {
		if event.Source == staticSource {
			actualStaticSourceEvent = event
			break
		}
	}

	require.NotNil(t, actualStaticSourceEvent)
	assert.Equal(t, types.GetGlobalEntityID(), actualStaticSourceEvent.EntityID)
	assert.True(t, actualStaticSourceEvent.IsComplete)
}

// nextStaticSourceEvent returns the next staticSource TagInfo published to the
// channel, failing the test if none arrives. It skips batches carrying other
// sources, because the collector publishes more than static tags.
func nextStaticSourceEvent(t *testing.T, collectorCh <-chan []*types.TagInfo) *types.TagInfo {
	t.Helper()
	for {
		select {
		case tagInfos := <-collectorCh:
			for _, event := range tagInfos {
				if event.Source == staticSource {
					return event
				}
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no staticSource event found")
			return nil
		}
	}
}

// The mark lives on its own entity so that it cannot be picked up by GlobalTags
// or EnrichTags, which reach metric samples.
func TestInfraTagInfo(t *testing.T) {
	tests := []struct {
		name     string
		mode     string
		expected []string
	}{
		{"cloud_cost_only is marked", "cloud_cost_only", []string{"infra_mode:cloud_cost_only"}},
		{"end_user_device is marked", "end_user_device", []string{"infra_mode:end_user_device"}},
		{"full is not marked", "full", nil},
		{"unset is not marked", "", nil},
		{"an unknown mode is not marked", "cloud_cost", nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("infrastructure_mode", tc.mode)

			tagInfo := InfraTagInfo(mockConfig)

			assert.Equal(t, types.GetInfraTagsEntityID(), tagInfo.EntityID)
			assert.NotEqual(t, types.GetGlobalEntityID(), tagInfo.EntityID)
			assert.True(t, tagInfo.IsComplete)
			if tc.expected == nil {
				// An unmarked mode still publishes the entity, so the Tagger can
				// tell a resolved mode carrying no mark from one not yet seen.
				assert.Empty(t, tagInfo.LowCardTags)
			} else {
				assert.Equal(t, tc.expected, tagInfo.LowCardTags)
			}
			assert.Empty(t, tagInfo.OrchestratorCardTags)
			assert.Empty(t, tagInfo.HighCardTags)
			assert.Empty(t, tagInfo.StandardTags)
		})
	}
}

// The collector publishes the mark at construction, so it is in the store before
// any check is configured and before the stream goroutine starts.
func TestNewWorkloadMetaCollectorPublishesInfraTags(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("infrastructure_mode", "cloud_cost_only")
	collectorCh := make(chan []*types.TagInfo, 10)

	NewWorkloadMetaCollector(context.Background(), mockConfig, nil, &fakeProcessor{collectorCh})

	var infraTagsEvent *types.TagInfo
	for len(collectorCh) > 0 {
		for _, event := range <-collectorCh {
			if event.Source == infraTagsSource {
				infraTagsEvent = event
			}
		}
	}

	require.NotNil(t, infraTagsEvent, "no infraTagsSource event found")
	assert.Equal(t, types.GetInfraTagsEntityID(), infraTagsEvent.EntityID)
	assert.Equal(t, []string{"infra_mode:cloud_cost_only"}, infraTagsEvent.LowCardTags)
}

func hasOrchClusterIDTag(tagInfo *types.TagInfo, value string) bool {
	want := tags.OrchClusterID + ":" + value
	return slices.Contains(tagInfo.LowCardTags, want)
}

// TestRefreshGlobalTags verifies the orch cluster ID tag gets corrected once it becomes available.
func TestRefreshGlobalTags(t *testing.T) {
	recordFlavor := flavor.GetFlavor()
	t.Cleanup(func() { flavor.SetFlavor(recordFlavor) })
	flavor.SetFlavor(flavor.ClusterAgent)

	clusterIDCacheKey := cache.BuildAgentKey("orchestratorClusterID")
	cache.Cache.Delete(clusterIDCacheKey)
	t.Cleanup(func() { cache.Cache.Delete(clusterIDCacheKey) })

	mockConfig := configmock.New(t)
	mockConfig.SetInTest("tags", []string{"some:tag"})
	collectorCh := make(chan []*types.TagInfo, 10)

	collector := NewWorkloadMetaCollector(context.Background(), mockConfig, nil, &fakeProcessor{collectorCh})

	firstEvent := nextStaticSourceEvent(t, collectorCh)
	assert.False(t, hasOrchClusterIDTag(firstEvent, "87654321-4321-4321-4321-210987654321"))
	assert.Contains(t, firstEvent.LowCardTags, "some:tag")

	// The Cluster Agent gets the cluster ID from Kubernetes, which is not available here.
	cache.Cache.Set(clusterIDCacheKey, "87654321-4321-4321-4321-210987654321", cache.NoExpiration)
	collector.collectStaticGlobalTags(context.Background(), mockConfig)

	secondEvent := nextStaticSourceEvent(t, collectorCh)
	assert.True(t, hasOrchClusterIDTag(secondEvent, "87654321-4321-4321-4321-210987654321"))
	assert.Contains(t, secondEvent.LowCardTags, "some:tag", "previously collected static tags must not be lost on refresh")
}

// TestRefreshGlobalTags_ConcurrentWithEventProcessing must not race, deadlock, or panic under -race.
func TestRefreshGlobalTags_ConcurrentWithEventProcessing(t *testing.T) {
	recordFlavor := flavor.GetFlavor()
	t.Cleanup(func() { flavor.SetFlavor(recordFlavor) })
	flavor.SetFlavor(flavor.ClusterAgent)

	mockConfig := configmock.New(t)
	mockConfig.SetInTest("tags", []string{"some:tag"})

	fakeStore := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	collectorCh := make(chan []*types.TagInfo, 1000)
	collector := NewWorkloadMetaCollector(context.Background(), mockConfig, fakeStore, &fakeProcessor{collectorCh})

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go collector.Run(ctx)

	stopDrain := make(chan struct{})
	t.Cleanup(func() { close(stopDrain) })
	go func() {
		for {
			select {
			case <-collectorCh:
			case <-stopDrain:
				return
			}
		}
	}()

	// Drive processEvents directly so it reliably overlaps with RefreshGlobalTags below.
	container := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainer,
			ID:   "refresh-race-container",
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "refresh-race-container",
		},
	}

	// refreshDone stops the reader loop once the refresh side is done.
	refreshDone := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for {
			select {
			case <-refreshDone:
				return
			default:
				collector.processEvents(workloadmeta.EventBundle{
					Events: []workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: container}},
					Ch:     make(chan struct{}),
				})
			}
		}
	}()

	go func() {
		defer wg.Done()
		defer close(refreshDone)
		for range 20 {
			collector.RefreshGlobalTags(context.Background())
		}
	}()

	wg.Wait()
}

func TestParseJSONValue(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    []string
		wantErr bool
	}{
		{
			name:    "empty json",
			value:   ``,
			want:    nil,
			wantErr: true,
		},
		{
			name:    "invalid json",
			value:   `{key}`,
			want:    nil,
			wantErr: true,
		},
		{
			name:  "strings and arrays",
			value: `{"key1": "val1", "key2": ["val2"]}`,
			want: []string{
				"key1:val1",
				"key2:val2",
			},
			wantErr: false,
		},
		{
			name:  "arrays only",
			value: `{"key1": ["val1", "val11"], "key2": ["val2", "val22"]}`,
			want: []string{
				"key1:val1",
				"key1:val11",
				"key2:val2",
				"key2:val22",
			},
			wantErr: false,
		},
		{
			name:  "strings only",
			value: `{"key1": "val1", "key2": "val2"}`,
			want: []string{
				"key1:val1",
				"key2:val2",
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tags := taglist.NewTagList()
			err := parseJSONValue(tt.value, tags)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseJSONValue() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			low, _, _, _ := tags.Compute()
			assert.ElementsMatch(t, tt.want, low)
		})
	}
}

func Test_mergeMaps(t *testing.T) {
	tests := []struct {
		name   string
		first  map[string]string
		second map[string]string
		want   map[string]string
	}{
		{
			name:   "no conflict",
			first:  map[string]string{"first-k1": "first-v1", "first-k2": "first-v2"},
			second: map[string]string{"second-k1": "second-v1", "second-k2": "second-v2"},
			want: map[string]string{
				"first-k1":  "first-v1",
				"first-k2":  "first-v2",
				"second-k1": "second-v1",
				"second-k2": "second-v2",
			},
		},
		{
			name:   "conflict",
			first:  map[string]string{"first-k1": "first-v1", "first-k2": "first-v2"},
			second: map[string]string{"first-k2": "second-v1", "second-k2": "second-v2"},
			want: map[string]string{
				"first-k1":  "first-v1",
				"first-k2":  "first-v2",
				"second-k2": "second-v2",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.EqualValues(t, tt.want, mergeMaps(tt.first, tt.second))
		})
	}
}

func assertTagInfoEqual(t *testing.T, expected *types.TagInfo, item *types.TagInfo) bool {
	t.Helper()
	sort.Strings(expected.LowCardTags)
	sort.Strings(item.LowCardTags)

	sort.Strings(expected.OrchestratorCardTags)
	sort.Strings(item.OrchestratorCardTags)

	sort.Strings(expected.HighCardTags)
	sort.Strings(item.HighCardTags)

	sort.Strings(expected.StandardTags)
	sort.Strings(item.StandardTags)

	return assert.Equal(t, expected, item)
}

func assertTagInfoListEqual(t *testing.T, expectedUpdates []*types.TagInfo, updates []*types.TagInfo) {
	t.Helper()
	require.Equal(t, len(expectedUpdates), len(updates))
	for i := range expectedUpdates {
		assertTagInfoEqual(t, expectedUpdates[i], updates[i])
	}
}

func TestHandleProcess(t *testing.T) {
	const (
		pid               = "12345"
		serviceNameFromDD = "my-service"
		envFromDD         = "production"
		versionFromDD     = "1.2.3"
		gpuUUID           = "gpu-uuid-123"
		gpuVendor         = "NVIDIA"
		gpuDevice         = "Tesla V100"
		gpuDriverVersion  = "525.60.13"
		gpuVirtMode       = "none"
		gpuSlicingMode    = "none"
	)

	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	// Add GPU entity to store for GPU-related tests
	store.Set(&workloadmeta.GPU{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindGPU,
			ID:   gpuUUID,
		},
		Vendor:             gpuVendor,
		Device:             gpuDevice,
		DriverVersion:      gpuDriverVersion,
		VirtualizationMode: gpuVirtMode,
		PCIBusID:           "0000:00:1e.0",
		SharingMode:        workloadmeta.GPUSharingModeKAIFraction,
	})

	cfg := configmock.New(t)
	collector := NewWorkloadMetaCollector(context.Background(), cfg, store, nil)

	tests := []struct {
		name            string
		process         *workloadmeta.Process
		expectedTagInfo *types.TagInfo
	}{
		{
			name: "process with complete UST service data",
			process: &workloadmeta.Process{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindProcess,
					ID:   pid,
				},
				Pid: 12345,
				Service: &workloadmeta.Service{
					UST: workloadmeta.UST{
						Service: serviceNameFromDD,
						Env:     envFromDD,
						Version: versionFromDD,
					},
				},
			},
			expectedTagInfo: &types.TagInfo{
				Source:   processSource,
				EntityID: types.NewEntityID(types.Process, pid),
				LowCardTags: []string{
					"env:" + envFromDD,
					"service:" + serviceNameFromDD,
					"version:" + versionFromDD,
				},
				OrchestratorCardTags: []string{},
				HighCardTags:         []string{},
				StandardTags: []string{
					"env:" + envFromDD,
					"service:" + serviceNameFromDD,
					"version:" + versionFromDD,
				},
			},
		},
		{
			name: "process with partial UST service data",
			process: &workloadmeta.Process{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindProcess,
					ID:   pid,
				},
				Pid: 12345,
				Service: &workloadmeta.Service{
					UST: workloadmeta.UST{
						Service: serviceNameFromDD,
						Env:     "", // Empty env
						Version: versionFromDD,
					},
				},
			},
			expectedTagInfo: &types.TagInfo{
				Source:   processSource,
				EntityID: types.NewEntityID(types.Process, pid),
				LowCardTags: []string{
					"service:" + serviceNameFromDD,
					"version:" + versionFromDD,
				},
				OrchestratorCardTags: []string{},
				HighCardTags:         []string{},
				StandardTags: []string{
					"service:" + serviceNameFromDD,
					"version:" + versionFromDD,
				},
			},
		},
		{
			name: "process with no service data",
			process: &workloadmeta.Process{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindProcess,
					ID:   pid,
				},
				Pid:     12345,
				Service: nil,
			},
		},
		{
			name: "process with empty service metadata",
			process: &workloadmeta.Process{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindProcess,
					ID:   pid,
				},
				Pid: 12345,
				Service: &workloadmeta.Service{
					// All UST fields empty
					UST: workloadmeta.UST{
						Service: "",
						Env:     "",
						Version: "",
					},
				},
			},
		},
		{
			name: "process with both UST and ProcessTags",
			process: &workloadmeta.Process{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindProcess,
					ID:   pid,
				},
				Pid: 12345,
				Service: &workloadmeta.Service{
					UST: workloadmeta.UST{
						Service: serviceNameFromDD,
						Env:     envFromDD,
						Version: versionFromDD,
					},
					TracerMetadata: []tracermetadata.TracerMetadata{
						{
							ProcessTags: "entrypoint.name:com.example.Main,service.type:tomcat",
						},
					},
				},
			},
			expectedTagInfo: &types.TagInfo{
				Source:   processSource,
				EntityID: types.NewEntityID(types.Process, pid),
				LowCardTags: []string{
					"entrypoint.name:com.example.Main",
					"env:" + envFromDD,
					"service:" + serviceNameFromDD,
					"service.type:tomcat",
					"version:" + versionFromDD,
				},
				OrchestratorCardTags: []string{},
				HighCardTags:         []string{},
				StandardTags: []string{
					"env:" + envFromDD,
					"service:" + serviceNameFromDD,
					"version:" + versionFromDD,
				},
			},
		},
		{
			name: "process with only ProcessTags (no UST)",
			process: &workloadmeta.Process{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindProcess,
					ID:   pid,
				},
				Pid: 12345,
				Service: &workloadmeta.Service{
					UST: workloadmeta.UST{}, // Empty UST
					TracerMetadata: []tracermetadata.TracerMetadata{
						{
							ProcessTags: "entrypoint.workdir:app,service.framework:spring-boot",
						},
					},
				},
			},
			expectedTagInfo: &types.TagInfo{
				Source:               processSource,
				EntityID:             types.NewEntityID(types.Process, pid),
				LowCardTags:          []string{"entrypoint.workdir:app", "service.framework:spring-boot"},
				OrchestratorCardTags: []string{},
				HighCardTags:         []string{},
				StandardTags:         []string{},
			},
		},
		{
			name: "process with multiple TracerMetadata entries",
			process: &workloadmeta.Process{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindProcess,
					ID:   pid,
				},
				Pid: 12345,
				Service: &workloadmeta.Service{
					UST: workloadmeta.UST{
						Service: serviceNameFromDD,
					},
					TracerMetadata: []tracermetadata.TracerMetadata{
						{
							ProcessTags: "entrypoint.name:com.myapp.Server1,service.runtime:openjdk-17",
						},
						{
							ProcessTags: "entrypoint.name:com.myapp.Server2,service.runtime:openjdk-17,entrypoint.workdir:myapp,service.type:web-server",
						},
					},
				},
			},
			expectedTagInfo: &types.TagInfo{
				Source:   processSource,
				EntityID: types.NewEntityID(types.Process, pid),
				LowCardTags: []string{
					"entrypoint.name:com.myapp.Server1",
					"entrypoint.name:com.myapp.Server2",
					"entrypoint.workdir:myapp",
					"service:" + serviceNameFromDD,
					"service.runtime:openjdk-17",
					"service.type:web-server",
				},
				OrchestratorCardTags: []string{},
				HighCardTags:         []string{},
				StandardTags: []string{
					"service:" + serviceNameFromDD,
				},
			},
		},
		{
			name: "process with mixed valid and invalid ProcessTags",
			process: &workloadmeta.Process{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindProcess,
					ID:   pid,
				},
				Pid: 12345,
				Service: &workloadmeta.Service{
					UST: workloadmeta.UST{
						Service: serviceNameFromDD,
					},
					TracerMetadata: []tracermetadata.TracerMetadata{
						{
							ProcessTags: "entrypoint.name:my.package.Main,invalid_tag,service.framework:nodejs", // Contains invalid tag
						},
					},
				},
			},
			expectedTagInfo: &types.TagInfo{
				Source:   processSource,
				EntityID: types.NewEntityID(types.Process, pid),
				LowCardTags: []string{
					"entrypoint.name:my.package.Main",
					"service:" + serviceNameFromDD,
					"service.framework:nodejs",
				},
				OrchestratorCardTags: []string{},
				HighCardTags:         []string{},
				StandardTags: []string{
					"service:" + serviceNameFromDD,
				},
			},
		},
		{
			name: "process with TracerMetadata service tags and multiple entries",
			process: &workloadmeta.Process{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindProcess,
					ID:   pid,
				},
				Pid: 12345,
				Service: &workloadmeta.Service{
					UST: workloadmeta.UST{
						Service: serviceNameFromDD,
						Env:     envFromDD,
						Version: versionFromDD,
					},
					TracerMetadata: []tracermetadata.TracerMetadata{
						{
							ServiceName:    "first-tracer-service",
							ServiceEnv:     "dev",
							ServiceVersion: "1.0.0",
							ProcessTags:    "framework:express",
						},
						{
							ServiceEnv: "test",
						},
						{
							// These will be skipped because they match the UST tags
							ServiceName:    serviceNameFromDD,
							ServiceEnv:     envFromDD,
							ServiceVersion: versionFromDD,
						},
						{
							ServiceName:    "second-tracer-service",
							ServiceEnv:     envFromDD,
							ServiceVersion: "2.0.0",
							ProcessTags:    "runtime:nodejs",
						},
					},
				},
			},
			expectedTagInfo: &types.TagInfo{
				Source:   processSource,
				EntityID: types.NewEntityID(types.Process, pid),
				LowCardTags: []string{
					"env:" + envFromDD,
					"framework:express",
					"runtime:nodejs",
					"tracer_service_env:dev",
					"tracer_service_env:test",
					"tracer_service_name:first-tracer-service",
					"tracer_service_name:second-tracer-service",
					"tracer_service_version:1.0.0",
					"tracer_service_version:2.0.0",
					"service:" + serviceNameFromDD,
					"version:" + versionFromDD,
				},
				OrchestratorCardTags: []string{},
				HighCardTags:         []string{},
				StandardTags: []string{
					"env:" + envFromDD,
					"service:" + serviceNameFromDD,
					"version:" + versionFromDD,
				},
			},
		},
		{
			name: "process with GPU reference but no service data",
			process: &workloadmeta.Process{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindProcess,
					ID:   pid,
				},
				Pid: 12345,
				GPUs: []workloadmeta.EntityID{
					{
						Kind: workloadmeta.KindGPU,
						ID:   gpuUUID,
					},
				},
			},
			expectedTagInfo: &types.TagInfo{
				Source:   processSource,
				EntityID: types.NewEntityID(types.Process, pid),
				LowCardTags: []string{
					"gpu_device:" + strings.ToLower(strings.ReplaceAll(gpuDevice, " ", "_")),
					"gpu_driver_version:" + gpuDriverVersion,
					"gpu_nvlink_capable:false",
					"gpu_uuid:" + strings.ToLower(gpuUUID),
					"gpu_vendor:" + strings.ToLower(gpuVendor),
					"gpu_virtualization_mode:" + gpuVirtMode,
					"gpu_pci_bus_id:0000:00:1e.0",
					"gpu_slicing_mode:" + gpuSlicingMode,
					"gpu_sharing_mode:kai-fraction",
					"gpu_mig_profile:none",
					"gpu_parent_uuid:" + strings.ToLower(gpuUUID),
				},
				OrchestratorCardTags: []string{},
				HighCardTags:         []string{},
				StandardTags:         []string{},
			},
		},
		{
			name: "process with GPU reference and service data",
			process: &workloadmeta.Process{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindProcess,
					ID:   pid,
				},
				Pid: 12345,
				GPUs: []workloadmeta.EntityID{
					{
						Kind: workloadmeta.KindGPU,
						ID:   gpuUUID,
					},
				},
				Service: &workloadmeta.Service{
					UST: workloadmeta.UST{
						Service: serviceNameFromDD,
						Env:     envFromDD,
						Version: versionFromDD,
					},
				},
			},
			expectedTagInfo: &types.TagInfo{
				Source:   processSource,
				EntityID: types.NewEntityID(types.Process, pid),
				LowCardTags: []string{
					"env:" + envFromDD,
					"gpu_device:" + strings.ToLower(strings.ReplaceAll(gpuDevice, " ", "_")),
					"gpu_driver_version:" + gpuDriverVersion,
					"gpu_nvlink_capable:false",
					"gpu_uuid:" + strings.ToLower(gpuUUID),
					"gpu_vendor:" + strings.ToLower(gpuVendor),
					"gpu_virtualization_mode:" + gpuVirtMode,
					"gpu_pci_bus_id:0000:00:1e.0",
					"service:" + serviceNameFromDD,
					"version:" + versionFromDD,
					"gpu_slicing_mode:" + gpuSlicingMode,
					"gpu_sharing_mode:kai-fraction",
					"gpu_mig_profile:none",
					"gpu_parent_uuid:" + strings.ToLower(gpuUUID),
				},
				OrchestratorCardTags: []string{},
				HighCardTags:         []string{},
				StandardTags: []string{
					"env:" + envFromDD,
					"service:" + serviceNameFromDD,
					"version:" + versionFromDD,
				},
			},
		},
		{
			name: "process with GPU reference but GPU entity not found in store",
			process: &workloadmeta.Process{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindProcess,
					ID:   pid,
				},
				Pid: 12345,
				GPUs: []workloadmeta.EntityID{
					{
						Kind: workloadmeta.KindGPU,
						ID:   "non-existent-gpu",
					},
				},
				Service: &workloadmeta.Service{
					UST: workloadmeta.UST{
						Service: serviceNameFromDD,
						Env:     envFromDD,
						Version: versionFromDD,
					},
				},
			},
			expectedTagInfo: &types.TagInfo{
				Source:   processSource,
				EntityID: types.NewEntityID(types.Process, pid),
				LowCardTags: []string{
					"env:" + envFromDD,
					"service:" + serviceNameFromDD,
					"version:" + versionFromDD,
				},
				OrchestratorCardTags: []string{},
				HighCardTags:         []string{},
				StandardTags: []string{
					"env:" + envFromDD,
					"service:" + serviceNameFromDD,
					"version:" + versionFromDD,
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event := workloadmeta.Event{
				Type:   workloadmeta.EventTypeSet,
				Entity: tt.process,
			}

			result := collector.handleProcess(event)

			if tt.expectedTagInfo == nil {
				assert.Nil(t, result)
			} else {
				require.Len(t, result, 1)
				assertTagInfoEqual(t, tt.expectedTagInfo, result[0])
			}
		})
	}
}

func TestRayClusterWorkloadName(t *testing.T) {
	for _, tt := range []struct {
		name string
		want string
	}{
		{name: "nlq-mixed-nqlnx", want: "nlq-mixed"},
		{name: "nlq-mixed-24567", want: "nlq-mixed"},
		{name: "nlq-mixed-nqlnx-bcdfg", want: "nlq-mixed-nqlnx"},
		{name: "nlq-mixed", want: "nlq-mixed"},
		{name: "nlq-mixed-abcde", want: "nlq-mixed-abcde"},
		{name: "nlq-mixed-12345", want: "nlq-mixed-12345"},
		{name: "nlq-mixed-bcdf", want: "nlq-mixed-bcdf"},
		{name: "nlq-mixed-bcdfgh", want: "nlq-mixed-bcdfgh"},
		{name: "nlq-mixed-", want: "nlq-mixed-"},
		{name: "-bcdfg", want: "-bcdfg"},
		{name: "bcdfg", want: "bcdfg"},
		{name: "", want: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, rayClusterWorkloadName(tt.name))
		})
	}
}

func TestExtractTagsFromPodAutoscalers(t *testing.T) {
	const (
		namespace  = "my-ns"
		replicaSet = "my-app-5d4f8b7c9d"
		workload   = "my-app"
	)
	replicaSetOwner := workloadmeta.KubernetesPodOwner{Kind: kubernetes.ReplicaSetKind, Name: replicaSet}
	rolloutLabels := map[string]string{kubernetes.ArgoRolloutLabelKey: "5d4f8b7c9d"}

	tests := []struct {
		name            string
		autoscalers     []*workloadmeta.KubernetesAutoscaler
		autoscalerKinds []workloadmeta.AutoscalerKind
		owner           workloadmeta.KubernetesPodOwner
		labels          map[string]string
		expectedTags    []string
	}{
		{
			name: "pod with Deployment owner and matching autoscaler",
			autoscalers: []*workloadmeta.KubernetesAutoscaler{newTestAutoscaler(
				workloadmeta.AutoscalerKindHPA,
				namespace,
				"a",
				workloadmeta.AutoscalerTargetDeployment,
				workload,
			)},
			owner:        workloadmeta.KubernetesPodOwner{Kind: kubernetes.DeploymentKind, Name: workload},
			expectedTags: []string{"kube_autoscaler_kind:horizontalpodautoscaler"},
		},
		{
			name: "pod with StatefulSet owner and matching autoscaler",
			autoscalers: []*workloadmeta.KubernetesAutoscaler{newTestAutoscaler(
				workloadmeta.AutoscalerKindHPA,
				namespace,
				"a",
				workloadmeta.AutoscalerTargetStatefulSet,
				workload,
			)},
			owner:        workloadmeta.KubernetesPodOwner{Kind: kubernetes.StatefulSetKind, Name: workload},
			expectedTags: []string{"kube_autoscaler_kind:horizontalpodautoscaler"},
		},
		{
			name: "pod with ReplicaSet owner that belongs to an Argo Rollout and matching autoscaler",
			autoscalers: []*workloadmeta.KubernetesAutoscaler{newTestAutoscaler(
				workloadmeta.AutoscalerKindHPA,
				namespace,
				"a",
				workloadmeta.AutoscalerTargetArgoRollout,
				workload,
			)},
			owner:        replicaSetOwner,
			labels:       rolloutLabels,
			expectedTags: []string{"kube_autoscaler_kind:horizontalpodautoscaler"},
		},
		{
			name: "pod with ReplicaSet owner that belongs to a Deployment and matching autoscaler",
			autoscalers: []*workloadmeta.KubernetesAutoscaler{newTestAutoscaler(
				workloadmeta.AutoscalerKindHPA,
				namespace,
				"a",
				workloadmeta.AutoscalerTargetDeployment,
				workload,
			)},
			owner:        replicaSetOwner,
			expectedTags: []string{"kube_autoscaler_kind:horizontalpodautoscaler"},
		},
		{
			name: "pod with unsupported owner and matching autoscaler",
			autoscalers: []*workloadmeta.KubernetesAutoscaler{newTestAutoscaler(
				workloadmeta.AutoscalerKindHPA,
				namespace,
				"a",
				workloadmeta.AutoscalerTargetDeployment,
				workload,
			)},
			// DaemonSet not supported
			owner:        workloadmeta.KubernetesPodOwner{Kind: kubernetes.DaemonSetKind, Name: workload},
			expectedTags: []string{},
		},
		{
			name: "multiple autoscalers matched",
			autoscalers: []*workloadmeta.KubernetesAutoscaler{
				newTestAutoscaler(
					workloadmeta.AutoscalerKindHPA,
					namespace,
					"a",
					workloadmeta.AutoscalerTargetDeployment,
					workload,
				),
				newTestAutoscaler(
					workloadmeta.AutoscalerKindVPA,
					namespace,
					"b",
					workloadmeta.AutoscalerTargetDeployment,
					workload,
				),
			},
			owner:        replicaSetOwner,
			expectedTags: []string{"kube_autoscaler_kind:horizontalpodautoscaler", "kube_autoscaler_kind:verticalpodautoscaler"},
		},
		{
			name: "no matching autoscaler",
			autoscalers: []*workloadmeta.KubernetesAutoscaler{newTestAutoscaler(
				workloadmeta.AutoscalerKindHPA,
				namespace,
				"a",
				workloadmeta.AutoscalerTargetDeployment,
				"other-app",
			)},
			owner:        replicaSetOwner,
			expectedTags: []string{},
		},
		{
			name: "node agent: pod with autoscaler kinds",
			// Node agents don't have autoscaler entities. The kinds come in the pod.
			autoscalerKinds: []workloadmeta.AutoscalerKind{workloadmeta.AutoscalerKindHPA, workloadmeta.AutoscalerKindVPA},
			owner:           replicaSetOwner,
			expectedTags:    []string{"kube_autoscaler_kind:horizontalpodautoscaler", "kube_autoscaler_kind:verticalpodautoscaler"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := fxutil.Test[workloadmetamock.Mock](
				t,
				fx.Options(
					fx.Provide(func() log.Component { return logmock.New(t) }),
					fx.Provide(func() config.Component { return config.NewMock(t) }),
					fx.Supply(context.Background()),
					workloadmetafxmock.MockModule(workloadmeta.NewParams()),
				),
			)

			collector := NewWorkloadMetaCollector(context.Background(), configmock.New(t), store, nil)
			for _, autoscaler := range test.autoscalers {
				collector.updateAutoscalerIndex(workloadmeta.EventTypeSet, autoscaler)
			}

			pod := &workloadmeta.KubernetesPod{
				EntityMeta: workloadmeta.EntityMeta{
					Namespace: namespace,
					Labels:    test.labels,
				},
				Owners:          []workloadmeta.KubernetesPodOwner{test.owner},
				AutoscalerKinds: test.autoscalerKinds,
			}
			tagList := taglist.NewTagList()
			collector.extractTagsFromPodAutoscalers(pod, tagList)

			low, _, _, _ := tagList.Compute()
			assert.ElementsMatch(t, test.expectedTags, low)
		})
	}
}

func TestHandleAutoscaledWorkloads(t *testing.T) {
	store := fxutil.Test[workloadmetamock.Mock](
		t,
		fx.Options(
			fx.Provide(func() log.Component { return logmock.New(t) }),
			fx.Provide(func() config.Component { return config.NewMock(t) }),
			fx.Supply(context.Background()),
			workloadmetafxmock.MockModule(workloadmeta.NewParams()),
		),
	)
	processor := &recordingProcessor{}
	collector := NewWorkloadMetaCollector(context.Background(), configmock.New(t), store, processor)

	processAutoscaler := func(eventType workloadmeta.EventType, autoscaler *workloadmeta.KubernetesAutoscaler) map[string][]string {
		processor.tagInfos = nil
		collector.processEvents(workloadmeta.EventBundle{
			Events: []workloadmeta.Event{{Type: eventType, Entity: autoscaler}},
			Ch:     make(chan struct{}),
		})
		return autoscaledWorkloadTagInfos(t, processor.tagInfos)
	}
	setAutoscaler := func(autoscaler *workloadmeta.KubernetesAutoscaler) map[string][]string {
		return processAutoscaler(workloadmeta.EventTypeSet, autoscaler)
	}
	unsetAutoscaler := func(autoscaler *workloadmeta.KubernetesAutoscaler) map[string][]string {
		return processAutoscaler(workloadmeta.EventTypeUnset, autoscaler)
	}

	// One autoscaler
	hpa := newTestAutoscaler(workloadmeta.AutoscalerKindHPA, "my-ns", "my-hpa", workloadmeta.AutoscalerTargetDeployment, "app-a")
	workloadTags := setAutoscaler(hpa)
	assert.Equal(t, map[string][]string{
		"deployment/my-ns/app-a": {"kube_autoscaler_kind:horizontalpodautoscaler"},
	}, workloadTags)

	// Two autoscalers on the same target
	vpa := newTestAutoscaler(workloadmeta.AutoscalerKindVPA, "my-ns", "my-vpa", workloadmeta.AutoscalerTargetDeployment, "app-a")
	workloadTags = setAutoscaler(vpa)
	assert.Equal(t, map[string][]string{
		"deployment/my-ns/app-a": {"kube_autoscaler_kind:horizontalpodautoscaler", "kube_autoscaler_kind:verticalpodautoscaler"},
	}, workloadTags)

	// Autoscalers in another namespace don't affect this one
	otherNsKEDA := newTestAutoscaler(workloadmeta.AutoscalerKindKEDA, "other-ns", "my-hpa", workloadmeta.AutoscalerTargetDeployment, "app-a")
	workloadTags = setAutoscaler(otherNsKEDA)
	assert.Equal(t, map[string][]string{
		"deployment/other-ns/app-a": {"kube_autoscaler_kind:keda"},
	}, workloadTags)

	// Target change: the old target keeps the other autoscaler, the new one is created
	hpa = newTestAutoscaler(workloadmeta.AutoscalerKindHPA, "my-ns", "my-hpa", workloadmeta.AutoscalerTargetStatefulSet, "app-b")
	workloadTags = setAutoscaler(hpa)
	assert.Equal(t, map[string][]string{
		"deployment/my-ns/app-a":  {"kube_autoscaler_kind:verticalpodautoscaler"},
		"statefulset/my-ns/app-b": {"kube_autoscaler_kind:horizontalpodautoscaler"},
	}, workloadTags)

	// The last autoscaler of a target is deleted: its tags are cleared
	workloadTags = unsetAutoscaler(vpa)
	assert.Equal(t, map[string][]string{"deployment/my-ns/app-a": {}}, workloadTags)

	workloadTags = unsetAutoscaler(hpa)
	assert.Equal(t, map[string][]string{"statefulset/my-ns/app-b": {}}, workloadTags)
}

func TestRetagAutoscalerDependentPods(t *testing.T) {
	const namespace = "my-ns"
	hpaA := newTestAutoscaler(workloadmeta.AutoscalerKindHPA, namespace, "my-hpa", workloadmeta.AutoscalerTargetDeployment, "app-a")
	// hpaB and kedaA have the same ID as hpaA, so setting them updates hpaA
	hpaB := newTestAutoscaler(workloadmeta.AutoscalerKindHPA, namespace, "my-hpa", workloadmeta.AutoscalerTargetDeployment, "app-b")
	kedaA := newTestAutoscaler(workloadmeta.AutoscalerKindKEDA, namespace, "my-hpa", workloadmeta.AutoscalerTargetDeployment, "app-a")
	vpaA := newTestAutoscaler(workloadmeta.AutoscalerKindVPA, namespace, "my-vpa", workloadmeta.AutoscalerTargetDeployment, "app-a")
	dpaD := newTestAutoscaler(workloadmeta.AutoscalerKindDPA, namespace, "my-dpa", workloadmeta.AutoscalerTargetDeployment, "app-d")

	pods := []*workloadmeta.KubernetesPod{
		newTestAutoscaledPod("pod-a1", namespace, "app-a"),
		newTestAutoscaledPod("pod-a2", namespace, "app-a"),
		newTestAutoscaledPod("pod-b", namespace, "app-b"),
		newTestAutoscaledPod("pod-c", namespace, "app-c"),
		newTestAutoscaledPod("pod-other-ns", "other-ns", "app-a"),
	}
	podD := newTestAutoscaledPod("pod-d", namespace, "app-d")
	podD.Annotations = map[string]string{datadogAutoscalingIDAnnotation: "my-dpa"}
	pods = append(pods, podD)

	tests := []struct {
		name        string
		autoscalers []*workloadmeta.KubernetesAutoscaler
		events      []workloadmeta.Event
		// expected has the kube_autoscaler_kind tags of the pods that are
		// re-tagged. Pods not in the map must not be re-tagged.
		expected map[string][]string
	}{
		{
			name:   "set",
			events: []workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: hpaA}},
			expected: map[string][]string{
				"pod-a1": {"kube_autoscaler_kind:horizontalpodautoscaler"},
				"pod-a2": {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
		},
		{
			name:        "unset",
			autoscalers: []*workloadmeta.KubernetesAutoscaler{hpaA},
			events:      []workloadmeta.Event{{Type: workloadmeta.EventTypeUnset, Entity: hpaA}},
			expected: map[string][]string{
				"pod-a1": {},
				"pod-a2": {},
			},
		},
		{
			name:        "target change",
			autoscalers: []*workloadmeta.KubernetesAutoscaler{hpaA},
			events:      []workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: hpaB}},
			expected: map[string][]string{
				"pod-a1": {},
				"pod-a2": {},
				"pod-b":  {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
		},
		{
			name:        "one of two autoscalers of a target is deleted",
			autoscalers: []*workloadmeta.KubernetesAutoscaler{hpaA, vpaA},
			events:      []workloadmeta.Event{{Type: workloadmeta.EventTypeUnset, Entity: vpaA}},
			expected: map[string][]string{
				"pod-a1": {"kube_autoscaler_kind:horizontalpodautoscaler"},
				"pod-a2": {"kube_autoscaler_kind:horizontalpodautoscaler"},
			},
		},
		{
			name:        "autoscaler kind change",
			autoscalers: []*workloadmeta.KubernetesAutoscaler{hpaA},
			events:      []workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: kedaA}},
			expected: map[string][]string{
				"pod-a1": {"kube_autoscaler_kind:keda"},
				"pod-a2": {"kube_autoscaler_kind:keda"},
			},
		},
		{
			name:        "unset of an unknown autoscaler re-tags nothing",
			autoscalers: []*workloadmeta.KubernetesAutoscaler{hpaA},
			events:      []workloadmeta.Event{{Type: workloadmeta.EventTypeUnset, Entity: vpaA}},
			expected:    map[string][]string{},
		},
		{
			name:   "dpa from the annotation and from the target ref",
			events: []workloadmeta.Event{{Type: workloadmeta.EventTypeSet, Entity: dpaD}},
			expected: map[string][]string{
				"pod-d": {"kube_autoscaler_kind:datadogpodautoscaler"},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store := fxutil.Test[workloadmetamock.Mock](
				t,
				fx.Options(
					fx.Provide(func() log.Component { return logmock.New(t) }),
					fx.Provide(func() config.Component { return config.NewMock(t) }),
					fx.Supply(context.Background()),
					workloadmetafxmock.MockModule(workloadmeta.NewParams()),
				),
			)
			for _, pod := range pods {
				store.Set(pod)
			}
			processor := &recordingProcessor{}
			collector := NewWorkloadMetaCollector(context.Background(), configmock.New(t), store, processor)

			for _, autoscaler := range test.autoscalers {
				collector.updateAutoscalerIndex(workloadmeta.EventTypeSet, autoscaler)
			}

			collector.processEvents(workloadmeta.EventBundle{Events: test.events, Ch: make(chan struct{})})

			assert.Equal(t, test.expected, podAutoscalerKindTags(processor.tagInfos))
		})
	}
}

func newTestAutoscaler(kind workloadmeta.AutoscalerKind, namespace, name string, targetKind workloadmeta.AutoscalerTargetKind, targetName string) *workloadmeta.KubernetesAutoscaler {
	return &workloadmeta.KubernetesAutoscaler{
		EntityID: workloadmeta.GenerateKubernetesAutoscalerEntityID(kind, namespace, name),
		EntityMeta: workloadmeta.EntityMeta{
			Name:      name,
			Namespace: namespace,
		},
		AutoscalerKind: kind,
		TargetKind:     targetKind,
		TargetName:     targetName,
	}
}

// autoscaledWorkloadTagInfos returns the tags of the autoscaled workload
// entities in a batch of tag infos, keyed by entity ID
func autoscaledWorkloadTagInfos(t *testing.T, tagInfos []*types.TagInfo) map[string][]string {
	t.Helper()

	workloadTags := make(map[string][]string)
	for _, tagInfo := range tagInfos {
		if tagInfo.EntityID.GetPrefix() != types.KubernetesAutoscaledWorkload {
			continue
		}
		assert.Equal(t, autoscaledWorkloadSource, tagInfo.Source)
		id := tagInfo.EntityID.GetID()
		assert.False(t, tagInfo.DeleteEntity)
		assert.True(t, tagInfo.IsComplete)
		assert.Empty(t, tagInfo.HighCardTags)
		assert.Empty(t, tagInfo.OrchestratorCardTags)
		lowCardTags := append([]string{}, tagInfo.LowCardTags...)
		sort.Strings(lowCardTags)
		workloadTags[id] = lowCardTags
	}
	return workloadTags
}

type recordingProcessor struct {
	tagInfos []*types.TagInfo
}

func (p *recordingProcessor) ProcessTagInfo(tagInfos []*types.TagInfo) {
	p.tagInfos = append(p.tagInfos, tagInfos...)
}

func newTestAutoscaledPod(id, namespace, deployment string) *workloadmeta.KubernetesPod {
	return &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   id,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      id,
			Namespace: namespace,
		},
		Owners: []workloadmeta.KubernetesPodOwner{{Kind: kubernetes.DeploymentKind, Name: deployment}},
	}
}

// podAutoscalerKindTags returns the kube_autoscaler_kind tags of the pod tag
// infos, keyed by pod ID.
func podAutoscalerKindTags(tagInfos []*types.TagInfo) map[string][]string {
	res := make(map[string][]string)
	for _, tagInfo := range tagInfos {
		if tagInfo.EntityID.GetPrefix() != types.KubernetesPodUID {
			continue
		}
		autoscalerTags := []string{}
		for _, tag := range tagInfo.LowCardTags {
			if strings.HasPrefix(tag, tags.KubeAutoscalerKind+":") {
				autoscalerTags = append(autoscalerTags, tag)
			}
		}
		sort.Strings(autoscalerTags)
		res[tagInfo.EntityID.GetID()] = autoscalerTags
	}
	return res
}

// The standalone-Pod integration creates a Workload owned by the Pod, even
// when the Pod itself belongs to a RayCluster. The job-uid label is streamed
// to node Agents, while the Pod may have neither workload-name reference.
func TestKueuePodUIDTagsPropagate(t *testing.T) {
	for _, workloadFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("workloadFirst=%t", workloadFirst), func(t *testing.T) {
			store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() config.Component { return config.NewMock(t) }),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))
			ch := make(chan []*types.TagInfo, 10)
			collector := NewWorkloadMetaCollector(context.Background(), configmock.New(t), store, &fakeProcessor{ch})
			pod := &workloadmeta.KubernetesPod{
				EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "pod-uid"},
				EntityMeta: workloadmeta.EntityMeta{Name: "ray-worker", Namespace: "team-a", Labels: map[string]string{
					kubernetes.KueueManagedLabelKey: "true",
				}},
				Containers: []workloadmeta.OrchestratorContainer{{ID: "container-id", Name: "worker"}},
			}
			store.Set(&workloadmeta.Container{EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "container-id"}})
			workload := &workloadmeta.KubernetesKueueWorkload{
				EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesKueueWorkload, ID: "team-a/pod-ray-worker-12345"},
				EntityMeta: workloadmeta.EntityMeta{Name: "pod-ray-worker-12345", Namespace: "team-a", UID: "workload-uid",
					Labels: map[string]string{kubernetes.KueueJobUIDLabelKey: pod.ID}},
				QueueName: "batch",
				PodSetAssignments: []workloadmeta.KueuePodSetAssignment{
					{Name: "main", Flavors: map[string]string{"nvidia.com/gpu": "a100"}},
				},
			}
			process := func(kind workloadmeta.EventType, entity workloadmeta.Entity) map[types.EntityID]*types.TagInfo {
				t.Helper()
				if kind == workloadmeta.EventTypeSet {
					store.Set(entity)
				} else {
					store.Unset(entity)
				}
				collector.processEvents(workloadmeta.EventBundle{Events: []workloadmeta.Event{{Type: kind, Entity: entity, IsComplete: true}}, Ch: make(chan struct{})})
				out := make(map[types.EntityID]*types.TagInfo)
				for len(ch) > 0 {
					for _, info := range <-ch {
						out[info.EntityID] = info
					}
				}
				return out
			}
			check := func(infos map[types.EntityID]*types.TagInfo, wantIdentity bool) {
				t.Helper()
				for _, id := range []types.EntityID{types.NewEntityID(types.KubernetesPodUID, pod.ID), types.NewEntityID(types.ContainerID, "container-id")} {
					require.Contains(t, infos, id)
					if wantIdentity {
						assert.Contains(t, infos[id].OrchestratorCardTags, "kueue_workload:"+workload.Name)
						assert.Contains(t, infos[id].OrchestratorCardTags, "kueue_workload_uid:workload-uid")
					} else {
						for _, tag := range infos[id].OrchestratorCardTags {
							assert.NotContains(t, tag, "kueue_workload")
						}
					}
				}
			}
			if workloadFirst {
				process(workloadmeta.EventTypeSet, workload)
				check(process(workloadmeta.EventTypeSet, pod), true)
			} else {
				check(process(workloadmeta.EventTypeSet, pod), false)
				check(process(workloadmeta.EventTypeSet, workload), true)
			}

			// Unresolved managed pods cannot inherit queue or flavor tags; queue-only
			// pods can inherit queue tags but never Workload flavor assignments.
			for id, labels := range map[string]map[string]string{
				"unresolved": {kubernetes.KueueManagedLabelKey: "true"},
				"queue-only": {kubernetes.KueueQueueNameLabelKey: "batch"},
			} {
				process(workloadmeta.EventTypeSet, &workloadmeta.KubernetesPod{
					EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: id},
					EntityMeta: workloadmeta.EntityMeta{Namespace: "team-a", Labels: labels},
				})
			}

			// A managed pod without name or queue labels still needs retagging
			// when its Workload's queue or ResourceFlavor arrives later.
			queue := &workloadmeta.KubernetesKueueQueue{
				EntityID:         workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesKueueQueue, ID: "localqueue/team-a/batch"},
				EntityMeta:       workloadmeta.EntityMeta{Name: "batch", Namespace: "team-a"},
				QueueType:        workloadmeta.KueueLocalQueue,
				ClusterQueueName: "cluster-batch",
			}
			queueInfos := process(workloadmeta.EventTypeSet, queue)
			check(queueInfos, true)
			assert.NotContains(t, queueInfos, types.NewEntityID(types.KubernetesPodUID, "unresolved"))
			assert.Contains(t, queueInfos, types.NewEntityID(types.KubernetesPodUID, "queue-only"))
			for _, info := range queueInfos {
				if info.EntityID.GetID() == pod.ID || info.EntityID.GetID() == "container-id" {
					assert.Contains(t, info.LowCardTags, "kueue_cluster_queue:cluster-batch")
				}
			}
			flavor := &workloadmeta.KubernetesKueueResourceFlavor{
				EntityID:           workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesKueueResourceFlavor, ID: "a100"},
				EntityMeta:         workloadmeta.EntityMeta{Name: "a100"},
				NodeAffinityLabels: map[string]string{"nvidia.com/gpu.family": "Ampere"},
			}
			flavorInfos := process(workloadmeta.EventTypeSet, flavor)
			check(flavorInfos, true)
			assert.NotContains(t, flavorInfos, types.NewEntityID(types.KubernetesPodUID, "unresolved"))
			assert.NotContains(t, flavorInfos, types.NewEntityID(types.KubernetesPodUID, "queue-only"))
			for _, info := range flavorInfos {
				if info.EntityID.GetID() == pod.ID || info.EntityID.GetID() == "container-id" {
					assert.Contains(t, info.LowCardTags, "gpu_architecture:ampere")
				}
			}

			// A duplicate claim is ambiguous; deleting it restores the mapping.
			duplicate := workload.DeepCopy().(*workloadmeta.KubernetesKueueWorkload)
			duplicate.ID, duplicate.Name = "team-a/duplicate", "duplicate"
			check(process(workloadmeta.EventTypeSet, duplicate), false)
			check(process(workloadmeta.EventTypeUnset, duplicate), true)

			// Repeated metadata updates preserve the same association.
			check(process(workloadmeta.EventTypeSet, workload), true)
			check(process(workloadmeta.EventTypeUnset, workload), false)
		})
	}
}

func TestProcessEventsIgnoresTopologies(t *testing.T) {
	cfg := configmock.New(t)
	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return cfg }),
		fx.Supply(t.Context()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	collector := NewWorkloadMetaCollector(t.Context(), cfg, store, nil)
	collectorCh := make(chan []*types.TagInfo, 2)
	collector.tagProcessor = &fakeProcessor{collectorCh}

	topology := &workloadmeta.KubernetesKueueTopology{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesKueueTopology, ID: "default"},
		Levels:   []string{"kubernetes.io/hostname"},
	}
	kaiTopology := &workloadmeta.KubernetesKAITopology{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesKAITopology, ID: "default"},
		Levels:   []string{"kubernetes.io/hostname"},
	}
	collector.processEvents(workloadmeta.EventBundle{
		Events: []workloadmeta.Event{
			{Type: workloadmeta.EventTypeSet, Entity: topology},
			{Type: workloadmeta.EventTypeUnset, Entity: topology},
			{Type: workloadmeta.EventTypeSet, Entity: kaiTopology},
			{Type: workloadmeta.EventTypeUnset, Entity: kaiTopology},
		},
		Ch: make(chan struct{}),
	})

	// Topologies have no tags, so nothing is sent to the tagger
	assert.Empty(t, collectorCh)
}
