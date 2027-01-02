// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks && kubeapiserver

package listeners

import (
	"fmt"
	"reflect"
	"sync"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/common/types"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/telemetry"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/log"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	k8stypes "k8s.io/apimachinery/pkg/types"
	infov1 "k8s.io/client-go/informers/core/v1"
	listv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

const (
	kubeEndpointsID   = "endpoints"
	kubeEndpointsName = "kube_endpoints"
	leaderAnnotation  = "control-plane.alpha.kubernetes.io/leader"
)

// KubeEndpointsListener listens to kubernetes endpoints creation
type KubeEndpointsListener struct {
	endpointsInformer  infov1.EndpointsInformer
	endpointsLister    listv1.EndpointsLister
	serviceInformer    infov1.ServiceInformer
	serviceLister      listv1.ServiceLister
	endpoints          map[k8stypes.UID][]*KubeEndpointService
	promInclAnnot      types.PrometheusAnnotations
	newService         chan<- Service
	delService         chan<- Service
	updService         chan<- ServiceUpdate
	targetAllEndpoints bool
	m                  sync.RWMutex
	filterStore        workloadfilter.Component
	telemetryStore     *telemetry.Store

	// events serializes the callbacks that change the cache, so that the events
	// they send reach Autodiscovery in the same order as the cache changes.
	events sync.Mutex
}

// KubeEndpointService represents an endpoint in a Kubernetes Endpoints
type KubeEndpointService struct {
	entity          string
	metadata        *workloadfilter.KubeEndpoint
	tags            []string
	hosts           map[string]string
	ports           []workloadmeta.ContainerPort
	metricsExcluded bool
	globalExcluded  bool
	namespace       string
}

// Make sure KubeEndpointService implements the Service interface
var _ Service = &KubeEndpointService{}

// NewKubeEndpointsListener returns the kube endpoints implementation of the ServiceListener interface
func NewKubeEndpointsListener(options ServiceListernerDeps) (ServiceListener, error) {
	// Using GetAPIClient (no wait) as Client should already be initialized by Cluster Agent main entrypoint before
	ac, err := apiserver.GetAPIClient()
	if err != nil {
		return nil, fmt.Errorf("cannot connect to apiserver: %s", err)
	}

	endpointsInformer := ac.InformerFactory.Core().V1().Endpoints()
	if endpointsInformer == nil {
		return nil, fmt.Errorf("cannot get endpoints informer: %s", err)
	}

	serviceInformer := ac.InformerFactory.Core().V1().Services()
	if serviceInformer == nil {
		return nil, fmt.Errorf("cannot get service informer: %s", err)
	}

	return &KubeEndpointsListener{
		endpoints:          make(map[k8stypes.UID][]*KubeEndpointService),
		endpointsInformer:  endpointsInformer,
		endpointsLister:    endpointsInformer.Lister(),
		serviceInformer:    serviceInformer,
		serviceLister:      serviceInformer.Lister(),
		promInclAnnot:      getPrometheusIncludeAnnotations(),
		targetAllEndpoints: options.Config.IsProviderEnabled(names.KubeEndpointsFileRegisterName),
		filterStore:        options.Filter,
		telemetryStore:     options.Telemetry,
	}, nil
}

// Listen starts watching service and endpoint events
func (l *KubeEndpointsListener) Listen(newSvc, delSvc chan<- Service, updSvc chan<- ServiceUpdate) {
	// setup the I/O channels
	l.newService = newSvc
	l.delService = delSvc
	l.updService = updSvc

	if _, err := l.endpointsInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    l.endpointsAdded,
		DeleteFunc: l.endpointsDeleted,
		UpdateFunc: l.endpointsUpdated,
	}); err != nil {
		log.Errorf("cannot add event handler to endpoints informer: %s", err)
	}

	if _, err := l.serviceInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		UpdateFunc: l.serviceUpdated,
	}); err != nil {
		log.Errorf("cannot add event handler to service informer: %s", err)
	}

	// Initial fill
	endpoints, err := l.endpointsLister.List(labels.Everything())
	if err != nil {
		log.Errorf("Cannot list Kubernetes endpoints: %s", err)
	}
	l.events.Lock()
	defer l.events.Unlock()
	for _, e := range endpoints {
		l.createService(e, true)
	}
}

