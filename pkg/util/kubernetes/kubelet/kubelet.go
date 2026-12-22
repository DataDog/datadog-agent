// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet

package kubelet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DataDog/datadog-agent/pkg/config/env"

	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	pkgErrors "github.com/DataDog/datadog-agent/pkg/errors"
	"github.com/DataDog/datadog-agent/pkg/util/cache"
	"github.com/DataDog/datadog-agent/pkg/util/ddot"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/retry"

	devicepluginv1beta1 "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
	kubeletv1alpha1 "k8s.io/kubelet/pkg/apis/stats/v1alpha1"
)

const (
	kubeletConfigPath      = "/configz"
	kubeletPodPath         = "/pods"
	kubeletMetricsPath     = "/metrics"
	kubeletStatsSummary    = "/stats/summary"
	authorizationHeaderKey = "Authorization"
	podListCacheKey        = "KubeletPodListCacheKey"
	configSourceAnnotation = "kubernetes.io/config.source"
)

var (
	globalKubeUtil              *KubeUtil
	globalKubeUtilMutex         sync.Mutex
	errFailedKubeletClientHTTPS = errors.New("failed to use HTTPS for kubelet client")
	errKubeletDisabled          = errors.New("kubelet access is disabled: otel-agent in DDOT standalone mode with otelcollector.standalone.use_kubelet_collector not set to true")

	// kubeletDisabledRetrier is the retrier GetKubeUtilWithRetrier returns
	// when ddot.KubeletDisabled: it failed permanently, without contacting the
	// kubelet, so that callers give up rather than retry.
	kubeletDisabledRetrier = sync.OnceValue(func() *retry.Retrier {
		r := &retry.Retrier{}
		r.SetupRetrier(&retry.Config{ //nolint:errcheck
			Name:          "kubeutil",
			AttemptMethod: func() error { return errKubeletDisabled },
			Strategy:      retry.OneTry,
		})
		r.TriggerRetry() //nolint:errcheck
		return r
	})
)

// Time is used to mirror the wrapped Time struct inn"k8s.io/apimachinery/pkg/apis/meta/v1"
type Time struct {
	time.Time
}

// StreamLogOptions is used to mirror the options we need from PodLogOptions in "k8s.io/api/core/v1"
// without importing the entire package
type StreamLogOptions struct {
	SinceTime  *Time
	Follow     bool
	Timestamps bool
}

// KubeUtil is a struct to hold the kubelet api url
// Instantiate with GetKubeUtil
type KubeUtil struct {
	// used to setup the KubeUtil
	initRetry retry.Retrier

	// used to switch to HTTPS scheme if available
	httpsRetry retry.Retrier

	kubeletClient        atomic.Pointer[kubeletClient]
	podListCacheDuration time.Duration // a duration of 0 disables the cache
	podUnmarshaller      *PodUnmarshaller
	podResourcesClient   *PodResourcesClient
	devicePluginsClient  DevicePluginClient

	useAPIServer bool

	// can be accessed concurrently if we re-init the kubelet client
	rawConnectionInfo      map[string]string // kept to pass to the python kubelet check
	rawConnectionInfoMutex sync.RWMutex

	// The node name is immutable in Kubernetes, so once it is fetched it should
	// be cached
	nodeName      string
	nodeNameMutex sync.RWMutex
}

// getKubeletClient return the currently used kubelet client.
// at runtime, if the kubelet client is init using HTTP,
// a second client can be init with https.
// This method ensure the caller always get the latest allocated
// kubelet client.
func (ku *KubeUtil) getKubeletClient() *kubeletClient {
	return ku.kubeletClient.Load()
}

// updateKubeletClient updates the currently used kubelet client and the raw connection info.
// both must be updated atomically to avoid race conditions.
func (ku *KubeUtil) updateKubeletClient(newKubeletClient *kubeletClient, rawConnectionInfos map[string]string) {
	// lock the raw connection info mutex to update the raw connection info
	// and prevent anyone reading connection info that mismatch the kubelet client.
	ku.rawConnectionInfoMutex.Lock()
	defer ku.rawConnectionInfoMutex.Unlock()

	ku.kubeletClient.Store(newKubeletClient)
	maps.Copy(ku.rawConnectionInfo, rawConnectionInfos)

}

