// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package apiserver provides an API client for the Kubernetes API server.
package apiserver

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	vpa "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/clientset/versioned"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/scale"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
	apiregistrationclient "k8s.io/kube-aggregator/pkg/client/clientset_generated/clientset/typed/apiregistration/v1"

	apiv1 "github.com/DataDog/datadog-agent/pkg/clusteragent/api/v1"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/util/cache"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/common"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/common/namespace"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
	"github.com/DataDog/datadog-agent/pkg/util/retry"
	"github.com/DataDog/datadog-agent/pkg/version"

	apiextentionsinformer "k8s.io/apiextensions-apiserver/pkg/client/informers/externalversions"
)

var (
	globalAPIClient     *APIClient
	globalAPIClientOnce sync.Once
	ErrNotFound         = errors.New("entity not found") //nolint:revive
	ErrNotLeader        = errors.New("not Leader")       //nolint:revive
)

const (
	// MetadataMapperCachePrefix is the prefix used for the cache key that
	// contains the Kubernetes metadata.
	MetadataMapperCachePrefix = "KubernetesMetadataMapping"

	tokenTime         = "tokenTimestamp"
	tokenKey          = "tokenKey"
	metadataMapExpire = 2 * time.Minute

	// Default QPS and Burst values for the clients
	informerClientQPSLimit = 5
	informerClientQPSBurst = 10
	// This is mostly required for built-in controllers in Cluster Agent (ExternalMetrics, Autoscaling that can generate a high number of `Update` requests)
	controllerClientQPSLimit = 150
	controllerClientQPSBurst = 300
	// Leader election operations are low-frequency (one lease update every ~15-60s) but must be
	// isolated from other components so they cannot be starved by other components' API traffic.
	leaderElectionClientQPSLimit = 20
	leaderElectionClientQPSBurst = 40
)

// APIClient provides authenticated access to the
// apiserver endpoints. Use the shared instance via GetApiClient.
type APIClient struct {
	//
	// Normal (low timeout) clients
	// Do not use them for Informers/Watch calls: the timeout closes every watch after
	// `kubernetes_apiserver_client_timeout` and fails slow initial lists.
	//

	// Cl holds the main kubernetes client
	Cl kubernetes.Interface

	// LeaderElectionCl holds a dedicated kubernetes client for leader election with independently
	// managed client-side rate limiting, so leader election is never starved by other components.
	LeaderElectionCl kubernetes.Interface

	// DynamicCl holds a dynamic kubernetes client
	DynamicCl dynamic.Interface

	// ScaleCl holds the scale kubernetes client
	ScaleCl scale.ScalesGetter

	// RESTMapper is used to map resources to GVR
	// Implement with restmapper.NewDeferredDiscoveryRESTMapper(cachedClient)
	// So that nothing is fetched until needed
	RESTMapper meta.RESTMapper

	//
	// Informer clients (high or no timeout, use for Informers/Watch calls)
	//

	// InformerCl holds the main kubernetes client with long TO
	InformerCl kubernetes.Interface

	// DynamicInformerCl holds a dynamic kubernetes client with long TO
	DynamicInformerCl dynamic.Interface

	// MetadataInformerCl holds a metadata-only kubernetes client with long TO
	MetadataInformerCl metadata.Interface

	// CRDInformerClient holds the extension kubernetes client with long TO
	CRDInformerClient clientset.Interface

	// APISInformerClient holds the APIService kubernetes client with long TO
	APISInformerClient apiregistrationclient.ApiregistrationV1Interface

	// VPAInformerClient holds kubernetes VerticalPodAutoscalers client with long TO
	VPAInformerClient vpa.Interface

	//
	// Informer factories (based on informers client)
	// Factories are not started by default.
	// Factories can be started multiple times safely.
	// Factories CANNOT be stopped safely. It means that you can only use these informers
	// if informer lifetime == agent lifetime (e.g. not in CLC and not if leader-based).
	//
	// Use the Informer* clients above to create your own factories if you need to.
	//

	// InformerFactory gives access to informers.
	InformerFactory informers.SharedInformerFactory

	// CertificateSecretInformerFactory gives access to filtered informers
	// This informer can be used by the Admission Controller to only watch the secret object
	// that contains the webhook certificate.
	CertificateSecretInformerFactory informers.SharedInformerFactory

	// WebhookConfigInformerFactory gives access to filtered informers
	// This informer can be used by the Admission Controller to only watch
	// the corresponding MutatingWebhookConfiguration object.
	WebhookConfigInformerFactory informers.SharedInformerFactory

	// DynamicInformerFactory gives access to dynamic informers
	DynamicInformerFactory dynamicinformer.DynamicSharedInformerFactory

	// CustomResourceDefinitionsFactory gives access to CustomResourceDefinition informers
	APIExentionsInformerFactory apiextentionsinformer.SharedInformerFactory

	//
	// Internal
	//

	// initRetry used to setup the APIClient
	initRetry retry.Retrier

	// Client and informer timeout
	defaultClientTimeout        time.Duration
	defaultInformerTimeout      time.Duration
	defaultInformerResyncPeriod time.Duration

	// QPS and burst for the standard client
	defaultClientQPS   float32
	defaultClientBurst int
}