// Stop is a stub
func (l *KubeEndpointsListener) Stop() {
	// We cannot deregister from the informer
}

func (l *KubeEndpointsListener) endpointsAdded(obj interface{}) {
	l.events.Lock()
	defer l.events.Unlock()

	castedObj, ok := obj.(*v1.Endpoints)
	if !ok {
		log.Errorf("Expected an *v1.Endpoints type, got: %T", obj)
		return
	}
	if isLockForLE(castedObj) {
		// Ignore Endpoints objects used for leader election
		return
	}
	l.createService(castedObj, true)
}

func (l *KubeEndpointsListener) endpointsDeleted(obj interface{}) {
	l.events.Lock()
	defer l.events.Unlock()

	castedObj, ok := obj.(*v1.Endpoints)
	if !ok {
		// It's possible that we got a DeletedFinalStateUnknown here
		deletedState, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			log.Errorf("Received unexpected object: %T", obj)
			return
		}

		castedObj, ok = deletedState.Obj.(*v1.Endpoints)
		if !ok {
			log.Errorf("Expected DeletedFinalStateUnknown to contain *v1.Endpoints, got: %T", deletedState.Obj)
			return
		}
	}
	if isLockForLE(castedObj) {
		// Ignore Endpoints objects used for leader election
		return
	}
	l.removeService(castedObj)
}

func (l *KubeEndpointsListener) endpointsUpdated(old, obj interface{}) {
	l.events.Lock()
	defer l.events.Unlock()

	// Cast the updated object or return on failure
	castedObj, ok := obj.(*v1.Endpoints)
	if !ok {
		log.Errorf("Expected an *v1.Endpoints type, got: %T", obj)
		return
	}
	if isLockForLE(castedObj) {
		// Ignore Endpoints objects used for leader election
		return
	}
	// Cast the old object, consider it an add on cast failure
	castedOld, ok := old.(*v1.Endpoints)
	if !ok {
		log.Errorf("Expected an *v1.Endpoints type, got: %T", old)
		l.createService(castedObj, true)
		return
	}
	if l.endpointsDiffer(castedObj, castedOld) {
		l.updateService(castedObj, true)
	}
}

func (l *KubeEndpointsListener) serviceUpdated(old, obj interface{}) {
	l.events.Lock()
	defer l.events.Unlock()

	// Cast the updated object or return on failure
	castedObj, ok := obj.(*v1.Service)
	if !ok {
		log.Errorf("Expected a *v1.Service type, got: %T", obj)
		return
	}

	// Cast the old object, consider it an add on cast failure
	castedOld, ok := old.(*v1.Service)
	if !ok {
		log.Errorf("Expected a *v1.Service type, got: %T", old)
		l.createService(l.endpointsForService(castedObj), false)
		return
	}

	// Detect if new annotations are added
	if !isServiceAnnotated(castedOld, kubeEndpointsID) && isServiceAnnotated(castedObj, kubeEndpointsID) {
		l.createService(l.endpointsForService(castedObj), false)
	}

	// Detect if prometheus annotations changed
	if l.promInclAnnot.AnnotationsDiffer(castedObj.GetAnnotations(), castedOld.GetAnnotations()) {
		l.createService(l.endpointsForService(castedObj), false)
	}

	// Detect changes of AD labels for standard tags if the Service is annotated
	if isServiceAnnotated(castedObj, kubeEndpointsID) && (standardTagsDigest(castedOld.GetLabels()) != standardTagsDigest(castedObj.GetLabels())) {
		l.updateService(l.endpointsForService(castedObj), false)
	}
}