func (ku *KubeUtil) initKubeletClientHTTPS() error {
	newKubeletClient, rawConnectionInfos, err := ku.initKubeletClient()
	if err != nil {
		return err
	}

	if newKubeletClient.config.scheme == "http" {
		return errFailedKubeletClientHTTPS
	}

	if ku.useAPIServer {
		// we need to lock the node name mutex here because:
		// - The "initKubeletClientHTTPS" method can be called while others are accessing the "kubeUtil" global instance
		// - The node name could be empty at start, we need to wait for anyone reading/setting the node name first.
		//   this possibly double set the same value but at least it's safe.
		ku.nodeNameMutex.RLock()
		newKubeletClient.config.nodeName = ku.nodeName
		ku.nodeNameMutex.RUnlock()
	}

	ku.updateKubeletClient(newKubeletClient, rawConnectionInfos)

	return nil
}

func (ku *KubeUtil) initKubeletClient() (*kubeletClient, map[string]string, error) {
	var err error
	var newKubeletClient *kubeletClient
	var rawConnectionInfo = map[string]string{}

	newKubeletClient, err = getKubeletClient(context.Background())
	if err != nil {
		return nil, nil, err
	}

	rawConnectionInfo["url"] = newKubeletClient.kubeletURL
	if newKubeletClient.config.scheme == "https" {
		rawConnectionInfo["verify_tls"] = strconv.FormatBool(newKubeletClient.config.tlsVerify)
		if newKubeletClient.config.caPath != "" {
			rawConnectionInfo["ca_cert"] = newKubeletClient.config.caPath
		}
		if newKubeletClient.config.clientCertPath != "" && newKubeletClient.config.clientKeyPath != "" {
			rawConnectionInfo["client_crt"] = newKubeletClient.config.clientCertPath
			rawConnectionInfo["client_key"] = newKubeletClient.config.clientKeyPath
		}
		if newKubeletClient.config.token != "" {
			rawConnectionInfo["token"] = newKubeletClient.config.token
		}
	}

	return newKubeletClient, rawConnectionInfo, nil
}

func (ku *KubeUtil) init() error {
	var err error

	newKubeletClient, newRawConnectionInfo, err := ku.initKubeletClient()
	if err != nil {
		return err
	}

	ku.updateKubeletClient(newKubeletClient, newRawConnectionInfo)

	if pkgconfigsetup.Datadog().GetBool("kubelet_use_api_server") {
		ku.useAPIServer = true
		nodeName, err := ku.getNodeNameFromStatsSummary(context.Background())
		if err != nil {
			return err
		}

		// We don't need to lock the node name mutex here because:
		// - The "init" method is called under the globalKubeUtilMutex lock, which ensures that no other thread can access the node name
		// - The "init" method is called once, so no concurrent access to the node name is possible
		newKubeletClient.config.nodeName = nodeName
		ku.nodeName = nodeName
	}

	if env.IsFeaturePresent(env.PodResources) {
		ku.podResourcesClient, err = NewPodResourcesClient(pkgconfigsetup.Datadog())
		if err != nil {
			log.Warnf("Failed to create pod resources client, resource data will not be available: %s", err)
		}
	}

	if env.IsFeaturePresent(env.KubernetesDevicePlugins) {
		ku.devicePluginsClient, err = NewDevicePluginClient(pkgconfigsetup.Datadog())
		if err != nil {
			log.Warnf("Failed to create device plugins client, devices health will not be available: %s", err)
		}
	}

	return nil
}

// NewKubeUtil returns a new KubeUtil
func NewKubeUtil() *KubeUtil {
	return &KubeUtil{
		rawConnectionInfo:    make(map[string]string),
		podListCacheDuration: pkgconfigsetup.Datadog().GetDuration("kubelet_cache_pods_duration") * time.Second,
		podUnmarshaller:      NewPodUnmarshaller(),
	}
}

