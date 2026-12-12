// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package ksm implements the Kubernetes State Core cluster check.
package ksm

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/samber/lo"
	"go.yaml.in/yaml/v3"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/tools/cache"
	"k8s.io/kube-state-metrics/v2/pkg/allowdenylist"
	"k8s.io/kube-state-metrics/v2/pkg/customresource"
	"k8s.io/kube-state-metrics/v2/pkg/customresourcestate"
	ksmDiscovery "k8s.io/kube-state-metrics/v2/pkg/discovery"
	"k8s.io/kube-state-metrics/v2/pkg/options"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	taggercommon "github.com/DataDog/datadog-agent/comp/core/tagger/common"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/comp/core/tagger/kubetags"
	"github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/ksm/customresources"
	"github.com/DataDog/datadog-agent/pkg/config/helper"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	configUtils "github.com/DataDog/datadog-agent/pkg/config/utils"
	kubestatemetrics "github.com/DataDog/datadog-agent/pkg/kubestatemetrics/builder"
	ksmstore "github.com/DataDog/datadog-agent/pkg/kubestatemetrics/store"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	hostnameUtil "github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clustername"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/retry"
)

const (
	// CheckName is the name of the check
	CheckName               = "kubernetes_state_core"
	maximumWaitForAPIServer = 10 * time.Second

	// createdByKindKey represents the KSM label key created_by_kind
	createdByKindKey = "created_by_kind"
	// createdByNameKey represents the KSM label key created_by_name
	createdByNameKey = "created_by_name"
	// ownerKindKey represents the KSM label key owner_kind
	ownerKindKey = "owner_kind"
	// ownerNameKey represents the KSM label key owner_name
	ownerNameKey = "owner_name"
	// namespaceKey represents the KSM label key namespace
	namespaceKey = "namespace"
	// deploymentKey represents the KSM label key deployment
	deploymentKey = "deployment"
	// statefulSetKey represents the KSM label key statefulset
	statefulSetKey = "statefulset"
	// replicaSetKey represents the KSM label key replicaset
	replicaSetKey = "replicaset"
	// podKey represents the KSM label key pod
	podKey = "pod"
	// uidKey represents the KSM label key uid
	uidKey = "uid"
)

var extendedCollectors = map[string]string{
	"deployments":  "apps/v1, Resource=deployments_extended",
	"replicasets":  "apps/v1, Resource=replicasets_extended",
	"statefulsets": "apps/v1, Resource=statefulsets_extended",
	"daemonsets":   "apps/v1, Resource=daemonsets_extended",
	"jobs":         "batch/v1, Resource=jobs_extended",
	"nodes":        "core/v1, Resource=nodes_extended",
	"pods":         "core/v1, Resource=pods_extended",
}

// DRA resources are enabled like any other resource, by listing them in the
// check's collectors, one name per resource. They are resolved here rather
// than through collectorNameReplacement because their GVR is not a constant:
// the group reached v1 only in Kubernetes 1.34, clusters in the field still
// serve a beta version, and DeviceTaintRule graduated later still (on 1.36,
// claims are at v1 while devicetaintrules is only at v1beta2).
const (
	draResourceClaims   = "resourceclaims"
	draResourceSlices   = "resourceslices"
	draDeviceTaintRules = "devicetaintrules"
)

// splitDRACollectors removes the DRA resource names from collectors and
// returns which of them were requested. Passed through as-is they would name
// no registered store, and WithEnabledResources fails the whole check instance
// on an unknown name -- every KSM metric, not only DRA.
func splitDRACollectors(collectors []string) ([]string, map[string]bool) {
	requested := map[string]bool{}
	remaining := make([]string, 0, len(collectors))
	for _, c := range collectors {
		switch c {
		case draResourceClaims, draResourceSlices, draDeviceTaintRules:
			requested[c] = true
		default:
			remaining = append(remaining, c)
		}
	}
	return remaining, requested
}

// draCollectors returns the store keys for the requested DRA resources the
// cluster serves. They must match the keys the factories register under
// (util.GVRFromType(factory.Name(), factory.ExpectedType())), so each uses the
// version negotiated for that resource: claims and slices share apiVersion,
// devicetaintrules has its own. An empty version means not served.
func draCollectors(requested map[string]bool, apiVersion, taintAPIVersion string) []string {
	var collectors []string
	if apiVersion != "" {
		gv := customresources.DRAGroup + "/" + apiVersion
		for _, r := range []string{draResourceClaims, draResourceSlices} {
			if requested[r] {
				collectors = append(collectors, gv+", Resource="+r)
			}
		}
	}
	if requested[draDeviceTaintRules] && taintAPIVersion != "" {
		collectors = append(collectors, customresources.DRAGroup+"/"+taintAPIVersion+", Resource="+draDeviceTaintRules)
	}
	return collectors
}

// collectorNameReplacement contains a mapping of collector names as they would appear in the KSM config to what
// their new collector name would be. For backwards compatibility.
var collectorNameReplacement = map[string]string{
	"apiservices":               "apiregistration.k8s.io/v1, Resource=apiservices",
	"customresourcedefinitions": "apiextensions.k8s.io/v1, Resource=customresourcedefinitions",
	// verticalpodautoscalers were removed from the built-in KSM metrics in KSM 2.9, and the changes made to
	// the KSM builder in KSM 2.9 result in the detected custom resource store name being different.
	"verticalpodautoscalers": "autoscaling.k8s.io/v1, Resource=verticalpodautoscalers",
	// controllerrevisions are not natively supported by KSM as a collector, so we register it as a custom resource
	"controllerrevisions": "apps/v1, Resource=controllerrevisions",
}

var matchAllCap = regexp.MustCompile("([a-z0-9])([A-Z])")

type podCollectionMode string

const (
	// defaultPodCollection is the default mode where pods are collected from
	// the API server.
	defaultPodCollection podCollectionMode = "default"

	// nodeKubeletPodCollection is the mode where pods are collected from the
	// kubelet.
	//
	// This is meant to be enabled when the check is running on the node agent.
	// This is useful in clusters with a large number of pods where emitting pod
	// metrics from a single instance might be too much and cause performance
	// issues.
	//
	// One thing to note is that when the node agent collects metrics from the
	// kubelet and the cluster agent or cluster check runner collects metrics
	// for other resources, label joins are not supported for pod metrics if the
	// join source is not a pod.
	nodeKubeletPodCollection podCollectionMode = "node_kubelet"

	// clusterUnassignedPodCollection is the mode where pods are collected from
	// the API server but only unassigned pods.
	//
	// This is meant to be enabled when the check is running on the cluster
	// agent or the cluster check runner and "nodeKubeletPodCollection" is
	// enabled on the node agents, because unassigned pods cannot be collected
	// from node agents.
	clusterUnassignedPodCollection podCollectionMode = "cluster_unassigned"

	// clusterAggregatesOnlyPodCollection is the authoritative source for the
	// cluster-aggregate `.total` metric family. It emits only the `.total`
	// aggregators (no per-pod metrics). Meant to run on the cluster-agent or
	// a cluster check runner (same isRunningOnNodeAgent guard as
	// clusterUnassignedPodCollection) — never on a node agent. When a cluster
	// check runner pool exists (a prerequisite for node_kubelet's
	// clusterUnassignedPodCollection companion mode), the check's normal
	// cluster-check dispatch (cluster_check: true in its instance config)
	// assigns this to exactly one runner in that pool, same as any other
	// cluster check; it only falls back to running directly on the
	// cluster-agent if no runner pool exists. Other modes suppress these
	// aggregators so the cluster sees exactly one authoritative source.
	//
	// Pod data is sourced via the same direct API-server reflector mechanism
	// the default/cluster_unassigned modes use — not workloadmeta — to avoid
	// depending on workloadmeta's pod store lifecycle (whether it's running,
	// and whether it's already fully populated) for correctness.
	clusterAggregatesOnlyPodCollection podCollectionMode = "cluster_aggregates_only"
)

// KSMConfig contains the check config parameters
type KSMConfig struct {
	// Collectors defines the resource type collectors.
	// Example: Enable pods and nodes collectors.
	// collectors:
	//   - nodes
	//   - pods
	Collectors []string `yaml:"collectors"`

	// CustomResourceStateMetrics defines the custom resource states metrics
	// https://github.com/kubernetes/kube-state-metrics/blob/main/docs/metrics/extend/customresourcestate-metrics.md
	// Example: Enable custom resource state metrics for CRD mycrd.
	// custom_resource:
	//    spec:
	//      resources:
	//      - groupVersionKind:
	//          group: "datadoghq.com"
	//          kind: "DatadogAgent"
	//          version: "v2alpha1"
	//        metrics:
	//          - name: "custom_metric"
	//            help: "custom_metric"
	//            each:
	//              type: Gauge
	//              gauge:
	//                path: [status, agent, available]
	CustomResource customresourcestate.Metrics `yaml:"custom_resource"`

	// LabelJoins allows adding the tags to join from other KSM metrics.
	// Example: Joining for deployment metrics. Based on:
	// kube_deployment_labels{deployment="kube-dns",label_addonmanager_kubernetes_io_mode="Reconcile"}
	// Use the following config to add the value of label_addonmanager_kubernetes_io_mode as a tag to your KSM
	// deployment metrics.
	// label_joins:
	//   kube_deployment_labels:
	//     labels_to_match:
	//       - deployment
	//     labels_to_get:
	//       - label_addonmanager_kubernetes_io_mode
	LabelJoins map[string]*JoinsConfigWithoutLabelsMapping `yaml:"label_joins"`

	// LabelsAsTags
	// Example:
	// labels_as_tags:
	//   pod:
	//     app: pod_app
	//   node:
	//     app: node_app
	//     team: node_team
	LabelsAsTags map[string]map[string]string `yaml:"labels_as_tags"`

	// AnnotationsAsTags
	// Example:
	// annotations_as_tags:
	//   pod:
	//     app: pod_app
	//   node:
	//     app: node_app
	//     team: node_team
	AnnotationsAsTags map[string]map[string]string `yaml:"annotations_as_tags"`

	// LabelsMapper can be used to translate kube-state-metrics labels to other tags.
	// Example: Adding kube_namespace tag instead of namespace.
	// labels_mapper:
	//   namespace: kube_namespace
	LabelsMapper map[string]string `yaml:"labels_mapper"`

	// DRADeviceClasses restricts DRA collection to claims requesting one of
	// these DeviceClasses. Empty means every claim is counted, including those
	// of non-accelerator drivers. Filtering is by DeviceClass, not driver: the
	// names coincide for NVIDIA but diverge in general. Only meaningful when
	// "resourceclaims" is listed in collectors.
	// Example:
	// dra_device_classes:
	//   - gpu.nvidia.com
	DRADeviceClasses []string `yaml:"dra_device_classes"`

	// Tags contains the list of tags to attach to every metric, event and service check emitted by this integration.
	// It is also enriched in `initTags` with `kube_cluster_name` and global tags.
	// Example:
	// tags:
	//   - env:prod
	//   - zone:eu
	Tags []string `yaml:"tags"`

	// DisableGlobalTags disables adding the global host tags defined via tags/DD_TAG in the Agent config, default false.
	DisableGlobalTags bool `yaml:"disable_global_tags"`

	// Namespaces contains the namespaces from which we collect metrics
	// Example: Enable metric collection for objects in prod and kube-system namespaces.
	// namespaces:
	//   - prod
	//   - kube-system
	Namespaces []string `yaml:"namespaces"`

	// ResyncPeriod is the frequency of resync'ing the metrics cache in seconds, default 5 minutes (kubernetes_informers_resync_period).
	ResyncPeriod int `yaml:"resync_period"`

	// Telemetry enables telemetry check's metrics, default false.
	// Metrics can be found under kubernetes_state.telemetry
	Telemetry bool `yaml:"telemetry"`

	// LeaderSkip forces ignoring the leader election when running the check
	// Can be useful when running the check as cluster check
	LeaderSkip bool `yaml:"skip_leader_election"`

	// Private field containing the label joins configuration built from `LabelJoins`, `LabelsAsTags` and `AnnotationsAsTags`.
	labelJoins map[string]*joinsConfig

	// UseAPIServerCache enables the use of the API server cache for the check
	UseAPIServerCache bool `yaml:"use_apiserver_cache"`

	// PodCollectionMode defines how pods are collected.
	// Accepted values are: "default", "node_kubelet", "cluster_unassigned",
	// and "cluster_aggregates_only".
	PodCollectionMode podCollectionMode `yaml:"pod_collection_mode"`

	// ClusterAggregatesEnabled tells a node_kubelet or cluster_unassigned
	// instance to suppress its .total accumulators, because a dedicated
	// cluster_aggregates_only instance is deployed elsewhere in the cluster as
	// the sole authoritative source. Off by default (legacy behavior). Set by
	// the operator/helm on the suppressing instances alongside that deployment.
	ClusterAggregatesEnabled bool `yaml:"cluster_aggregates_enabled"`
}

