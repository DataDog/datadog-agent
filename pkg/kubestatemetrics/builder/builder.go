// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package builder

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apiwatch "k8s.io/apimachinery/pkg/watch"
	clientset "k8s.io/client-go/kubernetes"
	kubescheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	ksmbuild "k8s.io/kube-state-metrics/v2/pkg/builder"
	ksmtypes "k8s.io/kube-state-metrics/v2/pkg/builder/types"
	"k8s.io/kube-state-metrics/v2/pkg/customresource"
	"k8s.io/kube-state-metrics/v2/pkg/metric"
	generator "k8s.io/kube-state-metrics/v2/pkg/metric_generator"
	metricsstore "k8s.io/kube-state-metrics/v2/pkg/metrics_store"
	"k8s.io/kube-state-metrics/v2/pkg/options"
	ksmutil "k8s.io/kube-state-metrics/v2/pkg/util"
	"k8s.io/kube-state-metrics/v2/pkg/watch"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/kubestatemetrics/store"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// Builder struct represents the metric store generator
// Follows the builder pattern: https://en.wikipedia.org/wiki/Builder_pattern
type Builder struct {
	ksmBuilder ksmtypes.BuilderInterface

	customResourceClients map[string]interface{}
	kubeClient            clientset.Interface
	namespaces            options.NamespaceList
	fieldSelectorFilter   string
	ctx                   context.Context
	allowDenyList         generator.FamilyGeneratorFilter
	metrics               *watch.ListWatchMetrics

	resync time.Duration

	collectOnlyUnassignedPods bool
	useWorkloadmetaForPods    bool
	WorkloadmetaReflector     *workloadmetaReflector
	workloadmetaStore         workloadmeta.Component

	callbackEnabledResources map[string]bool // resource types that should have callbacks enabled

	eventCallbacks map[string]map[store.StoreEventType]store.StoreEventCallback
	eventMutex     sync.RWMutex
}

// New returns new Builder instance
func New() *Builder {
	return &Builder{
		ksmBuilder:               ksmbuild.NewBuilder(),
		callbackEnabledResources: make(map[string]bool),
		eventCallbacks:           make(map[string]map[store.StoreEventType]store.StoreEventCallback),
	}
}

// WithNamespaces sets the namespaces property of a Builder.
func (b *Builder) WithNamespaces(nss options.NamespaceList) {
	b.namespaces = nss
	b.ksmBuilder.WithNamespaces(nss)
}

// WithFamilyGeneratorFilter configures the white or blacklisted metric to be
// exposed by the store build by the Builder.
func (b *Builder) WithFamilyGeneratorFilter(l generator.FamilyGeneratorFilter) {
	b.allowDenyList = l
	b.ksmBuilder.WithFamilyGeneratorFilter(l)
}

// WithCallbacksForResources configures which resource types should have event callbacks enabled
func (b *Builder) WithCallbacksForResources(resourceTypes []string) {
	for _, resourceType := range resourceTypes {
		b.callbackEnabledResources[resourceType] = true
	}
}

// RegisterStoreEventCallback registers a callback for a specific resource type and event type
func (b *Builder) RegisterStoreEventCallback(resourceType string, eventType store.StoreEventType, callback store.StoreEventCallback) {
	b.eventMutex.Lock()
	defer b.eventMutex.Unlock()

	if b.eventCallbacks[resourceType] == nil {
		b.eventCallbacks[resourceType] = make(map[store.StoreEventType]store.StoreEventCallback)
	}
	b.eventCallbacks[resourceType][eventType] = callback
}

// NotifyStoreEvent calls the registered callback for a resource type and event type
func (b *Builder) NotifyStoreEvent(eventType store.StoreEventType, resourceType string, obj interface{}) {
	b.eventMutex.RLock()
	resourceCallbacks, resourceExists := b.eventCallbacks[resourceType]
	if !resourceExists {
		b.eventMutex.RUnlock()
		return
	}

	callback, callbackExists := resourceCallbacks[eventType]
	b.eventMutex.RUnlock()

	if callbackExists {
		namespace, name := store.ExtractNamespaceAndName(obj)
		callback(eventType, resourceType, namespace, name, obj)
	}
}