// ResetGlobalKubeUtil is a helper to remove the current KubeUtil global
// It is ONLY to be used for tests
func ResetGlobalKubeUtil() {
	globalKubeUtilMutex.Lock()
	defer globalKubeUtilMutex.Unlock()
	globalKubeUtil = nil
}

// ResetCache deletes existing kubeutil related cache
func ResetCache() {
	cache.Cache.Delete(podListCacheKey)
}

// GetKubeUtilWithRetrier returns an instance of KubeUtil or a retrier. When
// ddot.KubeletDisabled, it returns a permanently failed retrier without
// contacting the kubelet.
func GetKubeUtilWithRetrier() (KubeUtilInterface, *retry.Retrier) {
	if ddot.KubeletDisabled(pkgconfigsetup.Datadog()) {
		return nil, kubeletDisabledRetrier()
	}

	globalKubeUtilMutex.Lock()
	defer globalKubeUtilMutex.Unlock()
	if globalKubeUtil == nil {
		globalKubeUtil = NewKubeUtil()
		globalKubeUtil.initRetry.SetupRetrier(&retry.Config{ //nolint:errcheck
			Name:              "kubeutil",
			AttemptMethod:     globalKubeUtil.init,
			Strategy:          retry.Backoff,
			InitialRetryDelay: 1 * time.Second,
			MaxRetryDelay:     5 * time.Minute,
		})

		// prepare a retrier to switch from HTTP to HTTPS if available
		globalKubeUtil.httpsRetry.SetupRetrier(&retry.Config{ //nolint:errcheck
			Name:              "kubeutil with HTTPS",
			AttemptMethod:     globalKubeUtil.initKubeletClientHTTPS, // call init(), returns an error until it uses HTTPS
			Strategy:          retry.Backoff,
			InitialRetryDelay: 10 * time.Second,
			MaxRetryDelay:     30 * time.Hour,
		})
	}
	err := globalKubeUtil.initRetry.TriggerRetry()
	if err != nil {
		log.Debugf("Kube util init error=%s", err.Error())
		return nil, &globalKubeUtil.initRetry
	}

	// try to switch to https
	if globalKubeUtil.getKubeletClient().config.scheme == "http" && time.Now().After(globalKubeUtil.httpsRetry.NextRetry()) {
		log.Info("kubelet client uses http, try https instead")
		err := globalKubeUtil.httpsRetry.TriggerRetry()

		// no error => happy path, we have HTTPS now.
		if err == nil {
			log.Info("successfully switched to https")
			return globalKubeUtil, nil
		}

		// when the error is `errFailedKubeletClientHTTPS` this mean we succeed to have a kubeletClient
		// but it uses HTTP, we failed to reach kubelet using HTTPS.
		// we can still return the client as is, as it works using HTTP only.
		// the next call to this function will retry reaching it using HTTPS
		if errors.Is(err, errFailedKubeletClientHTTPS) {
			log.Info("failed to try https, http only for now")
			return globalKubeUtil, nil
		}

		// error while init kubelet client
		return nil, &globalKubeUtil.httpsRetry
	}

	return globalKubeUtil, nil
}

// GetKubeUtil returns an instance of KubeUtil.
func GetKubeUtil() (KubeUtilInterface, error) {
	util, retrier := GetKubeUtilWithRetrier()
	if retrier != nil {
		return nil, retrier.LastError()
	}
	return util, nil
}

// StreamLogs connects to the kubelet and returns an open connection for the purposes of streaming container logs
func (ku *KubeUtil) StreamLogs(ctx context.Context, podNamespace, podName, containerName string, logOptions *StreamLogOptions) (io.ReadCloser, error) {
	query := fmt.Sprintf("follow=%t&timestamps=%t", logOptions.Follow, logOptions.Timestamps)
	if logOptions.SinceTime != nil {
		query += "&sinceTime=" + logOptions.SinceTime.Format(time.RFC3339)
	}
	path := fmt.Sprintf("/containerLogs/%s/%s/%s?%s", podNamespace, podName, containerName, query)
	return ku.getKubeletClient().queryWithResp(ctx, path)
}

