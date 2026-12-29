// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package kubernetesapiserver

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	apiv1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakediscovery "k8s.io/client-go/discovery/fake"
	fakeclientset "k8s.io/client-go/kubernetes/fake"

	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/metrics/event"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

func TestGetDDAlertType(t *testing.T) {
	tests := []struct {
		name    string
		k8sType string
		want    event.AlertType
	}{
		{
			name:    "normal",
			k8sType: "Normal",
			want:    event.AlertTypeInfo,
		},
		{
			name:    "warning",
			k8sType: "Warning",
			want:    event.AlertTypeWarning,
		},
		{
			name:    "unknown",
			k8sType: "Unknown",
			want:    event.AlertTypeInfo,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getDDAlertType(tt.k8sType)
			assert.Equal(t, got, tt.want)
		})
	}
}

func Test_getInvolvedObjectTags(t *testing.T) {
	taggerInstance := taggerfxmock.SetupFakeTagger(t)
	taggerInstance.SetTags(types.NewEntityID(types.KubernetesPodUID, "nginx"), "workloadmeta-kubernetes_pod", nil, []string{"additional_pod_tag:nginx"}, nil, nil)
	taggerInstance.SetTags(types.NewEntityID(types.KubernetesDeployment, "workload-redis/my-deployment-1"), "workloadmeta-kubernetes_deployment", nil, []string{"deployment_tag:redis-1"}, nil, nil)
	taggerInstance.SetTags(types.NewEntityID(types.KubernetesDeployment, "default/my-deployment-2"), "workloadmeta-kubernetes_deployment", nil, []string{"deployment_tag:redis-2"}, nil, nil)
	taggerInstance.SetTags(types.NewEntityID(types.KubernetesMetadata, string(util.GenerateKubeMetadataEntityID("", "namespaces", "", "default"))), "workloadmeta-kubernetes_node", []string{"team:container-int"}, nil, nil, nil)
	taggerInstance.SetTags(types.NewEntityID(types.KubernetesMetadata, string(util.GenerateKubeMetadataEntityID("api-group", "resourcetypes", "default", "generic-resource"))), "workloadmeta-kubernetes_resource", []string{"generic_tag:generic-resource"}, nil, nil, nil)
	taggerInstance.SetTags(types.NewEntityID(types.KubernetesNode, "my-node-1"), "workloadmeta-kubernetes_node", []string{"node_tag:my-node-1"}, nil, nil, nil)
	taggerInstance.SetTags(types.NewEntityID(types.KubernetesMetadata, string(util.GenerateKubeMetadataEntityID("infra.example.com", "nodes", "", "my-node-1"))), "workloadmeta-kubernetes_resource", []string{"custom_node_tag:my-node-1"}, nil, nil, nil)

	client := fakeclientset.NewClientset()
	fakeDiscoveryClient := client.Discovery().(*fakediscovery.FakeDiscovery)
	fakeDiscoveryClient.Resources = []*apiv1.APIResourceList{
		{
			GroupVersion: "api-group/v1",
			APIResources: []apiv1.APIResource{
				{Kind: "ResourceType", Name: "resourcetypes"},
			},
		},
		{
			GroupVersion: "infra.example.com/v1",
			APIResources: []apiv1.APIResource{
				{Kind: "Node", Name: "nodes"},
			},
		},
	}

	err := apiserver.InitializeGlobalResourceTypeCache(fakeDiscoveryClient)
	assert.NoError(t, err)

	tests := []struct {
		name           string
		involvedObject v1.ObjectReference
		tags           []string
		// dedicatedEntity is set for objects whose tagger entity doesn't need API discovery.
		dedicatedEntity bool
	}{
		{
			name:            "get pod basic tags",
			dedicatedEntity: true,
			involvedObject: v1.ObjectReference{
				UID:       "nginx",
				Kind:      "Pod",
				Name:      "my-pod",
				Namespace: "my-namespace",
			},
			tags: []string{
				"kube_kind:Pod",
				"kube_name:my-pod",
				"kubernetes_kind:Pod",
				"name:my-pod",
				"kube_namespace:my-namespace",
				"namespace:my-namespace",
				"pod_name:my-pod",
				"additional_pod_tag:nginx",
			},
		},
		{
			name:            "get pod namespace tags",
			dedicatedEntity: true,
			involvedObject: v1.ObjectReference{
				UID:       "nginx",
				Kind:      "Pod",
				Name:      "my-pod",
				Namespace: "default",
			},
			tags: []string{
				"kube_kind:Pod",
				"kube_name:my-pod",
				"kubernetes_kind:Pod",
				"name:my-pod",
				"kube_namespace:default",
				"namespace:default",
				"team:container-int", // this tag is coming from the namespace
				"pod_name:my-pod",
				"additional_pod_tag:nginx",
			},
		},
		{
			name:            "get deployment basic tags",
			dedicatedEntity: true,
			involvedObject: v1.ObjectReference{
				Kind:      "Deployment",
				Name:      "my-deployment-1",
				Namespace: "workload-redis",
			},
			tags: []string{
				"kube_kind:Deployment",
				"kube_name:my-deployment-1",
				"kubernetes_kind:Deployment",
				"name:my-deployment-1",
				"kube_namespace:workload-redis",
				"namespace:workload-redis",
				"kube_deployment:my-deployment-1",
				"deployment_tag:redis-1",
			},
		},
		{
			name:            "get deployment namespace tags",
			dedicatedEntity: true,
			involvedObject: v1.ObjectReference{
				Kind:      "Deployment",
				Name:      "my-deployment-2",
				Namespace: "default",
			},
			tags: []string{
				"kube_kind:Deployment",
				"kube_name:my-deployment-2",
				"kubernetes_kind:Deployment",
				"name:my-deployment-2",
				"kube_namespace:default",
				"namespace:default",
				"kube_deployment:my-deployment-2",
				"team:container-int", // this tag is coming from the namespace
				"deployment_tag:redis-2",
			},
		},
		{
			name:            "get node basic tags",
			dedicatedEntity: true,
			involvedObject: v1.ObjectReference{
				Kind: "Node",
				Name: "my-node-1",
			},
			tags: []string{
				"kube_kind:Node",
				"kube_name:my-node-1",
				"kubernetes_kind:Node",
				"name:my-node-1",
				"node_tag:my-node-1",
			},
		},
		{
			name:            "get legacy extensions deployment tags",
			dedicatedEntity: true,
			involvedObject: v1.ObjectReference{
				Kind:       "Deployment",
				Name:       "my-deployment-2",
				Namespace:  "default",
				APIVersion: "extensions/v1beta1",
			},
			tags: []string{
				"kube_kind:Deployment",
				"kube_name:my-deployment-2",
				"kubernetes_kind:Deployment",
				"name:my-deployment-2",
				"kube_namespace:default",
				"namespace:default",
				"team:container-int", // this tag is coming from the namespace
				"kube_deployment:my-deployment-2",
				"deployment_tag:redis-2",
			},
		},
		{
			name: "get tags for a custom resource with the kind of a node",
			involvedObject: v1.ObjectReference{
				Kind:       "Node",
				Name:       "my-node-1",
				APIVersion: "infra.example.com/v1",
			},
			tags: []string{
				"kube_kind:Node",
				"kube_name:my-node-1",
				"kubernetes_kind:Node",
				"name:my-node-1",
				"custom_node_tag:my-node-1",
			},
		},
		{
			name: "get tags for any metadata resource",
			involvedObject: v1.ObjectReference{
				Kind:       "ResourceType",
				Name:       "generic-resource",
				Namespace:  "default",
				APIVersion: "api-group/v1",
			},
			tags: []string{
				"kube_kind:ResourceType",
				"kube_name:generic-resource",
				"kubernetes_kind:ResourceType",
				"name:generic-resource",
				"kube_namespace:default",
				"namespace:default",
				"team:container-int", // this tag is coming from the namespace
				"generic_tag:generic-resource",
			},
		},
		{
			name: "get tags for a cronjob-owned job",
			involvedObject: v1.ObjectReference{
				Kind:      "Job",
				Name:      "my-cronjob-1234567",
				Namespace: "default",
			},
			tags: []string{
				"kube_kind:Job",
				"kube_name:my-cronjob-1234567",
				"kubernetes_kind:Job",
				"name:my-cronjob-1234567",
				"kube_namespace:default",
				"namespace:default",
				"team:container-int", // this tag is coming from the namespace
				"kube_job:my-cronjob-1234567",
				"kube_cronjob:my-cronjob",
			},
		},
		{
			name: "get tags for a standalone job",
			involvedObject: v1.ObjectReference{
				Kind:      "Job",
				Name:      "my-standalone-job",
				Namespace: "default",
			},
			tags: []string{
				"kube_kind:Job",
				"kube_name:my-standalone-job",
				"kubernetes_kind:Job",
				"name:my-standalone-job",
				"kube_namespace:default",
				"namespace:default",
				"team:container-int", // this tag is coming from the namespace
				"kube_job:my-standalone-job",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeDiscoveryClient.ClearActions()
			assert.ElementsMatch(t, getInvolvedObjectTags(tt.involvedObject, taggerInstance), tt.tags)
			if tt.dedicatedEntity {
				assert.Empty(t, fakeDiscoveryClient.Actions(), "a dedicated tagger entity must not refresh API discovery")
			}
		})
	}
}

