// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package externalmetrics

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	autoscaler "k8s.io/api/autoscaling/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamic_informer "k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/dynamic/fake"
	kube_informer "k8s.io/client-go/informers"
	kube_fake "k8s.io/client-go/kubernetes/fake"

	"github.com/DataDog/watermarkpodautoscaler/apis/datadoghq/v1alpha1"

	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/externalmetrics/model"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/autoscalers"
)

const (
	autoscalingGroup = "autoscaling"
	hpaResource      = "horizontalpodautoscalers"
)

func init() {
	autoscaler.AddToScheme(scheme)
	v1alpha1.AddToScheme(scheme)
}

// Test fixture
type autoscalerFixture struct {
	t *testing.T

	// Objects to put in the store.
	hpaLister []*autoscaler.HorizontalPodAutoscaler
	wpaLister []*unstructured.Unstructured
	// autoscaling/v2beta1 or autoscaling/v2beta2 HPAs, served instead of
	// autoscaling/v2 ones when set.
	legacyHPALister []*unstructured.Unstructured
	// Objects from here preloaded into fake clients.
	kubeObjects    []runtime.Object
	dynamicObjects []runtime.Object
	// Local store.
	store DatadogMetricsInternalStore
}

func newAutoscalerFixture(t *testing.T) *autoscalerFixture {
	return &autoscalerFixture{
		t:              t,
		kubeObjects:    []runtime.Object{},
		dynamicObjects: []runtime.Object{},
		store:          NewDatadogMetricsInternalStore(),
	}
}

func (f *autoscalerFixture) newAutoscalerWatcher(selector labels.Selector) (*AutoscalerWatcher, kube_informer.SharedInformerFactory, dynamic_informer.DynamicSharedInformerFactory) {
	for _, hpa := range f.hpaLister {
		f.kubeObjects = append(f.kubeObjects, hpa)
	}
	hpaVersion := "v2"
	if len(f.legacyHPALister) > 0 {
		hpaVersion = f.legacyHPALister[0].GroupVersionKind().Version
	}
	kubeClient := kube_fake.NewSimpleClientset(f.kubeObjects...)
	kubeClient.Resources = []*metav1.APIResourceList{
		{
			GroupVersion: fmt.Sprintf("%s/%s", autoscalingGroup, hpaVersion),
			APIResources: []metav1.APIResource{
				{
					Name:    hpaResource,
					Group:   autoscalingGroup,
					Version: hpaVersion,
				},
			},
		},
	}
	kubeInformer := kube_informer.NewSharedInformerFactory(kubeClient, noResyncPeriodFunc())

	hpaGVR, err := autoscalers.DiscoverHPAGroupVersionResource(kubeClient)
	if err != nil {
		return nil, nil, nil
	}

	for _, wpa := range f.wpaLister {
		f.dynamicObjects = append(f.dynamicObjects, wpa)
	}
	for _, hpa := range f.legacyHPALister {
		f.dynamicObjects = append(f.dynamicObjects, hpa)
	}
	dynamicClient := fake.NewSimpleDynamicClient(scheme, f.dynamicObjects...)
	dynamicInformer := dynamic_informer.NewDynamicSharedInformerFactory(dynamicClient, noResyncPeriodFunc())

	autoscalerWatcher, err := NewAutoscalerWatcher(0, true, 1, selector, hpaGVR, kubeInformer, dynamicInformer, dynamicInformer, getIsLeaderFunction(true), &f.store)
	if err != nil {
		return nil, nil, nil
	}
	autoscalerWatcher.autoscalerListerSynced = alwaysReady
	autoscalerWatcher.wpaListerSynced = alwaysReady

	for _, hpa := range f.hpaLister {
		kubeInformer.Autoscaling().V2().HorizontalPodAutoscalers().Informer().GetIndexer().Add(hpa)
	}

	for _, hpa := range f.legacyHPALister {
		dynamicInformer.ForResource(hpaGVR).Informer().GetIndexer().Add(hpa)
	}

	for _, wpa := range f.wpaLister {
		dynamicInformer.ForResource(gvr).Informer().GetIndexer().Add(wpa)
	}

	return autoscalerWatcher, kubeInformer, dynamicInformer
}

