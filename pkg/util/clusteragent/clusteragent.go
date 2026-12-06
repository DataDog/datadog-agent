// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package clusteragent

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	nativeerrors "errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-agent/pkg/api/security"
	pkgapiutil "github.com/DataDog/datadog-agent/pkg/api/util"
	apiv1 "github.com/DataDog/datadog-agent/pkg/clusteragent/api/v1"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/errors"
	pbgo "github.com/DataDog/datadog-agent/pkg/proto/pbgo/process"
	eksidentity "github.com/DataDog/datadog-agent/pkg/util/eks/identity"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/retry"
	"github.com/DataDog/datadog-agent/pkg/version"
)

/*
Client to query the Datadog Cluster Agent (DCA) API.
*/

const (
	authorizationHeaderKey = "Authorization"
	// RealIPHeader refers to the cluster level check runner ip passed in the request headers
	RealIPHeader          = "X-Real-Ip"
	languageDetectionPath = "api/v1/languagedetection"
)

var globalClusterAgentClient *DCAClient

// globalClusterAgentClientMu guards the creation of globalClusterAgentClient.
var globalClusterAgentClientMu sync.Mutex

// defaultTransport is a copy of http.DefaultTransport with adapted settings
func defaultTransport(tlsConfig *tls.Config) http.RoundTripper {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   1 * time.Second,
			KeepAlive: 20 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     false,
		TLSClientConfig:       tlsConfig,
		TLSHandshakeTimeout:   5 * time.Second,
		MaxConnsPerHost:       1,
		MaxIdleConnsPerHost:   1,
		IdleConnTimeout:       60 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 3 * time.Second,
	}
}

type metadataNames []string

// Metadata represents the metadata of a kubernetes resource including its name, namespace, annotations and labels
type Metadata struct {
	Name        string
	Namespace   string
	Annotations map[string]string
	Labels      map[string]string
}

// NodeSystemInfo is the subset of NodeSystemInfo from k8s.io/api/core/v1
type NodeSystemInfo struct {
	KernelVersion           string
	OSImage                 string
	ContainerRuntimeVersion string
	KubeletVersion          string
	OperatingSystem         string
	Architecture            string
}

// NodeCondition is a node condition, type and status only.
type NodeCondition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

// NodeStatus holds the conditions and the cordon state (spec.unschedulable) of a node.
type NodeStatus struct {
	// Conditions is nil when the answer has no conditions field: not an answer of
	// the endpoint, rather than a node without conditions.
	Conditions    *[]NodeCondition `json:"conditions"`
	Unschedulable bool             `json:"unschedulable"`
}

// DCAClientInterface is required to query the API of Datadog cluster agent
type DCAClientInterface interface {
	Version(withRefresh bool) version.Version
	ClusterAgentAPIEndpoint() string

	GetNodeLabels(nodeName string) (map[string]string, error)
	GetNodeAnnotations(nodeName string, filter ...string) (map[string]string, error)
	GetNodeInfo(nodeName string, filter ...string) (*NodeSystemInfo, error)

	GetNodeUID(nodeName string) (string, error)
	GetNamespaceLabels(nsName string) (map[string]string, error)
	GetNamespaceMetadata(nsName string) (*Metadata, error)
	GetPodsMetadataForNode(nodeName string) (apiv1.NamespacesPodsStringsSet, error)
	GetKubernetesMetadataNames(nodeName, ns, podName string) ([]string, error)
	GetCFAppsMetadataForNode(nodename string) (map[string][]string, error)

	PostClusterCheckStatus(ctx context.Context, nodeName string, status types.NodeStatus) (types.StatusResponse, error)
	GetClusterCheckConfigs(ctx context.Context, nodeName string) (types.ConfigResponse, error)
	GetEndpointsCheckConfigs(ctx context.Context, nodeName string) (types.ConfigResponse, error)
	GetKubernetesClusterID() (string, error)
	GetEKSClusterIdentity(ctx context.Context) (*eksidentity.ClusterIdentity, error)

	PostLanguageMetadata(ctx context.Context, data *pbgo.ParentLanguageAnnotationRequest) error
	SupportsNamespaceMetadataCollection() bool
}