// KSMCheck wraps the config and the metric stores needed to run the check
type KSMCheck struct {
	core.CheckBase
	agentConfig model.Config
	instance    *KSMConfig
	// tagCache and hostnameCache keep the tags and the hostnames of the series
	// across runs, so that the aggregator shares them (see stringCache).
	tagCache      stringCache[tagCacheKey]
	hostnameCache stringCache[string]
	// metricNames maps KSM metric names to the Datadog metric names of
	// metricNamesMapper, with their prefix, built once rather than per series.
	metricNames                map[string]string
	allStores                  [][]cache.Store
	telemetry                  *telemetryCache
	tagger                     tagger.Component
	cancel                     context.CancelFunc
	cancelCR                   context.CancelFunc
	crMu                       sync.Mutex
	isCLCRunner                bool
	isRunningOnNodeAgent       bool
	clusterIDTagValue          string
	clusterNameTagValue        string
	clusterNameRFC1123         string
	metricNamesMapper          map[string]string
	metricAggregators          map[string]metricAggregator
	metricTransformers         map[string]metricTransformerFunc
	initRetry                  retry.Retrier
	workloadmetaStore          workloadmeta.Component
	rolloutTracker             *customresources.RolloutTracker
	customResourceDiscoverer   *ksmDiscovery.CRDiscoverer
	namespaceTagsErrorLogLimit *log.Limit
	// Autoscaler tags for the current run, by pod uid and by pod owner, in
	// node_kubelet mode
	podAutoscalerTags      map[string][]string
	podOwnerAutoscalerTags map[podOwner][]string
	// Autoscaler tags cached for the current run, by workload, in the DCA and
	// CLC runners
	workloadAutoscalerTags map[autoscaledWorkload][]string
	// Namespace tags cached for the current run, by namespace
	runNamespaceTags map[string][]string
	// tagsBuffer is the buffer that hostnameAndTags builds the tags of every
	// series in
	tagsBuffer []string
	// infraModeTags is the number of infra mode tags that the sender appends
	// to the tags of every sample
	infraModeTags int
}

type podOwner struct {
	kind      string
	namespace string
	name      string
}

type autoscaledWorkload struct {
	kind      workloadmeta.AutoscalerTargetKind
	namespace string
	name      string
}

// JoinsConfigWithoutLabelsMapping contains the config parameters for label joins
type JoinsConfigWithoutLabelsMapping struct {
	// LabelsToMatch contains the labels that must
	// match the labels of the targeted metric
	LabelsToMatch []string `yaml:"labels_to_match"`

	// LabelsToGet contains the labels we want to get from the targeted metric
	LabelsToGet []string `yaml:"labels_to_get"`

	// GetAllLabels replaces LabelsToGet if enabled
	GetAllLabels bool `yaml:"get_all_labels"`
}

func (jc *JoinsConfigWithoutLabelsMapping) setupGetAllLabels() {
	if jc.GetAllLabels {
		return
	}

	if slices.Contains(jc.LabelsToGet, "*") {
		jc.GetAllLabels = true
		return
	}
}

var labelRegexp *regexp.Regexp

func init() {
	labelRegexp = regexp.MustCompile(`[\/]|[\.]|[\-]`)
}

// Configure prepares the configuration of the KSM check instance
func (k *KSMCheck) Configure(senderManager sender.SenderManager, integrationConfigDigest uint64, config, initConfig integration.Data, source string, provider string) error {
	k.BuildID(integrationConfigDigest, config, initConfig)
	k.agentConfig = pkgconfigsetup.Datadog()

	err := k.CommonConfigure(senderManager, initConfig, config, source, provider)
	if err != nil {
		return err
	}

	err = k.instance.parse(config)
	if err != nil {
		return err
	}

	maps.Copy(k.metricNamesMapper, customresources.GetCustomMetricNamesMapper(k.instance.CustomResource.Spec.Resources))

	// Retrieve cluster name
	k.getClusterName()

	// Retrieve the ClusterID from the cluster-agent
	k.getClusterID()

	// Initialize global tags and check tags
	k.initTags()

	// Prepare label joins
	for _, joinConf := range k.instance.LabelJoins {
		joinConf.setupGetAllLabels()
	}

	k.mergeLabelJoins(defaultLabelJoins())
	k.ensureArgoRolloutLabelJoin()

	// Prepare labels mapper
	k.mergeLabelsMapper(defaultLabelsMapper())

	// Start custom resource discovery if not running in a mode that only
	// consumes pods from workloadmeta (no API discovery needed in those modes).
	if k.instance.usesCustomResourceMetrics() &&
		k.instance.PodCollectionMode != nodeKubeletPodCollection &&
		k.instance.PodCollectionMode != clusterAggregatesOnlyPodCollection {
		k.crMu.Lock()
		if k.cancelCR == nil {
			ctx, cancel := context.WithCancel(context.Background())
			k.customResourceDiscoverer = customresources.StartDiscovery(ctx)
			k.cancelCR = cancel
		}
		k.crMu.Unlock()
	}

	// Retry configuration steps related to API Server in check executions if necessary
	// TODO: extract init configuration attempt function into a struct method
	err = k.initRetry.SetupRetrier(&retry.Config{
		Name:              fmt.Sprintf("%s_%s", CheckName, "configuration"),
		AttemptMethod:     k.buildStores,
		Strategy:          retry.Backoff,
		InitialRetryDelay: k.Interval(),
		MaxRetryDelay:     10 * k.Interval(),
	})
	if err != nil {
		return err
	}

	return nil
}

func (k *KSMCheck) setupLabelsAndAnnotationsAsTagsFunc() {
	metadataAsTags := configUtils.GetMetadataAsTags(pkgconfigsetup.Datadog())

	k.processLabelJoins()
	k.instance.LabelsAsTags = mergeLabelsOrAnnotationAsTags(metadataAsTags.GetResourcesLabelsAsTags(), k.instance.LabelsAsTags, true, k.isRunningOnNodeAgent)
	k.processLabelsAsTags()

	// We need to merge the user-defined annotations as tags with the default annotations first
	mergedAnnotationsAsTags := mergeLabelsOrAnnotationAsTags(k.instance.AnnotationsAsTags, defaultAnnotationsAsTags(), false, k.isRunningOnNodeAgent)
	k.instance.AnnotationsAsTags = mergeLabelsOrAnnotationAsTags(metadataAsTags.GetResourcesAnnotationsAsTags(), mergedAnnotationsAsTags, true, k.isRunningOnNodeAgent)
	k.processAnnotationsAsTags()
}