func (l *KubeEndpointsListener) endpointsForService(service *v1.Service) *v1.Endpoints {
	kendpoints, err := l.endpointsLister.Endpoints(service.Namespace).Get(service.Name)
	if err != nil {
		log.Warnf("Cannot get Kubernetes endpoints - Endpoints services won't be created - error: %s", err)
		return nil
	}

	return kendpoints
}

// endpointsDiffer compares two endpoints to only go forward
// when relevant fields are changed. This logic must be
// updated if more fields are used.
func (l *KubeEndpointsListener) endpointsDiffer(first, second *v1.Endpoints) bool {
	// Quick exit if resversion did not change
	if first.ResourceVersion == second.ResourceVersion {
		return false
	}

	ksvcFirst, err := l.serviceLister.Services(first.Namespace).Get(first.Name)
	if err != nil {
		log.Tracef("Cannot get Kubernetes service: %s", err)
		return true
	}

	ksvcSecond, err := l.serviceLister.Services(second.Namespace).Get(second.Name)
	if err != nil {
		log.Tracef("Cannot get Kubernetes service: %s", err)
		return true
	}

	// AD annotations on the corresponding services
	if isServiceAnnotated(ksvcFirst, kubeEndpointsID) != isServiceAnnotated(ksvcSecond, kubeEndpointsID) {
		return true
	}

	// AD labels - standard tags on the corresponding services
	if standardTagsDigest(ksvcFirst.GetLabels()) != standardTagsDigest(ksvcSecond.GetLabels()) {
		return true
	}

	// Endpoints' own annotations/labels, used for CEL workload-exclude filtering
	if metadataDiffers(first, second) {
		return true
	}

	// Endpoint subsets
	return subsetsDiffer(first, second)
}

// metadataDiffers detects if two objects have different annotations or labels.
func metadataDiffers(first, second metav1.Object) bool {
	return !equality.Semantic.DeepEqual(first.GetAnnotations(), second.GetAnnotations()) ||
		!equality.Semantic.DeepEqual(first.GetLabels(), second.GetLabels())
}

// subsetsDiffer detects if two Endpoints have different subsets.
// The function is separated from endpointsDiffer to facilitate testing.
func subsetsDiffer(first, second *v1.Endpoints) bool {
	return !equality.Semantic.DeepEqual(first.Subsets, second.Subsets)
}

// isEndpointsAnnotated looks for the corresponding service of a kubernetes endpoints object
// and returns true if the service has endpoints annotations, otherwise returns false.
func (l *KubeEndpointsListener) isEndpointsAnnotated(kep *v1.Endpoints) bool {
	ksvc, err := l.serviceLister.Services(kep.Namespace).Get(kep.Name)
	if err != nil {
		log.Tracef("Cannot get Kubernetes service: %s", err)
		return false
	}
	return isServiceAnnotated(ksvc, kubeEndpointsID) || l.promInclAnnot.IsMatchingAnnotations(ksvc.GetAnnotations())
}

func (l *KubeEndpointsListener) shouldIgnore(kep *v1.Endpoints) bool {
	if l.targetAllEndpoints {
		return false
	}

	return !l.isEndpointsAnnotated(kep)
}