func (ku *KubeUtil) getNodeNameFromStatsSummary(ctx context.Context) (string, error) {
	stats, err := ku.GetLocalStatsSummary(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to get kubernetes nodename from %s: %w", kubeletStatsSummary, err)
	}

	if stats.Node.NodeName == "" {
		return "", errors.New("stats endpoint returned an empty node name, can't determine nodename")
	}

	return stats.Node.NodeName, nil

}

// GetNodename returns the nodename
func (ku *KubeUtil) GetNodename(ctx context.Context) (string, error) {
	ku.nodeNameMutex.Lock()
	defer ku.nodeNameMutex.Unlock()

	if ku.nodeName != "" {
		return ku.nodeName, nil
	}

	var nodeName string

	if ku.useAPIServer {
		if ku.getKubeletClient().config.nodeName != "" {
			nodeName = ku.getKubeletClient().config.nodeName
		} else {
			statsNodeName, err := ku.getNodeNameFromStatsSummary(ctx)
			if err != nil {
				return "", err
			}

			nodeName = statsNodeName
		}

	} else {
		pods, err := ku.GetLocalPodList(ctx)
		if err != nil {
			return "", fmt.Errorf("error getting pod list from kubelet: %w", err)
		}

		for _, pod := range pods {
			if pod.Spec.NodeName != "" {
				nodeName = pod.Spec.NodeName
				break
			}
		}
		if nodeName == "" {
			return "", fmt.Errorf("failed to get the kubernetes nodename, pod list length: %d", len(pods))
		}
	}

	// Cache the node name, it's immutable
	ku.nodeName = nodeName

	return nodeName, nil
}

func (ku *KubeUtil) getLocalPodList(ctx context.Context) (*PodList, error) {
	var ok bool
	pods := PodList{}

	if ku.podListCacheDuration > 0 {
		if cached, hit := cache.Cache.Get(podListCacheKey); hit {
			pods, ok = cached.(PodList)
			if !ok {
				log.Errorf("Invalid pod list cache format, forcing a cache miss")
			} else {
				return &pods, nil
			}
		}
	}

	body, err := ku.queryPodList(ctx)
	if err != nil {
		return nil, pkgErrors.NewRetriable("podlist", err)
	}
	defer body.Close()

	err = ku.podUnmarshaller.Decode(body, &pods)
	if err != nil {
		return nil, pkgErrors.NewRetriable("podlist", fmt.Errorf("unable to unmarshal podlist, invalid or null: %w", err))
	}

	err = ku.addContainerResourcesData(ctx, pods.Items)
	if err != nil {
		log.Errorf("Error adding container resources data: %s", err)
	}

	// ensure we dont have nil pods
	tmpSlice := make([]*Pod, 0, len(pods.Items))
	for _, pod := range pods.Items {
		if pod != nil {
			// Validate allocation size.
			// Limits hardcoded here are huge enough to never be hit.
			if len(pod.Status.Containers) > 10000 ||
				len(pod.Status.InitContainers) > 10000 {
				log.Errorf("Pod %s has a crazy number of containers: %d or init containers: %d. Skipping it!",
					pod.Metadata.UID, len(pod.Status.Containers), len(pod.Status.InitContainers))
				continue
			}
			allContainers := make([]ContainerStatus, 0, len(pod.Status.InitContainers)+len(pod.Status.Containers)+len(pod.Status.EphemeralContainers))
			allContainers = append(allContainers, pod.Status.InitContainers...)
			allContainers = append(allContainers, pod.Status.Containers...)
			allContainers = append(allContainers, pod.Status.EphemeralContainers...)
			pod.Status.AllContainers = allContainers
			tmpSlice = append(tmpSlice, pod)
		}
	}
	pods.Items = tmpSlice

	if ku.podListCacheDuration > 0 {
		cache.Cache.Set(podListCacheKey, pods, ku.podListCacheDuration)
	}

	return &pods, nil
}