func (k *KSMCheck) buildStores() error {
	var err error
	builder := kubestatemetrics.New()
	builder.WithUsingAPIServerCache(k.instance.UseAPIServerCache)

	k.configurePodCollection(builder, k.instance.Collectors)

	var collectors []string
	var apiServerClient *apiserver.APIClient
	var resources []*v1.APIResourceList

	switch k.instance.PodCollectionMode {
	case nodeKubeletPodCollection:
		// Pods come from the kubelet, nothing API-server related to set up.
		// This mode runs on every node agent, so it must not collect
		// cluster-scoped resources such as the DRA ones -- each node would
		// report the whole cluster's claims and slices. Those belong to the
		// cluster-side companion instance (cluster_unassigned).
		collectors = []string{"pods"}
		k.setupLabelsAndAnnotationsAsTagsFunc()
	case clusterAggregatesOnlyPodCollection:
		collectors = []string{"pods"}
		k.setupLabelsAndAnnotationsAsTagsFunc()

		// Watch pods directly via the same API-server client mechanism as
		// defaultPodCollection, rather than through workloadmeta.
		apiServerClient, err = apiserver.GetAPIClient()
		if err != nil {
			return err
		}

		err = apiserver.InitializeGlobalResourceTypeCache(apiServerClient.Cl.Discovery())
		if err != nil {
			return err
		}

		builder.WithKubeClient(apiServerClient.InformerCl)
	case defaultPodCollection, clusterUnassignedPodCollection:
		// We can try to get the API Client directly because this code will be retried if it fails
		apiServerClient, err = apiserver.GetAPIClient()
		if err != nil {
			return err
		}

		err = apiserver.InitializeGlobalResourceTypeCache(apiServerClient.Cl.Discovery())
		if err != nil {
			return err
		}

		k.setupLabelsAndAnnotationsAsTagsFunc()

		// Discover resources that are currently available
		resources, err = discoverResources(apiServerClient.Cl.Discovery())
		if err != nil {
			return err
		}

		// Prepare the collectors for the resources specified in the configuration file.
		collectors, err = filterUnknownCollectors(k.instance.Collectors, resources)
		if err != nil {
			return err
		}

		// Enable the KSM default collectors if the config collectors list is empty.
		if len(collectors) == 0 {
			collectors = defaultCollectors()
		}

		builder.WithKubeClient(apiServerClient.InformerCl)
	}

	// Prepare watched namespaces
	namespaces := k.instance.Namespaces

	// Enable the KSM default namespaces if the config namespaces list is empty.
	if len(namespaces) == 0 {
		namespaces = options.DefaultNamespaces
	}

	builder.WithNamespaces(namespaces)
	allowDenyList, err := allowdenylist.New(k.buildAllowedMetricsSet(), options.MetricSet{})
	if err != nil {
		return err
	}

	if err := allowDenyList.Parse(); err != nil {
		return err
	}

	builder.WithFamilyGeneratorFilter(allowDenyList)

	ctx, cancel := context.WithCancel(context.Background())
	builder.WithContext(ctx)

	resyncPeriod := k.instance.ResyncPeriod
	if resyncPeriod == 0 {
		resyncPeriod = pkgconfigsetup.Datadog().GetInt("kubernetes_informers_resync_period")
	}

	builder.WithResync(time.Duration(resyncPeriod) * time.Second)

	builder.WithGenerateStoresFunc(builder.GenerateStores)

	// configure custom resources required for extended features and
	// compatibility across deprecated/removed versions of APIs
	cr := k.discoverCustomResources(apiServerClient, collectors, resources)
	builder.WithGenerateCustomResourceStoresFunc(builder.GenerateCustomResourceStoresFunc)
	builder.WithCustomResourceStoreFactories(cr.factories...)
	builder.WithCustomResourceClients(cr.clients)

	// Enable exposing resource annotations explicitly for kube_<resource>_annotations metadata metrics.
	// Equivalent to configuring --metric-annotations-allowlist.
	// cr.collectors carries the resolved store keys: DRA names from the
	// config (e.g. "devicetaintrules") are already expanded to their full
	// GVR form there, while the local collectors slice still has the short
	// names — the KSM builder validates these keys against store names.
	allowedAnnotations := map[string][]string{}
	for _, collector := range cr.collectors {
		// Any annotation can be used for label joins.
		allowedAnnotations[collector] = []string{"*"}
	}

	builder.WithAllowAnnotations(allowedAnnotations)

	// Enable exposing resource labels explicitly for kube_<resource>_labels metadata metrics.
	// Equivalent to configuring --metric-labels-allowlist.
	allowedLabels := map[string][]string{}
	for _, collector := range cr.collectors {
		// Any label can be used for label joins.
		allowedLabels[collector] = []string{"*"}
	}

	if err = builder.WithAllowLabels(allowedLabels); err != nil {
		cancel()
		return err
	}

	if err := builder.WithEnabledResources(cr.collectors); err != nil {
		cancel()
		return err
	}

	// Register event callbacks before building stores
	eventCallbacks := k.getEventCallbacks()

	var callbackResourceTypes []string
	for resourceType, config := range eventCallbacks {
		builder.RegisterStoreEventCallback(resourceType, config.EventType, config.Handler)
		callbackResourceTypes = append(callbackResourceTypes, resourceType)
	}

	// Configure builder to enable callbacks for specific resource types
	builder.WithCallbacksForResources(callbackResourceTypes)

	// Start the collection process
	k.allStores = builder.BuildStores()

	// Cancel the old reflectors after the new store is created. Cancelling the
	// old context ensures previous reflectors release their resources.
	if k.cancel != nil {
		k.cancel()
	}
	k.cancel = cancel

	return nil
}

func discoverResources(client discovery.DiscoveryInterface) ([]*v1.APIResourceList, error) {
	_, resources, err := client.ServerGroupsAndResources()
	if err != nil {
		if !discovery.IsGroupDiscoveryFailedError(err) {
			return nil, fmt.Errorf("unable to perform resource discovery: %s", err)
		}

		for group, apiGroupErr := range err.(*discovery.ErrGroupDiscoveryFailed).Groups {
			log.Warnf("unable to perform resource discovery for group %s: %s", group, apiGroupErr)
		}
	}
	return resources, nil
}

func filterUnknownCollectors(collectors []string, resources []*v1.APIResourceList) ([]string, error) {
	resourcesSet := make(map[string]struct{}, len(collectors))
	for _, resourceList := range resources {
		for _, resource := range resourceList.APIResources {
			resourcesSet[resource.Name] = struct{}{}
		}
	}

	filteredCollectors := make([]string, 0, len(collectors))
	for i := range collectors {
		if _, ok := resourcesSet[collectors[i]]; ok {
			if _, okRepl := collectorNameReplacement[collectors[i]]; okRepl {
				filteredCollectors = append(filteredCollectors, collectorNameReplacement[collectors[i]])
			} else {
				filteredCollectors = append(filteredCollectors, collectors[i])
			}
		} else {
			log.Warnf("resource %v is unknown and will not be collected", collectors[i])
		}
	}
	return filteredCollectors, nil
}

func (c *KSMConfig) parse(data []byte) error {
	return yaml.Unmarshal(data, c)
}

func (c *KSMConfig) usesCustomResourceMetrics() bool {
	return len(c.CustomResource.Spec.Resources) > 0
}

type customResources struct {
	collectors []string
	factories  []customresource.RegistryFactory
	clients    map[string]interface{}
}

func (k *KSMCheck) discoverCustomResources(c *apiserver.APIClient, collectors []string, resources []*v1.APIResourceList) customResources {
	// automatically add extended collectors if their standard ones are
	// enabled
	for _, c := range collectors {
		if extended, ok := extendedCollectors[c]; ok {
			collectors = append(collectors, extended)
		}
	}

	// DRA names are resolved below, against the versions the cluster serves;
	// see splitDRACollectors for why they cannot stay in the list as-is.
	collectors, draRequested := splitDRACollectors(collectors)

	if k.instance.PodCollectionMode == nodeKubeletPodCollection {
		// collectors is always just "pods" here (see Configure): this mode
		// runs per node and leaves cluster-scoped resources, DRA included, to
		// the cluster-side instance.
		return customResources{
			collectors: collectors,
			factories: []customresource.RegistryFactory{
				customresources.NewExtendedPodFactoryForKubelet(),
			},
		}
	}

	if k.instance.PodCollectionMode == clusterAggregatesOnlyPodCollection {
		// Enable ONLY the extended pod store — it produces the 4
		// owner-tagged source metrics for the .total family. Deliberately
		// omit the plain "pods" collector so the standard pod store (~54
		// per-pod generators, all discarded by processMetrics in this mode)
		// is never built or watched. extendedCollectors["pods"] is
		// "core/v1, Resource=pods_extended", the exact key
		// WithCustomResourceStoreFactories registers NewExtendedPodFactory
		// under (util.GVRFromType("pods_extended", *v1.Pod)), so BuildStores
		// finds and builds it. Returning nil collectors instead would build
		// neither store and make .total disappear.
		return customResources{
			collectors: []string{extendedCollectors["pods"]},
			factories: []customresource.RegistryFactory{
				customresources.NewExtendedPodFactory(c),
			},
		}
	}

	// extended resource collectors always have a factory registered
	factories := []customresource.RegistryFactory{
		customresources.NewExtendedJobFactory(c),
		customresources.NewCustomResourceDefinitionFactory(c),
		customresources.NewAPIServiceFactory(c),
		customresources.NewExtendedNodeFactory(c),
		customresources.NewExtendedPodFactory(c),
		customresources.NewVerticalPodAutoscalerFactory(c),
		customresources.NewDeploymentRolloutFactory(c, k.rolloutTracker),
		customresources.NewReplicaSetRolloutFactory(c, k.rolloutTracker),
		customresources.NewStatefulSetRolloutFactory(c, k.rolloutTracker),
		customresources.NewDaemonSetRolloutFactory(c, k.rolloutTracker),
		customresources.NewControllerRevisionRolloutFactory(c, k.rolloutTracker),
	}

	// Register a DRA factory only for a resource that was both requested and
	// is served at a version this code understands. Anything else would enable
	// a store with no factory behind it. A name for a resource the cluster does
	// not serve at all never reaches here: filterUnknownCollectors drops it.
	if len(draRequested) > 0 {
		draAPIVersion := customresources.DRAAPIVersion(resources)
		draTaintAPIVersion := customresources.DeviceTaintRuleAPIVersion(resources)

		if draAPIVersion == "" && (draRequested[draResourceClaims] || draRequested[draResourceSlices]) {
			log.Infof("resourceclaims/resourceslices are listed in collectors but this cluster serves no known %s API version (supported: %s); skipping them", customresources.DRAGroup, strings.Join(customresources.DRASupportedVersions(), ", "))
		}
		if draAPIVersion != "" && draRequested[draResourceClaims] {
			factories = append(factories, customresources.NewResourceClaimFactory(c, draAPIVersion, k.instance.DRADeviceClasses))
		}
		if draAPIVersion != "" && draRequested[draResourceSlices] {
			factories = append(factories, customresources.NewResourceSliceFactory(c, draAPIVersion))
		}
		if draRequested[draDeviceTaintRules] {
			if draTaintAPIVersion != "" {
				factories = append(factories, customresources.NewDeviceTaintRuleFactory(c, draTaintAPIVersion))
			} else {
				log.Infof("devicetaintrules is listed in collectors but this cluster serves no known %s version of it (stable in Kubernetes 1.37); skipping it", customresources.DRAGroup)
			}
		}
		collectors = lo.Uniq(append(collectors, draCollectors(draRequested, draAPIVersion, draTaintAPIVersion)...))
	}

	collectors, replacementFactories := manageResourcesReplacement(c, collectors, resources)
	factories = append(factories, replacementFactories...)

	// hpav2Factory (registered above via manageResourcesReplacement) only
	// runs when the cluster serves autoscaling/v2beta2 but not
	// autoscaling/v2. On clusters that serve autoscaling/v2, the upstream
	// KSM generator handles HPAs directly and never gets the ownerRef
	// enrichment, so add it here as an always-on extended collector,
	// mirroring NewExtendedPodFactory.
	if apiResourceAvailable(resources, "autoscaling/v2", "HorizontalPodAutoscaler") {
		factories = append(factories, customresources.NewExtendedHorizontalPodAutoscalerFactory(c))
		collectors = lo.Uniq(append(collectors, "autoscaling/v2, Resource=horizontalpodautoscalers_extended"))
	}

	clients := make(map[string]interface{}, len(factories))
	for _, f := range factories {
		client, _ := f.CreateClient(nil)
		// Key by the group-aware GVR string (see CustomResourceClientKey) so
		// that resources sharing a plural across API groups do not collide.
		clients[kubestatemetrics.CustomResourceClientKey(f.Name(), f.ExpectedType())] = client
	}

	if k.instance.usesCustomResourceMetrics() {
		customResourceFactories := customresources.GetCustomResourceFactories(k.customResourceDiscoverer, k.instance.CustomResource, c)
		customResourceClients, customResourceCollectors := customresources.GetCustomResourceClientsAndCollectors(customResourceFactories, c)

		collectors = lo.Uniq(append(collectors, customResourceCollectors...))
		maps.Copy(clients, customResourceClients)
		factories = append(factories, customResourceFactories...)
	}

	return customResources{
		collectors: collectors,
		clients:    clients,
		factories:  factories,
	}
}

