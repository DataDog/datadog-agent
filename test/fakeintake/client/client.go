// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package client implements helpers APIs to interact with a [fakeintake server] from go tests
// Helpers fetch fakeintake endpoints, unpackage payloads and store parsed data in aggregators
//
// # Using fakeintake in go tests
//
// In this example we assert that a fakeintake running at localhost on port 8080 received
// "system.uptime" metrics with tags "app:system" and values in range 4226000 < value < 4226050.
//
//	client := NewClient("http://localhost:8080")
//	metrics, err := client.FilterMetrics("system.uptime",
//			WithTags[*aggregator.MetricSeries]([]string{"app:system"}),
//			WithMetricValueInRange(4226000, 4226050))
//	assert.NoError(t, err)
//	assert.NotEmpty(t, metrics)
//
// In this example we assert that a fakeintake running at localhost on port 8080 received
// logs by service "system" with tags "app:system" and content containing "totoro"
//
//	client := NewClient("http://localhost:8080")
//	logs, err := client.FilterLogs("system",
//			WithTags[*aggregator.Log]([]string{"totoro"}),
//	assert.NoError(t, err)
//	assert.NotEmpty(t, logs)
//
// In this example we assert that a fakeintake running at localhost on port 8080 received
// check runs by name "totoro" with tags "status:ok"
//
//	client := NewClient("http://localhost:8080")
//	logs, err := client.GetCheckRun("totoro")
//	assert.NoError(t, err)
//	assert.NotEmpty(t, logs)
//
// [fakeintake server]: https://pkg.go.dev/github.com/DataDog/datadog-agent@main/test/fakeintake/server
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/samber/lo"

	agentmodel "github.com/DataDog/agent-payload/v5/process"

	"github.com/DataDog/datadog-agent/pkg/metrics/event"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	"github.com/DataDog/datadog-agent/test/fakeintake/api"
	"github.com/DataDog/datadog-agent/test/fakeintake/client/flare"
)

const (
	defaultGetTimeout            = 15 * time.Second
	fakeintakeIDHeader           = "Fakeintake-ID"
	metricsEndpoint              = "/api/v2/series"
	metricsV1Endpoint            = "/api/v1/series"
	metricsV3Endpoint            = "/api/intake/metrics/v3/series"
	sketchesEndpoint             = "/api/beta/sketches"
	sketchesV3Endpoint           = "/api/intake/metrics/v3/sketches"
	intakeEndpoint               = "/intake/"
	checkRunsEndpoint            = "/api/v1/check_run"
	logsEndpoint                 = "/api/v2/logs"
	complianceEndpoint           = "/api/v2/compliance"
	connectionsEndpoint          = "/api/v1/connections"
	processesEndpoint            = "/api/v1/collector"
	containersEndpoint           = "/api/v1/container"
	processDiscoveryEndpoint     = "/api/v1/discovery"
	agentDiscoveryEndpoint       = "/api/v2/agentdiscovery"
	genResourcesEndpoint         = "/api/v2/genresources"
	sdsResultEndpoint            = "/api/v2/sdsresult"
	containerImageEndpoint       = "/api/v2/contimage"
	containerLifecycleEndpoint   = "/api/v2/contlcycle"
	sbomEndpoint                 = "/api/v2/sbom"
	flareEndpoint                = "/support/flare"
	tracesEndpoint               = "/api/v0.2/traces"
	apmStatsEndpoint             = "/api/v0.2/stats"
	orchestratorEndpoint         = "/api/v2/orch"
	orchestratorManifestEndpoint = "/api/v2/orchmanif"
	metadataEndpoint             = "/api/v1/metadata"
	ndmEndpoint                  = "/api/v2/ndm"
	ndmflowEndpoint              = "/api/v2/ndmflow"
	netpathEndpoint              = "/api/v2/netpath"
	ncmEndpoint                  = "/api/v2/ndmconfig"
	apmTelemetryEndpoint         = "/api/v2/apmtelemetry"
	agentHealthEndpoint          = "/api/v2/agenthealth"
)

// ErrNoFlareAvailable is returned when no flare is available
var ErrNoFlareAvailable = errors.New("no flare available")

// Option is a configuration option for the client
type Option func(*Client)

// WithoutStrictFakeintakeIDCheck disables strict fakeintake ID check
func WithoutStrictFakeintakeIDCheck() Option {
	return func(c *Client) {
		c.strictFakeintakeIDCheck = false
	}
}

// WithGetBackoffDelay sets the delay between two retries in get
func WithGetBackoffDelay(delay time.Duration) Option {
	return func(c *Client) {
		c.getBackoffDelay = delay
	}
}

// WithGetBackoffRetries sets the number of retries in get
func WithGetBackoffRetries(retries uint) Option {
	return func(c *Client) {
		c.getBackoffRetries = retries
	}
}

// WithGetTimeout sets the timeout for each request to fakeintake.
func WithGetTimeout(timeout time.Duration) Option {
	return func(c *Client) {
		c.httpClient.Timeout = timeout
	}
}

// WithHTTPTransport sets the transport of every request to fakeintake, for instance one dialing an in-memory listener
// given to the server with server.WithListener. The Remote Config and Private Action Runner control requests then use
// the timeout set with WithGetTimeout too, rather than none as with http.DefaultClient.
func WithHTTPTransport(transport http.RoundTripper) Option {
	return func(c *Client) {
		c.httpClient.Transport = transport
	}
}

// controlHTTPClient returns the HTTP client of the Remote Config and Private Action Runner control requests:
// http.DefaultClient, or the client of the other requests when a transport is set with WithHTTPTransport, so they use
// that transport and the timeout set with WithGetTimeout.
func (c *Client) controlHTTPClient() *http.Client {
	if c.httpClient.Transport == nil {
		return http.DefaultClient
	}
	return c.httpClient
}