// WithFieldSelectorFilter sets the fieldSelector property of a Builder.
func (b *Builder) WithFieldSelectorFilter(fieldSelectors string) {
	b.fieldSelectorFilter = fieldSelectors
	b.ksmBuilder.WithFieldSelectorFilter(fieldSelectors)
}

// WithKubeClient sets the kubeClient property of a Builder.
func (b *Builder) WithKubeClient(c clientset.Interface) {
	b.kubeClient = c
	b.ksmBuilder.WithKubeClient(c)
}

// WithCustomResourceClients sets the customResourceClients property of a Builder.
func (b *Builder) WithCustomResourceClients(clients map[string]interface{}) {
	b.customResourceClients = clients
	b.ksmBuilder.WithCustomResourceClients(clients)
}

// WithMetrics sets the metrics property of a Builder.
func (b *Builder) WithMetrics(r prometheus.Registerer) {
	b.ksmBuilder.WithMetrics(r)
	b.metrics = watch.NewListWatchMetrics(r)
}

// WithEnabledResources sets the enabledResources property of a Builder.
func (b *Builder) WithEnabledResources(c []string) error {
	return b.ksmBuilder.WithEnabledResources(c)
}

// WithContext sets the ctx property of a Builder.
func (b *Builder) WithContext(ctx context.Context) {
	b.ksmBuilder.WithContext(ctx)
	b.ctx = ctx
}

// WithGenerateStoresFunc configures a constom generate store function
func (b *Builder) WithGenerateStoresFunc(f ksmtypes.BuildStoresFunc) {
	b.ksmBuilder.WithGenerateStoresFunc(f)
}

// WithGenerateCustomResourceStoresFunc configures a constom generate store function
func (b *Builder) WithGenerateCustomResourceStoresFunc(f ksmtypes.BuildCustomResourceStoresFunc) {
	b.ksmBuilder.WithGenerateCustomResourceStoresFunc(f)
}

// WithCustomResourceStoreFactories configures a constom store factory
func (b *Builder) WithCustomResourceStoreFactories(fs ...customresource.RegistryFactory) {
	b.ksmBuilder.WithCustomResourceStoreFactories(fs...)
}

// WithAllowLabels configures which labels can be returned for metrics
func (b *Builder) WithAllowLabels(l map[string][]string) error {
	return b.ksmBuilder.WithAllowLabels(l)
}

// WithAllowAnnotations configures which annotations can be returned for metrics
func (b *Builder) WithAllowAnnotations(l map[string][]string) {
	_ = b.ksmBuilder.WithAllowAnnotations(l)
}

// WithPodCollectionFromWorkloadmeta configures the builder to collect pods from
// workloadmeta instead of the API server. This has no effect if pod collection
// is disabled.
func (b *Builder) WithPodCollectionFromWorkloadmeta(store workloadmeta.Component) {
	b.useWorkloadmetaForPods = true
	b.workloadmetaStore = store
}

// WithUnassignedPodsCollection configures the builder to only collect pods that
// are not assigned to any node. This has no effect if pod collection is
// disabled.
func (b *Builder) WithUnassignedPodsCollection() {
	b.collectOnlyUnassignedPods = true
}

// Build initializes and registers all enabled stores.
// Returns metric writers.
func (b *Builder) Build() metricsstore.MetricsWriterList {
	return b.ksmBuilder.Build()
}

// BuildStores initializes and registers all enabled stores.
// It returns metric cache stores.
func (b *Builder) BuildStores() [][]cache.Store {
	stores := b.ksmBuilder.BuildStores()

	if b.WorkloadmetaReflector != nil {
		// Starting the workloadmeta reflector here allows us to start just one for all stores.
		err := b.WorkloadmetaReflector.start(b.ctx)
		if err != nil {
			log.Errorf("Failed to start the workloadmeta reflector: %s", err)
		}
	}

	return stores
}

type resourceInfo struct {
	name  string
	scope store.ResourceScope
}