func initAPIClient() {
	globalAPIClient = &APIClient{
		defaultClientTimeout:        time.Duration(pkgconfigsetup.Datadog().GetInt64("kubernetes_apiserver_client_timeout")) * time.Second,
		defaultInformerTimeout:      time.Duration(pkgconfigsetup.Datadog().GetInt64("kubernetes_apiserver_informer_client_timeout")) * time.Second,
		defaultInformerResyncPeriod: time.Duration(pkgconfigsetup.Datadog().GetInt64("kubernetes_informers_resync_period")) * time.Second,
		defaultClientQPS:            float32(pkgconfigsetup.Datadog().GetFloat64("kubernetes_apiserver_client_qps")),
		defaultClientBurst:          pkgconfigsetup.Datadog().GetInt("kubernetes_apiserver_client_burst"),
	}
	globalAPIClient.initRetry.SetupRetrier(&retry.Config{ //nolint:errcheck
		Name:              "apiserver",
		AttemptMethod:     globalAPIClient.connect,
		Strategy:          retry.Backoff,
		InitialRetryDelay: 1 * time.Second,
		MaxRetryDelay:     5 * time.Minute,
	})
}

// GetAPIClient returns the shared APIClient if already set
// it will trigger a retry if not, but won't wait until retries are exhausted
// See `WaitForAPIClient()` for a method that waits until APIClient is ready
func GetAPIClient() (*APIClient, error) {
	globalAPIClientOnce.Do(initAPIClient)

	err := globalAPIClient.initRetry.TriggerRetry()
	if err != nil {
		log.Debugf("API Server init error: %s", err)
		return nil, err
	}
	return globalAPIClient, nil
}

// GetClusterID returns the cluster ID from the ConfigMap of the Cluster Agent, and creates the ConfigMap when it is missing.
// It does not expose the APIClient type, because each package that uses this type adds several KiB to the binary.
func GetClusterID() (string, error) {
	client, err := GetAPIClient()
	if err != nil {
		return "", err
	}
	return common.GetOrCreateClusterID(client.Cl.CoreV1())
}

// WaitForAPIClient waits for availability of APIServer Client before returning
func WaitForAPIClient(ctx context.Context) (*APIClient, error) {
	globalAPIClientOnce.Do(initAPIClient)

	for {
		_ = globalAPIClient.initRetry.TriggerRetry()
		switch globalAPIClient.initRetry.RetryStatus() {
		case retry.OK:
			return globalAPIClient, nil
		case retry.PermaFail:
			return nil, errors.New("Permanent failure while waiting for Kubernetes APIServer")
		default:
			sleepFor := globalAPIClient.initRetry.NextRetry().UTC().Sub(time.Now().UTC()) + time.Second
			log.Debugf("Waiting for APIServer, next retry: %v", sleepFor)
			select {
			case <-ctx.Done():
				return nil, errors.New("Context deadline reached while waiting for Kubernetes APIServer")
			case <-time.After(sleepFor):
			}
		}
	}
}

// baseClientConfig is the source of the REST client configuration that GetClientConfig completes.
// It is a variable only to support testing, see SetBaseClientConfig.
var baseClientConfig = kubeconfigOrInCluster