// Client is a fake intake client
type Client struct {
	fakeintakeID            string
	fakeIntakeURL           string
	strictFakeintakeIDCheck bool
	fakeintakeIDMutex       sync.RWMutex

	// Get retry parameters
	getBackoffRetries uint
	getBackoffDelay   time.Duration
	httpClient        *http.Client

	metricAggregator               aggregator.MetricAggregator
	metricAggregatorV1             aggregator.MetricAggregator
	metricAggregatorV3             aggregator.MetricAggregator
	sketchAggregator               aggregator.SketchAggregator
	sketchAggregatorV3             aggregator.SketchAggregator
	histogramAggregator            aggregator.HistogramAggregator
	checkRunAggregator             aggregator.CheckRunAggregator
	eventAggregator                aggregator.EventAggregator
	logAggregator                  aggregator.LogAggregator
	connectionAggregator           aggregator.ConnectionsAggregator
	processAggregator              aggregator.ProcessAggregator
	containerAggregator            aggregator.ContainerAggregator
	processDiscoveryAggregator     aggregator.ProcessDiscoveryAggregator
	agentDiscoveryAggregator       aggregator.AgentDiscoveryAggregator
	genResourcesAggregator         aggregator.GenResourcesAggregator
	sdsResultAggregator            aggregator.SDSResultAggregator
	containerImageAggregator       aggregator.ContainerImageAggregator
	containerLifecycleAggregator   aggregator.ContainerLifecycleAggregator
	sbomAggregator                 aggregator.SBOMAggregator
	traceAggregator                aggregator.TraceAggregator
	apmStatsAggregator             aggregator.APMStatsAggregator
	orchestratorAggregator         aggregator.OrchestratorAggregator
	orchestratorManifestAggregator aggregator.OrchestratorManifestAggregator
	metadataAggregator             aggregator.MetadataAggregator
	ndmAggregator                  aggregator.NDMAggregator
	ndmflowAggregator              aggregator.NDMFlowAggregator
	netpathAggregator              aggregator.NetpathAggregator
	ncmAggregator                  aggregator.NCMAggregator
	hostAggregator                 aggregator.HostTagsAggregator
	agentHealthAggregator          aggregator.AgentHealthAggregator
	agentTelemetryLogAggregator    aggregator.AgentTelemetryLogAggregator
}

// NewClient creates a new fake intake client
// fakeIntakeURL: the host of the fake Datadog intake server
func NewClient(fakeIntakeURL string, opts ...Option) *Client {
	client := &Client{
		strictFakeintakeIDCheck:        true,
		fakeintakeIDMutex:              sync.RWMutex{},
		getBackoffRetries:              4,
		getBackoffDelay:                5 * time.Second,
		httpClient:                     &http.Client{Timeout: defaultGetTimeout},
		fakeIntakeURL:                  strings.TrimSuffix(fakeIntakeURL, "/"),
		metricAggregator:               aggregator.NewMetricAggregator(),
		metricAggregatorV1:             aggregator.NewMetricAggregatorV1(),
		metricAggregatorV3:             aggregator.NewMetricAggregatorV3(),
		sketchAggregator:               aggregator.NewSketchAggregator(),
		sketchAggregatorV3:             aggregator.NewSketchAggregatorV3(),
		histogramAggregator:            aggregator.NewHistogramAggregator(),
		checkRunAggregator:             aggregator.NewCheckRunAggregator(),
		eventAggregator:                aggregator.NewEventAggregator(),
		logAggregator:                  aggregator.NewLogAggregator(),
		connectionAggregator:           aggregator.NewConnectionsAggregator(),
		processAggregator:              aggregator.NewProcessAggregator(),
		containerAggregator:            aggregator.NewContainerAggregator(),
		processDiscoveryAggregator:     aggregator.NewProcessDiscoveryAggregator(),
		agentDiscoveryAggregator:       aggregator.NewAgentDiscoveryAggregator(),
		genResourcesAggregator:         aggregator.NewGenResourcesAggregator(),
		sdsResultAggregator:            aggregator.NewSDSResultAggregator(),
		containerImageAggregator:       aggregator.NewContainerImageAggregator(),
		containerLifecycleAggregator:   aggregator.NewContainerLifecycleAggregator(),
		sbomAggregator:                 aggregator.NewSBOMAggregator(),
		traceAggregator:                aggregator.NewTraceAggregator(),
		apmStatsAggregator:             aggregator.NewAPMStatsAggregator(),
		orchestratorAggregator:         aggregator.NewOrchestratorAggregator(),
		orchestratorManifestAggregator: aggregator.NewOrchestratorManifestAggregator(),
		metadataAggregator:             aggregator.NewMetadataAggregator(),
		ndmAggregator:                  aggregator.NewNDMAggregator(),
		ndmflowAggregator:              aggregator.NewNDMFlowAggregator(),
		netpathAggregator:              aggregator.NewNetpathAggregator(),
		ncmAggregator:                  aggregator.NewNCMAggregator(),
		hostAggregator:                 aggregator.NewHostTagsAggregator(),
		agentHealthAggregator:          aggregator.NewAgentHealthAggregator(),
		agentTelemetryLogAggregator:    aggregator.NewAgentTelemetryLogAggregator(),
	}
	for _, opt := range opts {
		opt(client)
	}

	return client
}

// PayloadFilter is used to filter payloads by name and resource type
type PayloadFilter struct {
	Name         string
	ResourceType agentmodel.MessageType
}