// resourceInfoIndex maps version-independent GroupKinds to their discovered
// resource name and scope. For example, apps/v1 and apps/v1beta1 Deployments
// share the {name: deployments, scope: namespaced} entry.
type resourceInfoIndex map[schema.GroupKind]resourceInfo

// resourceInfoIndexFromDiscovery builds a resource index from Kubernetes API
// discovery data. Subresources are excluded because their scope is inherited
// from their parent resource.
func resourceInfoIndexFromDiscovery(resources []*v1.APIResourceList) resourceInfoIndex {
	resourceInfos := make(resourceInfoIndex)
	ambiguous := make(map[schema.GroupKind]struct{})

	for _, resourceList := range resources {
		if resourceList == nil {
			continue
		}

		groupVersion, err := schema.ParseGroupVersion(resourceList.GroupVersion)
		if err != nil {
			log.Errorf("unable to parse discovered API group version %q: %s", resourceList.GroupVersion, err)
			continue
		}

		for _, resource := range resourceList.APIResources {
			// A subresource such as pods/status inherits the scope of pods.
			if strings.Contains(resource.Name, "/") {
				continue
			}

			groupKind := schema.GroupKind{Group: groupVersion.Group, Kind: resource.Kind}
			if _, found := ambiguous[groupKind]; found {
				continue
			}

			info := resourceInfo{name: resource.Name, scope: store.ResourceScopeCluster}
			if resource.Namespaced {
				info.scope = store.ResourceScopeNamespaced
			}

			if existing, found := resourceInfos[groupKind]; found && existing != info {
				// Do not guess: the wrong scope could create one cluster-wide watch per
				// namespace, and the wrong name could break resource colocation.
				log.Errorf("discovery reported conflicting resource metadata for %s", groupKind.String())
				delete(resourceInfos, groupKind)
				ambiguous[groupKind] = struct{}{}
				continue
			}
			resourceInfos[groupKind] = info
		}
	}

	return resourceInfos
}

// BuildStoreFactoryRegistry enumerates enabled collectors and registers their
// store factories without creating stores or starting reflectors.
func (b *Builder) BuildStoreFactoryRegistry(resources []*v1.APIResourceList) *store.FactoryRegistry {
	registry := store.NewStoreFactoryRegistry()
	// Reuse this check's discovery result; no additional API call is needed.
	resourceInfos := resourceInfoIndexFromDiscovery(resources)

	b.ksmBuilder.WithGenerateStoresFunc(func(
		metricFamilies []generator.FamilyGenerator,
		expectedType interface{},
		listWatchFunc func(kubeClient clientset.Interface, ns string, fieldSelector string) cache.ListerWatcher,
		useAPIServerCache bool,
		_ int64,
	) []cache.Store {
		if _, isConfigMap := expectedType.(*corev1.ConfigMap); isConfigMap {
			metadataClient, err := newConfigMapMetadataClient()
			if err == nil {
				err = registerConfigMapMetadataFactory(b, registry, resourceInfos, metricFamilies, metadataClient, useAPIServerCache)
			}
			if err == nil {
				log.Debug("Using meta.k8s.io API for configmap collection")
				return nil
			}
			log.Debugf("Defaulting to kube-state-metrics for configmap collection: %v", err)
		}

		if err := registerStoreFactory(
			b,
			registry,
			resourceInfos,
			"",
			metricFamilies,
			expectedType,
			b.kubeClient,
			listWatchFunc,
			useAPIServerCache,
		); err != nil {
			log.Errorf("unable to register store factory for %T: %s", expectedType, err)
		}
		return nil
	})

	b.ksmBuilder.WithGenerateCustomResourceStoresFunc(func(
		resourceName string,
		metricFamilies []generator.FamilyGenerator,
		expectedType interface{},
		listWatchFunc func(kubeClient interface{}, ns string, fieldSelector string) cache.ListerWatcher,
		useAPIServerCache bool,
		_ int64,
	) []cache.Store {
		if err := registerStoreFactory(
			b,
			registry,
			resourceInfos,
			resourceName,
			metricFamilies,
			expectedType,
			b.sharedWatchClient(b.getCustomResourceClient(resourceName, expectedType)),
			listWatchFunc,
			useAPIServerCache,
		); err != nil {
			log.Errorf("unable to register store factory for %s: %s", resourceName, err)
		}
		return nil
	})

	b.ksmBuilder.BuildStores()
	return registry
}