// DCAClient is required to query the API of Datadog cluster agent
type DCAClient struct {
	// used to setup the DCAClient
	initRetry retry.Retrier
	transport http.RoundTripper

	clusterAgentAPIEndpoint       string // ${SCHEME}://${clusterAgentHost}:${PORT}
	clusterAgentAPIRequestHeaders http.Header

	clusterAgentClientLock sync.RWMutex
	// initMu serializes GetClusterAgentClient's calls to the init retrier.
	initMu                sync.Mutex
	clusterAgentVersion   version.Version // Version of the cluster-agent we're connected to
	clusterAgentAPIClient *http.Client
	leaderClient          *leaderClient

	// reconnectHandlerOnce ensures startReconnectHandler is only ever started once for
	// this DCAClient, even if init() runs concurrently (e.g. via overlapping retries).
	reconnectHandlerOnce sync.Once
}

// resetGlobalClusterAgentClient is a helper to remove the current DCAClient global
// It is ONLY to be used for tests
func resetGlobalClusterAgentClient() {
	globalClusterAgentClientMu.Lock()
	defer globalClusterAgentClientMu.Unlock()
	globalClusterAgentClient = nil
}

// getGlobalClusterAgentClient returns the global DCAClient, creating it on first use. Startup
// components (the tagger, DogStatsD, OTLP) can make their first call concurrently, so creation is
// guarded. A mutex rather than sync.Once, since tests reset the global.
func getGlobalClusterAgentClient() *DCAClient {
	globalClusterAgentClientMu.Lock()
	defer globalClusterAgentClientMu.Unlock()
	if globalClusterAgentClient == nil {
		globalClusterAgentClient = newDCAClient(nil)
	}
	return globalClusterAgentClient
}

// GetClusterAgentClient returns or init the DCAClient
func GetClusterAgentClient() (*DCAClient, error) {
	client := getGlobalClusterAgentClient()
	// Concurrent first callers (the cluster ID call and the identity fetch of a Fargate sidecar,
	// the tagger, DogStatsD) would each run init(), which writes the client's fields. One runs it
	// and the others wait for its result.
	client.initMu.Lock()
	err := client.initRetry.TriggerRetry()
	client.initMu.Unlock()
	if err != nil {
		log.Debugf("Cluster Agent init error: %v", err)
		return nil, err
	}
	return client, nil
}

func newDCAClient(transport http.RoundTripper) *DCAClient {
	c := &DCAClient{transport: transport}
	c.initRetry.SetupRetrier(&retry.Config{ //nolint:errcheck
		Name:              "clusterAgentClient",
		AttemptMethod:     c.init,
		Strategy:          retry.Backoff,
		InitialRetryDelay: 1 * time.Second,
		MaxRetryDelay:     5 * time.Minute,
	})
	return c
}

func (c *DCAClient) init() error {
	var err error

	endpoint, err := utils.GetClusterAgentEndpoint()
	if err != nil {
		return err
	}

	authToken, err := security.GetClusterAgentAuthToken(pkgconfigsetup.Datadog())
	if err != nil {
		return err
	}

	headers := http.Header{}
	headers.Set(authorizationHeaderKey, "Bearer "+authToken)
	podIP := pkgconfigsetup.Datadog().GetString("clc_runner_host")
	headers.Set(RealIPHeader, podIP)

	// init() can run concurrently with readers (buildURL/doQuery/ClusterAgentAPIEndpoint)
	// via GetClusterAgentClient retries racing with ClusterChecksConfigProvider.IsUpToDate.
	// Guard the endpoint and request headers with the same lock that protects the
	// HTTP client and version (see #54638); build the values on locals first so we
	// don't hold the lock while doing config lookups.
	c.clusterAgentClientLock.Lock()
	c.clusterAgentAPIEndpoint = endpoint
	c.clusterAgentAPIRequestHeaders = headers
	c.clusterAgentClientLock.Unlock()

	if err := c.initHTTPClient(); err != nil {
		return err
	}

	// Run DCA connection refresh. Guarded by a sync.Once so that concurrent calls to
	// init() (e.g. overlapping retries from GetClusterAgentClient) don't spawn multiple
	// reconnect-handler goroutines racing on this DCAClient's state.
	c.reconnectHandlerOnce.Do(func() {
		c.startReconnectHandler(time.Duration(pkgconfigsetup.Datadog().GetInt64("cluster_agent.client_reconnect_period_seconds")) * time.Second)
	})

	log.Infof("Successfully connected to the Datadog Cluster Agent %s", c.clusterAgentVersion.String())
	return nil
}