func (f *autoscalerFixture) runWatcherUpdate() {
	autoscalerWatcher, kubeInformer, wpaInformer := f.newAutoscalerWatcher(nil)
	stopCh := make(chan struct{})
	defer close(stopCh)
	kubeInformer.Start(stopCh)
	wpaInformer.Start(stopCh)

	autoscalerWatcher.processAutoscalers()
}

func newFakeHorizontalPodAutoscaler(ns, name string, metrics []autoscaler.MetricSpec) *autoscaler.HorizontalPodAutoscaler {
	return newFakeHorizontalPodAutoscalerWithLabels(ns, name, nil, metrics)
}

func newFakeHorizontalPodAutoscalerWithLabels(ns, name string, hpaLabels map[string]string, metrics []autoscaler.MetricSpec) *autoscaler.HorizontalPodAutoscaler {
	return &autoscaler.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
			Labels:    hpaLabels,
		},
		Spec: autoscaler.HorizontalPodAutoscalerSpec{
			Metrics: metrics,
		},
	}
}

func newFakeWatermarkPodAutoscaler(ns, name string, metrics []interface{}) *unstructured.Unstructured {
	return newFakeWatermarkPodAutoscalerWithLabels(ns, name, nil, metrics)
}

func newFakeWatermarkPodAutoscalerWithLabels(ns, name string, wpaLabels map[string]string, metrics []interface{}) *unstructured.Unstructured {
	labelsMap := map[string]interface{}{}
	for k, v := range wpaLabels {
		labelsMap[k] = v
	}
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "datadoghq.com/v1alpha1",
			"kind":       "WatermarkPodAutoscaler",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": ns,
				"labels":    labelsMap,
			},
			"spec": map[string]interface{}{
				"metrics": metrics,
			},
		},
	}
}

func TestUpdateAutoscalerReferences(t *testing.T) {
	f := newAutoscalerFixture(t)
	updateTime := time.Now()

	f.hpaLister = []*autoscaler.HorizontalPodAutoscaler{
		newFakeHorizontalPodAutoscaler("ns0", "hpa0", []autoscaler.MetricSpec{
			{
				Type: autoscaler.ExternalMetricSourceType,
				External: &autoscaler.ExternalMetricSource{
					Metric: autoscaler.MetricIdentifier{
						Name: "datadogmetric@dd-metric-0",
					},
				},
			},
		}),
		newFakeHorizontalPodAutoscaler("ns1", "hpa1", []autoscaler.MetricSpec{
			{
				Type: autoscaler.ResourceMetricSourceType,
			},
		}),
	}

	f.wpaLister = []*unstructured.Unstructured{
		newFakeWatermarkPodAutoscaler("ns0", "wpa0", []interface{}{
			map[string]interface{}{
				"external": map[string]interface{}{
					"metricName": "datadogmetric@dd-metric-1",
				},
				"type": "External",
			},
		}),
	}

	ddm := model.DatadogMetricInternal{
		ID:         "ns0/dd-metric-0",
		Active:     false,
		Valid:      true,
		Value:      10.0,
		UpdateTime: updateTime,
		Error:      nil,
	}
	ddm.SetQueries("metric query0")
	f.store.Set("ns0/dd-metric-0", ddm, "utest")

	ddm = model.DatadogMetricInternal{
		ID:         "ns0/dd-metric-1",
		Active:     true,
		Valid:      true,
		Value:      11.0,
		UpdateTime: updateTime,
		Error:      nil,
	}
	ddm.SetQueries("metric query1")
	f.store.Set("ns0/dd-metric-1", ddm, "utest")

	ddm = model.DatadogMetricInternal{
		ID:                   "default/dd-metric-2",
		Active:               true,
		Valid:                true,
		Value:                12.0,
		UpdateTime:           updateTime,
		AutoscalerReferences: "hpa:ns1/hpa1",
		Error:                nil,
	}
	ddm.SetQueries("metric query2")
	f.store.Set("default/dd-metric-2", ddm, "utest")

	f.runWatcherUpdate()

	// Check internal store content
	assert.Equal(t, 3, f.store.Count())
	ddm = model.DatadogMetricInternal{
		ID:                   "ns0/dd-metric-0",
		Active:               true,
		Valid:                true,
		Value:                10.0,
		UpdateTime:           updateTime,
		Error:                nil,
		AutoscalerReferences: "hpa:ns0/hpa0",
	}
	ddm.SetQueries("metric query0")
	compareDatadogMetricInternal(t, &ddm, f.store.Get("ns0/dd-metric-0"))

	ddm = model.DatadogMetricInternal{
		ID:                   "ns0/dd-metric-1",
		Active:               true,
		Valid:                true,
		Value:                11.0,
		UpdateTime:           updateTime,
		Error:                nil,
		AutoscalerReferences: "wpa:ns0/wpa0",
	}
	ddm.SetQueries("metric query1")
	compareDatadogMetricInternal(t, &ddm, f.store.Get("ns0/dd-metric-1"))

	ddm = model.DatadogMetricInternal{
		ID:                   "default/dd-metric-2",
		Active:               false,
		Valid:                false,
		Value:                12.0,
		UpdateTime:           updateTime,
		Error:                nil,
		AutoscalerReferences: "",
	}
	ddm.SetQueries("metric query2")
	compareDatadogMetricInternal(t, &ddm, f.store.Get("default/dd-metric-2"))
}