// WithResync is used if a resync period is configured
func (b *Builder) WithResync(r time.Duration) {
	b.resync = r
}

// WithUsingAPIServerCache sets the API server cache usage
func (b *Builder) WithUsingAPIServerCache(u bool) {
	log.Debug("Using API server cache")
	b.ksmBuilder.WithUsingAPIServerCache(u)
}

// expectedTypeToGroupKind maps an expectedType to one unambiguous GroupKind.
// TODO this can be deprecated with an upstream KSM Fork change that threads the collector name through
func expectedTypeToGroupKind(expectedType interface{}) (schema.GroupKind, error) {
	obj, ok := expectedType.(runtime.Object)
	if !ok {
		return schema.GroupKind{}, fmt.Errorf("expected type %T does not implement runtime.Object", expectedType)
	}

	gvks, _, err := kubescheme.Scheme.ObjectKinds(obj)
	if err != nil {
		return schema.GroupKind{}, fmt.Errorf("finding GVK for %T: %w", expectedType, err)
	}

	if len(gvks) == 0 {
		return schema.GroupKind{}, fmt.Errorf("no GroupKind found for %T", expectedType)
	}

	// Ignore API version so a factory type can match any served version.
	groupKind := gvks[0].GroupKind()
	for _, gvk := range gvks[1:] {
		if gvk.GroupKind() != groupKind {
			return schema.GroupKind{}, fmt.Errorf("expected one GroupKind for %T, found %v", expectedType, gvks)
		}
	}
	return groupKind, nil
}

func resourceKey(groupKind schema.GroupKind) string {
	group := groupKind.Group
	if group == "" {
		group = "core"
	}
	return group + "/" + groupKind.Kind
}

// sharedWatchClient returns the client a hash-sharded watch uses for a custom
// resource factory. Extended collectors such as pods_extended list through
// the default typed client, while standard collectors use the informer client
// (b.kubeClient). Using the informer client for both lets them share one
// reflector, and keeps long-lived watches off the client with a request timeout.
func (b *Builder) sharedWatchClient(client interface{}) interface{} {
	if _, typed := client.(clientset.Interface); typed && b.kubeClient != nil {
		return b.kubeClient
	}
	return client
}

// typeName identifies a Go type by package path, so API versions that share a
// short package name, such as autoscaling/v2 and v2beta2, stay distinct.
func typeName(value interface{}) string {
	t := reflect.TypeOf(value)
	if t == nil {
		return "<nil>"
	}
	depth := 0
	for t.Kind() == reflect.Pointer {
		depth++
		t = t.Elem()
	}
	prefix := strings.Repeat("*", depth)
	if t.PkgPath() == "" {
		return prefix + t.String()
	}
	return prefix + t.PkgPath() + "." + t.Name()
}

