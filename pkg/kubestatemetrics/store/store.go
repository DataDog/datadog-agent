// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package store implements the store used by the Kubernetes State Core cluster
// check.
package store

import (
	"errors"
	"sync"

	"github.com/DataDog/datadog-agent/pkg/util/log"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/kube-state-metrics/v2/pkg/metric"
)

// EventNotifier interface for callback notification
// avoid builder import
type EventNotifier interface {
	NotifyStoreEvent(eventType StoreEventType, resourceType string, obj interface{})
}

// MetricsStore implements the k8s.io/client-go/tools/cache.Store
// interface. Instead of storing entire Kubernetes objects, it stores metrics
// generated based on those objects.
type MetricsStore struct {
	mutex sync.RWMutex
	// metrics is a map indexed by Kubernetes object id, containing a slice of
	// metric families, containing a slice of metrics.
	metrics map[types.UID][]DDMetricsFam
	// generateMetricsFunc generates metrics based on a given Kubernetes object
	// and returns them grouped by metric family.
	generateMetricsFunc func(interface{}) []metric.FamilyInterface

	MetricsType     string
	Resource        string        // resource name, like "pods" or "pods_extended"
	enableCallbacks bool          // flag to enable event callback functionality
	eventNotifier   EventNotifier // callback notifier (builder reference)

	// lastResourceVersion is the last resource version seen by the store,
	// protected by mutex.
	lastResourceVersion string
}

// DDMetric represents the data we care about for a context.
type DDMetric struct {
	Labels map[string]string
	Val    float64
}

// DDMetricsFam is the representation of a metric family.
type DDMetricsFam struct {
	Type        string
	Name        string
	ListMetrics []DDMetric
}

// NewMetricsStore returns a new MetricsStore.
func NewMetricsStore(generateFunc func(interface{}) []metric.FamilyInterface, mt string) *MetricsStore {
	return &MetricsStore{
		MetricsType:         mt,
		generateMetricsFunc: generateFunc,
		metrics:             map[types.UID][]DDMetricsFam{},
		enableCallbacks:     false,
	}
}

// EnableCallbacks enables event callback functionality for this store with a notifier
func (s *MetricsStore) EnableCallbacks(notifier EventNotifier) {
	s.enableCallbacks = true
	s.eventNotifier = notifier
}

func (d *DDMetricsFam) extract(f metric.Family) {
	// f.Type is not extracted (value of gauge, counter etc) as we only support gauges.
	d.Name = f.Name
	for _, m := range f.Metrics {
		var err error
		s := DDMetric{}
		s.Val = m.Value
		s.Labels, err = buildTags(m)
		if err != nil {
			// TODO test how verbose that could be.
			log.Errorf("Could not retrieve the labels for %s: %v", f.Name, err)
			continue
		}
		d.ListMetrics = append(d.ListMetrics, s)
	}
}

// Add inserts adds to the MetricsStore by calling the metrics generator functions and
// adding the generated metrics to the metrics map that underlies the MetricStore.
// Implementing k8s.io/client-go/tools/cache.Store interface
func (s *MetricsStore) Add(obj interface{}) error {
	o, err := meta.Accessor(obj)
	if err != nil {
		return err
	}

	// Notify callbacks if enabled
	if s.enableCallbacks && s.eventNotifier != nil {
		s.eventNotifier.NotifyStoreEvent(EventAdd, s.MetricsType, obj)
	}

	metricsForUID := s.generateMetricsFunc(obj)
	convertedMetricsForUID := make([]DDMetricsFam, len(metricsForUID))
	for i, f := range metricsForUID {
		metricConvertedList := DDMetricsFam{
			// Used to build a map to easily identify the Object associated with the metrics
			Type: s.MetricsType,
		}
		f.Inspect(metricConvertedList.extract)
		convertedMetricsForUID[i] = metricConvertedList
	}
	// We need to keep the store with UID as a key to handle the lifecycle of the objects and the metrics attached.
	s.mutex.Lock()
	s.metrics[o.GetUID()] = convertedMetricsForUID
	s.lastResourceVersion = o.GetResourceVersion()
	s.mutex.Unlock()

	return nil
}

func buildTags(metrics *metric.Metric) (map[string]string, error) {
	if len(metrics.LabelKeys) != len(metrics.LabelValues) {
		return nil, errors.New("LabelKeys and LabelValues not same size")
	}
	tags := make(map[string]string, len(metrics.LabelValues))
	for i, key := range metrics.LabelKeys {
		tags[key] = metrics.LabelValues[i]
	}
	return tags, nil
}

// Update updates the existing entry in the MetricsStore by overriding it.
func (s *MetricsStore) Update(obj interface{}) error {
	// Notify callbacks if enabled
	if s.enableCallbacks && s.eventNotifier != nil {
		s.eventNotifier.NotifyStoreEvent(EventUpdate, s.MetricsType, obj)
	}

	// TODO: For now, just call Add, in the future one could check if the resource version changed?
	return s.Add(obj)
}