// The namespace part of a `datadogmetric@<namespace>:<name>` reference is ignored, the DatadogMetric
// is always resolved in the namespace of the autoscaler, so a reference to another namespace never
// activates the DatadogMetric it points to.
func TestAutoscalerWatcherIgnoresDatadogMetricReferenceNamespace(t *testing.T) {
	f := newAutoscalerFixture(t)
	updateTime := time.Now()

	f.hpaLister = []*autoscaler.HorizontalPodAutoscaler{
		newFakeHorizontalPodAutoscaler("tenant-a", "hpa0", []autoscaler.MetricSpec{
			{
				Type: autoscaler.ExternalMetricSourceType,
				External: &autoscaler.ExternalMetricSource{
					Metric: autoscaler.MetricIdentifier{
						Name: "datadogmetric@shared:dd-metric-0",
					},
				},
			},
		}),
	}

	f.wpaLister = []*unstructured.Unstructured{
		newFakeWatermarkPodAutoscaler("tenant-b", "wpa0", []interface{}{
			map[string]interface{}{
				"external": map[string]interface{}{
					"metricName": "datadogmetric@shared:dd-metric-0",
				},
				"type": "External",
			},
		}),
	}

	ddm := model.DatadogMetricInternal{
		ID:         "shared/dd-metric-0",
		Active:     false,
		Valid:      true,
		Value:      10.0,
		UpdateTime: updateTime,
		Error:      nil,
	}
	ddm.SetQueries("metric query0")
	f.store.Set("shared/dd-metric-0", ddm, "utest")

	f.runWatcherUpdate()

	assert.Equal(t, 1, f.store.Count())
	ddm = model.DatadogMetricInternal{
		ID:                   "shared/dd-metric-0",
		Active:               false,
		Valid:                true,
		Value:                10.0,
		UpdateTime:           updateTime,
		Error:                nil,
		AutoscalerReferences: "",
	}
	ddm.SetQueries("metric query0")
	compareDatadogMetricInternal(t, &ddm, f.store.Get("shared/dd-metric-0"))
}