func registerStoreFactory[T any](
	b *Builder,
	registry *store.FactoryRegistry,
	resourceInfos resourceInfoIndex,
	collector string,
	metricFamilies []generator.FamilyGenerator,
	expectedType interface{},
	client T,
	listWatchFunc func(kubeClient T, ns string, fieldSelector string) cache.ListerWatcher,
	useAPIServerCache bool,
) error {
	filteredMetricFamilies := generator.FilterFamilyGenerators(b.allowDenyList, metricFamilies)
	composedMetricGenFuncs := generator.ComposeMetricGenFuncs(filteredMetricFamilies)
	groupKind, err := expectedTypeToGroupKind(expectedType)
	if err != nil {
		return fmt.Errorf("determining resource key: %w", err)
	}
	resourceInfo, found := resourceInfos[groupKind]
	if !found {
		// Neither default is safe: one can miss stores and the other can duplicate them.
		return fmt.Errorf("resource metadata for %s was not found in API discovery", groupKind.String())
	}

	key := resourceKey(groupKind)
	fieldSelector := b.fieldSelectorFor(groupKind)
	registry.RegisterWatchSource(
		key,
		resourceInfo.name,
		collector,
		resourceInfo.scope,
		store.SharedWatchSource{
			// Everything that changes what the reflector lists, watches and
			// decodes. The collector is deliberately absent: a standard
			// collector and its extended variant (pods and pods_extended)
			// watch the same objects and share one reflector, each feeding
			// its own store. Metric generation is per store.
			Fingerprint: fmt.Sprintf("%s|%s|type=%s|client=%s|fieldSelector=%s|apiServerCache=%t|resync=%s",
				key, resourceInfo.name, typeName(expectedType), typeName(client), fieldSelector, useAPIServerCache, b.resync),
			NewStore: func() cache.Store {
				return b.createStoreForType(composedMetricGenFuncs, expectedType)
			},
			Start: func(ctx context.Context, sink cache.Store, ns string, excludedNamespaces []string) {
				listWatch := listWatchFunc(client, ns, store.NamespaceExclusionFieldSelector(fieldSelector, excludedNamespaces))
				b.startReflector(ctx, expectedType, sink, listWatch, useAPIServerCache)
			},
		},
	)
	return nil
}

// GenerateStores is used to generate new Metrics Store for Metrics Families
func GenerateStores[T any](
	b *Builder,
	metricFamilies []generator.FamilyGenerator,
	expectedType interface{},
	client T,
	listWatchFunc func(kubeClient T, ns string, fieldSelector string) cache.ListerWatcher,
	useAPIServerCache bool,
) []cache.Store {
	filteredMetricFamilies := generator.FilterFamilyGenerators(b.allowDenyList, metricFamilies)
	composedMetricGenFuncs := generator.ComposeMetricGenFuncs(filteredMetricFamilies)

	isPod := false
	if _, ok := expectedType.(*corev1.Pod); ok {
		isPod = true
	} else if u, ok := expectedType.(*unstructured.Unstructured); ok {
		isPod = u.GetAPIVersion() == "v1" && u.GetKind() == "Pod"
	} else if _, ok := expectedType.(*corev1.ConfigMap); ok {
		configMapStore, err := generateConfigMapStores(b, metricFamilies, useAPIServerCache)
		if err != nil {
			log.Debugf("Defaulting to kube-state-metrics for configmap collection: %v", err)
		} else {
			log.Debug("Using meta.k8s.io API for configmap collection")
			return configMapStore
		}
	}

	if b.namespaces.IsAllNamespaces() {
		store := b.createStoreForType(composedMetricGenFuncs, expectedType)

		if isPod {
			// Pods are handled differently because depending on the configuration
			// they're collected from the API server or the Kubelet.
			handlePodCollection(b, store, client, listWatchFunc, corev1.NamespaceAll, useAPIServerCache)
		} else {
			listWatcher := listWatchFunc(client, corev1.NamespaceAll, b.fieldSelectorFilter)
			b.startReflector(b.ctx, expectedType, store, listWatcher, useAPIServerCache)
		}
		return []cache.Store{store}

	}

	stores := make([]cache.Store, 0, len(b.namespaces))
	for _, ns := range b.namespaces {
		store := b.createStoreForType(composedMetricGenFuncs, expectedType)
		if isPod {
			// Pods are handled differently because depending on the configuration
			// they're collected from the API server or the Kubelet.
			handlePodCollection(b, store, client, listWatchFunc, ns, useAPIServerCache)
		} else {
			listWatcher := listWatchFunc(client, ns, b.fieldSelectorFilter)
			b.startReflector(b.ctx, expectedType, store, listWatcher, useAPIServerCache)
		}
		stores = append(stores, store)
	}

	return stores
}

// GenerateStores is used to generate new Metrics Store for the given metric families
func (b *Builder) GenerateStores(
	metricFamilies []generator.FamilyGenerator,
	expectedType interface{},
	listWatchFunc func(kubeClient clientset.Interface, ns string, fieldSelector string) cache.ListerWatcher,
	useAPIServerCache bool,
	_ int64,
) []cache.Store {
	return GenerateStores(b, metricFamilies, expectedType, b.kubeClient, listWatchFunc, useAPIServerCache)
}