// kubeconfigOrInCluster builds the REST client configuration from the configured kubeconfig or from the service account.
func kubeconfigOrInCluster() (*rest.Config, error) {
	var clientConfig *rest.Config
	var err error
	cfgPath := pkgconfigsetup.Datadog().GetString("kubernetes_kubeconfig_path")
	if cfgPath == "" {
		clientConfig, err = rest.InClusterConfig()
		if err != nil {
			log.Debugf("Can't create a config for the official client from the service account's token: %v", err)
			return nil, err
		}

		if !pkgconfigsetup.Datadog().GetBool("kubernetes_apiserver_tls_verify") {
			clientConfig.TLSClientConfig.Insecure = true
		}

		if customCAPath := pkgconfigsetup.Datadog().GetString("kubernetes_apiserver_ca_path"); customCAPath != "" {
			clientConfig.TLSClientConfig.CAFile = customCAPath
		}
	} else {
		// use the current context in kubeconfig
		clientConfig, err = clientcmd.BuildConfigFromFlags("", cfgPath)
		if err != nil {
			log.Debugf("Can't create a config for the official client from the configured path to the kubeconfig: %s, %v", cfgPath, err)
			return nil, err
		}
	}
	return clientConfig, nil
}

// GetClientConfig returns a REST client configuration
func GetClientConfig(timeout time.Duration, qps float32, burst int) (*rest.Config, error) {
	clientConfig, err := baseClientConfig()
	if err != nil {
		return nil, err
	}

	if pkgconfigsetup.Datadog().GetBool("kubernetes_apiserver_use_protobuf") {
		clientConfig.ContentType = "application/vnd.kubernetes.protobuf"
	} else {
		// TEST ONLY: since client-go v0.33 (k8s.io bump of #37844), the typed clients of
		// built-in types decode protobuf whenever ContentType is left unset. Setting it
		// brings back the JSON decoding the Agent had before.
		clientConfig.ContentType = "application/json"
	}

	clientConfig.Timeout = timeout
	clientConfig.QPS = qps
	clientConfig.Burst = burst
	// client-go derives its User-Agent from the client-go library version, which
	// is not compiled into the Agent and therefore reports as v0.0.0 in apiserver
	// audit logs (e.g. GKE control-plane telemetry). Set it explicitly so the
	// Agent flavor and version issuing the call can be identified.
	clientConfig.UserAgent = fmt.Sprintf("datadog-%s/%s", strings.ReplaceAll(flavor.GetFlavor(), "_", "-"), version.AgentVersion)
	clientConfig.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return NewCustomRoundTripper(rt, timeout)
	})

	return clientConfig, nil
}

// GetKubeClient returns a kubernetes API server client
// You should not use this function except if you need to create a *NEW* Client.
func GetKubeClient(timeout time.Duration, qps float32, burst int) (kubernetes.Interface, error) {
	// TODO: Remove custom warning logger when we remove usage of ComponentStatus
	rest.SetDefaultWarningHandler(CustomWarningLogger{})
	clientConfig, err := GetClientConfig(timeout, qps, burst)
	if err != nil {
		return nil, err
	}

	return kubernetes.NewForConfig(clientConfig)
}

func getKubeDynamicClient(timeout time.Duration, qps float32, burst int) (dynamic.Interface, error) {
	clientConfig, err := GetClientConfig(timeout, qps, burst)
	if err != nil {
		return nil, err
	}

	return dynamic.NewForConfig(clientConfig)
}

func getKubeMetadataClient(timeout time.Duration, qps float32, burst int) (metadata.Interface, error) {
	clientConfig, err := GetClientConfig(timeout, qps, burst)
	if err != nil {
		return nil, err
	}

	return metadata.NewForConfig(clientConfig)
}

func getCRDClient(timeout time.Duration, qps float32, burst int) (*clientset.Clientset, error) {
	clientConfig, err := GetClientConfig(timeout, qps, burst)
	if err != nil {
		return nil, err
	}

	return clientset.NewForConfig(clientConfig)
}

func getAPISClient(timeout time.Duration, qps float32, burst int) (*apiregistrationclient.ApiregistrationV1Client, error) {
	clientConfig, err := GetClientConfig(timeout, qps, burst)
	if err != nil {
		return nil, err
	}
	return apiregistrationclient.NewForConfig(clientConfig)
}