func TestCreateAutogenDatadogMetrics(t *testing.T) {
	f := newAutoscalerFixture(t)
	updateTime := time.Now()

	f.hpaLister = []*autoscaler.HorizontalPodAutoscaler{
		newFakeHorizontalPodAutoscaler("ns0", "hpa0", []autoscaler.MetricSpec{
			{
				Type: autoscaler.ExternalMetricSourceType,
				External: &autoscaler.ExternalMetricSource{
					Metric: autoscaler.MetricIdentifier{
						Name: "docker.cpu.usage",
						Selector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"foo": "bar",
							},
						},
					},
				},
			},
		}),
		newFakeHorizontalPodAutoscaler("ns0", "hpa1", []autoscaler.MetricSpec{
			{
				Type: autoscaler.ExternalMetricSourceType,
				External: &autoscaler.ExternalMetricSource{
					Metric: autoscaler.MetricIdentifier{
						Name: "datadogmetric@ns0:donotexist",
					},
				},
			},
		}),
	}

	f.wpaLister = []*unstructured.Unstructured{
		newFakeWatermarkPodAutoscaler("ns0", "wpa0", []interface{}{
			map[string]interface{}{
				"external": map[string]interface{}{
					"metricName": "docker.cpu.usage",
					"metricSelector": map[string]interface{}{
						"matchLabels": map[string]interface{}{
							"bar": "foo",
						},
					},
				},
				"type": "External",
			},
		}),
	}

	ddm := model.DatadogMetricInternal{
		ID:         "default/dd-metric-0",
		Active:     true,
		Valid:      true,
		Value:      10.0,
		UpdateTime: updateTime,
		Error:      nil,
	}
	ddm.SetQuery("metric query0")
	f.store.Set("default/dd-metric-0", ddm, "utest")

	f.runWatcherUpdate()

	// Check internal store content
	assert.Equal(t, 3, f.store.Count())
	ddm = model.DatadogMetricInternal{
		ID:         "default/dd-metric-0",
		Active:     false,
		Valid:      false,
		Value:      10.0,
		UpdateTime: updateTime,
		Error:      nil,
	}
	ddm.SetQuery("metric query0")
	compareDatadogMetricInternal(t, &ddm, f.store.Get("default/dd-metric-0"))

	ddm = model.DatadogMetricInternal{
		ID:                   "ns0/dcaautogen-f311ac1e6b29e3723d1445645c43afd4340d22",
		Active:               true,
		Valid:                false,
		Autogen:              true,
		ExternalMetricName:   "docker.cpu.usage",
		Value:                0.0,
		UpdateTime:           updateTime,
		Error:                nil,
		AutoscalerReferences: "hpa:ns0/hpa0",
	}
	ddm.SetQuery("avg:docker.cpu.usage{foo:bar}.rollup(30)")
	compareDatadogMetricInternal(t, &ddm, f.store.Get("ns0/dcaautogen-f311ac1e6b29e3723d1445645c43afd4340d22"))

	ddm = model.DatadogMetricInternal{
		ID:                   "ns0/dcaautogen-b6ea72b610c00aba6791b5eca1912e68dc7412",
		Active:               true,
		Valid:                false,
		Autogen:              true,
		ExternalMetricName:   "docker.cpu.usage",
		Value:                0.0,
		UpdateTime:           updateTime,
		Error:                nil,
		AutoscalerReferences: "wpa:ns0/wpa0",
	}
	ddm.SetQuery("avg:docker.cpu.usage{bar:foo}.rollup(30)")
	compareDatadogMetricInternal(t, &ddm, f.store.Get("ns0/dcaautogen-b6ea72b610c00aba6791b5eca1912e68dc7412"))
}

func TestCreateAutogenDatadogMetricsInAutoscalerNamespace(t *testing.T) {
	f := newAutoscalerFixture(t)
	updateTime := time.Now()

	f.hpaLister = []*autoscaler.HorizontalPodAutoscaler{
		newFakeHorizontalPodAutoscaler("ns-a", "hpa0", []autoscaler.MetricSpec{
			{
				Type: autoscaler.ExternalMetricSourceType,
				External: &autoscaler.ExternalMetricSource{
					Metric: autoscaler.MetricIdentifier{
						Name:     "docker.cpu.usage",
						Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"foo": "bar"}},
					},
				},
			},
		}),
	}

	f.wpaLister = []*unstructured.Unstructured{
		newFakeWatermarkPodAutoscaler("ns-b", "wpa0", []interface{}{
			map[string]interface{}{
				"external": map[string]interface{}{
					"metricName": "docker.cpu.usage",
					"metricSelector": map[string]interface{}{
						"matchLabels": map[string]interface{}{
							"foo": "bar",
						},
					},
				},
				"type": "External",
			},
		}),
	}

	f.runWatcherUpdate()

	// Same query from two namespaces: one DatadogMetric per autoscaler namespace, none elsewhere.
	assert.Equal(t, 2, f.store.Count())
	assert.Nil(t, f.store.Get("default/dcaautogen-f311ac1e6b29e3723d1445645c43afd4340d22"))

	for ns, ref := range map[string]string{"ns-a": "hpa:ns-a/hpa0", "ns-b": "wpa:ns-b/wpa0"} {
		id := ns + "/dcaautogen-f311ac1e6b29e3723d1445645c43afd4340d22"
		ddm := model.DatadogMetricInternal{
			ID:                   id,
			Active:               true,
			Valid:                false,
			Autogen:              true,
			ExternalMetricName:   "docker.cpu.usage",
			UpdateTime:           updateTime,
			AutoscalerReferences: ref,
		}
		ddm.SetQuery("avg:docker.cpu.usage{foo:bar}.rollup(30)")
		stored := f.store.Get(id)
		require.NotNil(t, stored, id)
		compareDatadogMetricInternal(t, &ddm, stored)
	}
}