func (l *KubeEndpointsListener) createService(kep *v1.Endpoints, checkServiceAnnotations bool) {
	if kep == nil {
		return
	}

	if checkServiceAnnotations && l.shouldIgnore(kep) {
		// Ignore endpoints with no AD annotation on their corresponding service if checkServiceAnnotations
		// Typically we are called with checkServiceAnnotations = false when updates are due to changes on Kube Service object
		return
	}

	// Look for standard tags
	tags, err := l.getStandardTagsForEndpoints(kep)
	if err != nil {
		log.Debugf("Couldn't get standard tags for %s/%s: %v", kep.Namespace, kep.Name, err)
		tags = []string{}
	}

	eps := processEndpoints(kep, tags, l.filterStore)

	l.m.Lock()
	l.endpoints[kep.UID] = eps
	l.m.Unlock()
	telemetryStorePresent := l.telemetryStore != nil

	if telemetryStorePresent {
		l.telemetryStore.WatchedResources.Inc(kubeEndpointsName, telemetry.ResourceKubeService)
	}

	for _, ep := range eps {
		log.Debugf("Creating a new AD service: %s", ep.entity)
		l.newService <- ep
		if telemetryStorePresent {
			l.telemetryStore.WatchedResources.Inc(kubeEndpointsName, telemetry.ResourceKubeEndpoint)
		}
	}
}

func (l *KubeEndpointsListener) updateService(kep *v1.Endpoints, checkServiceAnnotations bool) {
	if kep == nil {
		return
	}

	var eps []*KubeEndpointService
	ignored := checkServiceAnnotations && l.shouldIgnore(kep)
	if !ignored {
		tags, err := l.getStandardTagsForEndpoints(kep)
		if err != nil {
			log.Debugf("Couldn't get standard tags for %s/%s: %v", kep.Namespace, kep.Name, err)
			tags = []string{}
		}
		eps = processEndpoints(kep, tags, l.filterStore)
	}

	l.m.Lock()
	old, found := l.endpoints[kep.UID]
	if ignored {
		delete(l.endpoints, kep.UID)
	} else {
		l.endpoints[kep.UID] = eps
	}
	l.m.Unlock()

	if l.telemetryStore != nil {
		if found {
			l.telemetryStore.WatchedResources.Dec(kubeEndpointsName, telemetry.ResourceKubeService)
		}
		if !ignored {
			l.telemetryStore.WatchedResources.Inc(kubeEndpointsName, telemetry.ResourceKubeService)
		}
		for range old {
			l.telemetryStore.WatchedResources.Dec(kubeEndpointsName, telemetry.ResourceKubeEndpoint)
		}
		for range eps {
			l.telemetryStore.WatchedResources.Inc(kubeEndpointsName, telemetry.ResourceKubeEndpoint)
		}
	}

	sendEndpointsUpdate(l.newService, l.delService, l.updService, old, eps)
}

// sendEndpointsUpdate sends a ServiceUpdate for each service ID found in both
// old and eps, and a deletion or a new service for the others. An IP listed in
// several subsets gives endpoints that share a service ID; Autodiscovery keeps
// the first one it is sent, so only the first endpoint of each ID is used.
func sendEndpointsUpdate(newService, delService chan<- Service, updService chan<- ServiceUpdate, old, eps []*KubeEndpointService) {
	old, eps = firstByServiceID(old), firstByServiceID(eps)
	oldByID := make(map[string]*KubeEndpointService, len(old))
	for _, ep := range old {
		oldByID[ep.GetServiceID()] = ep
	}
	kept := make(map[string]struct{}, len(eps))
	for _, ep := range eps {
		if _, found := oldByID[ep.GetServiceID()]; found {
			kept[ep.GetServiceID()] = struct{}{}
		}
	}

	for _, ep := range old {
		if _, found := kept[ep.GetServiceID()]; !found {
			log.Debugf("Deleting AD service: %s", ep.entity)
			delService <- ep
		}
	}
	for _, ep := range eps {
		if prev, found := oldByID[ep.GetServiceID()]; found {
			log.Debugf("Updating AD service: %s", ep.entity)
			updService <- ServiceUpdate{Old: prev, New: ep}
		} else {
			log.Debugf("Creating a new AD service: %s", ep.entity)
			newService <- ep
		}
	}
}

func firstByServiceID(eps []*KubeEndpointService) []*KubeEndpointService {
	seen := make(map[string]struct{}, len(eps))
	first := make([]*KubeEndpointService, 0, len(eps))
	for _, ep := range eps {
		if _, found := seen[ep.GetServiceID()]; found {
			continue
		}
		seen[ep.GetServiceID()] = struct{}{}
		first = append(first, ep)
	}
	return first
}