// CustomResourceClientKey computes the key under which a custom resource client
// is registered in the customResourceClients map. It is the fully-qualified GVR
// string, which is group-aware. Keying by resourceName alone (the plural,
// group-less name) is not sufficient because two CRDs can share the same
// Kind/plural across different API groups, in which case they would collide
// onto a single client and the reflectors would receive objects of an
// unexpected GVK. Both the populate side (the ksm check's discoverCustomResources)
// and the lookup side (getCustomResourceClient) must use this function so their
// keys agree. Falls back to resourceName when the GVR cannot be derived,
// matching upstream kube-state-metrics behavior.
func CustomResourceClientKey(resourceName string, expectedType interface{}) string {
	gvr, err := ksmutil.GVRFromType(resourceName, expectedType)
	if err != nil || gvr == nil {
		return resourceName
	}
	return gvr.String()
}

func (b *Builder) getCustomResourceClient(resourceName string, expectedType interface{}) interface{} {
	if client, ok := b.customResourceClients[CustomResourceClientKey(resourceName, expectedType)]; ok {
		return client
	}

	return b.kubeClient
}

// GenerateCustomResourceStoresFunc use to generate new Metrics Store for Metrics Families
func (b *Builder) GenerateCustomResourceStoresFunc(
	resourceName string,
	metricFamilies []generator.FamilyGenerator,
	expectedType interface{},
	listWatchFunc func(kubeClient interface{}, ns string, fieldSelector string) cache.ListerWatcher,
	useAPIServerCache bool,
	_ int64,
) []cache.Store {
	return GenerateStores(b, metricFamilies,
		expectedType,
		b.getCustomResourceClient(resourceName, expectedType),
		listWatchFunc,
		useAPIServerCache,
	)
}

// startReflector creates a Kubernetes client-go reflector with the given
// listWatcher for each given namespace and registers it with the given store.
func (b *Builder) startReflector(
	ctx context.Context,
	expectedType interface{},
	store cache.Store,
	listWatcher cache.ListerWatcher,
	useAPIServerCache bool,
) {
	if useAPIServerCache {
		// Bind lists to the reflector's context: a shared reflector can outlive
		// the check whose builder created it.
		listWatcher = newCacheEnabledListerWatcher(ctx, listWatcher)
	}
	reflector := cache.NewReflector(listWatcher, expectedType, store, b.resync)
	go reflector.Run(ctx.Done())
}

type cacheEnabledListerWatcher struct {
	lw  cache.ListerWatcherWithContext
	rv  string
	ctx context.Context
}

func newCacheEnabledListerWatcher(ctx context.Context, lw cache.ListerWatcher) cache.ListerWatcher {
	return &cacheEnabledListerWatcher{
		ctx: ctx,
		lw:  cache.ToListerWatcherWithContext(lw),
		rv:  "0",
	}
}

// List uses `ResourceVersion` and `ResourceVersionMatch=NotOlderThan` to avoid a quorum from ETCD.
// https://kubernetes.io/docs/reference/using-api/api-concepts/#resource-versions
// The first list will use RV=0, and the subsequent list will use the RV from the previous list.
// The APIServer will return any data more recent than the rv, preferring the latest one.
// The implementation differs from kube-state-metrics that uses rv = 0 for list operations.
// https://github.com/kubernetes/kube-state-metrics/blob/7995d5fd23bcff7ae24ab6849f7c393d262fb025/pkg/watch/watch.go#L77
func (c *cacheEnabledListerWatcher) List(options v1.ListOptions) (runtime.Object, error) {
	options.ResourceVersion = c.rv
	options.ResourceVersionMatch = v1.ResourceVersionMatchNotOlderThan
	res, err := c.lw.ListWithContext(c.ctx, options)
	if err == nil {
		metadataAccessor, err := meta.ListAccessor(res)
		if err != nil {
			return nil, err
		}
		c.rv = metadataAccessor.GetResourceVersion()
	}

	return res, err
}