// manageResourcesReplacement supports older k8s versions that only serve
// resources at an API version that is no longer supported in KSM. It returns
// the factories of the stores replacing the KSM built-in ones for those
// resources, and collectors with the built-in store names replaced by the
// replacement store keys.
func manageResourcesReplacement(c *apiserver.APIClient, collectors []string, resources []*v1.APIResourceList) ([]string, []customresource.RegistryFactory) {
	resourceReplacements := []struct {
		kind               string
		groupVersion       string // served version supported by KSM
		legacyGroupVersion string // served version supported by the replacement factory
		newFactory         func(c *apiserver.APIClient) customresource.RegistryFactory
	}{
		{"CronJob", "batch/v1", "batch/v1beta1", customresources.NewCronJobV1Beta1Factory},
		{"PodDisruptionBudget", "policy/v1", "policy/v1beta1", customresources.NewPodDisruptionBudgetV1Beta1Factory},
		{"HorizontalPodAutoscaler", "autoscaling/v2", "autoscaling/v2beta2", customresources.NewHorizontalPodAutoscalerV2Beta2Factory},
	}

	var factories []customresource.RegistryFactory
	for _, r := range resourceReplacements {
		if apiResourceAvailable(resources, r.groupVersion, r.kind) || !apiResourceAvailable(resources, r.legacyGroupVersion, r.kind) {
			// either the KSM built-in store supports this resource, or the
			// replacement store wouldn't support it either
			continue
		}

		factory := r.newFactory(c)
		factories = append(factories, factory)
		// The replacement store is registered under its group/version
		// qualified key (see util.GVRFromType), not under the name of the
		// built-in store, which is the factory name. It must be enabled under
		// that key, otherwise KSM builds the built-in store, for an API
		// version that isn't served.
		collectors = lo.Replace(collectors, factory.Name(), kubestatemetrics.CustomResourceClientKey(factory.Name(), factory.ExpectedType()), -1)
	}

	return collectors, factories
}

// apiResourceAvailable reports whether the given kind is served under the
// given group/version, per cluster discovery.
func apiResourceAvailable(resources []*v1.APIResourceList, groupVersion, kind string) bool {
	for _, resource := range resources {
		if resource.GroupVersion != groupVersion {
			continue
		}
		for _, apiResource := range resource.APIResources {
			if apiResource.Kind == kind {
				return true
			}
		}
	}
	return false
}

// shouldDropForMetadata reports whether name is a metadata-only metric.
// Metadata metrics are useful for label joins but shouldn't be submitted unless they're customresource metrics.
func shouldDropForMetadata(name string) bool {
	if strings.HasPrefix(name, "kube_customresource") {
		return false
	}
	return strings.HasSuffix(name, "_labels") || strings.HasSuffix(name, "_info") || strings.HasSuffix(name, "_status_reason")
}

// Run runs the KSM check
func (k *KSMCheck) Run() error {
	if err := k.initRetry.TriggerRetry(); err != nil {
		return err.LastTryError
	}

	// Check if the custom resource discoverer was updated and rebuild KSM if needed
	// Only check if discoverer was initialized (not in node_kubelet mode)
	k.crMu.Lock()
	discoverer := k.customResourceDiscoverer
	k.crMu.Unlock()
	if discoverer != nil {
		wasUpdated := false
		discoverer.SafeRead(func() {
			wasUpdated = discoverer.WasUpdated
		})

		if wasUpdated {
			if err := k.buildStores(); err != nil {
				log.Errorf("Failed to rebuild KSM: %v", err)
			}
			discoverer.SafeWrite(func() {
				discoverer.WasUpdated = false
			})
		}
	}

	// this check uses a "raw" sender, for better performance.  That requires
	// careful consideration of uses of this sender.  In particular, the `tags
	// []string` arguments must not be used after they are passed to the sender
	// methods, as they may be mutated in-place.
	sender, err := k.GetRawSender()
	if err != nil {
		return err
	}

	// Normally the sender is kept for the lifetime of the check.
	// But as `SetCheckCustomTags` is cheap and `k.instance.Tags` is immutable
	// It's fast and safe to set it after we get the sender.
	sender.SetCheckCustomTags(k.instance.Tags)

	// Do not fallback to the Agent hostname if the hostname corresponding to the KSM metric is unknown
	// Note that by design, some metrics cannot have hostnames (e.g kubernetes_state.pod.unschedulable)
	sender.DisableDefaultHostname(true)

	// If KSM is running in the node agent, and it's configured to collect only
	// pods and from the node agent, we don't need to run leader election,
	// because each node agent is responsible for collecting its own pods.
	podsFromKubeletInNodeAgent := k.isRunningOnNodeAgent && k.instance.PodCollectionMode == nodeKubeletPodCollection

	// If the check is configured as a cluster check, the cluster check worker needs to skip the leader election section.
	// we also do a safety check for dedicated runners to avoid trying the leader election
	if (!k.isCLCRunner || !k.instance.LeaderSkip) && !podsFromKubeletInNodeAgent {
		// Only run if Leader Election is enabled.
		if !pkgconfigsetup.Datadog().GetBool("leader_election") {
			return log.Error("Leader Election not enabled. The cluster-agent will not run the kube-state-metrics core check.")
		}

		leader, errLeader := cluster.RunLeaderElection()
		if errLeader != nil {
			if errLeader == apiserver.ErrNotLeader {
				log.Debugf("Not leader (leader is %q). Skipping the kube-state-metrics core check", leader)
				return nil
			}

			_ = k.Warn("Leader Election error. Not running the kube-state-metrics core check.")
			return err
		}

		log.Tracef("Current leader: %q, running kube-state-metrics core check", leader)
	}

	defer sender.Commit()
	// Only the runs that commit end a run of the caches, like they end one of
	// the aggregator contexts: a run that isn't the leader keeps them, as the
	// aggregator keeps its contexts.
	defer k.endStringCachesRun()
	// The namespace and autoscaler tags are cached for the stores of this run
	// only
	defer k.resetRunCaches()

	labelJoiner := newLabelJoiner(k.instance.labelJoins)
	for _, stores := range k.allStores {
		for _, store := range stores {
			var metricsStore *ksmstore.MetricsStore
			if ms, ok := store.(*ksmstore.MetricsStore); ok {
				metricsStore = ms
			}

			if metricsStore != nil {
				metrics := metricsStore.Push(k.familyFilter, k.metricFilter)
				labelJoiner.insertFamilies(metrics)
			}
		}
	}

	currentTime := time.Now()
	for _, stores := range k.allStores {
		for _, store := range stores {
			var metricsStore *ksmstore.MetricsStore
			if ms, ok := store.(*ksmstore.MetricsStore); ok {
				metricsStore = ms
			}

			if metricsStore != nil {
				metrics := metricsStore.Push(ksmstore.GetAllFamilies, ksmstore.GetAllMetrics)
				k.processMetrics(sender, metrics, labelJoiner, currentTime)
				k.processTelemetry(metrics)
			}
		}
	}

	k.sendTelemetry(sender)

	return nil
}

// Cancel is called when the check is unscheduled, it stops the informers used by the metrics store
func (k *KSMCheck) Cancel() {
	log.Infof("Shutting down informers used by the check '%s'", k.ID())
	if k.cancel != nil {
		k.cancel()
	}
	k.crMu.Lock()
	if k.cancelCR != nil {
		log.Infof("Shutting down custom resource informers")
		k.cancelCR()
		k.cancelCR = nil
	}
	k.crMu.Unlock()
}

// processMetrics attaches tags and forwards metrics to the aggregator
func (k *KSMCheck) processMetrics(sender sender.Sender, metrics map[string][]ksmstore.DDMetricsFam, labelJoiner *labelJoiner, now time.Time) {
	// Suppress .total accumulation on the per-node instances that would otherwise
	// collide, but only when the instance sets cluster_aggregates_enabled: true:
	//   - node_kubelet      (per-node agents — same reduced-tag gauge collides across nodes)
	//   - cluster_unassigned (CLC runner — partial view, would emit an incomplete .total)
	// default mode is intentionally excluded: a single full-pod check is already the
	// authoritative source for .total (no collision), so it must stay unaffected (design goal #5).
	//
	// Turning this on also starts the DCA's cluster_aggregates_only reflector
	// warmup in the same window these instances start suppressing — there is no
	// clean "DCA serving first, then nodes go quiet" handoff. Expect a brief
	// (seconds-scale) window at flag-flip where .total is absent, then correct.
	// The flag is a config signal, not a live DCA health check. While it is off
	// (the default), nodes fall back to the pre-fix under-reported emission
	// rather than going silent.
	suppressClusterAggregates := (k.instance.PodCollectionMode == nodeKubeletPodCollection ||
		k.instance.PodCollectionMode == clusterUnassignedPodCollection) &&
		k.instance.ClusterAggregatesEnabled
	// In cluster_aggregates_only mode, the check emits only the .total family
	// (via aggregator flush). Skip per-pod transformer/mapper dispatch to avoid
	// double-emission of per-pod metrics already produced by node-agents.
	aggregatesOnly := k.instance.PodCollectionMode == clusterAggregatesOnlyPodCollection
	k.podAutoscalerTags, k.podOwnerAutoscalerTags = nil, nil
	if k.isRunningOnNodeAgent && k.instance.PodCollectionMode == nodeKubeletPodCollection && k.workloadmetaStore != nil {
		k.podAutoscalerTags, k.podOwnerAutoscalerTags = autoscalerTagsFromPods(k.workloadmetaStore.ListKubernetesPods())
	}
	for _, metricsList := range metrics {
		for _, metricFamily := range metricsList {
			if suppressClusterAggregates && isClusterAggregateSourceMetric(metricFamily.Name) {
				continue
			}
			// In cluster_aggregates_only mode accumulate only the four .total source
			// metrics. Accumulating other aggregators (e.g. pod.count) would double-count
			// with node-agents which already emit those metrics individually.
			if aggregatesOnly && !isClusterAggregateSourceMetric(metricFamily.Name) {
				continue
			}
			// First check for aggregator, because the check use _labels metrics to aggregate values.
			if aggregator, found := k.metricAggregators[metricFamily.Name]; found {
				for _, m := range metricFamily.ListMetrics {
					aggregator.accumulate(m)
				}
				// Some metrics can be aggregated and consumed as-is or by a transformer.
				// So, let’s continue the processing.
			}
			if aggregatesOnly {
				continue
			}
			if transform, found := k.metricTransformers[metricFamily.Name]; found {
				lMapperOverride := labelsMapperOverride(metricFamily.Name)
				for _, m := range metricFamily.ListMetrics {
					hostname, tagList := k.hostnameAndTags(metricFamily.Name, m.Labels, labelJoiner, lMapperOverride)
					transform(sender, metricFamily.Name, m, hostname, tagList, now)
				}
				continue
			}
			if ddname, found := k.ddMetricName(metricFamily.Name); found {
				lMapperOverride := labelsMapperOverride(metricFamily.Name)
				for _, m := range metricFamily.ListMetrics {
					hostname, tagList := k.hostnameAndTags(metricFamily.Name, m.Labels, labelJoiner, lMapperOverride)
					sender.Gauge(ddname, m.Val, hostname, tagList)
				}
				continue
			}
			if _, found := k.metricAggregators[metricFamily.Name]; found {
				continue
			}
			if shouldDropForMetadata(metricFamily.Name) {
				// metadata metrics are only used by the check for label joins
				// they shouldn't be forwarded to Datadog unless they're customresource metrics
				continue
			}
			// ignore the metric if it doesn't have a transformer
			// or if it isn't mapped to a datadog metric name
			if log.ShouldLog(log.TraceLvl) {
				log.Tracef("KSM metric '%s' is unknown for the check, ignoring it", metricFamily.Name)
			}
		}
	}
	for _, aggregator := range k.metricAggregators {
		aggregator.flush(sender, k, labelJoiner)
	}
}