// queryPodList opens the pod list response. The caller must close it.
func (ku *KubeUtil) queryPodList(ctx context.Context) (io.ReadCloser, error) {
	kc := ku.getKubeletClient()
	_, response, err := kc.queryResp(ctx, kubeletPodPath)
	if err != nil {
		return nil, fmt.Errorf("error performing kubelet query %s%s: %w", kc.kubeletURL, kubeletPodPath, err)
	}
	if response.StatusCode != http.StatusOK {
		defer response.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return nil, fmt.Errorf("unexpected status code %d on %s%s: %s", response.StatusCode, kc.kubeletURL, kubeletPodPath, data)
	}
	return response.Body, nil
}

// addContainerResourcesData modifies the given pod list, populating the
// resources field of each container. If the pod resources API is not available,
// this is a no-op.
func (ku *KubeUtil) addContainerResourcesData(ctx context.Context, pods []*Pod) error {
	if ku.podResourcesClient == nil {
		return nil
	}

	containerResourcesMap, err := ku.podResourcesClient.GetContainerResourcesMap(ctx)
	if err != nil {
		return fmt.Errorf("error getting container resources data: %w", err)
	}

	for _, pod := range pods {
		ku.addResourcesToContainerList(containerResourcesMap, pod, pod.Status.InitContainers)
		ku.addResourcesToContainerList(containerResourcesMap, pod, pod.Status.Containers)
	}

	return nil
}

func (ku *KubeUtil) addResourcesToContainerList(containerResourcesMap map[ContainerKey][]ContainerAllocatedResource, pod *Pod, containers []ContainerStatus) {
	for i := range containers {
		container := &containers[i] // take the pointer so that we can modify the original
		key := ContainerKey{
			Namespace:     pod.Metadata.Namespace,
			PodName:       pod.Metadata.Name,
			ContainerName: container.Name,
		}
		allocatedResources, ok := containerResourcesMap[key]
		if !ok {
			continue
		}

		container.ResolvedAllocatedResources = append(container.ResolvedAllocatedResources, allocatedResources...)
	}
}

// GetDevicesList returns the list of devices registered to the kubelet on the node.
// Information is cached for as configured by kubernetes_kubelet_deviceplugins_cache_duration
func (ku *KubeUtil) GetDevicesList(ctx context.Context) ([]*Device, error) {
	if ku.devicePluginsClient == nil {
		return nil, nil
	}

	if err := ku.devicePluginsClient.Refresh(ctx); err != nil {
		return nil, err
	}

	info, err := ku.devicePluginsClient.ListDevices(ctx)
	if err != nil {
		return nil, err
	}

	devices := []*Device{}
	for _, d := range info {
		devices = append(devices, &Device{
			ID:      d.ID,
			Healthy: d.Health == devicepluginv1beta1.Healthy,
		})
	}

	return devices, nil
}

// GetLocalPodList returns the list of pods running on the node.
// If kubernetes_pod_expiration_duration is set, old exited pods
// will be filtered out to keep the podlist size down: see json.go
func (ku *KubeUtil) GetLocalPodList(ctx context.Context) ([]*Pod, error) {
	pods, err := ku.getLocalPodList(ctx)
	if err != nil {
		return nil, err
	}

	return pods.Items, nil
}

// GetLocalPodListWithMetadata returns the list of pods running on the node,
// along with metadata surrounding that list, such as the number of pods
// which were expired and therefore removed from the list when it was generated.
func (ku *KubeUtil) GetLocalPodListWithMetadata(ctx context.Context) (*PodList, error) {
	return ku.getLocalPodList(ctx)
}

// GetLocalStatsSummary returns node and pod stats from kubelet
func (ku *KubeUtil) GetLocalStatsSummary(ctx context.Context) (*kubeletv1alpha1.Summary, error) {
	data, code, err := ku.QueryKubelet(ctx, kubeletStatsSummary)
	if err != nil {
		return nil, pkgErrors.NewRetriable("statssummary", fmt.Errorf("error performing kubelet query %s%s: %w", ku.getKubeletClient().kubeletURL, kubeletStatsSummary, err))
	}
	if code != http.StatusOK {
		return nil, pkgErrors.NewRetriable("statssummary", fmt.Errorf("unexpected status code %d on %s%s: %s", code, ku.getKubeletClient().kubeletURL, kubeletStatsSummary, string(data)))
	}

	statsSummary := &kubeletv1alpha1.Summary{}
	if err := json.Unmarshal(data, statsSummary); err != nil {
		return nil, err
	}

	return statsSummary, nil
}