// Watch simply delegates to the wrapped ListerWatcherWithContext
func (c *cacheEnabledListerWatcher) Watch(options v1.ListOptions) (apiwatch.Interface, error) {
	return c.lw.WatchWithContext(c.ctx, options)
}

func handlePodCollection[T any](b *Builder, store cache.Store, client T, listWatchFunc func(kubeClient T, ns string, fieldSelector string) cache.ListerWatcher, namespace string, useAPIServerCache bool) {
	if b.useWorkloadmetaForPods {
		if b.WorkloadmetaReflector == nil {
			wr, err := newWorkloadmetaReflector(b.workloadmetaStore, b.namespaces)
			if err != nil {
				log.Errorf("Failed to create workloadmetaReflector: %s", err)
				return
			}
			b.WorkloadmetaReflector = &wr
		}

		err := b.WorkloadmetaReflector.addStore(store)
		if err != nil {
			log.Errorf("Failed to add store to workloadmetaReflector: %s", err)
			return
		}

		// The workloadmeta reflector will be started when all stores are added.
		return
	}

	listWatcher := listWatchFunc(client, namespace, b.podFieldSelector())
	b.startReflector(b.ctx, &corev1.Pod{}, store, listWatcher, useAPIServerCache)
}

// unassignedPodsFieldSelector matches pods not yet scheduled to a node.
const unassignedPodsFieldSelector = "spec.nodeName="

// podFieldSelector returns the field selector for pod watches. In
// cluster_unassigned mode the node agents collect scheduled pods from their
// kubelet, so the cluster-side watch must only see unassigned ones. This
// ignores b.fieldSelectorFilter, which is not set in practice.
func (b *Builder) podFieldSelector() string {
	if b.collectOnlyUnassignedPods {
		return unassignedPodsFieldSelector
	}
	return b.fieldSelectorFilter
}

// fieldSelectorFor returns the field selector for a hash-sharded watch of
// groupKind. Pod collectors, including pods_extended, follow the same rule as
// the eager path.
func (b *Builder) fieldSelectorFor(groupKind schema.GroupKind) string {
	if groupKind == (schema.GroupKind{Kind: "Pod"}) {
		return b.podFieldSelector()
	}
	return b.fieldSelectorFilter
}

// configMapGVR is the resource listed through the metadata-only API.
var configMapGVR = schema.GroupVersionResource{Group: "", Version: "v1", Resource: "configmaps"}

// newConfigMapMetadataClient returns a client for the meta.k8s.io API. KSM's
// ConfigMap metrics only read metadata, so listing PartialObjectMetadata
// avoids transferring and decoding ConfigMap data.
func newConfigMapMetadataClient() (metadata.Interface, error) {
	restConfig, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to create in-cluster config for metadata client: %w", err)
	}
	restConfig.UserAgent = fmt.Sprintf("datadog-%s/%s", strings.ReplaceAll(flavor.GetFlavor(), "_", "-"), version.AgentVersion)

	metadataClient, err := metadata.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create metadata client: %w", err)
	}
	return metadataClient, nil
}

// registerConfigMapMetadataFactory registers the ConfigMap collector for
// hash-sharded watches through the metadata-only API, matching the eager path.
// The metadata client type is part of the watch key, so this watch is never
// shared with a full ConfigMap watch.
func registerConfigMapMetadataFactory(
	b *Builder,
	registry *store.FactoryRegistry,
	resourceInfos resourceInfoIndex,
	metricFamilies []generator.FamilyGenerator,
	metadataClient metadata.Interface,
	useAPIServerCache bool,
) error {
	return registerStoreFactory(
		b,
		registry,
		resourceInfos,
		"",
		metricFamilies,
		&corev1.ConfigMap{},
		metadataClient,
		func(client metadata.Interface, ns string, fieldSelector string) cache.ListerWatcher {
			return createConfigMapListWatch(client, configMapGVR, ns, fieldSelector)
		},
		useAPIServerCache,
	)
}