// hostnameAndTags returns the tags and the hostname for a metric based on the metric name and labels and the check configuration.
//
// This function must always return a "fresh" slice of tags, that will not be accessed after return.
func (k *KSMCheck) hostnameAndTags(metricName string, labels ksmstore.Labels, labelJoiner *labelJoiner, lMapperOverride map[string]string) (string, []string) {
	hostname := ""

	// The tags are built in a buffer reused for every series, then copied into
	// a slice of their size, so that their number doesn't have to be predicted
	tagList := k.tagsBuffer[:0]
	var owner seriesOwner

	for key, value := range labels.All() {
		tagList, hostname = k.appendLabelTag(tagList, hostname, &owner, key, value, lMapperOverride)
	}
	// apply label joins
	for _, leaf := range labelJoiner.matchingLeaves(labels) {
		joined := k.leafTags(labelJoiner, leaf, lMapperOverride)
		if joined == nil {
			for _, label := range leaf.labelsToAdd {
				tagList, hostname = k.appendLabelTag(tagList, hostname, &owner, label.key, label.value, lMapperOverride)
			}
			continue
		}
		tagList = append(tagList, joined.tags...)
		if joined.hostname != "" {
			hostname = joined.hostname
		}
		if joined.hasOwnerLabels {
			for _, label := range leaf.labelsToAdd {
				owner.record(label.key, label.value)
			}
		}
	}

	tagList, deploymentName := k.appendOwnerTags(tagList, owner.kind, owner.name)

	if owner.isArgoRollout && deploymentName != "" {
		tagList = append(tagList, k.cachedTag(tags.KubeArgoRollout, deploymentName))
	}

	tagList = append(tagList, k.namespaceTags(owner.namespace)...)

	if k.isRunningOnNodeAgent && k.instance.PodCollectionMode == nodeKubeletPodCollection {
		// Node agents don't have autoscaled workload entities, but they have
		// the autoscaler kinds of their pods in workloadmeta
		if uid := labels.Get(uidKey); uid != "" {
			tagList = append(tagList, k.podAutoscalerTags[uid]...)
		} else {
			// Aggregated series have no uid. They get the tags of their owner.
			tagList = append(tagList, k.podOwnerAutoscalerTags[podOwner{kind: owner.kind, namespace: owner.namespace, name: owner.name}]...)
		}
	} else if owner.namespace != "" {
		var workloads [2]autoscaledWorkload // To avoid an allocation on every call
		for _, workload := range autoscaledWorkloads(workloads[:0], metricName, labels, owner.namespace, owner.kind, owner.name, owner.isArgoRollout) {
			tagList = append(tagList, k.autoscaledWorkloadTags(workload)...)
		}
	}

	k.tagsBuffer = tagList
	// With room for the check tags and the infra mode tag that the sender
	// appends in place, so that it doesn't grow the slice
	return hostname, append(make([]string, 0, len(tagList)+len(k.instance.Tags)+k.infraModeTags), tagList...)
}

// seriesOwner holds the labels of a series that lead to tags other than theirs.
type seriesOwner struct {
	namespace, kind, name string
	isArgoRollout         bool
}

// record records the label key=value in owner if it is one of its labels. It
// reports whether it is, and whether the label has a tag of its own: only the
// namespace has both.
func (owner *seriesOwner) record(key, value string) (recorded, tagged bool) {
	switch key {
	case createdByKindKey, ownerKindKey:
		owner.kind = value
	case createdByNameKey, ownerNameKey:
		owner.name = value
	case argoRolloutLabelName:
		owner.isArgoRollout = value != ""
	case namespaceKey:
		owner.namespace = value
		return true, true
	default:
		return false, true
	}
	// The other labels of the owner only lead to the owner tags
	return true, false
}

// appendLabelTag appends to tagList the tag of the label key=value, unless it
// only leads to the owner tags, and records it in owner if it is one of its
// labels. It returns tagList along with the hostname of the series, which the
// label sets when it is a host or a node.
func (k *KSMCheck) appendLabelTag(tagList []string, hostname string, owner *seriesOwner, key, value string, lMapperOverride map[string]string) ([]string, string) {
	if _, tagged := owner.record(key, value); tagged {
		return k.appendTag(tagList, hostname, key, value, lMapperOverride)
	}
	return tagList, hostname
}

// appendTag appends to tagList the tag of the label key=value. It returns
// tagList along with the hostname of the series, which the label sets when it
// is a host or a node.
func (k *KSMCheck) appendTag(tagList []string, hostname string, key, value string, lMapperOverride map[string]string) ([]string, string) {
	tag, hostTag := k.buildTag(key, value, lMapperOverride)
	if hostTag != "" {
		hostname = k.hostname(hostTag)
	}
	return append(tagList, tag), hostname
}

// leafTags returns what the labels to add of leaf lead to, or nil when the
// series has to build their tags itself. It is the same for all the series that
// match leaf, so it is built once and kept in leaf: the label joiner is rebuilt
// on every run, and all its metrics are inserted before the series are
// processed. It is built again only for a series with another labels mapper
// override.
//
// It is kept from the second series that matches leaf on: keeping the tag of a
// single label, or the tags of a leaf that a single series matches, would take
// more memory than it saves time.
func (k *KSMCheck) leafTags(lj *labelJoiner, leaf *joinLeaf, lMapperOverride map[string]string) *joinedTags {
	joined := leaf.joined
	switch {
	case len(leaf.labelsToAdd) <= 1:
		return nil
	case joined == nil:
		leaf.joined = &matchedOnce
		return nil
	}
	built := joined != &matchedOnce
	if built && sameMap(joined.lMapperOverride, lMapperOverride) {
		return joined
	}

	// The tags built for another override are overwritten: which labels have a
	// tag doesn't depend on it, so the new ones take exactly their place.
	var tags []string
	if built {
		tags = joined.tags[:0]
	} else {
		joined = lj.joined.one()
		leaf.joined = joined
		tags = lj.tags.next(len(leaf.labelsToAdd))
	}
	hostname, hasOwnerLabels := "", false
	var owner seriesOwner
	for _, label := range leaf.labelsToAdd {
		recorded, tagged := owner.record(label.key, label.value)
		hasOwnerLabels = hasOwnerLabels || recorded
		if tagged {
			tags, hostname = k.appendTag(tags, hostname, label.key, label.value, lMapperOverride)
		}
	}
	if !built {
		tags = lj.tags.done(tags)
	}
	*joined = joinedTags{lMapperOverride: lMapperOverride, tags: tags, hostname: hostname, hasOwnerLabels: hasOwnerLabels}
	return joined
}

// sameMap reports whether a and b are the same map, rather than equal maps.
func sameMap(a, b map[string]string) bool {
	return reflect.ValueOf(a).UnsafePointer() == reflect.ValueOf(b).UnsafePointer()
}

// resetRunCaches drops the namespace and autoscaler tags cached for a run, and
// the tags that the buffer of hostnameAndTags still refers to.
func (k *KSMCheck) resetRunCaches() {
	k.runNamespaceTags, k.workloadAutoscalerTags = nil, nil
	clear(k.tagsBuffer[:cap(k.tagsBuffer)])
}

// namespaceTags returns the tags of the namespace from the tagger, which copies
// them. They are cached for the run, because many series belong to the same
// namespace.
func (k *KSMCheck) namespaceTags(namespace string) []string {
	if namespace == "" {
		return nil
	}
	if namespaceTags, found := k.runNamespaceTags[namespace]; found {
		return namespaceTags
	}

	namespaceTags, err := k.tagger.Tag(types.NewEntityID(types.KubernetesMetadata, string(util.GenerateKubeMetadataEntityID("", "namespaces", "", namespace))), types.LowCardinality)
	if err != nil {
		if k.namespaceTagsErrorLogLimit.ShouldLog() {
			log.Errorf("failed to get namespace tags for %q from tagger: %v", namespace, err)
		}
		// Not cached: the next series of the namespace tries again
		return nil
	}

	if k.runNamespaceTags == nil {
		k.runNamespaceTags = make(map[string][]string)
	}
	k.runNamespaceTags[namespace] = namespaceTags
	return namespaceTags
}

// autoscaledWorkloadTags returns the autoscaler tags of the workload. They are
// cached for the run, because many series belong to the same workload.
func (k *KSMCheck) autoscaledWorkloadTags(workload autoscaledWorkload) []string {
	if autoscalerTags, found := k.workloadAutoscalerTags[workload]; found {
		return autoscalerTags
	}

	entityID := taggercommon.BuildAutoscaledWorkloadEntityID(workloadmeta.AutoscalerTarget{
		Kind:      workload.kind,
		Namespace: workload.namespace,
		Name:      workload.name,
	})
	// A missing entity means no autoscaler and returns no tags. That's cached
	// too, so workloads without autoscalers are also looked up once per run.
	autoscalerTags, _ := k.tagger.Tag(entityID, types.LowCardinality)

	if k.workloadAutoscalerTags == nil {
		k.workloadAutoscalerTags = make(map[autoscaledWorkload][]string)
	}
	k.workloadAutoscalerTags[workload] = autoscalerTags
	return autoscalerTags
}

func autoscalerKindTags(kinds []workloadmeta.AutoscalerKind) []string {
	autoscalerTags := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		autoscalerTags = append(autoscalerTags, tags.KubeAutoscalerKind+":"+string(kind))
	}
	return autoscalerTags
}