// processEndpoints parses a kubernetes Endpoints object
// and returns a slice of KubeEndpointService per endpoint
func processEndpoints(kep *v1.Endpoints, tags []string, filterStore workloadfilter.Component) []*KubeEndpointService {
	var eps []*KubeEndpointService

	filterableEndpoint := workloadfilter.CreateKubeEndpoint(kep.Name, kep.Namespace, kep.GetAnnotations(), kep.GetLabels())
	metricsExcluded := filterStore.GetKubeEndpointAutodiscoveryFilters(workloadfilter.MetricsFilter).IsExcluded(filterableEndpoint)
	globalExcluded := filterStore.GetKubeEndpointAutodiscoveryFilters(workloadfilter.GlobalFilter).IsExcluded(filterableEndpoint)

	for i := range kep.Subsets {
		ports := []workloadmeta.ContainerPort{}
		// Ports
		for _, port := range kep.Subsets[i].Ports {
			ports = append(ports, workloadmeta.ContainerPort{Port: int(port.Port), Name: port.Name})
		}
		// Hosts
		for _, host := range kep.Subsets[i].Addresses {
			// create a separate AD service per host
			ep := &KubeEndpointService{
				entity:   apiserver.EntityForEndpoints(kep.Namespace, kep.Name, host.IP),
				metadata: filterableEndpoint,
				hosts:    map[string]string{"endpoint": host.IP},
				ports:    ports,
				tags: []string{
					"kube_service:" + kep.Name,
					"kube_namespace:" + kep.Namespace,
					"kube_endpoint_ip:" + host.IP,
				},
				metricsExcluded: metricsExcluded,
				globalExcluded:  globalExcluded,
				namespace:       kep.Namespace,
			}
			ep.tags = append(ep.tags, tags...)
			eps = append(eps, ep)
		}
	}
	return eps
}

func (l *KubeEndpointsListener) removeService(kep *v1.Endpoints) {
	if kep == nil {
		return
	}
	l.m.RLock()
	eps, ok := l.endpoints[kep.UID]
	l.m.RUnlock()
	if ok {
		l.m.Lock()
		delete(l.endpoints, kep.UID)
		l.m.Unlock()

		telemetryStorePresent := l.telemetryStore != nil

		if telemetryStorePresent {
			l.telemetryStore.WatchedResources.Dec(kubeEndpointsName, telemetry.ResourceKubeService)
		}

		for _, ep := range eps {
			log.Debugf("Deleting AD service: %s", ep.entity)
			l.delService <- ep
			if telemetryStorePresent {
				l.telemetryStore.WatchedResources.Dec(kubeEndpointsName, telemetry.ResourceKubeEndpoint)
			}
		}
	} else {
		log.Debugf("Entity %s not found, not removing", kep.UID)
	}
}

// isLockForLE returns true if the Endpoints object is used for leader election.
func isLockForLE(kep *v1.Endpoints) bool {
	if kep != nil {
		if _, found := kep.GetAnnotations()[leaderAnnotation]; found {
			return true
		}
	}
	return false
}

// getStandardTagsForEndpoints returns the standard tags defined in the labels
// of the Service that corresponds to a given Endpoints object.
func (l *KubeEndpointsListener) getStandardTagsForEndpoints(kep *v1.Endpoints) ([]string, error) {
	ksvc, err := l.serviceLister.Services(kep.Namespace).Get(kep.Name)
	if err != nil {
		return nil, err
	}
	return getStandardTags(ksvc.GetLabels()), nil
}