func (c *DCAClient) startReconnectHandler(reconnectPeriod time.Duration) {
	if reconnectPeriod <= 0 {
		return
	}

	go func() {
		t := time.NewTicker(reconnectPeriod)
		defer t.Stop()
		for {
			<-t.C
			err := c.initHTTPClient()
			if err != nil {
				log.Infof("Failed to re-create HTTP Connection, err: %v", err)
			}
		}
	}()
}

func (c *DCAClient) initHTTPClient() error {
	var err error

	// Get Cross Node Client TLS Config
	tlsConfig, err := pkgapiutil.GetCrossNodeClientTLSConfig()
	if err != nil {
		return fmt.Errorf("failed to get cross-node client TLS config: %w", err)
	}

	transport := c.transport
	if transport == nil {
		transport = defaultTransport(tlsConfig)
	}
	clusterAgentAPIClient := &http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
	}

	// We need to have a client to perform `GetVersion`, only happens during the first call
	c.clusterAgentClientLock.Lock()
	if c.clusterAgentAPIClient == nil {
		c.clusterAgentAPIClient = clusterAgentAPIClient
	}
	c.clusterAgentClientLock.Unlock()

	// Validate the cluster-agent client by checking the version
	clusterAgentVersion, err := c.getVersion()
	if err != nil {
		return err
	}

	c.clusterAgentClientLock.Lock()
	defer c.clusterAgentClientLock.Unlock()
	c.clusterAgentAPIClient = clusterAgentAPIClient
	c.clusterAgentVersion = clusterAgentVersion

	// Before DCA 1.21, we cannot rely on DCA follower forwarding, creating a leaderClient in this case
	// TODO: Remove when we drop compatibility
	if c.clusterAgentVersion.Major == 1 && c.clusterAgentVersion.Minor < 21 {
		log.Warnf("You're using an older Cluster Agent version. Newer Agent versions work best with Cluster Agent >= 1.21")
		c.initLeaderClient()
	}

	return nil
}

func (c *DCAClient) initLeaderClient() {
	c.leaderClient = newLeaderClient(c.clusterAgentAPIClient, c.clusterAgentAPIEndpoint)
}

// Version returns ClusterAgentVersion already stored in the DCAClient
// It refreshes the cached version before returning it if withRefresh is true
func (c *DCAClient) Version(withRefresh bool) version.Version {
	if withRefresh {
		ver, err := c.getVersion()
		if err != nil {
			log.Errorf("failed to refresh cluster agent version")
		} else {
			c.clusterAgentClientLock.Lock()
			c.clusterAgentVersion = ver
			c.clusterAgentClientLock.Unlock()
		}
	}

	c.clusterAgentClientLock.RLock()
	defer c.clusterAgentClientLock.RUnlock()

	return c.clusterAgentVersion
}

// ClusterAgentAPIEndpoint returns the Agent API Endpoint URL as a string
func (c *DCAClient) ClusterAgentAPIEndpoint() string {
	c.clusterAgentClientLock.RLock()
	defer c.clusterAgentClientLock.RUnlock()
	return c.clusterAgentAPIEndpoint
}

// TODO: remove when we drop compatibility with older Agents, see end of `init()`
func (c *DCAClient) buildURL(useLeaderClient bool, path string) string {
	if useLeaderClient && c.leaderClient != nil {
		return c.leaderClient.buildURL(path)
	}

	c.clusterAgentClientLock.RLock()
	defer c.clusterAgentClientLock.RUnlock()
	return c.clusterAgentAPIEndpoint + "/" + path
}

// requestHeaders returns a copy of the request headers safe to mutate. It takes the
// read lock so it doesn't race with init() rebuilding the headers.
func (c *DCAClient) requestHeaders() http.Header {
	c.clusterAgentClientLock.RLock()
	defer c.clusterAgentClientLock.RUnlock()
	return c.clusterAgentAPIRequestHeaders.Clone()
}