func getKubeVPAClient(timeout time.Duration, qps float32, burst int) (vpa.Interface, error) {
	clientConfig, err := GetClientConfig(timeout, qps, burst)
	if err != nil {
		return nil, err
	}

	return vpa.NewForConfig(clientConfig)
}

func getScaleClient(discoveryCl discovery.ServerResourcesInterface, restMapper meta.RESTMapper, timeout time.Duration, qps float32, burst int) (scale.ScalesGetter, error) {
	clientConfig, err := GetClientConfig(timeout, qps, burst)
	if err != nil {
		return nil, err
	}

	// borrowed from HPA controller
	// we don't use cached discovery because DiscoveryScaleKindResolver does its own caching,
	// so we want to re-fetch every time when we actually ask for it
	scaleKindResolver := scale.NewDiscoveryScaleKindResolver(discoveryCl)
	return scale.NewForConfig(clientConfig, restMapper, dynamic.LegacyAPIPathResolverFunc, scaleKindResolver)
}

// GetInformerWithOptions returns
func (c *APIClient) GetInformerWithOptions(resyncPeriod *time.Duration, options ...informers.SharedInformerOption) informers.SharedInformerFactory {
	if resyncPeriod == nil {
		resyncPeriod = &c.defaultInformerResyncPeriod
	}

	return informers.NewSharedInformerFactoryWithOptions(c.InformerCl, *resyncPeriod, options...)
}

// GetAPIExtensionsInformerWithOptions return the informer factory for customResourceDefinitions
func (c *APIClient) GetAPIExtensionsInformerWithOptions(resyncPeriod *time.Duration, options ...apiextentionsinformer.SharedInformerOption) apiextentionsinformer.SharedInformerFactory {
	if resyncPeriod == nil {
		resyncPeriod = &c.defaultInformerResyncPeriod
	}

	return apiextentionsinformer.NewSharedInformerFactoryWithOptions(c.CRDInformerClient, *resyncPeriod, options...)
}

