// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package schedulergoodput

import (
	"errors"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	gpuutil "github.com/DataDog/datadog-agent/pkg/util/gpu"
)

var start = time.Date(2026, 6, 16, 10, 0, 0, 0, time.UTC)

// at returns the instant that is the given number of seconds after start.
func at(seconds float64) time.Time {
	return start.Add(time.Duration(seconds * float64(time.Second)))
}

// fakeWmeta answers the Kueue queue and ResourceFlavor lookups of the check.
type fakeWmeta struct {
	workloadmeta.Component
	queues  map[string]*workloadmeta.KubernetesKueueQueue
	flavors map[string]*workloadmeta.KubernetesKueueResourceFlavor

	updates      chan workloadmeta.EventBundle
	filter       *workloadmeta.Filter
	unsubscribed bool
}

func (f *fakeWmeta) Subscribe(_ string, _ workloadmeta.SubscriberPriority, filter *workloadmeta.Filter) chan workloadmeta.EventBundle {
	f.filter = filter
	f.updates = make(chan workloadmeta.EventBundle)
	return f.updates
}

func (f *fakeWmeta) Unsubscribe(ch chan workloadmeta.EventBundle) {
	f.unsubscribed = true
	close(ch)
}

var errNotFound = errors.New("not found")

func (f *fakeWmeta) GetKubernetesKueueQueue(id string) (*workloadmeta.KubernetesKueueQueue, error) {
	if queue, found := f.queues[id]; found {
		return queue, nil
	}
	return nil, errNotFound
}

func (f *fakeWmeta) GetKubernetesKueueResourceFlavor(id string) (*workloadmeta.KubernetesKueueResourceFlavor, error) {
	if flavor, found := f.flavors[id]; found {
		return flavor, nil
	}
	return nil, errNotFound
}

func newFakeWmeta() *fakeWmeta {
	return &fakeWmeta{
		queues:  map[string]*workloadmeta.KubernetesKueueQueue{},
		flavors: map[string]*workloadmeta.KubernetesKueueResourceFlavor{},
	}
}

func (f *fakeWmeta) setLocalQueue(namespace, name, clusterQueue string) {
	id, _ := workloadmeta.GenerateKueueQueueEntityID(workloadmeta.KueueLocalQueue, namespace, name)
	f.queues[id] = &workloadmeta.KubernetesKueueQueue{ClusterQueueName: clusterQueue}
}

func (f *fakeWmeta) setFlavor(name, product string) {
	labels := map[string]string{}
	if product != "" {
		labels[gpuutil.GFDProductLabel] = product
	}
	f.flavors[workloadmeta.GenerateKueueResourceFlavorEntityID(name)] = &workloadmeta.KubernetesKueueResourceFlavor{NodeAffinityLabels: labels}
}

// gpuContainer returns a container that requests GPUs through its limits, as
// most jobs do.
func gpuContainer(gpus string) corev1.Container {
	return corev1.Container{Resources: corev1.ResourceRequirements{
		Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse(gpus)},
	}}
}

// sums adds up the points by metric and by a tag, or in total when tag is "",
// as a query that sums the series by that tag would.
func sums(points []point, tag string) map[string]float64 {
	out := map[string]float64{}
	for _, p := range points {
		key := p.metric
		if tag != "" {
			value, found := tagValue(p.tags, tag)
			if !found {
				continue
			}
			key += "|" + value
		}
		out[key] += p.value
	}
	return out
}

func tagValue(tags []string, name string) (string, bool) {
	for _, tag := range tags {
		if value, found := strings.CutPrefix(tag, name+":"); found {
			return value, true
		}
	}
	return "", false
}

// gpuSeconds sums the GPU-seconds of the contributions by category and reason.
func gpuSeconds(contributions []contribution) map[string]float64 {
	out := map[string]float64{}
	for _, c := range contributions {
		key := "fully_admitted"
		if c.category == categoryBadput {
			key = "badput/" + string(c.cause)
		}
		out[key] += c.gpus * c.seconds
	}
	return out
}