// TODO: remove when we drop compatibility with older Agents, see end of `init()`
func (c *DCAClient) httpClient(useLeaderClient bool) *http.Client {
	c.clusterAgentClientLock.RLock()
	defer c.clusterAgentClientLock.RUnlock()

	if useLeaderClient && c.leaderClient != nil {
		return &c.leaderClient.Client
	}

	return c.clusterAgentAPIClient
}

// StatusError is returned when the Cluster Agent answered a query with a non-200 HTTP status,
// as opposed to the query failing before any answer was received. It unwraps to the
// remote-service error, so errors.IsRemoteService still matches it.
type StatusError struct {
	StatusCode int
	// RetryLater is set by GetEKSClusterIdentity when the answer can change within a node's
	// startup budget (see identityAnswerCanChange).
	RetryLater bool
	Err        error
	// header is the answer's headers, for the query method to read what belongs to it.
	header http.Header
}

func (e *StatusError) Error() string {
	return e.Err.Error()
}

func (e *StatusError) Unwrap() error {
	return e.Err
}

// TODO: remove the client parameter when we drop compatibility with older Agents, see end of `init()`
func (c *DCAClient) doQuery(ctx context.Context, path, method string, body io.Reader, readResponseBody, useLeaderClient bool) ([]byte, error) {
	respBody, err := c.doQueryWithStatus(ctx, path, method, body, readResponseBody, useLeaderClient)
	var statusErr *StatusError
	if nativeerrors.As(err, &statusErr) {
		return nil, statusErr.Err
	}
	return respBody, err
}

// doQueryWithStatus is doQuery, except that a non-200 answer is returned as a *StatusError.
func (c *DCAClient) doQueryWithStatus(ctx context.Context, path, method string, body io.Reader, readResponseBody, useLeaderClient bool) ([]byte, error) {
	url := c.buildURL(useLeaderClient, path)
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, fmt.Errorf("unable to build request during query to: %s, err: %w", url, err)
	}
	req.Header = c.requestHeaders()

	client := c.httpClient(useLeaderClient)
	resp, err := client.Do(req)
	if err != nil {
		if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
			err = errors.NewTimeoutError(url, err)
		}

		return nil, errors.NewRemoteServiceError(url, err.Error())
	}
	defer resp.Body.Close()

	if readResponseBody && resp.StatusCode == http.StatusOK {
		respBody, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, errors.NewRemoteServiceError(url, err.Error())
		}

		return respBody, nil
	}

	// Make sure we read always body, required to re-use HTTP Connections
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{
			StatusCode: resp.StatusCode,
			Err:        errors.NewRemoteServiceError(url, resp.Status),
			header:     resp.Header,
		}
	}
	return nil, nil
}

func (c *DCAClient) doJSONQuery(ctx context.Context, path, method string, body io.Reader, obj interface{}, useLeaderClient bool) error {
	respBody, err := c.doQuery(ctx, path, method, body, true, useLeaderClient)
	if err != nil {
		return err
	}

	err = json.Unmarshal(respBody, obj)
	if err != nil {
		return fmt.Errorf("failed to unmarshal JSON from URL: %s, err: %w, raw message: %q", path, err, respBody)
	}

	return nil
}

// TODO: remove when we drop compatibility with older Agents, see end of `init()`
func (c *DCAClient) doJSONQueryToLeader(ctx context.Context, path, method string, body io.Reader, obj interface{}) error {
	if c.leaderClient == nil {
		return c.doJSONQuery(ctx, path, method, body, obj, false)
	}

	willRetry := c.leaderClient.hasLeader()
	err := c.doJSONQuery(ctx, path, method, body, obj, true)
	if err != nil && willRetry {
		log.Debugf("Got error on leader, retrying via the service: %v", err)
		c.leaderClient.resetURL()
		err = c.doJSONQuery(ctx, path, method, body, obj, true)
	}

	return err
}

// getVersion fetches the version of the Cluster Agent
func (c *DCAClient) getVersion() (version.Version, error) {
	var version version.Version
	err := c.doJSONQuery(context.TODO(), "version", "GET", nil, &version, false)
	return version, err
}

// GetNodeLabels returns the node labels from the Cluster Agent.
func (c *DCAClient) GetNodeLabels(nodeName string) (map[string]string, error) {
	var result map[string]string
	err := c.doJSONQuery(context.TODO(), "api/v1/tags/node/"+nodeName, "GET", nil, &result, false)
	return result, err
}