func (c *APIClient) connect() error {
	var err error
	// Clients
	c.Cl, err = GetKubeClient(c.defaultClientTimeout, c.defaultClientQPS, c.defaultClientBurst)
	if err != nil {
		log.Infof("Could not get apiserver client: %v", err)
		return err
	}

	c.LeaderElectionCl, err = GetKubeClient(c.defaultClientTimeout, leaderElectionClientQPSLimit, leaderElectionClientQPSBurst)
	if err != nil {
		log.Infof("Could not get leader election apiserver client: %v", err)
		return err
	}

	c.DynamicCl, err = getKubeDynamicClient(c.defaultClientTimeout, controllerClientQPSLimit, controllerClientQPSBurst)
	if err != nil {
		log.Infof("Could not get apiserver dynamic client: %v", err)
		return err
	}

	// RESTMapper
	cachedClient := memory.NewMemCacheClient(c.Cl.Discovery())
	c.RESTMapper = restmapper.NewDeferredDiscoveryRESTMapper(cachedClient)

	// Scale client  has specific init and dependencies
	c.ScaleCl, err = getScaleClient(c.Cl.Discovery(), c.RESTMapper, c.defaultClientTimeout, controllerClientQPSLimit, controllerClientQPSBurst)
	if err != nil {
		log.Infof("Could not get scale client: %v", err)
		return err
	}

	// Informer clients
	c.InformerCl, err = GetKubeClient(c.defaultInformerTimeout, informerClientQPSLimit, informerClientQPSBurst)
	if err != nil {
		log.Infof("Could not get apiserver client: %v", err)
		return err
	}

	c.DynamicInformerCl, err = getKubeDynamicClient(c.defaultInformerTimeout, informerClientQPSLimit, informerClientQPSBurst)
	if err != nil {
		log.Infof("Could not get apiserver dynamic client: %v", err)
		return err
	}

	c.MetadataInformerCl, err = getKubeMetadataClient(c.defaultInformerTimeout, informerClientQPSLimit, informerClientQPSBurst)
	if err != nil {
		log.Infof("Could not get apiserver metadata client: %v", err)
		return err
	}

	c.VPAInformerClient, err = getKubeVPAClient(c.defaultInformerTimeout, informerClientQPSLimit, informerClientQPSBurst)
	if err != nil {
		log.Infof("Could not get apiserver vpa client: %v", err)
		return err
	}

	c.CRDInformerClient, err = getCRDClient(c.defaultInformerTimeout, informerClientQPSLimit, informerClientQPSBurst)
	if err != nil {
		log.Infof("Could not get apiserver CRDClient client: %v", err)
		return err
	}

	c.APISInformerClient, err = getAPISClient(c.defaultInformerTimeout, informerClientQPSLimit, informerClientQPSBurst)
	if err != nil {
		log.Infof("Could not get apiserver APISClient client: %v", err)
		return err
	}

	// Creating informers
	c.InformerFactory = c.GetInformerWithOptions(nil)
	c.APIExentionsInformerFactory = c.GetAPIExtensionsInformerWithOptions(nil)

	if pkgconfigsetup.Datadog().GetBool("admission_controller.enabled") ||
		pkgconfigsetup.Datadog().GetBool("compliance_config.enabled") ||
		pkgconfigsetup.Datadog().GetBool("orchestrator_explorer.enabled") ||
		// needed to watch HPAs on clusters that don't serve autoscaling/v2 (Kubernetes < 1.23)
		pkgconfigsetup.Datadog().GetBool("external_metrics_provider.enabled") ||
		pkgconfigsetup.Datadog().GetBool("external_metrics_provider.use_datadogmetric_crd") ||
		pkgconfigsetup.Datadog().GetBool("external_metrics_provider.wpa_controller") ||
		pkgconfigsetup.Datadog().GetBool("instrumentation_crd_controller.enabled") ||
		pkgconfigsetup.Datadog().GetBool("cluster_checks.enabled") ||
		pkgconfigsetup.Datadog().GetBool("autoscaling.workload.enabled") ||
		pkgconfigsetup.Datadog().GetBool("autoscaling.cluster.enabled") {
		c.DynamicInformerFactory = dynamicinformer.NewDynamicSharedInformerFactory(c.DynamicInformerCl, c.defaultInformerResyncPeriod)
	}

	if pkgconfigsetup.Datadog().GetBool("admission_controller.enabled") {
		nameFieldkey := "metadata.name"
		optionsForService := func(options *metav1.ListOptions) {
			options.FieldSelector = fields.OneTermEqualSelector(nameFieldkey, pkgconfigsetup.Datadog().GetString("admission_controller.certificate.secret_name")).String()
		}
		c.CertificateSecretInformerFactory = c.GetInformerWithOptions(
			nil,
			informers.WithTweakListOptions(optionsForService),
			informers.WithNamespace(namespace.GetResourcesNamespace()),
		)

		optionsForWebhook := func(options *metav1.ListOptions) {
			options.FieldSelector = fields.OneTermEqualSelector(nameFieldkey, pkgconfigsetup.Datadog().GetString("admission_controller.webhook_name")).String()
		}
		c.WebhookConfigInformerFactory = c.GetInformerWithOptions(
			nil,
			informers.WithTweakListOptions(optionsForWebhook),
		)
	}

	// Try to get apiserver version to confim connectivity
	APIversion := c.Cl.Discovery().RESTClient().APIVersion()
	if APIversion.Empty() {
		return errors.New("cannot retrieve the version of the API server at the moment")
	}
	log.Debugf("Connected to kubernetes apiserver, version %s", APIversion.Version)

	return nil
}

// MetadataMapperBundle maps pod names to associated metadata.
type MetadataMapperBundle struct {
	Services apiv1.NamespacesPodsStringsSet
	mapOnIP  bool // temporary opt-out of the new mapping logic
}

// NewMetadataMapperBundle returns a new MetadataMapperBundle
func NewMetadataMapperBundle() *MetadataMapperBundle {
	return &MetadataMapperBundle{
		Services: apiv1.NewNamespacesPodsStringsSet(),
		mapOnIP:  pkgconfigsetup.Datadog().GetBool("kubernetes_map_services_on_ip"),
	}
}

// ComponentStatuses returns the component status list from the APIServer
func (c *APIClient) ComponentStatuses() (*v1.ComponentStatusList, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.defaultClientTimeout)
	defer cancel()

	return c.Cl.CoreV1().ComponentStatuses().List(ctx, metav1.ListOptions{})
}