func TestDisableDatadogMetricAutogen(t *testing.T) {
	f := newAutoscalerFixture(t)

	f.hpaLister = []*autoscaler.HorizontalPodAutoscaler{
		newFakeHorizontalPodAutoscaler("ns0", "hpa0", []autoscaler.MetricSpec{
			{
				Type: autoscaler.ExternalMetricSourceType,
				External: &autoscaler.ExternalMetricSource{
					Metric: autoscaler.MetricIdentifier{
						Name: "docker.cpu.usage",
						Selector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"foo": "bar",
							},
						},
					},
				},
			},
		}),
	}

	f.wpaLister = []*unstructured.Unstructured{
		newFakeWatermarkPodAutoscaler("ns0", "wpa0", []interface{}{
			map[string]interface{}{
				"external": map[string]interface{}{
					"metricName": "docker.cpu.usage",
					"metricSelector": map[string]interface{}{
						"matchLabels": map[string]interface{}{
							"bar": "foo",
						},
					},
				},
				"type": "External",
			},
		}),
	}

	autoscalerWatcher, kubeInformer, wpaInformer := f.newAutoscalerWatcher(nil)
	autoscalerWatcher.autogenEnabled = false

	stopCh := make(chan struct{})
	defer close(stopCh)
	kubeInformer.Start(stopCh)
	wpaInformer.Start(stopCh)

	autoscalerWatcher.processAutoscalers()

	// The non-DatadogMetric HPA and WPA should not create any autogenerated
	// DatadogMetrics; they should be ignored.
	assert.Equal(t, 0, f.store.Count())
}