func Test_getEventHostInfoImpl(t *testing.T) {
	providerIDFunc := func(clusterName string) string { return "foo-" + clusterName }

	type args struct {
		clusterName string
		ev          *v1.Event
	}
	tests := []struct {
		name string
		args args
		want eventHostInfo
	}{
		{
			// the Kubelet source is providing the Host in the source section
			name: "node event from kubelet",
			args: args{
				clusterName: "my-cluster",
				ev: &v1.Event{
					InvolvedObject: v1.ObjectReference{
						Name: "my-node-1",
						Kind: nodeKind,
					},
					Source: v1.EventSource{
						Component: "kubelet",
						Host:      "my-node-1",
					},
				},
			},
			want: eventHostInfo{
				hostname: "my-node-1-my-cluster",
				nodename: "my-node-1",
			},
		},
		{
			// other controller like `draino`, `cluster-autoscaler` doesn't set the host name in source.
			name: "node event from kubelet",
			args: args{
				clusterName: "my-cluster",
				ev: &v1.Event{
					InvolvedObject: v1.ObjectReference{
						Name: "my-node-1",
						Kind: nodeKind,
					},
					Source: v1.EventSource{
						Component: "draino",
					},
				},
			},
			want: eventHostInfo{
				hostname: "my-node-1-my-cluster",
				nodename: "my-node-1",
			},
		},
		{
			// the Kubelet source is providing the Host in the source section
			name: "Pod event from kubelet",
			args: args{
				clusterName: "my-cluster",
				ev: &v1.Event{
					InvolvedObject: v1.ObjectReference{
						Name:      "my-pod-cdasd-adffd",
						Namespace: "foo",
						Kind:      podKind,
					},
					Source: v1.EventSource{
						Component: "kubelet",
						Host:      "my-node-1",
					},
				},
			},
			want: eventHostInfo{
				hostname: "my-node-1-my-cluster",
				nodename: "my-node-1",
			},
		},
		{
			// other controller like draino don't set the host in the source section
			// for now the Nodename will be empty, but with workload meta in the cluster-agent
			// we should be able to retrieve the Node name.
			name: "Pod event from draino",
			args: args{
				clusterName: "my-cluster",
				ev: &v1.Event{
					InvolvedObject: v1.ObjectReference{
						Name:      "my-pod-cdasd-adffd",
						Namespace: "foo",
						Kind:      podKind,
					},
					Source: v1.EventSource{
						Component: "draino",
					},
				},
			},
			want: eventHostInfo{
				hostname: "",
				nodename: "",
			},
		},
		{
			// the scheduler is not a node, so its events carry no Source.Host;
			// the node is taken from the message instead of a Pod GET.
			name: "Pod Scheduled event from the scheduler",
			args: args{
				clusterName: "my-cluster",
				ev: &v1.Event{
					InvolvedObject: v1.ObjectReference{
						Name:      "my-pod-cdasd-adffd",
						Namespace: "foo",
						Kind:      podKind,
					},
					Reason:  "Scheduled",
					Message: "Successfully assigned foo/my-pod-cdasd-adffd to my-node-1",
					Source: v1.EventSource{
						Component: "default-scheduler",
					},
				},
			},
			want: eventHostInfo{
				hostname: "my-node-1-my-cluster",
				nodename: "my-node-1",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getEventHostInfoImpl(providerIDFunc, tt.args.clusterName, tt.args.ev); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("getEventHostInfo() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_nodeFromScheduledMessage(t *testing.T) {
	tests := []struct {
		name string
		ev   *v1.Event
		want string
	}{
		{
			name: "scheduler wording",
			ev:   &v1.Event{Reason: "Scheduled", Message: "Successfully assigned foo/my-pod to my-node-1"},
			want: "my-node-1",
		},
		{
			name: "trailing newline",
			ev:   &v1.Event{Reason: "Scheduled", Message: "Successfully assigned foo/my-pod to my-node-1\n"},
			want: "my-node-1",
		},
		{
			name: "other reason with a look-alike message",
			ev:   &v1.Event{Reason: "FailedScheduling", Message: "Successfully assigned foo/my-pod to my-node-1"},
			want: "",
		},
		{
			name: "unexpected wording",
			ev:   &v1.Event{Reason: "Scheduled", Message: "Pod foo/my-pod placed on my-node-1"},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, nodeFromScheduledMessage(tt.ev))
		})
	}
}

func Test_getEventSource(t *testing.T) {
	tests := []struct {
		name                                  string
		controllerName                        string
		sourceComponent                       string
		kubernetesEventSourceDetectionEnabled bool
		want                                  string
	}{
		{
			name:                                  "kubernetes event source detection maps controller name",
			kubernetesEventSourceDetectionEnabled: true,
			controllerName:                        "datadog-operator-manager",
			sourceComponent:                       "",
			want:                                  "datadog operator",
		},
		{
			name:                                  "kubernetes event source detection source component name",
			kubernetesEventSourceDetectionEnabled: true,
			controllerName:                        "",
			sourceComponent:                       "datadog-operator-manager",
			want:                                  "datadog operator",
		},
		{
			name:                                  "kubernetes event source detection uses default value if controller name not found",
			kubernetesEventSourceDetectionEnabled: true,
			controllerName:                        "abcd-test-controller",
			sourceComponent:                       "abcd-test-source",
			want:                                  "kubernetes",
		},
		{
			name:                                  "kubernetes event source detection uses default value if source detection disabled",
			kubernetesEventSourceDetectionEnabled: false,
			controllerName:                        "datadog-operator-manager",
			sourceComponent:                       "datadog-operator-manager",
			want:                                  "kubernetes",
		},
	}
	for _, tt := range tests {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest("kubernetes_events_source_detection.enabled", tt.kubernetesEventSourceDetectionEnabled)
		t.Run(tt.name, func(t *testing.T) {
			if got := getEventSource(tt.controllerName, tt.sourceComponent); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("getEventSource() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_shouldCollect(t *testing.T) {
	tests := []struct {
		name           string
		ev             *v1.Event
		collectedTypes []collectedEventType
		shouldCollect  bool
	}{
		{
			name: "kubernetes event collection matches based on kind",
			ev: &v1.Event{
				InvolvedObject: v1.ObjectReference{
					Name: "my-pod-1",
					Kind: podKind,
				},
				Source: v1.EventSource{
					Component: "kubelet",
					Host:      "my-node-1",
				},
			},
			collectedTypes: []collectedEventType{
				{
					Kind: "Pod",
				},
			},
			shouldCollect: true,
		},
		{
			name: "kubernetes event collection matches based on source",
			ev: &v1.Event{
				InvolvedObject: v1.ObjectReference{
					Name: "my-pod-1",
					Kind: podKind,
				},
				Source: v1.EventSource{
					Component: "kubelet",
					Host:      "my-node-1",
				},
			},
			collectedTypes: []collectedEventType{
				{
					Source: "kubelet",
				},
			},
			shouldCollect: true,
		},
		{
			name: "kubernetes event collection matches based on reason",
			ev: &v1.Event{
				InvolvedObject: v1.ObjectReference{
					Name: "my-pod-1",
					Kind: podKind,
				},
				Source: v1.EventSource{
					Component: "kubelet",
					Host:      "my-node-1",
				},
				Reason: "CrashLoopBackOff",
			},
			collectedTypes: []collectedEventType{
				{
					Reasons: []string{"CrashLoopBackOff"},
				},
			},
			shouldCollect: true,
		},
		{
			name: "kubernetes event collection matches by kind and reason",
			ev: &v1.Event{
				InvolvedObject: v1.ObjectReference{
					Name: "my-pod-1",
					Kind: podKind,
				},
				Source: v1.EventSource{
					Component: "kubelet",
					Host:      "my-node-1",
				},
				Reason: "CrashLoopBackOff",
			},
			collectedTypes: []collectedEventType{
				{
					Kind:    "Pod",
					Reasons: []string{"Failed", "BackOff", "Unhealthy", "FailedScheduling", "FailedMount", "FailedAttachVolume"},
				},
				{
					Kind:    "Node",
					Reasons: []string{"TerminatingEvictedPod", "NodeNotReady", "Rebooted", "HostPortConflict"},
				},
				{
					Kind:    "CronJob",
					Reasons: []string{"SawCompletedJob"},
				},
				{
					Reasons: []string{"CrashLoopBackOff"},
				},
			},
			shouldCollect: true,
		},
		{
			name: "kubernetes event collection matches by source and reason",
			ev: &v1.Event{
				InvolvedObject: v1.ObjectReference{
					Name: "my-pod-1",
					Kind: podKind,
				},
				Source: v1.EventSource{
					Component: "kubelet",
					Host:      "my-node-1",
				},
				Reason: "CrashLoopBackOff",
			},
			collectedTypes: []collectedEventType{
				{
					Source:  "kubelet",
					Reasons: []string{"CrashLoopBackOff"},
				},
			},
			shouldCollect: true,
		},
		{
			name: "kubernetes event collection matches none",
			ev: &v1.Event{
				InvolvedObject: v1.ObjectReference{
					Name: "my-pod-1",
					Kind: podKind,
				},
				Source: v1.EventSource{
					Component: "kubelet",
				},
				Reason: "something",
			},
			collectedTypes: []collectedEventType{
				{
					Source:  "kubelet",
					Reasons: []string{"CrashLoopBackOff"},
				},
			},
			shouldCollect: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.shouldCollect, shouldCollect(tt.ev, tt.collectedTypes))
		})
	}
}

func Test_shouldCollectByDefault_watermarkPodAutoscaler(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("kubernetes_events_source_detection.enabled", true)

	tests := []struct {
		name   string
		kind   string
		reason string
		want   bool
	}{
		{name: "warning reason on a WPA is collected", kind: "WatermarkPodAutoscaler", reason: "FailedScale", want: true},
		{name: "rescale on a WPA is collected", kind: "WatermarkPodAutoscaler", reason: "Scaling", want: true},
		{name: "periodic NotScaling on a WPA is dropped", kind: "WatermarkPodAutoscaler", reason: "NotScaling", want: false},
		{name: "WPA reason on another kind is dropped", kind: "Deployment", reason: "FailedScale", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ev := &v1.Event{
				InvolvedObject:      v1.ObjectReference{Name: "web", Kind: tt.kind},
				ReportingController: "wpa_controller",
				Reason:              tt.reason,
			}
			if got := shouldCollectByDefault(ev); got != tt.want {
				t.Errorf("shouldCollectByDefault() = %v, want %v", got, tt.want)
			}
		})
	}
}