// autoscalerTagsFromPods returns the kube_autoscaler_kind tags of the given
// pods by uid, and of their owners. Owners are keyed like in the aggregated
// series: as is for pod.count, and with ReplicaSets turned into Deployments for
// the .total series (see containerResourceOwnerGenerator in
// customresources/pod.go).
func autoscalerTagsFromPods(pods []*workloadmeta.KubernetesPod) (autoscalerTagsByUID map[string][]string, autoscalerTagsByOwner map[podOwner][]string) {
	autoscalerTagsByUID = make(map[string][]string)
	autoscalerTagsByOwner = make(map[podOwner][]string)
	for _, pod := range pods {
		if len(pod.AutoscalerKinds) == 0 {
			continue
		}

		podTags := autoscalerKindTags(pod.AutoscalerKinds)
		autoscalerTagsByUID[pod.ID] = podTags
		for _, owner := range pod.Owners {
			autoscalerTagsByOwner[podOwner{kind: owner.Kind, namespace: pod.Namespace, name: owner.Name}] = podTags
			if owner.Kind == kubernetes.ReplicaSetKind {
				if deployment := kubernetes.ParseDeploymentForReplicaSet(owner.Name); deployment != "" {
					autoscalerTagsByOwner[podOwner{kind: kubernetes.DeploymentKind, namespace: pod.Namespace, name: deployment}] = podTags
				}
			}
		}
	}
	return autoscalerTagsByUID, autoscalerTagsByOwner
}

// autoscaledWorkloads appends to dst the workloads whose kube_autoscaler_kind
// tags a metric gets, and returns the result. Only pod, container, ReplicaSet,
// Deployment and StatefulSet metrics get those tags.
func autoscaledWorkloads(dst []autoscaledWorkload, metricName string, labels ksmstore.Labels, namespace, ownerKind, ownerName string, isArgoRollout bool) []autoscaledWorkload {
	workload := func(kind workloadmeta.AutoscalerTargetKind, name string) autoscaledWorkload {
		return autoscaledWorkload{kind: kind, namespace: namespace, name: name}
	}

	// Aggregated metrics (e.g. pod.count) lose the labels that tell a
	// Deployment from an Argo Rollout, so both are looked up. That gives the
	// right tags when only one of them exists.
	// Limitation: If a Deployment and an Argo Rollout have the same name in the
	// same namespace, their tags are merged, so the aggregated series of one
	// can get the autoscaler kinds of the other. The more likely scenario of
	// this happening is when migrating deployments to Argo Rollouts.
	deploymentOrArgoRollout := func(name string) []autoscaledWorkload {
		return append(dst,
			workload(workloadmeta.AutoscalerTargetDeployment, name),
			workload(workloadmeta.AutoscalerTargetArgoRollout, name),
		)
	}

	switch {
	case strings.HasPrefix(metricName, "kube_pod_"):
		switch ownerKind {
		case kubernetes.ReplicaSetKind:
			name := kubernetes.ParseDeploymentForReplicaSet(ownerName)
			if name == "" {
				return dst
			}
			if isArgoRollout {
				return append(dst, workload(workloadmeta.AutoscalerTargetArgoRollout, name))
			}
			// Series of a single pod have a pod label, so the kube_pod_labels
			// join adds the Argo Rollout label to them when the pod has it
			// (ensureArgoRolloutLabelJoin makes sure it's joined). Without
			// it, the pod's ReplicaSet belongs to a Deployment.
			if labels.Get(podKey) != "" {
				return append(dst, workload(workloadmeta.AutoscalerTargetDeployment, name))
			}
			// Aggregated metrics have no pod label
			return deploymentOrArgoRollout(name)
		case kubernetes.DeploymentKind:
			// Pods aren't owned by Deployments, but the with_owner_tag
			// metrics replace the ReplicaSet owner with a Deployment parsed
			// from its name, also for Argo Rollouts
			return deploymentOrArgoRollout(ownerName)
		case kubernetes.StatefulSetKind:
			return append(dst, workload(workloadmeta.AutoscalerTargetStatefulSet, ownerName))
		}

	case strings.HasPrefix(metricName, "kube_replicaset_"):
		// The ReplicaSet owner is only known for kube_replicaset_owner
		switch ownerKind {
		case kubernetes.DeploymentKind:
			return append(dst, workload(workloadmeta.AutoscalerTargetDeployment, ownerName))
		case kubernetes.RolloutKind:
			return append(dst, workload(workloadmeta.AutoscalerTargetArgoRollout, ownerName))
		}
		// ReplicaSet series have a replicaset label, so the
		// kube_replicaset_labels join adds the Argo Rollout label to them when
		// the ReplicaSet has it. Without it, the ReplicaSet belongs to a
		// Deployment.
		if name := kubernetes.ParseDeploymentForReplicaSet(labels.Get(replicaSetKey)); name != "" {
			if isArgoRollout {
				return append(dst, workload(workloadmeta.AutoscalerTargetArgoRollout, name))
			}
			return append(dst, workload(workloadmeta.AutoscalerTargetDeployment, name))
		}

	case strings.HasPrefix(metricName, "kube_deployment_"):
		if name := labels.Get(deploymentKey); name != "" {
			return append(dst, workload(workloadmeta.AutoscalerTargetDeployment, name))
		}

	case strings.HasPrefix(metricName, "kube_statefulset_"):
		if name := labels.Get(statefulSetKey); name != "" {
			return append(dst, workload(workloadmeta.AutoscalerTargetStatefulSet, name))
		}
	}

	return dst
}

// familyFilter is a metric families filter for label joins
// It ensures that we only get the configured metric names to
// get labels based on the label joins config
func (k *KSMCheck) familyFilter(f ksmstore.DDMetricsFam) bool {
	_, found := k.instance.labelJoins[f.Name]
	return found
}

// metricFilter is a metrics filter for label joins
// It ensures that we only get metadata-only metrics for label joins
// metadata-only metrics that are used for label joins are always equal to 1
// this is required for metrics where all combinations of a state are sent
// but only the active one is set to 1 (others are set to 0)
// example: kube_pod_status_phase
func (k *KSMCheck) metricFilter(m ksmstore.DDMetric) bool {
	return m.Val == float64(1)
}

// buildTag applies the LabelsMapper config and returns the tag in a key:value string format
// The second return value is the hostname of the metric if a 'node' or 'host' tag is found, empty string otherwise
func (k *KSMCheck) buildTag(key, value string, lMapperOverride map[string]string) (tag, hostname string) {
	if newKey, found := k.instance.LabelsMapper[key]; found {
		key = newKey
	}

	if lMapperOverride != nil {
		if keyOverride, found := lMapperOverride[key]; found {
			key = keyOverride
		}
	}

	if key == "host" || key == "node" {
		hostname = value
	}

	return k.cachedTag(key, value), hostname
}

// cachedTag returns the key:value tag, built once for as long as the runs use
// it.
func (k *KSMCheck) cachedTag(key, value string) string {
	cacheKey := tagCacheKey{key: key, value: value}
	if tag, found := k.tagCache.get(cacheKey); found {
		return tag
	}

	tag := key + ":" + value
	// The key of the entry is made of parts of the tag, rather than of key and
	// value, which may be the strings of an object that a later update of the
	// object replaces: the cache would keep them as long as the tag.
	k.tagCache.put(tagCacheKey{key: tag[:len(key)], value: tag[len(key)+1:]}, tag)
	return tag
}

// hostname returns the hostname of the series of the host or node hostTag:
// hostTag, suffixed with the cluster name when it is known.
func (k *KSMCheck) hostname(hostTag string) string {
	if k.clusterNameRFC1123 == "" {
		return hostTag
	}
	if hostname, found := k.hostnameCache.get(hostTag); found {
		return hostname
	}
	hostname := hostTag + "-" + k.clusterNameRFC1123
	// Keyed by a part of hostname, rather than by hostTag: see cachedTag
	k.hostnameCache.put(hostname[:len(hostTag)], hostname)
	return hostname
}

// ddMetricName returns the Datadog metric name of the KSM metric ksmName
// configured in metricNamesMapper, with its prefix.
func (k *KSMCheck) ddMetricName(ksmName string) (string, bool) {
	if name, found := k.metricNames[ksmName]; found {
		return name, true
	}
	ddname, found := k.metricNamesMapper[ksmName]
	if !found {
		return "", false
	}
	metricPrefix := ksmMetricPrefix
	if strings.HasPrefix(ddname, "customresource.") {
		metricPrefix = metricPrefix[:len(metricPrefix)-1] + "_"
	}
	name := metricPrefix + ddname
	if k.metricNames == nil {
		k.metricNames = make(map[string]string)
	}
	k.metricNames[ksmName] = name
	return name, true
}

// mergeLabelsMapper adds extra label mappings to the configured labels mapper
// User-defined mappings are prioritized over additional mappings
func (k *KSMCheck) mergeLabelsMapper(extra map[string]string) {
	for key, value := range extra {
		if _, found := k.instance.LabelsMapper[key]; !found {
			k.instance.LabelsMapper[key] = value
		}
	}
}

// ensureArgoRolloutLabelJoin makes sure the internal label the
// kube_argo_rollout tag is derived from is joined for pod labels, and for
// ReplicaSet labels (used for the kube_autoscaler_kind tag). mergeLabelJoins
// only adds the default joins when the key is absent, so a user-defined join
// would otherwise silently drop this required label.
func (k *KSMCheck) ensureArgoRolloutLabelJoin() {
	for _, family := range argoRolloutLabelFamilies {
		labelJoin, found := k.instance.LabelJoins[family]
		if !found || labelJoin.GetAllLabels || slices.Contains(labelJoin.LabelsToGet, argoRolloutLabelName) {
			continue
		}

		labelJoin.LabelsToGet = append(labelJoin.LabelsToGet, argoRolloutLabelName)
	}
}

// mergeLabelJoins adds extra label joins to the configured label joins
// User-defined label joins are prioritized over additional label joins
func (k *KSMCheck) mergeLabelJoins(extra map[string]*JoinsConfigWithoutLabelsMapping) {
	for key, value := range extra {
		if _, found := k.instance.LabelJoins[key]; !found {
			k.instance.LabelJoins[key] = value
		}
	}
}

func (k *KSMCheck) processLabelJoins() {
	k.instance.labelJoins = make(map[string]*joinsConfig)
	for metric, joinConf := range k.instance.LabelJoins {
		labelsToGet := make(map[string]string)
		for _, label := range joinConf.LabelsToGet {
			labelsToGet[label] = label
		}
		k.instance.labelJoins[metric] = &joinsConfig{
			labelsToMatch: joinConf.LabelsToMatch,
			labelsToGet:   labelsToGet,
			getAllLabels:  joinConf.GetAllLabels,
		}
	}
}

func (k *KSMCheck) processLabelsAsTags() {
	k.processLabelsOrAnnotationsAsTags("label", k.instance.LabelsAsTags)
}