func TestCleanUpAutogenDatadogMetrics(t *testing.T) {
	f := newAutoscalerFixture(t)
	// AutogenExpirationPeriod is set to 1 hour in our unit tests
	oldUpdateTime := time.Now().Add(time.Duration(-30) * time.Minute)
	expiredUpdateTime := time.Now().Add(time.Duration(-90) * time.Minute)

	// This DatadogMetric is expired, but it's not an autogen one - should not touch it
	ddm := model.DatadogMetricInternal{
		ID:         "default/dd-metric-0",
		Active:     true,
		Valid:      true,
		Value:      10.0,
		UpdateTime: expiredUpdateTime,
		Error:      nil,
	}
	ddm.SetQueries("metric query0")
	f.store.Set("default/dd-metric-0", ddm, "utest")

	// HPA has been deleted but last update time was 30 minutes ago, we should keep it
	ddm = model.DatadogMetricInternal{
		ID:                 "default/dcaautogen-f311ac1e6b29e3723d1445645c43afd4340d22",
		Active:             true,
		Valid:              false,
		Autogen:            true,
		ExternalMetricName: "docker.cpu.usage",
		Deleted:            false,
		Value:              0.0,
		UpdateTime:         oldUpdateTime,
		Error:              nil,
	}
	ddm.SetQueries("avg:docker.cpu.usage{foo:bar}.rollup(30)")
	f.store.Set("default/dcaautogen-f311ac1e6b29e3723d1445645c43afd4340d22", ddm, "utest")

	// WPA has been deleted for 90 minutes, we should flag this as deleted
	ddm = model.DatadogMetricInternal{
		ID:                 "default/dcaautogen-b6ea72b610c00aba6791b5eca1912e68dc7412",
		Active:             true,
		Valid:              false,
		Autogen:            true,
		ExternalMetricName: "docker.cpu.usage",
		Deleted:            true,
		Value:              0.0,
		UpdateTime:         expiredUpdateTime,
		Error:              nil,
	}
	ddm.SetQueries("avg:docker.cpu.usage{bar:foo}.rollup(30)")
	f.store.Set("default/dcaautogen-b6ea72b610c00aba6791b5eca1912e68dc7412", ddm, "utest")

	f.runWatcherUpdate()

	// Check internal store content
	assert.Equal(t, 3, f.store.Count())
	ddm = model.DatadogMetricInternal{
		ID:         "default/dd-metric-0",
		Active:     false,
		Valid:      false,
		Deleted:    false,
		Value:      10.0,
		UpdateTime: expiredUpdateTime,
		Error:      nil,
	}
	ddm.SetQueries("metric query0")
	compareDatadogMetricInternal(t, &ddm, f.store.Get("default/dd-metric-0"))

	ddm = model.DatadogMetricInternal{
		ID:                 "default/dcaautogen-f311ac1e6b29e3723d1445645c43afd4340d22",
		Active:             false,
		Valid:              false,
		Autogen:            true,
		ExternalMetricName: "docker.cpu.usage",
		Deleted:            false,
		Value:              0.0,
		UpdateTime:         oldUpdateTime,
		Error:              nil,
	}
	ddm.SetQueries("avg:docker.cpu.usage{foo:bar}.rollup(30)")
	compareDatadogMetricInternal(t, &ddm, f.store.Get("default/dcaautogen-f311ac1e6b29e3723d1445645c43afd4340d22"))

	ddm = model.DatadogMetricInternal{
		ID:                 "default/dcaautogen-b6ea72b610c00aba6791b5eca1912e68dc7412",
		Active:             false,
		Valid:              false,
		Autogen:            true,
		ExternalMetricName: "docker.cpu.usage",
		Deleted:            true,
		Value:              0.0,
		UpdateTime:         expiredUpdateTime,
		Error:              nil,
	}
	ddm.SetQueries("avg:docker.cpu.usage{bar:foo}.rollup(30)")
	compareDatadogMetricInternal(t, &ddm, f.store.Get("default/dcaautogen-b6ea72b610c00aba6791b5eca1912e68dc7412"))
}