// QueryKubelet allows to query the KubeUtil registered kubelet API on the parameter path
// path commonly used are /healthz, /pods, /metrics
// return the content of the response, the response HTTP status code and an error in case of
func (ku *KubeUtil) QueryKubelet(ctx context.Context, path string) ([]byte, int, error) {
	return ku.getKubeletClient().query(ctx, path)
}

// GetRawConnectionInfo returns a map containging the url and credentials to connect to the kubelet
// It refreshes the auth token on each call.
// Possible map entries:
//   - url: full url with scheme (required)
//   - verify_tls: "true" or "false" string
//   - ca_cert: path to the kubelet CA cert if set
//   - token: content of the bearer token if set
//   - client_crt: path to the client cert if set
//   - client_key: path to the client key if set
func (ku *KubeUtil) GetRawConnectionInfo() map[string]string {
	ku.rawConnectionInfoMutex.Lock()
	defer ku.rawConnectionInfoMutex.Unlock()

	if ku.getKubeletClient().config.scheme == "https" && ku.getKubeletClient().config.token != "" {
		token, err := kubernetes.GetBearerToken(ku.getKubeletClient().config.tokenPath)
		if err != nil {
			log.Warnf("Couldn't read auth token defined in %q: %v", ku.getKubeletClient().config.tokenPath, err)
		} else {
			ku.rawConnectionInfo["token"] = token
		}
	}

	return maps.Clone(ku.rawConnectionInfo)
}

// GetRawMetrics returns the raw kubelet metrics payload
func (ku *KubeUtil) GetRawMetrics(ctx context.Context) ([]byte, error) {
	data, code, err := ku.QueryKubelet(ctx, kubeletMetricsPath)
	if err != nil {
		return nil, fmt.Errorf("error performing kubelet query %s%s: %s", ku.getKubeletClient().kubeletURL, kubeletMetricsPath, err)
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("unexpected status code %d on %s%s: %s", code, ku.getKubeletClient().kubeletURL, kubeletMetricsPath, string(data))
	}

	return data, nil
}

// GetConfig returns the kubelet configuration from /configz. Since
// kubernetes/kubernetes#136044, the inner kubeletconfig object carries
// APIVersion and Kind; older kubelets leave them empty.
func (ku *KubeUtil) GetConfig(ctx context.Context) ([]byte, *ConfigDocument, error) {
	bytes, code, err := ku.QueryKubelet(ctx, kubeletConfigPath)
	if err != nil {
		return bytes, nil, fmt.Errorf("error performing kubelet query %s%s: %w", ku.getKubeletClient().kubeletURL, kubeletConfigPath, err)
	}
	if code != http.StatusOK {
		return bytes, nil, fmt.Errorf("unexpected status code %d on %s%s: %s", code, ku.getKubeletClient().kubeletURL, kubeletConfigPath, string(bytes))
	}

	var config *ConfigDocument
	err = json.Unmarshal(bytes, &config)
	if err != nil {
		return bytes, nil, err
	}

	return bytes, config, nil
}

// IsPodReady return a bool if the Pod is ready
func IsPodReady(pod *Pod) bool {
	// static pods are always reported as Pending, so we make an exception there
	if pod.Status.Phase == "Pending" && isPodStatic(pod) {
		return true
	}

	if pod.Status.Phase != "Running" {
		return false
	}

	for _, status := range pod.Status.Conditions {
		if status.Type == "Ready" && status.Status == "True" {
			return true
		}
	}
	return false
}

// isPodStatic identifies whether a pod is static or not based on an annotation
// Static pods can be sent to the kubelet from files or an http endpoint.
func isPodStatic(pod *Pod) bool {
	if source, ok := pod.Metadata.Annotations[configSourceAnnotation]; ok && (source == "file" || source == "http") {
		return len(pod.Status.Containers) == 0
	}
	return false
}