// Equal returns whether the two KubeEndpointService are equal
func (s *KubeEndpointService) Equal(o Service) bool {
	s2, ok := o.(*KubeEndpointService)
	if !ok {
		return false
	}

	return s.entity == s2.entity &&
		reflect.DeepEqual(s.tags, s2.tags) &&
		reflect.DeepEqual(s.hosts, s2.hosts) &&
		reflect.DeepEqual(s.ports, s2.ports)
}

// GetServiceID returns the unique entity name linked to that service
func (s *KubeEndpointService) GetServiceID() string {
	return s.entity
}

// GetADIdentifiers returns the service AD identifiers
func (s *KubeEndpointService) GetADIdentifiers() []string {
	return []string{s.entity, string(types.CelEndpointIdentifier)}
}

// GetHosts returns the pod hosts
func (s *KubeEndpointService) GetHosts() (map[string]string, error) {
	if s.hosts == nil {
		return map[string]string{}, nil
	}
	return s.hosts, nil
}

// GetPid is not supported
func (s *KubeEndpointService) GetPid() (int, error) {
	return -1, ErrNotSupported
}

// GetPorts returns the endpoint's ports
func (s *KubeEndpointService) GetPorts() ([]workloadmeta.ContainerPort, error) {
	if s.ports == nil {
		return []workloadmeta.ContainerPort{}, nil
	}
	return s.ports, nil
}

// GetTags retrieves tags
func (s *KubeEndpointService) GetTags() ([]string, error) {
	if s.tags == nil {
		return []string{}, nil
	}
	return s.tags, nil
}

// GetTagsWithCardinality returns the tags with given cardinality.
func (s *KubeEndpointService) GetTagsWithCardinality(_ string) ([]string, error) {
	return s.GetTags()
}

// GetHostname returns nil and an error because port is not supported in Kubelet
func (s *KubeEndpointService) GetHostname() (string, error) {
	return "", ErrNotSupported
}

// IsReady returns if the service is ready
func (s *KubeEndpointService) IsReady() bool {
	return true
}

// HasFilter returns whether the kube endpoint should not collect certain metrics
// due to filtering applied.
func (s *KubeEndpointService) HasFilter(fs workloadfilter.Scope) bool {
	switch fs {
	case workloadfilter.MetricsFilter:
		return s.metricsExcluded
	case workloadfilter.GlobalFilter:
		return s.globalExcluded
	default:
		return false
	}
}

// GetExtraConfig isn't supported
func (s *KubeEndpointService) GetExtraConfig(key string) (string, error) {
	switch key {
	case "namespace":
		return s.namespace, nil
	}
	return "", ErrNotSupported
}

// FilterTemplates filters the given configs based on the service's CEL selector
// and endpoint annotation precedence.
func (s *KubeEndpointService) FilterTemplates(configs map[string]integration.Config) {
	filterTemplatesMatched(s, configs)
	s.filterTemplatesOverriddenChecks(configs)
}

// filterTemplatesOverriddenChecks drops DatadogInstrumentation endpoint
// templates when an endpoint annotation configures the same integration.
func (s *KubeEndpointService) filterTemplatesOverriddenChecks(configs map[string]integration.Config) {
	annotationCheckNames := make(map[string]struct{})
	for _, config := range configs {
		if config.Provider == names.KubeEndpoints || config.Provider == names.KubeEndpointSlices {
			annotationCheckNames[config.Name] = struct{}{}
		}
	}

	for digest, config := range configs {
		if config.Provider != names.KubeEndpointSlicesCR {
			continue
		}
		if _, found := annotationCheckNames[config.Name]; found {
			log.Debugf("Ignoring config from %s: endpoint annotation overrides check %s for service %s",
				config.Source, config.Name, s.GetServiceID())
			delete(configs, digest)
		}
	}
}

// GetFilterableEntity returns the filterable entity of the service
func (s *KubeEndpointService) GetFilterableEntity() workloadfilter.Filterable {
	return s.metadata
}

// GetImageName does nothing
func (s *KubeEndpointService) GetImageName() string {
	return ""
}