// GetNamespaceLabels returns the namespace labels from the Cluster Agent.
func (c *DCAClient) GetNamespaceLabels(nsName string) (map[string]string, error) {
	var result map[string]string
	err := c.doJSONQuery(context.TODO(), "api/v1/tags/namespace/"+nsName, "GET", nil, &result, false)
	return result, err
}

// GetNodeUID returns the node UID from the Cluster Agent.
func (c *DCAClient) GetNodeUID(nodeName string) (string, error) {
	var result map[string]string

	err := c.doJSONQuery(context.TODO(), "api/v1/uid/node/"+nodeName, "GET", nil, &result, false)
	log.Debugf("GetNodeUID from DCA for node '%s': %v", nodeName, result)

	if err != nil {
		log.Debugf("Error getting node UID from DCA: %v", err)
		return "", err
	}
	return result["uid"], nil
}

// GetNamespaceMetadata returns the namespace metadata from the Cluster Agent.
func (c *DCAClient) GetNamespaceMetadata(nsName string) (*Metadata, error) {
	var result Metadata
	err := c.doJSONQuery(context.TODO(), "api/v1/metadata/namespace/"+nsName, "GET", nil, &result, false)
	return &result, err
}

// GetNodeAnnotations returns the node annotations from the Cluster Agent.
func (c *DCAClient) GetNodeAnnotations(nodeName string, filter ...string) (map[string]string, error) {
	var result map[string]string

	base := "api/v1/annotations/node/" + nodeName
	path, err := buildQueryList(base, "filter", filter)
	if err != nil {
		return result, err
	}

	err = c.doJSONQuery(context.TODO(), path, "GET", nil, &result, false)
	return result, err
}

// GetNodeInfo returns the node system info from the Cluster Agent.
func (c *DCAClient) GetNodeInfo(nodeName string, filter ...string) (*NodeSystemInfo, error) {
	ni := NodeSystemInfo{}
	base := "api/v1/info/node/" + nodeName
	path, err := buildQueryList(base, "filter", filter)
	if err != nil {
		return nil, err
	}

	err = c.doJSONQuery(context.TODO(), path, "GET", nil, &ni, false)
	return &ni, err
}

// GetNodeStatus returns the conditions and cordon state of a node from the Cluster Agent.
func (c *DCAClient) GetNodeStatus(nodeName string) (*NodeStatus, error) {
	var result NodeStatus
	err := c.doJSONQuery(context.TODO(), "api/v1/info/node/"+nodeName+"/status", "GET", nil, &result, false)
	return &result, err
}

// GetCFAppsMetadataForNode returns the CF application tags from the Cluster Agent.
func (c *DCAClient) GetCFAppsMetadataForNode(nodename string) (map[string][]string, error) {
	var result map[string][]string
	err := c.doJSONQuery(context.TODO(), "api/v1/tags/cf/apps/"+nodename, "GET", nil, &result, false)
	return result, err
}

// GetPodsMetadataForNode queries the datadog cluster agent to get nodeName registered
// Kubernetes pods metadata.
func (c *DCAClient) GetPodsMetadataForNode(nodeName string) (apiv1.NamespacesPodsStringsSet, error) {
	/* https://host:port/api/v1/tags/pod/{nodeName}
	response example:
	{
		"Nodes": {
			"node1": {
				"services": {
					"default": {
						"datadog-monitoring-cluster-agent-58f45b9b44-pkxrv": {
							"datadog-monitoring-cluster-agent": {},
							"datadog-monitoring-cluster-agent-metrics-api": {}
						}
					},
					"kube-system": {
						"kube-dns-6b98c9c9bf-ts7gc": {
							"kube-dns": {}
						}
					}
				}
			}
		}
	}
	*/
	metadataPodPayload := apiv1.NewMetadataResponse()
	err := c.doJSONQuery(context.TODO(), "api/v1/tags/pod/"+nodeName, "GET", nil, metadataPodPayload, false)
	if err != nil {
		return nil, err
	}
	if _, ok := metadataPodPayload.Nodes[nodeName]; !ok {
		return nil, fmt.Errorf("cluster agent didn't return pods metadata for node: %s", nodeName)
	}
	return metadataPodPayload.Nodes[nodeName].Services, nil
}