func generateConfigMapStores(
	b *Builder,
	metricFamilies []generator.FamilyGenerator,
	useAPIServerCache bool,
) ([]cache.Store, error) {
	metadataClient, err := newConfigMapMetadataClient()
	if err != nil {
		return nil, err
	}
	gvr := configMapGVR

	filteredMetricFamilies := generator.FilterFamilyGenerators(b.allowDenyList, metricFamilies)
	composedMetricGenFuncs := generator.ComposeMetricGenFuncs(filteredMetricFamilies)

	stores := make([]cache.Store, 0)

	if b.namespaces.IsAllNamespaces() {
		log.Infof("Using NamespaceAll for ConfigMap collection.")
		store := store.NewMetricsStore(composedMetricGenFuncs, "configmap")
		listWatcher := createConfigMapListWatch(metadataClient, gvr, v1.NamespaceAll, "")
		b.startReflector(b.ctx, &corev1.ConfigMap{}, store, listWatcher, useAPIServerCache)
		return []cache.Store{store}, nil
	}

	for _, ns := range b.namespaces {
		store := store.NewMetricsStore(composedMetricGenFuncs, "configmap")
		listWatcher := createConfigMapListWatch(metadataClient, gvr, ns, "")
		b.startReflector(b.ctx, &corev1.ConfigMap{}, store, listWatcher, useAPIServerCache)
		stores = append(stores, store)
	}

	return stores, nil
}

// createConfigMapListWatch lists and watches ConfigMap metadata in namespace.
// A non-empty fieldSelector replaces the one the reflector passes.
func createConfigMapListWatch(metadataClient metadata.Interface, gvr schema.GroupVersionResource, namespace string, fieldSelector string) *cache.ListWatch {
	return &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, options v1.ListOptions) (runtime.Object, error) {
			if fieldSelector != "" {
				options.FieldSelector = fieldSelector
			}
			result, err := metadataClient.Resource(gvr).Namespace(namespace).List(ctx, options)
			if err != nil {
				return nil, err
			}

			configMapList := &corev1.ConfigMapList{}
			for _, item := range result.Items {
				configMapList.Items = append(configMapList.Items, corev1.ConfigMap{
					ObjectMeta: v1.ObjectMeta{
						Name:            item.GetName(),
						Namespace:       item.GetNamespace(),
						UID:             item.GetUID(),
						ResourceVersion: item.GetResourceVersion(),
						Labels:          item.GetLabels(),
						Annotations:     item.GetAnnotations(),
					},
				})
			}

			return configMapList, nil
		},
		WatchFuncWithContext: func(ctx context.Context, options v1.ListOptions) (apiwatch.Interface, error) {
			if fieldSelector != "" {
				options.FieldSelector = fieldSelector
			}
			watcher, err := metadataClient.Resource(gvr).Namespace(namespace).Watch(ctx, options)
			if err != nil {
				return nil, err
			}

			return apiwatch.Filter(watcher, func(event apiwatch.Event) (apiwatch.Event, bool) {
				if event.Object == nil {
					return event, false
				}

				partialObject, ok := event.Object.(*v1.PartialObjectMetadata)
				if !ok {
					return event, false
				}

				configMap := &corev1.ConfigMap{
					ObjectMeta: v1.ObjectMeta{
						Name:            partialObject.GetName(),
						Namespace:       partialObject.GetNamespace(),
						UID:             partialObject.GetUID(),
						ResourceVersion: partialObject.GetResourceVersion(),
						Labels:          partialObject.GetLabels(),
						Annotations:     partialObject.GetAnnotations(),
					},
				}

				event.Object = configMap
				return event, true
			}), nil
		},
	}
}

func (b *Builder) createStoreForType(composedMetricGenFuncs func(interface{}) []metric.FamilyInterface, expectedType interface{}) cache.Store {
	typeName := reflect.TypeOf(expectedType).String()
	metricsStore := store.NewMetricsStore(composedMetricGenFuncs, typeName)

	// Enable callbacks if this resource type is configured for them
	if b.callbackEnabledResources[typeName] {
		metricsStore.EnableCallbacks(b)
	}

	return metricsStore
}