func (k *KSMCheck) processAnnotationsAsTags() {
	k.processLabelsOrAnnotationsAsTags("annotation", k.instance.AnnotationsAsTags)
}

// parseLabels parses the labels mapper and returns the labels, wildcard template and getAllLabels flag.
func parseLabels(what string, labelsMapper map[string]string) (map[string]string, string, bool) {
	labels := make(map[string]string)
	var wildcardTemplate string
	var getAllLabels bool

	for label, tag := range labelsMapper {
		if label == "*" {
			wildcardTemplate = tag
			getAllLabels = true
			continue
		}
		// KSM converts labels to snake case.
		// Ref: https://github.com/kubernetes/kube-state-metrics/blob/v2.2.2/internal/store/utils.go#L133
		label = what + "_" + toSnakeCase(labelRegexp.ReplaceAllString(label, "_"))
		labels[label] = tag
	}

	return labels, wildcardTemplate, getAllLabels
}

func (k *KSMCheck) processLabelsOrAnnotationsAsTags(what string, configStuffAsTags map[string]map[string]string) {
	for resourceKind, labelsMapper := range configStuffAsTags {
		labels, wildcardTemplate, getAllLabels := parseLabels(what, labelsMapper)

		if joinsCfg, ok := k.instance.labelJoins["kube_"+resourceKind+"_"+what+"s"]; ok {
			maps.Copy(joinsCfg.labelsToGet, labels)
			joinsCfg.wildcardTemplate = wildcardTemplate
			joinsCfg.getAllLabels = getAllLabels
		} else {
			joinsConfig := &joinsConfig{
				labelsToMatch:    getLabelToMatchForKind(resourceKind),
				labelsToGet:      labels,
				wildcardTemplate: wildcardTemplate,
				getAllLabels:     getAllLabels,
			}
			k.instance.labelJoins["kube_"+resourceKind+"_"+what+"s"] = joinsConfig
		}
	}
}

// getClusterName retrieves the name of the cluster, if found
func (k *KSMCheck) getClusterName() {
	hostname, _ := hostnameUtil.Get(context.TODO())
	if clusterName := clustername.GetRFC1123CompliantClusterName(context.TODO(), hostname); clusterName != "" {
		k.clusterNameRFC1123 = clusterName
	}

	if clusterName := clustername.GetClusterNameTagValue(context.TODO(), hostname); clusterName != "" {
		k.clusterNameTagValue = clusterName
	}
}

func (k *KSMCheck) getClusterID() {
	clusterID, err := clustername.GetClusterID()
	if err != nil {
		log.Warnf("Error retrieving the cluster ID: %s", err)
		return
	}
	k.clusterIDTagValue = clusterID
}

// initTags avoids keeping a nil Tags field in the check instance
// Sets the kube_cluster_name tag for all metrics.
// Sets the orch_cluster_id tag for all metrics.
// Adds the global user-defined tags from the Agent config.
func (k *KSMCheck) initTags() {
	if k.clusterNameTagValue != "" {
		k.instance.Tags = append(k.instance.Tags, tags.KubeClusterName+":"+k.clusterNameTagValue)
	}

	if k.clusterIDTagValue != "" {
		k.instance.Tags = append(k.instance.Tags, tags.OrchClusterID+":"+k.clusterIDTagValue)
	}

	if !k.instance.DisableGlobalTags {
		k.instance.Tags = append(k.instance.Tags, configUtils.GetConfiguredTags(k.agentConfig, false)...)
	}
}

func (k *KSMCheck) configurePodCollection(builder *kubestatemetrics.Builder, collectors []string) {
	switch k.instance.PodCollectionMode {
	case "":
		k.instance.PodCollectionMode = defaultPodCollection
	case defaultPodCollection:
		// No need to do anything
	case nodeKubeletPodCollection:
		if k.isRunningOnNodeAgent {
			// If the check is running in a node agent, we can collect pods from
			// the kubelet but only if it's the only collector enabled. When
			// there are more collectors enabled, we need leader election and
			// pods would only be collected from one of the agents.
			if len(collectors) == 1 && collectors[0] == "pods" {
				builder.WithPodCollectionFromWorkloadmeta(k.workloadmetaStore)
			} else {
				log.Warnf("pod collection from the Kubelet is enabled but it's only supported when the only collector enabled is pods, " +
					"so the check will collect pods from the API server instead of the Kubelet")
				k.instance.PodCollectionMode = defaultPodCollection
			}
		} else {
			log.Warnf("pod collection from the Kubelet is enabled but KSM is running in the cluster agent or cluster check runner, " +
				"so the check will collect pods from the API server instead of the Kubelet")
			k.instance.PodCollectionMode = defaultPodCollection
		}
	case clusterUnassignedPodCollection:
		if k.isRunningOnNodeAgent {
			log.Warnf("collection of unassigned pods is enabled but KSM is running in a node agent, so the option will be ignored")
			k.instance.PodCollectionMode = defaultPodCollection
		} else {
			builder.WithUnassignedPodsCollection()
		}
	case clusterAggregatesOnlyPodCollection:
		if k.isRunningOnNodeAgent {
			log.Warnf("cluster_aggregates_only is enabled but KSM is running in a node agent, so the option will be ignored " +
				"(it is only supported on the cluster agent or a cluster check runner)")
			k.instance.PodCollectionMode = defaultPodCollection
		}
		// Else: leave the builder unconfigured here. buildStores() takes the
		// same API-server-client branch it uses for defaultPodCollection, and
		// the default (non-WLM) reflector path runs as-is — no field selector
		// is set, so it watches all pods in the configured namespaces (all
		// namespaces by default, same as this mode needs; still subject to
		// instance.Namespaces if the user has restricted it).
	default:
		log.Warnf("invalid pod collection mode %q, falling back to the default mode", k.instance.PodCollectionMode)
		k.instance.PodCollectionMode = defaultPodCollection
	}
}

// endStringCachesRun drops the cached tags and hostnames that the last runs
// didn't use, so that those of deleted objects do not accumulate over the
// check's lifetime
func (k *KSMCheck) endStringCachesRun() {
	k.tagCache.endRun()
	k.hostnameCache.endRun()
}

// processTelemetry accumulates the telemetry metric values, it can be called multiple times
// during a check run then sendTelemetry should be called to forward the calculated values
func (k *KSMCheck) processTelemetry(metrics map[string][]ksmstore.DDMetricsFam) {
	if !k.instance.Telemetry {
		return
	}

	for name, list := range metrics {
		isMetadataMetric := shouldDropForMetadata(name)
		if !k.isKnownMetric(name) && !isMetadataMetric {
			k.telemetry.incUnknown()
			continue
		}
		if isMetadataMetric {
			continue
		}
		count := 0
		for _, family := range list {
			count += len(family.ListMetrics)
		}
		k.telemetry.incTotal(count)
		if resource := resourceNameFromMetric(name); resource != "" {
			k.telemetry.incResource(resourceNameFromMetric(name), count)
		}
	}
}

// sendTelemetry converts the cached telemetry values and forwards them as telemetry metrics
func (k *KSMCheck) sendTelemetry(s sender.Sender) {
	if !k.instance.Telemetry {
		return
	}

	// reset the cache for the next check run
	defer k.telemetry.reset()

	s.Gauge(ksmMetricPrefix+"telemetry.metrics.count.total", float64(k.telemetry.getTotal()), "", nil)
	s.Gauge(ksmMetricPrefix+"telemetry.unknown_metrics.count", float64(k.telemetry.getUnknown()), "", nil) // useful to track metrics that aren't mapped to DD metrics
	for resource, count := range k.telemetry.getResourcesCount() {
		s.Gauge(ksmMetricPrefix+"telemetry.metrics.count", float64(count), "", []string{"resource_name:" + resource})
	}
}

// Factory creates a new check factory
func Factory(tagger tagger.Component, wmeta workloadmeta.Component) option.Option[func() check.Check] {
	return option.New(func() check.Check {
		return newCheck(tagger, wmeta)
	})
}

func newCheck(tagger tagger.Component, wmeta workloadmeta.Component) check.Check {
	return newKSMCheck(
		core.NewCheckBase(CheckName),
		&KSMConfig{
			LabelsMapper: make(map[string]string),
			LabelJoins:   make(map[string]*JoinsConfigWithoutLabelsMapping),
			Namespaces:   []string{},
		},
		tagger,
		wmeta,
	)
}

// KubeStateMetricsFactoryWithParam is used only by test/benchmarks/kubernetes_state
func KubeStateMetricsFactoryWithParam(labelsMapper map[string]string, labelJoins map[string]*JoinsConfigWithoutLabelsMapping, allStores [][]cache.Store, tagger tagger.Component) *KSMCheck {
	check := newKSMCheck(
		core.NewCheckBase(CheckName),
		&KSMConfig{
			LabelsMapper: labelsMapper,
			LabelJoins:   labelJoins,
			Namespaces:   []string{},
			// Use the node_kubelet pod collection mode to avoid leader election
			PodCollectionMode: "node_kubelet",
			// Enable telemetry for the benchmark
			Telemetry: true,
		},
		tagger,
		nil,
	)
	check.allStores = allStores
	// Configure() is skipped here, so initRetry is never set up by SetupRetrier and
	// would otherwise stay at its zero-value NeedSetup status, making Run() return
	// immediately with a nil error on every call without processing any metrics.
	_ = check.initRetry.SetupRetrier(&retry.Config{Strategy: retry.JustTesting})
	return check
}

func newKSMCheck(base core.CheckBase, instance *KSMConfig, tagger tagger.Component, wmeta workloadmeta.Component) *KSMCheck {
	k := &KSMCheck{
		CheckBase:                  base,
		agentConfig:                pkgconfigsetup.Datadog(),
		instance:                   instance,
		telemetry:                  newTelemetryCache(),
		tagger:                     tagger,
		isCLCRunner:                helper.IsCLCRunner(pkgconfigsetup.Datadog()),
		isRunningOnNodeAgent:       flavor.GetFlavor() != flavor.ClusterAgent && !helper.IsCLCRunner(pkgconfigsetup.Datadog()),
		metricNamesMapper:          defaultMetricNamesMapper(),
		metricAggregators:          defaultMetricAggregators(),
		workloadmetaStore:          wmeta,
		rolloutTracker:             customresources.NewRolloutTracker(),
		namespaceTagsErrorLogLimit: log.NewLogLimit(10, 10*time.Minute),
	}
	// The sender appends an infra_mode tag in the marked infra modes (see
	// infratags.NewMetricTagger)
	if configUtils.MarkedInfraMode(pkgconfigsetup.Datadog()) != "" {
		k.infraModeTags = 1
	}
	// The cached strings live as long as the aggregator contexts that share them
	keepRuns := pkgconfigsetup.Datadog().GetInt("check_sampler_bucket_commits_count_expiry")
	k.tagCache = newStringCache[tagCacheKey](keepRuns)
	k.hostnameCache = newStringCache[string](keepRuns)

	// Initialize metricTransformers after k is created since it needs a reference to k
	k.metricTransformers = defaultMetricTransformers(k)

	return k
}