func TestAutoscalerAutogenLabelSelectorFiltering(t *testing.T) {
	f := newAutoscalerFixture(t)

	f.hpaLister = []*autoscaler.HorizontalPodAutoscaler{
		// hpa0 matches label selector, no datadogmetric@ reference — included via label match
		newFakeHorizontalPodAutoscalerWithLabels("ns0", "hpa0", map[string]string{"team": "infra"}, []autoscaler.MetricSpec{
			{
				Type: autoscaler.ExternalMetricSourceType,
				External: &autoscaler.ExternalMetricSource{
					Metric: autoscaler.MetricIdentifier{
						Name:     "requests_per_s",
						Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"kube_container_name": "app"}},
					},
				},
			},
		}),
		// hpa1 does NOT match label selector, but has datadogmetric@ reference — included via direct reference
		newFakeHorizontalPodAutoscalerWithLabels("ns0", "hpa1", map[string]string{"app.kubernetes.io/managed-by": "keda-operator"}, []autoscaler.MetricSpec{
			{
				Type: autoscaler.ExternalMetricSourceType,
				External: &autoscaler.ExternalMetricSource{
					Metric: autoscaler.MetricIdentifier{
						Name: "datadogmetric@ns0:dd-metric-ref",
					},
				},
			},
		}),
		// hpa2 does NOT match label selector and has no datadogmetric@ reference — excluded
		newFakeHorizontalPodAutoscalerWithLabels("ns0", "hpa2", map[string]string{"app.kubernetes.io/managed-by": "keda-operator"}, []autoscaler.MetricSpec{
			{
				Type: autoscaler.ExternalMetricSourceType,
				External: &autoscaler.ExternalMetricSource{
					Metric: autoscaler.MetricIdentifier{
						Name:     "keda_metric",
						Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"queue": "jobs"}},
					},
				},
			},
		}),
	}

	f.wpaLister = []*unstructured.Unstructured{
		// wpa0 matches label selector, no datadogmetric@ reference — included via label match
		newFakeWatermarkPodAutoscalerWithLabels("ns0", "wpa0", map[string]string{"team": "infra"}, []interface{}{
			map[string]interface{}{
				"external": map[string]interface{}{
					"metricName": "docker.cpu.usage",
					"metricSelector": map[string]interface{}{
						"matchLabels": map[string]interface{}{
							"bar": "foo",
						},
					},
				},
				"type": "External",
			},
		}),
		// wpa1 does NOT match label selector and has no datadogmetric@ reference — excluded
		newFakeWatermarkPodAutoscalerWithLabels("ns0", "wpa1", map[string]string{"app.kubernetes.io/managed-by": "keda-operator"}, []interface{}{
			map[string]interface{}{
				"external": map[string]interface{}{
					"metricName": "keda_wpa_metric",
					"metricSelector": map[string]interface{}{
						"matchLabels": map[string]interface{}{
							"queue": "jobs",
						},
					},
				},
				"type": "External",
			},
		}),
	}

	ddm := model.DatadogMetricInternal{
		ID:         "ns0/dd-metric-ref",
		Active:     false,
		Valid:      true,
		Value:      20.0,
		UpdateTime: time.Now(),
		Error:      nil,
	}
	ddm.SetQueries("metric query ref")
	f.store.Set("ns0/dd-metric-ref", ddm, "utest")

	// Parse a selector that excludes autoscalers with app.kubernetes.io/managed-by=keda-operator
	selector, err := labels.Parse("app.kubernetes.io/managed-by!=keda-operator")
	assert.NoError(t, err)

	autoscalerWatcher, kubeInformer, wpaInformer := f.newAutoscalerWatcher(selector)
	stopCh := make(chan struct{})
	defer close(stopCh)
	kubeInformer.Start(stopCh)
	wpaInformer.Start(stopCh)

	autoscalerWatcher.processAutoscalers()

	// Check all store entries for autoscaler references
	foundHpa0Ref := false
	foundHpa2Ref := false
	foundWpa0Ref := false
	foundWpa1Ref := false
	for _, m := range f.store.GetAll() {
		if m.AutoscalerReferences == "hpa:ns0/hpa0" {
			foundHpa0Ref = true
		}
		if m.AutoscalerReferences == "hpa:ns0/hpa2" {
			foundHpa2Ref = true
		}
		if m.AutoscalerReferences == "wpa:ns0/wpa0" {
			foundWpa0Ref = true
		}
		if m.AutoscalerReferences == "wpa:ns0/wpa1" {
			foundWpa1Ref = true
		}
	}

	// hpa0 matched label selector — should be included and create autogen metric
	assert.True(t, foundHpa0Ref, "hpa0 should be included (matches label selector)")

	// hpa1 has datadogmetric@ reference — dd-metric-ref should be active despite failing label selector
	refMetric := f.store.Get("ns0/dd-metric-ref")
	assert.NotNil(t, refMetric)
	assert.True(t, refMetric.Active)
	assert.Equal(t, "hpa:ns0/hpa1", refMetric.AutoscalerReferences)

	// hpa2 should be excluded — no label match, no datadogmetric@ reference
	assert.False(t, foundHpa2Ref, "hpa2 should be excluded (no label match and no datadogmetric@ reference)")

	// wpa0 matched label selector — should be included and create autogen metric
	assert.True(t, foundWpa0Ref, "wpa0 should be included (matches label selector)")

	// wpa1 should be excluded — no label match, no datadogmetric@ reference
	assert.False(t, foundWpa1Ref, "wpa1 should be excluded (no label match and no datadogmetric@ reference)")
}