func (c *APIClient) getOrCreateConfigMap(name, namespace string) (cmEvent *v1.ConfigMap, err error) {
	cmEvent, err = c.Cl.CoreV1().ConfigMaps(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("could not get the ConfigMap %s: %w", name, err)
		}
		log.Errorf("Could not get the ConfigMap %s: %s, trying to create it.", name, err.Error())
		cmEvent, err = c.Cl.CoreV1().ConfigMaps(namespace).Create(context.TODO(), &v1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
			},
		}, metav1.CreateOptions{})
		if err != nil {
			return nil, fmt.Errorf("could not create the ConfigMap: %s", err.Error())
		}
		log.Infof("Created the ConfigMap %s", name)
	}
	return cmEvent, nil
}

// GetTokenFromConfigmap returns the value of the `tokenValue` from the `tokenKey` in the ConfigMap `configMapDCAToken` if its timestamp is less than tokenTimeout old.
func (c *APIClient) GetTokenFromConfigmap(token string) (string, time.Time, error) {
	ns := namespace.GetResourcesNamespace()
	nowTs := time.Now()

	configMapDCAToken := pkgconfigsetup.Datadog().GetString("cluster_agent.token_name")
	cmEvent, err := c.getOrCreateConfigMap(configMapDCAToken, ns)
	if err != nil {
		// we do not process event if we can't interact with the CM.
		return "", time.Now(), err
	}
	eventTokenKey := token + "." + tokenKey
	if cmEvent.Data == nil {
		cmEvent.Data = make(map[string]string)
	}
	tokenValue, found := cmEvent.Data[eventTokenKey]
	if !found {
		log.Debugf("%s was not found in the ConfigMap %s, updating it to resync.", eventTokenKey, configMapDCAToken)
		// we should try to set it to "" .
		err = c.UpdateTokenInConfigmap(token, "", time.Now())
		return "", time.Now(), err
	}
	log.Tracef("%s is %q", token, tokenValue)

	eventTokenTS := token + "." + tokenTime
	tokenTimeStr, set := cmEvent.Data[eventTokenTS]
	if !set {
		log.Debugf("Could not find timestamp associated with %s in the ConfigMap %s. Refreshing.", eventTokenTS, configMapDCAToken)
		// The timestamp of the last List is not present, it will be set during the next Collection.
		return tokenValue, nowTs, nil
	}

	tokenTime, err := time.Parse(time.RFC3339, tokenTimeStr)
	if err != nil {
		log.Errorf("Could not convert the timestamp associated with %s from the ConfigMap %s, resync might not work correctly.", token, configMapDCAToken)
		return tokenValue, nowTs, nil
	}
	return tokenValue, tokenTime, err
}

// UpdateTokenInConfigmap updates the value of the `tokenValue` from the `tokenKey` and
// sets its collected timestamp in the ConfigMap `configmaptokendca`
func (c *APIClient) UpdateTokenInConfigmap(token, tokenValue string, timestamp time.Time) error {
	ns := namespace.GetResourcesNamespace()
	configMapDCAToken := pkgconfigsetup.Datadog().GetString("cluster_agent.token_name")
	tokenConfigMap, err := c.getOrCreateConfigMap(configMapDCAToken, ns)
	if err != nil {
		return err
	}
	eventTokenKey := token + "." + tokenKey
	if tokenConfigMap.Data == nil {
		tokenConfigMap.Data = make(map[string]string)
	}
	tokenConfigMap.Data[eventTokenKey] = tokenValue

	eventTokenTS := token + "." + tokenTime
	tokenConfigMap.Data[eventTokenTS] = timestamp.Format(time.RFC3339) // Timestamps in the ConfigMap should all use the type int.

	_, err = c.Cl.CoreV1().ConfigMaps(ns).Update(context.TODO(), tokenConfigMap, metav1.UpdateOptions{})
	if err != nil {
		return err
	}
	log.Debugf("Updated %s to %s in the ConfigMap %s", eventTokenKey, tokenValue, configMapDCAToken)
	return nil
}