// mergeLabelsOrAnnotationAsTags adds extra labels or annotations to the instance mapping
func mergeLabelsOrAnnotationAsTags(extra, instanceMap map[string]map[string]string, shouldTransformResource bool, isNodeAgent bool) map[string]map[string]string {
	if instanceMap == nil {
		instanceMap = make(map[string]map[string]string)
	}
	// In the case of a misconfiguration issue, the value could be explicitly set to nil
	for resource, mapping := range instanceMap {
		if mapping == nil {
			delete(instanceMap, resource)
		}
	}

	for resource, mapping := range extra {
		singularName := resource
		var err error
		if shouldTransformResource && !isNodeAgent {
			// modify the resource name to the singular form of the resource
			singularName, err = toSingularResourceName(resource)
			if err != nil {
				log.Errorf("failed to get singular resource name for %q: %v", resource, err)
				continue
			}
		}

		_, found := instanceMap[singularName]
		if !found {
			instanceMap[singularName] = make(map[string]string)
			instanceMap[singularName] = mapping
			continue
		}
		for key, value := range mapping {
			if _, found := instanceMap[singularName][key]; !found {
				instanceMap[singularName][key] = value
			}
		}
	}

	return instanceMap
}

// resourceNameFromMetric returns the resource name based on the metric name
// It relies on the conventional KSM naming format kube_<resource>_suffix
// returns an empty string otherwise
func resourceNameFromMetric(name string) string {
	parts := strings.SplitN(name, "_", 3)
	if len(parts) < 2 {
		return ""
	}
	return parts[1]
}

// isKnownMetric returns whether the KSM metric name is known by the check
// A known metric should satisfy one of the conditions:
//   - has a datadog metric name
//   - has a metric transformer
//   - has a metric aggregator
func (k *KSMCheck) isKnownMetric(name string) bool {
	if _, found := k.metricNamesMapper[name]; found {
		return true
	}
	if _, found := k.metricTransformers[name]; found {
		return true
	}
	if _, found := k.metricAggregators[name]; found {
		return true
	}
	return false
}

// excludedDefaultCollectors are KSM default resources left out of the check
// defaults. The check maps none of their metrics, and their stores watch
// admissionregistration.k8s.io/v1 resources only served since Kubernetes 1.30
// (validating) or 1.36 (mutating), so on most clusters they would only add
// failing watches. They can still be enabled through the collectors option.
// Keep in sync with excludedDefaultKSMCollectors in
// pkg/clusteragent/clusterchecks/ksm_sharding.go, which expands the defaults
// of sharded instances.
var excludedDefaultCollectors = []string{
	"mutatingadmissionpolicies",
	"mutatingadmissionpolicybindings",
	"validatingadmissionpolicies",
	"validatingadmissionpolicybindings",
}

// defaultCollectors returns the KSM default resource collectors, minus
// excludedDefaultCollectors, with "endpoints" added back for backward
// compatibility (upstream KSM v2.18 replaced "endpoints" with
// "endpointslices" in its defaults).
func defaultCollectors() []string {
	collectors := slices.DeleteFunc(options.DefaultResources.AsSlice(), func(c string) bool {
		return slices.Contains(excludedDefaultCollectors, c)
	})
	if _, found := options.DefaultResources["endpoints"]; !found {
		collectors = append(collectors, "endpoints")
	}
	// DRA collectors are added by discoverCustomResources instead: they depend
	// on the API version the cluster serves, which is not known here.
	return collectors
}

// buildAllowedMetricsSet returns the set of KSM family names the check actually does something with:
//   - sent via metricNamesMapper
//   - sent via metricTransformers
//   - accumulated by a metricAggregator
//   - consumed as a label-join source
//
// All four sources are derived from configuration (defaults plus the check
// instance's config) and are not modified at runtime based on discovered
// resources or the metrics store itself.
func (k *KSMCheck) buildAllowedMetricsSet() options.MetricSet {
	allowedMetrics := make(options.MetricSet)
	for name := range k.metricNamesMapper {
		allowedMetrics["^"+name+"$"] = struct{}{}
	}
	for name := range k.metricTransformers {
		allowedMetrics["^"+name+"$"] = struct{}{}
	}
	for name := range k.metricAggregators {
		allowedMetrics["^"+name+"$"] = struct{}{}
	}
	for name := range k.instance.labelJoins {
		allowedMetrics["^"+name+"$"] = struct{}{}
	}
	// The rollout-tracker families emit no metrics, so they appear in none of
	// the maps above, but their generators populate the rollout tracker that
	// the rollout-duration transformers read. Keep them allowed or the
	// generator filter drops them before the side effects run.
	allowedMetrics["^"+customresources.ReplicaSetRolloutTrackerFamily+"$"] = struct{}{}
	allowedMetrics["^"+customresources.ControllerRevisionRolloutTrackerFamily+"$"] = struct{}{}
	return allowedMetrics
}

// appendOwnerTags appends to tagList the kube_<kind> tags based on given kind and name, and returns them along with the resolved Deployment name.
// If the owner is a replicaset, it tries to get the kube_deployment tag and Deployment name in addition to kube_replica_set.
// If the owner is a job, it tries to get the kube_cronjob tag in addition to kube_job.
func (k *KSMCheck) appendOwnerTags(tagList []string, kind, name string) ([]string, string) {
	if kind == "" || name == "" {
		return tagList, ""
	}

	tagKey, err := kubetags.GetTagForKubernetesKind(kind)
	if err != nil {
		return tagList, ""
	}

	switch kind {
	case kubernetes.JobKind:
		if cronjob, _ := kubernetes.ParseCronJobForJob(name); cronjob != "" {
			return append(tagList, k.cachedTag(tagKey, name), k.cachedTag(tags.KubeCronjob, cronjob)), ""
		}
	case kubernetes.ReplicaSetKind:
		if deployment := kubernetes.ParseDeploymentForReplicaSet(name); deployment != "" {
			return append(tagList, k.cachedTag(tagKey, name), k.cachedTag(tags.KubeDeployment, deployment)), deployment
		}
	}

	return append(tagList, k.cachedTag(tagKey, name)), ""
}

var (
	podLabelsMapperOverride = map[string]string{
		"phase": "pod_phase",
	}

	ingressLabelsMapperOverride = map[string]string{
		"host":         "kube_ingress_host",
		"path":         "kube_ingress_path",
		"service_name": "kube_service",
		"service_port": "kube_service_port",
	}

	serviceLabelsMapperOverride = map[string]string{
		"service": "kube_service",
	}

	hpaLabelsMapperOverride = map[string]string{
		"ownerref_kind": tags.KubeOwnerRefKind,
		"ownerref_name": tags.KubeOwnerRefName,
	}
)

// labelsMapperOverride allows overriding the default label mapping for
// a given metric depending on the metric family.
// The returned map is shared and must not be modified by callers. The same map
// is returned for all the metrics it applies to, so that hostnameAndTags
// doesn't build the tags of the label joins again for each of them.
// Current use-cases:
//   - `phase` tag should be mapped to `pod_phase` on pod metrics only.
//   - Ingress metrics have generic tag names (host/path/service_name/service_port).
//     It's important to have them in a dedicated mapper override for ingresses.
func labelsMapperOverride(metricName string) map[string]string {
	if strings.HasPrefix(metricName, "kube_pod") {
		return podLabelsMapperOverride
	}

	if strings.HasPrefix(metricName, "kube_ingress") {
		return ingressLabelsMapperOverride
	}

	if strings.HasPrefix(metricName, "kube_service") {
		return serviceLabelsMapperOverride
	}

	if strings.HasPrefix(metricName, "kube_horizontalpodautoscaler") {
		return hpaLabelsMapperOverride
	}
	return nil
}

func toSnakeCase(s string) string {
	snake := matchAllCap.ReplaceAllString(s, "${1}_${2}")
	return strings.ToLower(snake)
}

func toSingularResourceName(resourceGroup string) (string, error) {
	// Expected input in the form of: resourceTypePlural.apiGroup
	resourceType, group, _ := strings.Cut(resourceGroup, ".")
	kind, err := apiserver.GetResourceKind(resourceType, group)
	return strings.ToLower(kind), err
}

// EventCallbackConfig holds the configuration for a resource event callback
type EventCallbackConfig struct {
	EventType ksmstore.StoreEventType
	Handler   ksmstore.StoreEventCallback
}

// getEventCallbacks returns a map of resource types to their corresponding event callback configurations
func (k *KSMCheck) getEventCallbacks() map[string]EventCallbackConfig {
	return map[string]EventCallbackConfig{
		"*v1.Deployment":         {ksmstore.EventDelete, k.handleDeploymentEvent},
		"*v1.ReplicaSet":         {ksmstore.EventDelete, k.handleReplicaSetEvent},
		"*v1.StatefulSet":        {ksmstore.EventDelete, k.handleStatefulSetEvent},
		"*v1.DaemonSet":          {ksmstore.EventDelete, k.handleDaemonSetEvent},
		"*v1.ControllerRevision": {ksmstore.EventDelete, k.handleControllerRevisionEvent},
	}
}

// handleDeploymentEvent handles events for deployments
func (k *KSMCheck) handleDeploymentEvent(eventType ksmstore.StoreEventType, _, namespace, name string, _ interface{}) {
	if eventType == ksmstore.EventDelete {
		k.rolloutTracker.CleanupDeployment(namespace, name)
	}
}

// handleReplicaSetEvent handles events for replicasets
func (k *KSMCheck) handleReplicaSetEvent(eventType ksmstore.StoreEventType, _, namespace, name string, _ interface{}) {
	if eventType == ksmstore.EventDelete {
		k.rolloutTracker.CleanupReplicaSet(namespace, name)
	}
}

// handleStatefulSetEvent handles events for statefulsets
func (k *KSMCheck) handleStatefulSetEvent(eventType ksmstore.StoreEventType, _, namespace, name string, _ interface{}) {
	if eventType == ksmstore.EventDelete {
		k.rolloutTracker.CleanupStatefulSet(namespace, name)
	}
}

// handleDaemonSetEvent handles events for daemonsets
func (k *KSMCheck) handleDaemonSetEvent(eventType ksmstore.StoreEventType, _, namespace, name string, _ interface{}) {
	if eventType == ksmstore.EventDelete {
		k.rolloutTracker.CleanupDaemonSet(namespace, name)
	}
}

// handleControllerRevisionEvent handles events for controllerrevisions
func (k *KSMCheck) handleControllerRevisionEvent(eventType ksmstore.StoreEventType, _, namespace, name string, _ interface{}) {
	if eventType == ksmstore.EventDelete {
		k.rolloutTracker.CleanupControllerRevision(namespace, name)
	}
}