// TestNewAutoscalerWatcherDoesNotDiscoverHPA verifies the watcher does not perform live HPA discovery.
func TestNewAutoscalerWatcherDoesNotDiscoverHPA(t *testing.T) {
	f := newAutoscalerFixture(t)

	kubeClient := kube_fake.NewSimpleClientset()
	kubeInformer := kube_informer.NewSharedInformerFactory(kubeClient, noResyncPeriodFunc())
	dynamicInformer := dynamic_informer.NewDynamicSharedInformerFactory(fake.NewSimpleDynamicClient(scheme), noResyncPeriodFunc())

	hpaGVR := schema.GroupVersionResource{Group: "autoscaling", Version: "v2beta1", Resource: "horizontalpodautoscalers"}

	_, err := NewAutoscalerWatcher(0, true, 1, labels.Everything(), hpaGVR, kubeInformer, dynamicInformer, nil, getIsLeaderFunction(true), &f.store)
	assert.NoError(t, err)
}

// newFakeLegacyHorizontalPodAutoscaler returns an autoscaling/v2beta1 or
// autoscaling/v2beta2 HPA, as served by the dynamic client on clusters that
// don't serve autoscaling/v2.
func newFakeLegacyHorizontalPodAutoscaler(version, ns, name, metricName string, metricLabels map[string]interface{}) *unstructured.Unstructured {
	selector := map[string]interface{}{"matchLabels": metricLabels}
	external := map[string]interface{}{"metric": map[string]interface{}{"name": metricName, "selector": selector}}
	if version == "v2beta1" {
		external = map[string]interface{}{"metricName": metricName, "metricSelector": selector}
	}

	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": autoscalingGroup + "/" + version,
			"kind":       "HorizontalPodAutoscaler",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": ns,
			},
			"spec": map[string]interface{}{
				"metrics": []interface{}{
					map[string]interface{}{"type": "External", "external": external},
				},
			},
		},
	}
}

// TestUpdateAutoscalerReferencesLegacyHPAVersions checks that the HPAs of
// clusters that don't serve autoscaling/v2 are watched with the dynamic informer.
func TestUpdateAutoscalerReferencesLegacyHPAVersions(t *testing.T) {
	for _, version := range []string{"v2beta2", "v2beta1"} {
		t.Run(version, func(t *testing.T) {
			f := newAutoscalerFixture(t)
			updateTime := time.Now()

			f.legacyHPALister = []*unstructured.Unstructured{
				newFakeLegacyHorizontalPodAutoscaler(version, "ns0", "hpa0", "datadogmetric@dd-metric-0", map[string]interface{}{}),
				newFakeLegacyHorizontalPodAutoscaler(version, "ns0", "hpa1", "docker.cpu.usage", map[string]interface{}{"foo": "bar"}),
			}

			ddm := model.DatadogMetricInternal{
				ID:         "ns0/dd-metric-0",
				Active:     false,
				Valid:      true,
				Value:      10.0,
				UpdateTime: updateTime,
				Error:      nil,
			}
			ddm.SetQueries("metric query0")
			f.store.Set("ns0/dd-metric-0", ddm, "utest")

			f.runWatcherUpdate()

			// Check internal store content
			assert.Equal(t, 2, f.store.Count())
			ddm.Active = true
			ddm.AutoscalerReferences = "hpa:ns0/hpa0"
			compareDatadogMetricInternal(t, &ddm, f.store.Get("ns0/dd-metric-0"))

			ddm = model.DatadogMetricInternal{
				ID:                   "ns0/dcaautogen-f311ac1e6b29e3723d1445645c43afd4340d22",
				Active:               true,
				Valid:                false,
				Autogen:              true,
				ExternalMetricName:   "docker.cpu.usage",
				Value:                0.0,
				UpdateTime:           updateTime,
				Error:                nil,
				AutoscalerReferences: "hpa:ns0/hpa1",
			}
			ddm.SetQuery("avg:docker.cpu.usage{foo:bar}.rollup(30)")
			compareDatadogMetricInternal(t, &ddm, f.store.Get("ns0/dcaautogen-f311ac1e6b29e3723d1445645c43afd4340d22"))
		})
	}
}