// NodeLabels is used to fetch the labels attached to a given node.
func (c *APIClient) NodeLabels(nodeName string) (map[string]string, error) {
	node, err := c.Cl.CoreV1().Nodes().Get(context.TODO(), nodeName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return node.Labels, nil
}

// NodeAnnotations is used to fetch the annotations attached to a given node.
func (c *APIClient) NodeAnnotations(nodeName string) (map[string]string, error) {
	node, err := c.Cl.CoreV1().Nodes().Get(context.TODO(), nodeName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	return node.Annotations, nil
}

// GetNodeForPod retrieves a pod and returns the name of the node it is scheduled on
func (c *APIClient) GetNodeForPod(ctx context.Context, namespace, podName string) (string, error) {
	pod, err := c.Cl.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	return pod.Spec.NodeName, nil
}

// GetMetadataMapBundleOnAllNodes is used for the CLI svcmap command to run fetch the metadata map of all nodes.
func GetMetadataMapBundleOnAllNodes(cl *APIClient) (*apiv1.MetadataResponse, error) {
	stats := apiv1.NewMetadataResponse()
	var err error

	nodes, err := getNodeList(cl)
	if err != nil {
		stats.Errors = "Failed to get nodes from the API server: " + err.Error()
		return stats, err
	}

	for _, node := range nodes {
		var bundle *MetadataMapperBundle
		bundle, err = getMetadataMapBundle(node.Name)
		if err != nil {
			warn := fmt.Sprintf("Node %s could not be added to the service map bundle: %s", node.Name, err.Error())
			stats.Warnings = append(stats.Warnings, warn)
			continue
		}
		stats.Nodes[node.Name] = convertmetadataMapperBundleToAPI(bundle)
	}
	return stats, nil
}

// GetMetadataMapBundleOnNode is used for the CLI metamap command to output given a nodeName.
func GetMetadataMapBundleOnNode(nodeName string) (*apiv1.MetadataResponse, error) {
	stats := apiv1.NewMetadataResponse()
	bundle, err := getMetadataMapBundle(nodeName)
	if err != nil {
		stats.Warnings = []string{fmt.Sprintf("Node %s could not be added to the metadata map bundle: %s", nodeName, err.Error())}
		return stats, err
	}

	stats.Nodes[nodeName] = convertmetadataMapperBundleToAPI(bundle)
	return stats, nil
}

// GetPodMetadataNames is used when the API endpoint of the DCA to get the metadata of a pod is hit.
func GetPodMetadataNames(nodeName, ns, podName string) ([]string, error) {
	metaBundle, err := getMetadataMapBundle(nodeName)
	if err != nil {
		log.Tracef("no metadata was found for the pod %s on node %s", podName, nodeName)
		return nil, nil
	}

	// The list of metadata collected in the metaBundle is extensible and is handled here.
	// If new cluster level tags need to be collected by the agent, only this needs to be modified.
	serviceList, foundServices := metaBundle.ServicesForPod(ns, podName)
	if !foundServices {
		log.Tracef("no cached services list found for the pod %s on the node %s", podName, nodeName)
		return nil, nil
	}
	log.Tracef("found %d services for the pod %s on the node %s", len(serviceList), podName, nodeName)
	metaList := make([]string, len(serviceList))
	for i, s := range serviceList {
		metaList[i] = "kube_service:" + s
	}
	return metaList, nil
}

func getMetadataMapBundle(nodeName string) (*MetadataMapperBundle, error) {
	nodeNameCacheKey := cache.BuildAgentKey(MetadataMapperCachePrefix, nodeName)
	metaBundle, found := cache.Cache.Get(nodeNameCacheKey)
	if !found {
		return nil, fmt.Errorf("the key %s was not found in the cache", nodeNameCacheKey)
	}
	return metaBundle.(*MetadataMapperBundle), nil
}

func getNodeList(cl *APIClient) ([]v1.Node, error) {
	nodes, err := cl.Cl.CoreV1().Nodes().List(context.TODO(), metav1.ListOptions{TimeoutSeconds: pointer.Ptr(int64(cl.defaultClientTimeout.Seconds()))})
	if err != nil {
		log.Errorf("Can't list nodes from the API server: %s", err.Error())
		return nil, err
	}
	return nodes.Items, nil
}

// GetNode retrieves a node by name
func GetNode(cl *APIClient, name string) (*v1.Node, error) {
	node, err := cl.Cl.CoreV1().Nodes().Get(context.TODO(), name, metav1.GetOptions{})
	if err != nil {
		log.Errorf("Can't get node from the API server: %s", err.Error())
		return nil, err
	}
	return node, nil
}

// GetRESTObject allows to retrieve a custom resource from the APIserver
func (c *APIClient) GetRESTObject(path string, output runtime.Object) error {
	result := c.Cl.CoreV1().RESTClient().Get().AbsPath(path).Do(context.TODO())
	if result.Error() != nil {
		return result.Error()
	}

	return result.Into(output)
}

// IsAPIServerReady retrieves the API Server readiness status
func (c *APIClient) IsAPIServerReady() (bool, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.defaultClientTimeout)
	defer cancel()

	path := "/readyz"
	body, err := c.Cl.Discovery().RESTClient().Get().AbsPath(path).Param("verbose", "").DoRaw(ctx)

	if err != nil {
		return false, false, err
	}

	apiServerReady := false
	etcdReady := false
	for line := range strings.SplitSeq(string(body), "\n") {
		switch {
		case strings.Contains(line, "ready checked passed"):
			apiServerReady = true
		case strings.Contains(line, "[+]etcd-readiness ok"):
			etcdReady = true
		}
	}

	return apiServerReady, etcdReady, nil
}

func convertmetadataMapperBundleToAPI(input *MetadataMapperBundle) *apiv1.MetadataResponseBundle {
	output := apiv1.NewMetadataResponseBundle()
	if input == nil {
		return output
	}
	maps.Copy(output.Services, input.Services)
	return output
}

// GetARandomNodeName chooses a random node and returns its name. Returns an
// error if there are no nodes or if there's an error listing them.
func (c *APIClient) GetARandomNodeName(ctx context.Context) (string, error) {
	nodeList, err := c.Cl.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		Limit: 1,
	})
	if err != nil {
		return "", err
	}

	if len(nodeList.Items) == 0 {
		return "", errors.New("No node found")
	}

	return nodeList.Items[0].Name, nil
}