// Delete deletes an existing entry in the MetricsStore.
func (s *MetricsStore) Delete(obj interface{}) error {
	o, err := meta.Accessor(obj)
	if err != nil {
		return err
	}

	// Notify callbacks if enabled
	if s.enableCallbacks && s.eventNotifier != nil {
		s.eventNotifier.NotifyStoreEvent(EventDelete, s.MetricsType, obj)
	}

	s.mutex.Lock()
	defer s.mutex.Unlock()

	delete(s.metrics, o.GetUID())
	s.lastResourceVersion = o.GetResourceVersion()

	return nil
}

// HasSynced reports whether the store got the initial list of objects.
func (s *MetricsStore) HasSynced() bool {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	return s.lastResourceVersion != ""
}

// Len returns the number of objects in the store.
func (s *MetricsStore) Len() int {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	return len(s.metrics)
}

// List implements the List method of the store interface.
func (s *MetricsStore) List() []interface{} {
	return nil
}

// ListKeys implements the ListKeys method of the store interface.
func (s *MetricsStore) ListKeys() []string {
	return nil
}

// Get implements the Get method of the store interface.
func (s *MetricsStore) Get(_ interface{}) (item interface{}, exists bool, err error) {
	return nil, false, nil
}

// GetByKey implements the GetByKey method of the store interface.
func (s *MetricsStore) GetByKey(_ string) (item interface{}, exists bool, err error) {
	return nil, false, nil
}

// Replace will delete the contents of the store, using instead the
// given list, and records the given resource version as the last one seen.
func (s *MetricsStore) Replace(list []interface{}, resourceVersion string) error {
	s.mutex.Lock()
	s.metrics = map[types.UID][]DDMetricsFam{}
	s.mutex.Unlock()

	for _, o := range list {
		err := s.Add(o)
		if err != nil {
			return err
		}
	}

	s.Bookmark(resourceVersion)

	return nil
}

// Resync implements the Resync method of the store interface.
func (s *MetricsStore) Resync() error {
	return nil
}

// Bookmark implements the Bookmark method of the store interface.
func (s *MetricsStore) Bookmark(resourceVersion string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.lastResourceVersion = resourceVersion
}

// LastStoreSyncResourceVersion implements the LastStoreSyncResourceVersion
// method of the store interface.
func (s *MetricsStore) LastStoreSyncResourceVersion() string {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	return s.lastResourceVersion
}

// FamilyAllow is a metric-family-based filtering function provided by the store clients
type FamilyAllow func(DDMetricsFam) bool

// GetAllFamilies is family metric filter that allows all metric families
var GetAllFamilies FamilyAllow = func(DDMetricsFam) bool { return true }

// MetricAllow is a metric-based filtering function provided by the store clients
type MetricAllow func(DDMetric) bool

// GetAllMetrics is a metric filter that allows all metrics
var GetAllMetrics MetricAllow = func(DDMetric) bool { return true }

// Push is used to take all the metrics from the store and push them to the check for
// further processing.
// FamilyAllow and MetricAllow filtering functions can be used
// to get a subset of metrics from the store.
func (s *MetricsStore) Push(familyFilter FamilyAllow, metricFilter MetricAllow) map[string][]DDMetricsFam {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	// The first pass is to presize the result map and the per-name slices.
	familyCounts := make(map[string]int)
	for _, metricFamList := range s.metrics {
		for _, metricFam := range metricFamList {
			if !familyFilter(metricFam) {
				continue
			}
			if len(metricFam.ListMetrics) == 0 {
				continue
			}
			familyCounts[metricFam.Name]++
		}
	}

	mRes := make(map[string][]DDMetricsFam, len(familyCounts))

	// Iterate through all metrics with filters
	for _, metricFamList := range s.metrics {
		for _, metricFam := range metricFamList {
			if !familyFilter(metricFam) {
				continue
			}

			// Skip families with no metrics - nothing to process
			if len(metricFam.ListMetrics) == 0 {
				continue
			}

			// Preallocate with full capacity to avoid slice growth reallocations
			resMetric := make([]DDMetric, 0, len(metricFam.ListMetrics))

			for _, metric := range metricFam.ListMetrics {
				if !metricFilter(metric) {
					continue
				}
				resMetric = append(resMetric, metric)
			}

			// Skip families where all metrics were filtered out
			if len(resMetric) == 0 {
				continue
			}

			fams, found := mRes[metricFam.Name]
			if !found {
				fams = make([]DDMetricsFam, 0, familyCounts[metricFam.Name])
			}
			mRes[metricFam.Name] = append(fams, DDMetricsFam{
				ListMetrics: resMetric,
				Type:        metricFam.Type,
				Name:        metricFam.Name,
			})
		}
	}

	return mRes
}