func (c *Client) getMetrics() error {
	payloads, err := c.getFakePayloads(metricsEndpoint)
	if err != nil {
		return err
	}
	return c.metricAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getCheckRuns() error {
	payloads, err := c.getFakePayloads(checkRunsEndpoint)
	if err != nil {
		return err
	}
	return c.checkRunAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getEvents() error {
	payloads, err := c.getFakePayloads(intakeEndpoint)
	if err != nil {
		return err
	}
	return c.eventAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getLogs() error {
	payloads, err := c.getFakePayloads(logsEndpoint)
	if err != nil {
		return err
	}
	return c.logAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getConnections() error {
	payloads, err := c.getFakePayloads(connectionsEndpoint)
	if err != nil {
		return err
	}
	return c.connectionAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getProcesses() error {
	payloads, err := c.getFakePayloads(processesEndpoint)
	if err != nil {
		return err
	}
	return c.processAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getContainers() error {
	payloads, err := c.getFakePayloads(containersEndpoint)
	if err != nil {
		return err
	}
	return c.containerAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getProcessDiscoveries() error {
	payloads, err := c.getFakePayloads(processDiscoveryEndpoint)
	if err != nil {
		return err
	}
	return c.processDiscoveryAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getAgentDiscoveryPayloads() error {
	payloads, err := c.getFakePayloads(agentDiscoveryEndpoint)
	if err != nil {
		return err
	}
	return c.agentDiscoveryAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getSDSResults() error {
	payloads, err := c.getFakePayloads(sdsResultEndpoint)
	if err != nil {
		return err
	}
	return c.sdsResultAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getContainerImages() error {
	payloads, err := c.getFakePayloads(containerImageEndpoint)
	if err != nil {
		return err
	}
	return c.containerImageAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getContainerLifecycleEvents() error {
	payloads, err := c.getFakePayloads(containerLifecycleEndpoint)
	if err != nil {
		return err
	}
	return c.containerLifecycleAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getSBOMs() error {
	payloads, err := c.getFakePayloads(sbomEndpoint)
	if err != nil {
		return err
	}
	return c.sbomAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getTraces() error {
	payloads, err := c.getFakePayloads(tracesEndpoint)
	if err != nil {
		return err
	}
	return c.traceAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getOrchestratorResources() error {
	payloads, err := c.getFakePayloads(orchestratorEndpoint)
	if err != nil {
		return err
	}
	return c.orchestratorAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getOrchestratorManifests() error {
	payloads, err := c.getFakePayloads(orchestratorManifestEndpoint)
	if err != nil {
		return err
	}
	return c.orchestratorManifestAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getAPMStats() error {
	payloads, err := c.getFakePayloads(apmStatsEndpoint)
	if err != nil {
		return err
	}
	return c.apmStatsAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getNDMPayloads() error {
	payloads, err := c.getFakePayloads(ndmEndpoint)
	if err != nil {
		return err
	}
	return c.ndmAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getNDMFlows() error {
	payloads, err := c.getFakePayloads(ndmflowEndpoint)
	if err != nil {
		return err
	}
	return c.ndmflowAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getNetpathEvents() error {
	payloads, err := c.getFakePayloads(netpathEndpoint)
	if err != nil {
		return err
	}
	return c.netpathAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getNCMEvents() error {
	payloads, err := c.getFakePayloads(ncmEndpoint)
	if err != nil {
		return err
	}
	return c.ncmAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getHostTags() error {
	payloads, err := c.getFakePayloads(intakeEndpoint)
	if err != nil {
		return err
	}

	return c.hostAggregator.UnmarshallPayloads(payloads)
}

// getSketches refreshes both sketch endpoints. Which one the agent uses depends on
// `serializer_experimental_use_v3_api.sketches.endpoints`, so both are always fetched.
func (c *Client) getSketches() error {
	payloads, err := c.getFakePayloads(sketchesEndpoint)
	if err != nil {
		return err
	}
	if err := c.sketchAggregator.UnmarshallPayloads(payloads); err != nil {
		return err
	}
	payloads, err = c.getFakePayloads(sketchesV3Endpoint)
	if err != nil {
		return err
	}
	return c.sketchAggregatorV3.UnmarshallPayloads(payloads)
}

func (c *Client) getHistograms() error {
	payloads, err := c.getFakePayloads(sketchesV3Endpoint)
	if err != nil {
		return err
	}
	return c.histogramAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getAgentHealth() error {
	payloads, err := c.getFakePayloads(agentHealthEndpoint)
	if err != nil {
		return err
	}
	return c.agentHealthAggregator.UnmarshallPayloads(payloads)
}

func (c *Client) getAgentTelemetryLogs() error {
	payloads, err := c.getFakePayloads(apmTelemetryEndpoint)
	if err != nil {
		return err
	}
	return c.agentTelemetryLogAggregator.UnmarshallPayloads(payloads)
}

// FilterMetrics fetches fakeintake on `/api/v1/series`, `/api/v2/series` and
// `/api/intake/metrics/v3/series` and returns metrics matching `name` and any
// [MatchOpt](#MatchOpt) options. Results from all three endpoints are merged.
func (c *Client) FilterMetrics(name string, options ...MatchOpt[*aggregator.MetricSeries]) ([]*aggregator.MetricSeries, error) {
	metrics, err := c.getMetric(name)
	if err != nil {
		return nil, err
	}
	return filterPayload(metrics, options...)
}

// FilterSketches fetches fakeintake on `/api/beta/sketches` and
// `/api/intake/metrics/v3/sketches` and returns DDSketch series matching `name` and any
// [MatchOpt](#MatchOpt) options. Results from both endpoints are merged. Use this for
// distribution metrics — counters/gauges go through FilterMetrics instead, and OTel
// histograms through FilterHistograms.
func (c *Client) FilterSketches(name string, options ...MatchOpt[*aggregator.Sketch]) ([]*aggregator.Sketch, error) {
	if err := c.getSketches(); err != nil {
		return nil, err
	}
	sketches := c.sketchAggregator.GetPayloadsByName(name)
	sketches = append(sketches, c.sketchAggregatorV3.GetPayloadsByName(name)...)
	return filterPayload(sketches, options...)
}

// FilterHistograms fetches fakeintake on `/api/intake/metrics/v3/sketches` and returns
// OTel histogram series matching `name` and any [MatchOpt](#MatchOpt) options.
func (c *Client) FilterHistograms(name string, options ...MatchOpt[*aggregator.Histogram]) ([]*aggregator.Histogram, error) {
	if err := c.getHistograms(); err != nil {
		return nil, err
	}
	return filterPayload(c.histogramAggregator.GetPayloadsByName(name), options...)
}

func (c *Client) getMetricsV1() error {
	payloads, err := c.getFakePayloads(metricsV1Endpoint)
	if err != nil {
		return err
	}
	return c.metricAggregatorV1.UnmarshallPayloads(payloads)
}

func (c *Client) getMetricsV3() error {
	payloads, err := c.getFakePayloads(metricsV3Endpoint)
	if err != nil {
		return err
	}
	return c.metricAggregatorV3.UnmarshallPayloads(payloads)
}

// FilterCheckRuns fetches fakeintake on `/api/v1/check_run` endpoint and returns
// metrics matching `name` and any [MatchOpt](#MatchOpt) options
func (c *Client) FilterCheckRuns(name string, options ...MatchOpt[*aggregator.CheckRun]) ([]*aggregator.CheckRun, error) {
	checkRuns, err := c.GetCheckRun(name)
	if err != nil {
		return nil, err
	}
	return filterPayload(checkRuns, options...)
}

// FilterEvents fetches fakeintake on `/intake/` endpoint and returns
// events matching `name` and any [MatchOpt](#MatchOpt) options
func (c *Client) FilterEvents(name string, options ...MatchOpt[*aggregator.Event]) ([]*aggregator.Event, error) {
	events, err := c.getEvent(name)
	if err != nil {
		return nil, err
	}
	return filterPayload(events, options...)
}

// FilterLogs fetches fakeintake on `/api/v2/logs` endpoint, unpackage payloads and returns
// logs matching `service` and any [MatchOpt](#MatchOpt) options
func (c *Client) FilterLogs(service string, options ...MatchOpt[*aggregator.Log]) ([]*aggregator.Log, error) {
	logs, err := c.getLog(service)
	if err != nil {
		return nil, err
	}
	// apply filters one after the other
	return filterPayload(logs, options...)
}

// FilterContainerImages fetches fakeintake on `/api/v2/contimage` endpoint and returns
// container images matching `name` and any [MatchOpt](#MatchOpt) options
func (c *Client) FilterContainerImages(name string, options ...MatchOpt[*aggregator.ContainerImagePayload]) ([]*aggregator.ContainerImagePayload, error) {
	images, err := c.getContainerImage(name)
	if err != nil {
		return nil, err
	}
	// apply filters one after the other
	return filterPayload(images, options...)
}

// GetLatestFlare queries the Fake Intake to fetch flares that were sent by a Datadog Agent and returns the latest flare as a Flare struct
// TODO: handle multiple flares / flush when returning latest flare
func (c *Client) GetLatestFlare() (flare.Flare, error) {
	payloads, err := c.getFakePayloads(flareEndpoint)
	if err != nil {
		return flare.Flare{}, err
	}

	if len(payloads) == 0 {
		return flare.Flare{}, ErrNoFlareAvailable
	}

	return flare.ParseRawFlare(payloads[len(payloads)-1])
}

// GetRawPayloads returns the raw payloads received on the given endpoint,
// including their Content-Encoding and server-parsed request metadata. The typed
// Filter*/Get* methods decompress and parse payloads, discarding request metadata; use this when a test needs
// to assert properties of the raw request such as the compression algorithm.
func (c *Client) GetRawPayloads(endpoint string) ([]api.Payload, error) {
	return c.getFakePayloads(endpoint)
}

// GetRawPayloadPage returns up to limit (1..128) original payloads without
// fetching earlier history. Start with an empty cursor, then reuse NextCursor,
// including after HasMore is false, to poll for appends. Each page observes its
// own high-water mark; it does not pin retention or provide a cross-page snapshot.
// Flush, restart or retention can expire a cursor (HTTP 410). Treat that error
// as incomplete history rather than silently restarting the export.
func (c *Client) GetRawPayloadPage(endpoint, cursor string, limit int) (api.PayloadPage, error) {
	query := url.Values{"endpoint": {endpoint}, "cursor": {cursor}, "limit": {strconv.Itoa(limit)}}
	body, err := c.get("fakeintake/payloads/page?" + query.Encode())
	if err != nil {
		return api.PayloadPage{}, err
	}
	var page api.PayloadPage
	err = json.Unmarshal(body, &page)
	return page, err
}

func (c *Client) getFakePayloads(endpoint string) (rawPayloads []api.Payload, err error) {
	body, err := c.get("fakeintake/payloads?endpoint=" + endpoint)
	if err != nil {
		return nil, err
	}
	var response api.APIFakeIntakePayloadsRawGETResponse
	err = json.Unmarshal(body, &response)
	if err != nil {
		return nil, err
	}
	return response.Payloads, nil
}

// ComplianceFinding is a compliance check event received at /api/v2/compliance.
type ComplianceFinding struct {
	FrameworkID string `json:"agent_framework_id"`
	RuleID      string `json:"agent_rule_id"`
	Result      string `json:"result"`
	CCRID       string `json:"ccrid"`
}

// GetComplianceFindings returns the compliance findings received at the
// /api/v2/compliance intake. The endpoint has no typed aggregator, so payloads
// are read from the generic store and decoded here.
func (c *Client) GetComplianceFindings() ([]*ComplianceFinding, error) {
	payloads, err := c.getFakePayloads(complianceEndpoint)
	if err != nil {
		return nil, err
	}
	var findings []*ComplianceFinding
	for _, p := range payloads {
		data, err := aggregator.Inflate(p.Data, p.Encoding)
		if err != nil {
			return nil, err
		}
		var items []json.RawMessage
		if err := json.Unmarshal(data, &items); err != nil {
			continue
		}
		for _, item := range items {
			// Findings travel through the logs pipeline, so each item is a log
			// entry whose "message" holds the marshalled check event; fall back to
			// a flat event for robustness.
			var entry struct {
				ComplianceFinding
				Message string `json:"message"`
			}
			if json.Unmarshal(item, &entry) != nil {
				continue
			}
			f := entry.ComplianceFinding
			if f.FrameworkID == "" && entry.Message != "" {
				_ = json.Unmarshal([]byte(entry.Message), &f)
			}
			if f.FrameworkID != "" {
				findings = append(findings, &f)
			}
		}
	}
	return findings, nil
}

// GetServerHealth fetches fakeintake health status and returns an error if
// fakeintake is unhealthy
func (c *Client) GetServerHealth() error {
	resp, err := c.httpClient.Get(c.fakeIntakeURL + "/fakeintake/health")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("error code %v", resp.StatusCode)
	}
	return nil
}

// ConfigureOverride sets a response override on the fakeintake server
func (c *Client) ConfigureOverride(override api.ResponseOverride) error {
	route := c.fakeIntakeURL + "/fakeintake/configure/override"

	buf := new(bytes.Buffer)
	err := json.NewEncoder(buf).Encode(override)
	if err != nil {
		return err
	}

	resp, err := c.httpClient.Post(route, "application/json", buf)
	if err != nil {
		return err
	}

	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("error code %v", resp.StatusCode)
	}
	return nil
}

// GetLastAPIKey returns the last apiKey sent with a payload to the intake
func (c *Client) GetLastAPIKey() (string, error) {
	resp, err := c.httpClient.Get(c.fakeIntakeURL + "/debug/lastAPIKey")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(body)), nil
}

func (c *Client) getMetric(name string) ([]*aggregator.MetricSeries, error) {
	if err := c.getAllMetrics(); err != nil {
		return nil, err
	}
	series := c.metricAggregator.GetPayloadsByName(name)
	series = append(series, c.metricAggregatorV1.GetPayloadsByName(name)...)
	series = append(series, c.metricAggregatorV3.GetPayloadsByName(name)...)
	return series, nil
}

// getAllMetrics refreshes every series endpoint. Which one the agent uses depends on
// `use_v2_api.series` and `use_v3_api.series`, so all three are always fetched.
func (c *Client) getAllMetrics() error {
	if err := c.getMetrics(); err != nil {
		return err
	}
	if err := c.getMetricsV1(); err != nil {
		return err
	}
	return c.getMetricsV3()
}

// A MatchOpt to filter fakeintake payloads
type MatchOpt[P aggregator.PayloadItem] func(payload P) (bool, error)

// GetMetricNames fetches fakeintake on `/api/v1/series`, `/api/v2/series` and
// `/api/intake/metrics/v3/series` and returns all received metric names.
func (c *Client) GetMetricNames() ([]string, error) {
	if err := c.getAllMetrics(); err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	allNames := c.metricAggregator.GetNames()
	allNames = append(allNames, c.metricAggregatorV1.GetNames()...)
	allNames = append(allNames, c.metricAggregatorV3.GetNames()...)
	for _, name := range allNames {
		seen[name] = struct{}{}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	return names, nil
}

// GetSketchNames fetches fakeintake on `/api/beta/sketches` and
// `/api/intake/metrics/v3/sketches` and returns every distinct sketch metric name received.
func (c *Client) GetSketchNames() ([]string, error) {
	if err := c.getSketches(); err != nil {
		return nil, err
	}
	names := append(c.sketchAggregator.GetNames(), c.sketchAggregatorV3.GetNames()...)
	slices.Sort(names)
	return slices.Compact(names), nil
}

// GetHistogramNames fetches fakeintake on `/api/intake/metrics/v3/sketches` and returns
// every distinct OTel histogram metric name received.
func (c *Client) GetHistogramNames() ([]string, error) {
	if err := c.getHistograms(); err != nil {
		return nil, err
	}
	return c.histogramAggregator.GetNames(), nil
}

// WithTags filters by `tags`
func WithTags[P aggregator.PayloadItem](tags []string) MatchOpt[P] {
	return func(payload P) (bool, error) {
		if aggregator.AreTagsSubsetOfOtherTags(tags, payload.GetTags()) {
			return true, nil
		}
		// TODO return similarity error score
		return false, nil
	}
}

// WithMatchingTags filters by `tags` where tags is an array of regex strings
func WithMatchingTags[P aggregator.PayloadItem](tags []*regexp.Regexp) MatchOpt[P] {
	return func(payload P) (bool, error) {
		return lo.EveryBy(tags, func(regTag *regexp.Regexp) bool {
			return lo.SomeBy(payload.GetTags(), func(t string) bool {
				return regTag.MatchString(t)
			})
		}), nil
	}
}

// WithMetricValueInRange filters metrics with values in range `minValue < value < maxValue`
func WithMetricValueInRange(minValue float64, maxValue float64) MatchOpt[*aggregator.MetricSeries] {
	return func(metric *aggregator.MetricSeries) (bool, error) {
		isMatch, err := WithMetricValueHigherThan(minValue)(metric)
		if !isMatch || err != nil {
			return isMatch, err
		}
		return WithMetricValueLowerThan(maxValue)(metric)
	}
}

// WithMetricValueLowerThan filters metrics with values lower than `maxValue`
func WithMetricValueLowerThan(maxValue float64) MatchOpt[*aggregator.MetricSeries] {
	return func(metric *aggregator.MetricSeries) (bool, error) {
		for _, point := range metric.Points {
			if point.Value < maxValue {
				return true, nil
			}
		}
		// TODO return similarity error score
		return false, nil
	}
}

// WithMetricValueHigherThan filters metrics with values higher than `minValue`
func WithMetricValueHigherThan(minValue float64) MatchOpt[*aggregator.MetricSeries] {
	return func(metric *aggregator.MetricSeries) (bool, error) {
		for _, point := range metric.Points {
			if point.Value > minValue {
				return true, nil
			}
		}
		// TODO return similarity error score
		return false, nil
	}
}

func (c *Client) getEvent(source string) ([]*aggregator.Event, error) {
	err := c.getEvents()
	if err != nil {
		return nil, err
	}
	return c.eventAggregator.GetPayloadsByName(source), nil
}

// GetEventSources fetches fakeintake on `/intake/` endpoint and returns
// all received event sources
func (c *Client) GetEventSources() ([]string, error) {
	err := c.getEvents()
	if err != nil {
		return nil, err
	}
	return c.eventAggregator.GetNames(), nil
}

// WithAlertType filters events by `alertType`
func WithAlertType(alertType event.AlertType) MatchOpt[*aggregator.Event] {
	return func(event *aggregator.Event) (bool, error) {
		if event.AlertType == alertType {
			return true, nil
		}
		// TODO return similarity score in error
		return false, nil
	}
}

func (c *Client) getLog(service string) ([]*aggregator.Log, error) {
	err := c.getLogs()
	if err != nil {
		return nil, err
	}
	return c.logAggregator.GetPayloadsByName(service), nil
}

// GetLogServiceNames fetches fakeintake on `/api/v2/logs` endpoint and returns
// all received log service names
func (c *Client) GetLogServiceNames() ([]string, error) {
	err := c.getLogs()
	if err != nil {
		return nil, err
	}
	return c.logAggregator.GetNames(), nil
}

// WithMessageContaining filters logs by message containing `content`
func WithMessageContaining(content string) MatchOpt[*aggregator.Log] {
	return func(log *aggregator.Log) (bool, error) {
		if strings.Contains(log.Message, content) {
			return true, nil
		}
		// TODO return similarity score in error
		return false, nil
	}
}

// WithMessageMatching filters logs by message matching [regexp](https://pkg.go.dev/regexp) `pattern`
func WithMessageMatching(pattern string) MatchOpt[*aggregator.Log] {
	return func(log *aggregator.Log) (bool, error) {
		matched, err := regexp.MatchString(pattern, log.Message)
		if err != nil {
			return false, err
		}
		if matched {
			return true, nil
		}
		// TODO return similarity score in error
		return false, nil
	}
}

// GetCheckRunNames fetches fakeintake on `/api/v1/check_run` endpoint and returns
// all received check run names
func (c *Client) GetCheckRunNames() ([]string, error) {
	err := c.getCheckRuns()
	if err != nil {
		return nil, err
	}
	return c.checkRunAggregator.GetNames(), nil
}

// GetCheckRun fetches fakeintake on `/api/v1/check_run` endpoint, unpackage payloads and returns
// checks matching `name`
func (c *Client) GetCheckRun(name string) ([]*aggregator.CheckRun, error) {
	err := c.getCheckRuns()
	if err != nil {
		return nil, err
	}
	return c.checkRunAggregator.GetPayloadsByName(name), nil
}

// FlushServerAndResetAggregators sends a request to delete any stored payload
// and resets client's  aggregators
// Call this in between tests to reset the fakeintake status on both client and server side
func (c *Client) FlushServerAndResetAggregators() error {
	err := c.flushPayloads()
	if err != nil {
		return err
	}
	c.checkRunAggregator.Reset()
	c.connectionAggregator.Reset()
	c.metricAggregator.Reset()
	c.metricAggregatorV1.Reset()
	c.metricAggregatorV3.Reset()
	c.sketchAggregator.Reset()
	c.sketchAggregatorV3.Reset()
	c.histogramAggregator.Reset()
	c.logAggregator.Reset()
	c.apmStatsAggregator.Reset()
	c.traceAggregator.Reset()
	c.agentDiscoveryAggregator.Reset()
	c.genResourcesAggregator.Reset()
	c.sdsResultAggregator.Reset()
	c.agentTelemetryLogAggregator.Reset()
	return nil
}

func (c *Client) flushPayloads() error {
	resp, err := c.httpClient.Get(c.fakeIntakeURL + "/fakeintake/flushPayloads")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("error code %v", resp.StatusCode)
	}
	return nil
}

// GetConnections fetches fakeintake on `/api/v1/connections` endpoint and returns
// all received connections
func (c *Client) GetConnections() (conns *aggregator.ConnectionsAggregator, err error) {
	err = c.getConnections()
	if err != nil {
		return nil, err
	}
	return &c.connectionAggregator, nil
}

// GetConnectionsNames fetches fakeintake on `/api/v1/connections` endpoint and returns
// all received connections from hostname+network_id
func (c *Client) GetConnectionsNames() ([]string, error) {
	err := c.getConnections()
	if err != nil {
		return []string{}, err
	}
	return c.connectionAggregator.GetNames(), nil
}

// URL returns the client's URL
func (c *Client) URL() string {
	return c.fakeIntakeURL
}

// GetProcesses fetches fakeintake on `/api/v1/collector` endpoint and returns
// all received process payloads
func (c *Client) GetProcesses() ([]*aggregator.ProcessPayload, error) {
	err := c.getProcesses()
	if err != nil {
		return nil, err
	}

	var procs []*aggregator.ProcessPayload
	for _, name := range c.processAggregator.GetNames() {
		procs = append(procs, c.processAggregator.GetPayloadsByName(name)...)
	}

	return procs, nil
}

// GetLastProcessPayloadAPIKey fetches fakeintake on `/api/v1/collector` endpoint and returns
// the API key of the last received process payload
func (c *Client) GetLastProcessPayloadAPIKey() (string, error) {
	payloads, err := c.getFakePayloads(processesEndpoint)
	if err != nil {
		return "", err
	}
	if len(payloads) == 0 {
		return "", errors.New("no process payloads found")
	}
	return payloads[len(payloads)-1].APIKey, nil
}

// GetAllProcessPayloadAPIKeys fetches fakeintake on `/api/v1/collector` endpoint and returns
// a list of unique API keys of the received process payloads
func (c *Client) GetAllProcessPayloadAPIKeys() ([]string, error) {
	payloads, err := c.getFakePayloads(processesEndpoint)
	if err != nil {
		return nil, err
	}

	if len(payloads) == 0 {
		return nil, errors.New("no process payloads found")
	}

	keysFound := make(map[string]struct{})
	keys := make([]string, 0)
	for _, payload := range payloads {
		if _, ok := keysFound[payload.APIKey]; !ok {
			keysFound[payload.APIKey] = struct{}{}
			keys = append(keys, payload.APIKey)
		}
	}

	return keys, nil
}

// GetContainers fetches fakeintake on `/api/v1/container` endpoint and returns
// all received container payloads
func (c *Client) GetContainers() ([]*aggregator.ContainerPayload, error) {
	err := c.getContainers()
	if err != nil {
		return nil, err
	}

	var containers []*aggregator.ContainerPayload
	for _, name := range c.containerAggregator.GetNames() {
		containers = append(containers, c.containerAggregator.GetPayloadsByName(name)...)
	}

	return containers, nil
}

// GetProcessDiscoveries fetches fakeintake on `/api/v1/discovery` endpoint and returns
// all received process discovery payloads
func (c *Client) GetProcessDiscoveries() ([]*aggregator.ProcessDiscoveryPayload, error) {
	err := c.getProcessDiscoveries()
	if err != nil {
		return nil, err
	}

	var discs []*aggregator.ProcessDiscoveryPayload
	for _, name := range c.processDiscoveryAggregator.GetNames() {
		discs = append(discs, c.processDiscoveryAggregator.GetPayloadsByName(name)...)
	}

	return discs, nil
}

// GetAgentDiscoveryPayloads fetches fakeintake on `/api/v2/agentdiscovery` endpoint and returns
// all received Agent Discovery payloads.
func (c *Client) GetAgentDiscoveryPayloads() ([]*aggregator.AgentDiscoveryPayload, error) {
	if err := c.getAgentDiscoveryPayloads(); err != nil {
		return nil, err
	}

	var payloads []*aggregator.AgentDiscoveryPayload
	for _, name := range c.agentDiscoveryAggregator.GetNames() {
		payloads = append(payloads, c.agentDiscoveryAggregator.GetPayloadsByName(name)...)
	}

	return payloads, nil
}

// GetGenResources returns all generic resource events received by fakeintake.
func (c *Client) GetGenResources() ([]*aggregator.GenResourcePayload, error) {
	payloads, err := c.getFakePayloads(genResourcesEndpoint)
	if err != nil {
		return nil, err
	}
	if err := c.genResourcesAggregator.UnmarshallPayloads(payloads); err != nil {
		return nil, err
	}

	var resources []*aggregator.GenResourcePayload
	for _, name := range c.genResourcesAggregator.GetNames() {
		resources = append(resources, c.genResourcesAggregator.GetPayloadsByName(name)...)
	}
	return resources, nil
}

// FilterGenResources returns events matching the resource type and all options.
func (c *Client) FilterGenResources(resourceType string, options ...MatchOpt[*aggregator.GenResourcePayload]) ([]*aggregator.GenResourcePayload, error) {
	resources, err := c.GetGenResources()
	if err != nil {
		return nil, err
	}
	byType := func(payload *aggregator.GenResourcePayload) (bool, error) {
		return payload.GetResource().GetType() == resourceType, nil
	}
	return filterPayload(resources, append([]MatchOpt[*aggregator.GenResourcePayload]{byType}, options...)...)
}

// GetSDSResults fetches fakeintake on `/api/v2/sdsresult` and returns all received
// sds-result payloads.
func (c *Client) GetSDSResults() ([]*aggregator.SDSResultPayload, error) {
	if err := c.getSDSResults(); err != nil {
		return nil, err
	}

	var payloads []*aggregator.SDSResultPayload
	for _, name := range c.sdsResultAggregator.GetNames() {
		payloads = append(payloads, c.sdsResultAggregator.GetPayloadsByName(name)...)
	}

	return payloads, nil
}

func (c *Client) getContainerImage(name string) ([]*aggregator.ContainerImagePayload, error) {
	if err := c.getContainerImages(); err != nil {
		return nil, err
	}
	return c.containerImageAggregator.GetPayloadsByName(name), nil
}

// GetContainerImageNames fetches fakeintake on `/api/v2/contimage` endpoint and returns
// all received container image names
func (c *Client) GetContainerImageNames() ([]string, error) {
	if err := c.getContainerImages(); err != nil {
		return nil, err
	}
	return c.containerImageAggregator.GetNames(), nil
}

// GetContainerLifecycleEvents fetches fakeintake on `/api/v2/contlcycle` endpoint and returns
// all received container lifecycle payloads
func (c *Client) GetContainerLifecycleEvents() ([]*aggregator.ContainerLifecyclePayload, error) {
	if err := c.getContainerLifecycleEvents(); err != nil {
		return nil, err
	}

	var events []*aggregator.ContainerLifecyclePayload
	for _, name := range c.containerLifecycleAggregator.GetNames() {
		events = append(events, c.containerLifecycleAggregator.GetPayloadsByName(name)...)
	}

	return events, nil
}

func (c *Client) getSBOM(id string) ([]*aggregator.SBOMPayload, error) {
	if err := c.getSBOMs(); err != nil {
		return nil, err
	}
	return c.sbomAggregator.GetPayloadsByName(id), nil
}

// GetSBOMIDs fetches fakeintake on `/api/v2/sbom` endpoint and returns
// all received SBOM IDs
func (c *Client) GetSBOMIDs() ([]string, error) {
	if err := c.getSBOMs(); err != nil {
		return nil, err
	}
	return c.sbomAggregator.GetNames(), nil
}

// FilterSBOMs fetches fakeintake on `/api/v2/sbom` endpoint and returns
// SBOMs matching `id` and any [MatchOpt](#MatchOpt) options
func (c *Client) FilterSBOMs(id string, options ...MatchOpt[*aggregator.SBOMPayload]) ([]*aggregator.SBOMPayload, error) {
	sboms, err := c.getSBOM(id)
	if err != nil {
		return nil, err
	}
	// apply filters one after the other
	filteredSBOMs := []*aggregator.SBOMPayload{}
	for _, sbom := range sboms {
		matchCount := 0
		for _, matchOpt := range options {
			isMatch, err := matchOpt(sbom)
			if err != nil {
				return nil, err
			}
			if !isMatch {
				break
			}
			matchCount++
		}
		if matchCount == len(options) {
			filteredSBOMs = append(filteredSBOMs, sbom)
		}
	}
	return filteredSBOMs, nil
}

// GetMetadata fetches fakeintake on `/api/v1/metadata` endpoint and returns a list of metadata payloads
func (c *Client) GetMetadata() ([]*aggregator.MetadataPayload, error) {
	payloads, err := c.getFakePayloads(metadataEndpoint)
	if err != nil {
		return nil, err
	}
	err = c.metadataAggregator.UnmarshallPayloads(payloads)
	if err != nil {
		return nil, err
	}
	metadata := make([]*aggregator.MetadataPayload, 0, len(c.metadataAggregator.GetNames()))
	for _, name := range c.metadataAggregator.GetNames() {
		metadata = append(metadata, c.metadataAggregator.GetPayloadsByName(name)...)
	}
	return metadata, nil
}

// GetOrchestratorResources fetches fakeintake on `/api/v2/orch` endpoint and returns
// all received process payloads
func (c *Client) GetOrchestratorResources(filter *PayloadFilter) ([]*aggregator.OrchestratorPayload, error) {
	err := c.getOrchestratorResources()
	if err != nil {
		return nil, err
	}

	var orchs []*aggregator.OrchestratorPayload
	for _, name := range c.orchestratorAggregator.GetNames() {
		if filter != nil && filter.Name != "" && filter.Name != name {
			continue
		}
		for _, payload := range c.orchestratorAggregator.GetPayloadsByName(name) {
			if filter != nil && filter.ResourceType != 0 && filter.ResourceType != payload.Type {
				continue
			}
			orchs = append(orchs, payload)
		}
	}
	return orchs, nil
}

// GetOrchestratorResourcesPayloadAPIKeys fetches fakeintake on `/api/v2/orch` endpoint and returns
// the API keys of the received orchestrator payloads
func (c *Client) GetOrchestratorResourcesPayloadAPIKeys() ([]string, error) {
	payloads, err := c.getFakePayloads(orchestratorEndpoint)
	if err != nil {
		return nil, err
	}

	keys := make([]string, 0, len(payloads))
	uniqueKeys := make(map[string]struct{}, len(payloads))
	for _, payload := range payloads {
		if _, ok := uniqueKeys[payload.APIKey]; !ok {
			keys = append(keys, payload.APIKey)
			uniqueKeys[payload.APIKey] = struct{}{}
		}
	}
	return keys, nil
}

// GetOrchestratorManifests fetches fakeintake on `/api/v2/orchmanif` endpoint and returns
// all received process payloads
func (c *Client) GetOrchestratorManifests() ([]*aggregator.OrchestratorManifestPayload, error) {
	err := c.getOrchestratorManifests()
	if err != nil {
		return nil, err
	}

	var manifs []*aggregator.OrchestratorManifestPayload
	for _, name := range c.orchestratorManifestAggregator.GetNames() {
		manifs = append(manifs, c.orchestratorManifestAggregator.GetPayloadsByName(name)...)
	}

	return manifs, nil
}

func (c *Client) get(route string) ([]byte, error) {
	body, err := backoff.Retry(context.Background(), func() ([]byte, error) {
		tmpResp, err := c.httpClient.Get(fmt.Sprintf("%s/%s", c.fakeIntakeURL, route))
		if err != nil {
			return nil, err
		}

		defer tmpResp.Body.Close()
		if tmpResp.StatusCode != http.StatusOK {
			var errStr string
			if errBody, _ := io.ReadAll(tmpResp.Body); len(errBody) > 0 {
				errStr = string(errBody)
			}
			return nil, fmt.Errorf("expected %d got %d: %s", http.StatusOK, tmpResp.StatusCode, errStr)
		}
		// If strictFakeintakeIDCheck is enabled, we check that the fakeintake ID is the same as the one we expect
		// If the fakeintake ID is not set yet we set the one we get from the first request
		// If the fakeintake does not return its id in the header we do not check it
		requestFakeintakeID := tmpResp.Header.Get(fakeintakeIDHeader)
		if c.strictFakeintakeIDCheck && requestFakeintakeID != "" {
			if c.fakeintakeID == "" {
				c.fakeintakeIDMutex.Lock()
				c.fakeintakeID = requestFakeintakeID
				c.fakeintakeIDMutex.Unlock()
			} else {
				c.fakeintakeIDMutex.RLock()
				currentFakeintakeID := c.fakeintakeID
				c.fakeintakeIDMutex.RUnlock()
				if currentFakeintakeID != requestFakeintakeID {
					panic(fmt.Sprintf("expected fakeintakeID %s got %s: The fakeintake probably restarted during your test", currentFakeintakeID, requestFakeintakeID))
				}
			}
		}

		return io.ReadAll(tmpResp.Body)
	}, backoff.WithBackOff(backoff.NewConstantBackOff(c.getBackoffDelay)), backoff.WithMaxTries(c.getBackoffRetries))
	return body, err
}

// RouteStats queries the routestats fakeintake endpoint to get statistics about each route.
// It only returns statistics about endpoint which store some payloads.
func (c *Client) RouteStats() (map[string]int, error) {
	body, err := c.get("fakeintake/routestats")
	if err != nil {
		return nil, err
	}

	var routestats api.APIFakeIntakeRouteStatsGETResponse
	err = json.Unmarshal(body, &routestats)
	if err != nil {
		return nil, err
	}

	routes := map[string]int{}
	for endpoint, stats := range routestats.Routes {
		// the count of a given endpoint can be zero when old payloads are periodically removed
		if stats.Count != 0 {
			routes[endpoint] = stats.Count
		}
	}

	return routes, nil
}

// GetTraces fetches fakeintake on /api/v0.2/traces endpoint and returns all received trace payloads
func (c *Client) GetTraces() ([]*aggregator.TracePayload, error) {
	err := c.getTraces()
	if err != nil {
		return nil, err
	}
	var traces []*aggregator.TracePayload
	for _, name := range c.traceAggregator.GetNames() {
		traces = append(traces, c.traceAggregator.GetPayloadsByName(name)...)
	}
	return traces, nil
}

// GetAPMStats fetches fakeintake on /api/v0.2/stats endpoint and returns all received apm stats payloads
func (c *Client) GetAPMStats() ([]*aggregator.APMStatsPayload, error) {
	err := c.getAPMStats()
	if err != nil {
		return nil, err
	}
	var stats []*aggregator.APMStatsPayload
	for _, name := range c.apmStatsAggregator.GetNames() {
		stats = append(stats, c.apmStatsAggregator.GetPayloadsByName(name)...)
	}
	return stats, nil
}

// GetNDMPayloads fetches fakeintake on `/api/v2/ndm` endpoint and returns all received NDM payloads
func (c *Client) GetNDMPayloads() ([]*aggregator.NDMPayload, error) {
	err := c.getNDMPayloads()
	if err != nil {
		return nil, err
	}
	var ndmDevices []*aggregator.NDMPayload
	for _, name := range c.ndmAggregator.GetNames() {
		ndmDevices = append(ndmDevices, c.ndmAggregator.GetPayloadsByName(name)...)
	}
	return ndmDevices, nil
}

// GetNDMFlows fetches fakeintake on `/api/v2/ndmflows` endpoint and returns all received ndmflow payloads
func (c *Client) GetNDMFlows() ([]*aggregator.NDMFlow, error) {
	err := c.getNDMFlows()
	if err != nil {
		return nil, err
	}
	var ndmflows []*aggregator.NDMFlow
	for _, name := range c.ndmflowAggregator.GetNames() {
		ndmflows = append(ndmflows, c.ndmflowAggregator.GetPayloadsByName(name)...)
	}
	return ndmflows, nil
}

// GetNetpathEvents returns all received netpath events.
func (c *Client) GetNetpathEvents() ([]*aggregator.Netpath, error) {
	err := c.getNetpathEvents()
	if err != nil {
		return nil, err
	}
	var netpaths []*aggregator.Netpath
	for _, name := range c.netpathAggregator.GetNames() {
		netpaths = append(netpaths, c.netpathAggregator.GetPayloadsByName(name)...)
	}
	return netpaths, nil
}

// GetLatestNetpathEvents returns the latest netpath events by destination
func (c *Client) GetLatestNetpathEvents() ([]*aggregator.Netpath, error) {
	err := c.getNetpathEvents()
	if err != nil {
		return nil, err
	}
	var netpaths []*aggregator.Netpath
	for _, name := range c.netpathAggregator.GetNames() {
		payloads := c.netpathAggregator.GetPayloadsByName(name)
		if len(payloads) > 0 {
			// take the latest payload for this destination
			netpaths = append(netpaths, payloads[len(payloads)-1])
		}
	}
	return netpaths, nil
}

// GetNCMPayloads fetches fakeintake on `/api/v2/ndmconfig` endpoint and returns all received NCM payloads
func (c *Client) GetNCMPayloads() ([]*aggregator.NCMPayload, error) {
	err := c.getNCMEvents()
	if err != nil {
		return nil, err
	}
	var ncmPayloads []*aggregator.NCMPayload
	for _, name := range c.ncmAggregator.GetNames() {
		ncmPayloads = append(ncmPayloads, c.ncmAggregator.GetPayloadsByName(name)...)
	}
	return ncmPayloads, nil
}

// GetHostTags returns the host tags received by the fake intake
func (c *Client) GetHostTags(hostname string) ([]*aggregator.HostTags, error) {
	err := c.getHostTags()
	if err != nil {
		return nil, err
	}

	return c.hostAggregator.GetPayloadsByName(hostname), nil
}

// GetHosts returns the list of all known hostnames that have sent some host-tags
func (c *Client) GetHosts() ([]string, error) {
	err := c.getHostTags()

	if err != nil {
		return nil, err
	}

	return c.hostAggregator.GetNames(), nil
}

// GetAgentTelemetryLogs fetches fakeintake on `/api/v2/apmtelemetry` and returns
// all agent-logs telemetry records received since the last flush. Each call
// fetches the server's full accumulated state (UnmarshallPayloads replaces, not
// appends). Payloads whose request_type is not "agent-logs" are silently skipped.
func (c *Client) GetAgentTelemetryLogs() ([]*aggregator.AgentTelemetryLog, error) {
	if err := c.getAgentTelemetryLogs(); err != nil {
		return nil, err
	}
	var logs []*aggregator.AgentTelemetryLog
	for _, name := range c.agentTelemetryLogAggregator.GetNames() {
		logs = append(logs, c.agentTelemetryLogAggregator.GetPayloadsByName(name)...)
	}
	return logs, nil
}

// GetAgentHealth fetches fakeintake on `/api/v2/agenthealth` endpoint and returns all received agent health payloads
func (c *Client) GetAgentHealth() ([]*aggregator.AgentHealthPayload, error) {
	err := c.getAgentHealth()
	if err != nil {
		return nil, err
	}
	var agentHealthPayloads []*aggregator.AgentHealthPayload
	for _, name := range c.agentHealthAggregator.GetNames() {
		agentHealthPayloads = append(agentHealthPayloads, c.agentHealthAggregator.GetPayloadsByName(name)...)
	}
	return agentHealthPayloads, nil
}

// filterPayload returns payloads matching any [MatchOpt](#MatchOpt) options
func filterPayload[T aggregator.PayloadItem](payloads []T, options ...MatchOpt[T]) ([]T, error) {
	// apply filters one after the other
	filteredPayloads := make([]T, 0, len(payloads))
	for _, payload := range payloads {
		matchCount := 0
		for _, matchOpt := range options {
			isMatch, err := matchOpt(payload)
			if err != nil {
				return nil, err
			}
			if !isMatch {
				break
			}
			matchCount++
		}
		if matchCount == len(options) {
			filteredPayloads = append(filteredPayloads, payload)
		}
	}
	return filteredPayloads, nil
}