// RESTClient returns a new REST client
func (c *APIClient) RESTClient(apiPath string, groupVersion *schema.GroupVersion, negotiatedSerializer runtime.NegotiatedSerializer) (*rest.RESTClient, error) {
	clientConfig, err := GetClientConfig(c.defaultClientTimeout, c.defaultClientQPS, c.defaultClientBurst)
	if err != nil {
		return nil, err
	}

	clientConfig.APIPath = apiPath
	clientConfig.GroupVersion = groupVersion
	clientConfig.NegotiatedSerializer = negotiatedSerializer

	return rest.RESTClientFor(clientConfig)
}

// MetadataClient returns a new kubernetes metadata client
func (c *APIClient) MetadataClient() (metadata.Interface, error) {
	clientConfig, err := GetClientConfig(c.defaultInformerTimeout, c.defaultClientQPS, c.defaultClientBurst)
	if err != nil {
		return nil, err
	}

	metaclient := metadata.NewForConfigOrDie(clientConfig)
	return metaclient, nil
}

// NewSPDYExecutor returns a new SPDY executor for the provided method and URL
func (c *APIClient) NewSPDYExecutor(apiPath string, groupVersion *schema.GroupVersion, negotiatedSerializer runtime.NegotiatedSerializer, method string, url *url.URL) (remotecommand.Executor, error) {
	clientConfig, err := GetClientConfig(c.defaultClientTimeout, c.defaultClientQPS, c.defaultClientBurst)
	if err != nil {
		return nil, err
	}

	clientConfig.APIPath = apiPath
	clientConfig.GroupVersion = groupVersion
	clientConfig.NegotiatedSerializer = negotiatedSerializer

	return remotecommand.NewSPDYExecutor(clientConfig, method, url)
}

// GetKubeSecret fetches a secret from k8s
func GetKubeSecret(namespace string, name string) (map[string][]byte, error) {
	kubeClient, err := GetKubeClient(10*time.Second, 0, 0) // Default QPS and burst to Kube client defaults using 0)
	if err != nil {
		return nil, err
	}

	secret, err := kubeClient.CoreV1().Secrets(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}

	return secret.Data, nil
}