// GetKubernetesMetadataNames queries the datadog cluster agent to get nodeName/podName registered
// Kubernetes metadata.
func (c *DCAClient) GetKubernetesMetadataNames(nodeName, ns, podName string) ([]string, error) {
	var metadataNames metadataNames
	err := c.doJSONQuery(context.TODO(), fmt.Sprintf("api/v1/tags/pod/%s/%s/%s", nodeName, ns, podName), "GET", nil, &metadataNames, false)
	if err != nil {
		return nil, err
	}
	return metadataNames, nil
}

// GetKubernetesClusterID queries the datadog cluster agent to get the Kubernetes cluster ID
// Prefer calling clustername.GetClusterID which has a cached response
func (c *DCAClient) GetKubernetesClusterID() (string, error) {
	var clusterID string
	err := c.doJSONQuery(context.TODO(), "api/v1/cluster/id", "GET", nil, &clusterID, false)
	if err != nil {
		return "", err
	}
	return clusterID, nil
}

// identityAnswerCanChange reports whether an identity answer with this status and
// eksidentity.RetryLaterHeader value can change within a node's startup budget. The Cluster
// Agent marks every answer it produces. An unmarked answer comes from something in front of it
// (a proxy, a mesh sidecar, a crash), and is worth retrying when it is a 408, a 429 or a 5xx.
// A 404 is final, marked or not, and so are 401 and 403. A Cluster Agent built before the
// identity endpoint answers 403: its token middleware does not list the path as external and
// rejects the node's token as an intra-pod token before routing.
func identityAnswerCanChange(status int, mark string) bool {
	switch {
	case status == http.StatusNotFound || status == http.StatusUnauthorized || status == http.StatusForbidden:
		return false
	case mark != "":
		return mark == "true"
	default:
		return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
	}
}

// GetEKSClusterIdentity queries the Cluster Agent for authoritative EKS identity. When the Cluster
// Agent answers with a non-200 status, the error is a *StatusError, with RetryLater set by
// identityAnswerCanChange.
func (c *DCAClient) GetEKSClusterIdentity(ctx context.Context) (*eksidentity.ClusterIdentity, error) {
	path := "api/v1/cluster/eks-identity"
	respBody, err := c.doQueryWithStatus(ctx, path, "GET", nil, true, false)
	if err != nil {
		var statusErr *StatusError
		if nativeerrors.As(err, &statusErr) {
			statusErr.RetryLater = identityAnswerCanChange(statusErr.StatusCode, statusErr.header.Get(eksidentity.RetryLaterHeader))
		}
		return nil, err
	}
	identity := &eksidentity.ClusterIdentity{}
	if err := json.Unmarshal(respBody, identity); err != nil {
		return nil, fmt.Errorf("failed to unmarshal JSON from URL: %s, err: %w, raw message: %q", path, err, respBody)
	}
	return identity, nil
}

// PostLanguageMetadata is called by the core-agent's language detection client
func (c *DCAClient) PostLanguageMetadata(ctx context.Context, data *pbgo.ParentLanguageAnnotationRequest) error {
	queryBody, err := proto.Marshal(data)
	if err != nil {
		return err
	}

	// query https://host:port/api/v1/languagedetection without expecting a response
	_, err = c.doQuery(ctx, languageDetectionPath, "POST", bytes.NewBuffer(queryBody), false, false)
	return err
}

// SupportsNamespaceMetadataCollection returns true only if the cluster agent supports collecting namespace metadata
func (c *DCAClient) SupportsNamespaceMetadataCollection() bool {
	dcaVersion := c.Version(false)
	return dcaVersion.Major >= 7 && dcaVersion.Minor >= 55
}

func buildQueryList(path string, key string, list []string) (string, error) {
	if key == "" {
		return "", nativeerrors.New("URL query parameter list must not have an empty key")
	}

	encodedKey := url.QueryEscape(key)

	var builder strings.Builder
	builder.WriteString(path)
	for i, val := range list {
		encodedVal := url.QueryEscape(val)
		if i == 0 {
			builder.WriteString("?") // first parameter starts with a ?
		} else {
			builder.WriteString("&") // the rest start with &
		}
		builder.WriteString(encodedKey)
		builder.WriteString("=")
		builder.WriteString(encodedVal)
	}
	return builder.String(), nil
}
