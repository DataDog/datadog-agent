// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agenttelemetryimpl

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/zstd"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	mocktelemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgremoteflags "github.com/DataDog/datadog-agent/pkg/remoteflags"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/jsonquery"
)

// HTTP client mock
type clientMock struct {
	body []byte
}

func (c *clientMock) Do(req *http.Request) (*http.Response, error) {
	c.body, _ = io.ReadAll(req.Body)
	return &http.Response{
		Status:     "200 OK",
		StatusCode: 200,
	}, nil
}

func newClientMock() client {
	return &clientMock{}
}

// Sender mock
type senderMock struct {
	sentMetrics []*agentmetric

	// Captures from the errortracking flush path. Protected by mu
	// because the flush job may run concurrently with test setup and
	// assertions; readers MUST take the lock or use a synchronisation
	// barrier (e.g. wait on runner.stop().Done) that establishes
	// happens-before with the job's completion.
	//
	// sendLogsCallCount counts sendLogsBatch invocations; sentLogs
	// flattens every batch into one accumulating slice. The pair lets
	// tests distinguish "1 call with N records" from "N calls with 1
	// record each" — the latter would be a regression to per-batch
	// dispatch that the flattened slice alone cannot detect.
	sentLogsMu        sync.Mutex
	sentLogs          []Log
	sendLogsCallCount int
}

func (s *senderMock) startSession(_ context.Context) *senderSession {
	return &senderSession{}
}
func (s *senderMock) flushSession(_ *senderSession) error {
	return nil
}
func (s *senderMock) sendAgentMetricPayloads(_ *senderSession, metrics []*agentmetric) {
	s.sentMetrics = append(s.sentMetrics, metrics...)
}
func (s *senderMock) sendEventPayload(_ *senderSession, _ *Event, _ map[string]interface{}) {
}
func (s *senderMock) sendLogsBatch(_ context.Context, logs []Log) error {
	s.sentLogsMu.Lock()
	defer s.sentLogsMu.Unlock()
	s.sendLogsCallCount++
	s.sentLogs = append(s.sentLogs, logs...)
	return nil
}

// capturedLogs returns a thread-safe snapshot of the records captured
// via sendLogsBatch. Tests should call this rather than reading
// sentLogs directly.
func (s *senderMock) capturedLogs() []Log {
	s.sentLogsMu.Lock()
	defer s.sentLogsMu.Unlock()
	out := make([]Log, len(s.sentLogs))
	copy(out, s.sentLogs)
	return out
}

// sendLogsCalls returns a thread-safe snapshot of how many times
// sendLogsBatch was invoked. Pair with capturedLogs to assert
// "one HTTP call per flush" (N records via 1 call, not 1 record via N
// calls).
func (s *senderMock) sendLogsCalls() int {
	s.sentLogsMu.Lock()
	defer s.sentLogsMu.Unlock()
	return s.sendLogsCallCount
}

// Runner mock (TODO: use use mock.Mock)
type runnerMock struct {
	mock.Mock
	jobs []job
}

func (r *runnerMock) run() {
	for _, j := range r.jobs {
		j.Run()
	}
}

func (r *runnerMock) start() {
}

func (r *runnerMock) stop() context.Context {
	return context.Background()
}

func (r *runnerMock) addJob(j job) {
	r.jobs = append(r.jobs, j)
}

func newRunnerMock() runner {
	return &runnerMock{}
}

// ------------------------------
// Utility functions

func makeStableMetricMap(metrics []*dto.Metric) map[string]*dto.Metric {
	if len(metrics) == 0 {
		return nil
	}

	metricMap := make(map[string]*dto.Metric)
	for _, m := range metrics {
		var tagsKeyBuilder strings.Builder

		// sort by names and values before insertion
		origTags := m.GetLabel()
		if len(origTags) > 0 {
			for _, tag := range cloneLabelsSorted(origTags) {
				// Omit the default emitter so callers can identify metrics by assertion-specific labels.
				if tag.GetName() == emitterTagName && tag.GetValue() == defaultEmitter {
					continue
				}
				tagsKeyBuilder.WriteString(tag.GetName())
				tagsKeyBuilder.WriteByte(':')
				tagsKeyBuilder.WriteString(tag.GetValue())
				tagsKeyBuilder.WriteByte(':')
			}
		}

		metricMap[tagsKeyBuilder.String()] = m
	}

	return metricMap
}

func testLabel(name, value string) *dto.LabelPair {
	return &dto.LabelPair{Name: &name, Value: &value}
}

func testGaugeMetric(value float64, labels ...*dto.LabelPair) *dto.Metric {
	return &dto.Metric{Label: labels, Gauge: &dto.Gauge{Value: &value}}
}

func testCounterMetric(value float64, labels ...*dto.LabelPair) *dto.Metric {
	return &dto.Metric{Label: labels, Counter: &dto.Counter{Value: &value}}
}

func testMetricFamily(metricType dto.MetricType, metrics ...*dto.Metric) *dto.MetricFamily {
	name := "foo_metric"
	return &dto.MetricFamily{Name: &name, Type: &metricType, Metric: metrics}
}

func TestConvertPromCountersTreatsDecreaseAsReset(t *testing.T) {
	previousValues := make(map[string]float64)

	for _, testCase := range []struct {
		current float64
		want    float64
	}{
		{current: 100, want: 100},
		{current: 175, want: 75},
		{current: 20, want: 20},
		{current: 35, want: 15},
	} {
		metric := testCounterMetric(testCase.current)
		convertPromCountersToDatadogCountersValues([]*dto.Metric{metric}, previousValues, []string{"test-counter"})

		require.Equal(t, testCase.want, metric.GetCounter().GetValue())
		require.Equal(t, testCase.current, previousValues["test-counter"])
	}
}

func metricLabels(metric *dto.Metric) map[string]string {
	labels := make(map[string]string, len(metric.GetLabel()))
	for _, label := range metric.GetLabel() {
		labels[label.GetName()] = label.GetValue()
	}
	return labels
}

func compileTestMetric(t *testing.T, preserveTags []string, aggregateTotal bool) (*Profile, *MetricConfig) {
	t.Helper()
	profile := &Profile{
		Name: "test",
		Metric: &AgentMetricConfig{Metrics: []MetricConfig{{
			Name:           "foo.metric",
			PreserveTags:   preserveTags,
			AggregateTotal: aggregateTotal,
		}}},
	}
	require.NoError(t, compileConfig(&Config{Profiles: []*Profile{profile}}))
	return profile, &profile.Metric.Metrics[0]
}

type constMetricCollector struct {
	desc        *prometheus.Desc
	value       float64
	labelValues []string
}

func (c *constMetricCollector) Describe(chan<- *prometheus.Desc) {}

func (c *constMetricCollector) Collect(ch chan<- prometheus.Metric) {
	ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, c.value, c.labelValues...)
}

func makeTelMock(t *testing.T) telemetry.Component {
	// Little hack. Telemetry component is not fully componentized, and relies on global registry so far
	// so we need to reset it before running the test. This is not ideal and will be improved in the future.
	tel := fxutil.Test[telemetry.Mock](t, mocktelemetry.Module())
	tel.Reset()
	return tel
}

func makeLogMock(t *testing.T) log.Component {
	return logmock.New(t)
}

func makeSenderImpl(t *testing.T, cl client, c string) sender {
	cfg := configmock.NewFromYAML(t, c)
	log := makeLogMock(t)
	if cl == nil {
		cl = newClientMock()
	}
	sndr, err := newSenderImpl(cfg, log, cl)
	assert.NoError(t, err)
	return sndr
}

// aggregator mock function
func getTestAtel(t *testing.T,
	tel telemetry.Component,
	YAMLConf string,
	sndr sender,
	client client,
	runner runner) *atel {

	if tel == nil {
		tel = makeTelMock(t)
	}

	if client == nil {
		client = newClientMock()
	}

	if runner == nil {
		runner = newRunnerMock()
	}

	cfg := configmock.NewFromYAML(t, YAMLConf)
	log := makeLogMock(t)

	var err error
	if sndr == nil {
		sndr, err = newSenderImpl(cfg, log, client)
	}
	assert.NoError(t, err)

	atel := createAtel(cfg, log, tel, sndr, runner)
	if atel == nil {
		err = errors.New("failed to create atel")
	}
	assert.NoError(t, err)

	return atel
}

func getCommonYAMLConfig(enabled bool, site string) string {
	if site == "" {
		return fmt.Sprintf("agent_telemetry:\n  enabled: %t", enabled)
	}
	return fmt.Sprintf("site: %s\nagent_telemetry:\n  enabled: %t", site, enabled)
}

func findErrortrackingJob(t *testing.T, runner *runnerMock) job {
	t.Helper()

	for _, scheduledJob := range runner.jobs {
		if scheduledJob.profiles == nil {
			return scheduledJob
		}
	}

	t.Fatal("errortracking job not found")
	return job{}
}

func TestCreateAtel_NegativeErrortrackingBufferSizeDoesNotPanic(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
site: datadoghq.com
agent_telemetry:
  enabled: true
  errortracking:
    enabled: true
    buffer_size: -1
`)
	log := makeLogMock(t)

	var atel *atel
	assert.NotPanics(t, func() {
		atel = createAtel(cfg, log, makeTelMock(t), &senderMock{}, &runnerMock{})
	})
	require.NotNil(t, atel)
	require.NotNil(t, testQueue(atel))
	assert.Equal(t, defaultErrortrackingBufferSize, cap(testQueue(atel)))
}

func TestCreateAtel_NegativeErrortrackingValuesFallbackToSafeDefaults(t *testing.T) {
	runner := &runnerMock{}
	atel := getTestAtel(t, nil, `
site: datadoghq.com
agent_telemetry:
  enabled: true
  errortracking:
    enabled: true
    flush_interval_seconds: -1
    startup_jitter_seconds: -1
    shutdown_drain_timeout_seconds: -1
`, &senderMock{}, nil, runner)

	assert.Equal(t, 60*time.Second, atel.errLogsFlushInterval)
	assert.Equal(t, time.Duration(0), atel.errLogsStartupJitter)
	assert.Equal(t, 5*time.Second, atel.shutdownDrainTimeout)

	assert.NotPanics(t, func() {
		require.NoError(t, atel.start())
	})
	t.Cleanup(func() {
		atel.cancel()
	})

	errortrackingJob := findErrortrackingJob(t, runner)
	assert.Equal(t, uint(defaultErrortrackingFlushIntervalSeconds), errortrackingJob.schedule.Period)
	assert.Equal(t, uint(0), errortrackingJob.schedule.StartAfter)
}

func TestCreateAtel_ErrortrackingZeroValuesPreserveCurrentSemantics(t *testing.T) {
	runner := &runnerMock{}
	atel := getTestAtel(t, nil, `
site: datadoghq.com
agent_telemetry:
  enabled: true
  errortracking:
    enabled: true
    buffer_size: 0
    flush_interval_seconds: 0
    startup_jitter_seconds: 0
    shutdown_drain_timeout_seconds: 0
`, &senderMock{}, nil, runner)

	require.NotNil(t, testQueue(atel))
	assert.Equal(t, 0, cap(testQueue(atel)))
	assert.Equal(t, time.Duration(0), atel.errLogsFlushInterval)
	assert.Equal(t, time.Duration(0), atel.errLogsStartupJitter)
	assert.Equal(t, time.Duration(0), atel.shutdownDrainTimeout)

	require.NoError(t, atel.start())
	t.Cleanup(func() {
		atel.cancel()
	})

	errortrackingJob := findErrortrackingJob(t, runner)
	assert.Equal(t, uint(5), errortrackingJob.schedule.Period)
	assert.Equal(t, uint(0), errortrackingJob.schedule.StartAfter)
}

func (p *Payload) UnmarshalAgentMetrics(itfPayload map[string]interface{}) error {
	var ok bool

	p.RequestType = "agent-metrics"
	p.APIVersion = itfPayload["request_type"].(string)

	var metricsItfPayload map[string]interface{}
	metricsItfPayload, ok = itfPayload["payload"].(map[string]interface{})
	if !ok {
		return errors.New("payload not found")
	}
	var metricsItf map[string]interface{}
	metricsItf, ok = metricsItfPayload["metrics"].(map[string]interface{})
	if !ok {
		return errors.New("metrics not found")
	}

	var err error
	var metricsPayload AgentMetricsPayload
	metricsPayload.Metrics = make(map[string]interface{})
	for k, v := range metricsItf {
		if k == "agent_metadata" {
			// Re(un)marshal the meatadata
			var metadata AgentMetadataPayload
			var metadataBytes []byte
			if metadataBytes, err = json.Marshal(v); err != nil {
				return err
			}
			if err = json.Unmarshal(metadataBytes, &metadata); err != nil {
				return err
			}
			metricsPayload.Metrics[k] = metadata
		} else {
			// Re(un)marshal the metric
			var metric MetricPayload
			var metricBytes []byte
			if metricBytes, err = json.Marshal(v); err != nil {
				return err
			}
			if err = json.Unmarshal(metricBytes, &metric); err != nil {
				return err
			}
			metricsPayload.Metrics[k] = metric
		}
	}
	p.Payload = metricsPayload
	return nil
}

func (p *Payload) UnmarshalMessageBatch(itfPayload map[string]interface{}) error {
	payloadsRaw, ok := itfPayload["payload"].([]interface{})
	if !ok {
		return errors.New("payload not found")
	}

	// ensure all payloads which should be agent-metrics
	var payloads []Payload
	for _, payloadRaw := range payloadsRaw {
		itfChildPayload, ok := payloadRaw.(map[string]interface{})
		if !ok {
			return errors.New("invalid payload item type")
		}

		requestTypeRaw, ok := itfChildPayload["request_type"]
		if !ok {
			return errors.New("request_type not found")
		}
		requestType, ok := requestTypeRaw.(string)
		if !ok {
			return errors.New("request_type type is invalid")
		}

		if requestType != "agent-metrics" {
			return errors.New("request_type should be agent-metrics")
		}

		var payload Payload
		if err := payload.UnmarshalAgentMetrics(itfChildPayload); err != nil {
			return err
		}
		payloads = append(payloads, payload)

	}
	p.Payload = payloads

	return nil
}

// This is a unit test function do not use it for actual code (at least yet)
// since it is not 100% full implementation of the unmarshalling
func (p *Payload) UnmarshalJSON(b []byte) (err error) {
	var itfPayload map[string]interface{}
	if err := json.Unmarshal(b, &itfPayload); err != nil {
		return err
	}

	requestTypeRaw, ok := itfPayload["request_type"]
	if !ok {
		return errors.New("request_type not found")
	}
	requestType, ok := requestTypeRaw.(string)
	if !ok {
		return errors.New("request_type type is invalid")
	}

	if requestType == "agent-metrics" {
		return p.UnmarshalAgentMetrics(itfPayload)
	}

	if requestType == "message-batch" {
		return p.UnmarshalMessageBatch(itfPayload)
	}

	return errors.New("request_type should be either agent-metrics or message-batch")
}

func getPayload(a *atel) (*Payload, error) {
	payloadJSON, err := a.getAsJSON()
	if err != nil {
		return nil, err
	}

	var payload Payload
	err = json.Unmarshal(payloadJSON, &payload)
	return &payload, err
}

func getPayloadMetric(a *atel, metricName string) (*MetricPayload, bool) {
	payload, err := getPayload(a)
	if err != nil {
		return nil, false
	}
	metrics := payload.Payload.(AgentMetricsPayload).Metrics
	if metricItf, ok := metrics[metricName]; ok {
		metric := metricItf.(MetricPayload)
		return &metric, true
	}

	return nil, false
}

// If you have multiple metrics with the same name (timeseries) and filtered by a metric, use getPayloadFilteredMetricList
func getPayloadFilteredMetricList(a *atel, metricName string) ([]*MetricPayload, bool) {
	payload, err := getPayload(a)
	if err != nil {
		return nil, false
	}

	var payloads []*MetricPayload
	for _, payload := range payload.Payload.([]Payload) {
		metrics := payload.Payload.(AgentMetricsPayload).Metrics
		if metricItf, ok := metrics[metricName]; ok {
			metric := metricItf.(MetricPayload)
			payloads = append(payloads, &metric)
		}
	}

	return payloads, true
}

// If you have multiple metrics with different name (timeseries), meaning no multiple tags use getPayloadMetricMap
func getPayloadMetricMap(a *atel) map[string]*MetricPayload {
	payload, err := getPayload(a)
	if err != nil {
		return nil
	}

	payloads := make(map[string]*MetricPayload)

	if mm, ok := payload.Payload.([]Payload); ok {
		for _, payload := range mm {
			metrics := payload.Payload.(AgentMetricsPayload).Metrics
			for metricName, metricItf := range metrics {
				metric := metricItf.(MetricPayload)
				payloads[metricName] = &metric
			}
		}
		return payloads
	}

	if m, ok := payload.Payload.(AgentMetricsPayload); ok {
		metrics := m.Metrics
		for metricName, metricItf := range metrics {
			if metric, ok2 := metricItf.(MetricPayload); ok2 {
				payloads[metricName] = &metric
			}
		}
		return payloads
	}

	return nil
}

// Existing callers omit the mandatory default emitter so their assertions stay focused on their own labels.
func getPayloadMetricByTagValues(metrics []*MetricPayload, tags map[string]interface{}) (*MetricPayload, bool) {
	expectedTags := maps.Clone(tags)
	if _, found := expectedTags[emitterTagName]; !found {
		expectedTags[emitterTagName] = defaultEmitter
	}
	for _, m := range metrics {
		if maps.Equal(m.Tags, expectedTags) {
			return m, true
		}
	}

	return nil, false
}

// Validate the payload

// metric, ok := metrics["foo.bar"]

// ------------------------------
// Tests

func TestEnabled(t *testing.T) {
	a := getTestAtel(t, nil, getCommonYAMLConfig(true, "foo.bar"), nil, nil, nil)
	assert.True(t, a.enabled)
}

func TestDisable(t *testing.T) {
	a := getTestAtel(t, nil, getCommonYAMLConfig(false, "foo.bar"), nil, nil, nil)
	assert.False(t, a.enabled)
}

func TestDisableIfFipsEnabled(t *testing.T) {
	c := `
site: "foo.bar"
agent_telemetry:
  enabled: true
fips:
  enabled: true
`
	a := getTestAtel(t, nil, c, nil, nil, nil)
	assert.False(t, a.enabled)
}

func TestEnableIfFipsDisabled(t *testing.T) {
	c := `
site: "foo.bar"
agent_telemetry:
  enabled: true
fips:
  enabled: false
`
	a := getTestAtel(t, nil, c, nil, nil, nil)
	assert.True(t, a.enabled)
}

func TestDisableIfGovCloud(t *testing.T) {
	c := `
site: "ddog-gov.com"
agent_telemetry:
  enabled: true
`
	a := getTestAtel(t, nil, c, nil, nil, nil)
	assert.False(t, a.enabled)
}

func TestDisableIfLongGovCloud(t *testing.T) {
	c := `
site: "xxxx99.ddog-gov.com"
agent_telemetry:
  enabled: true
`
	a := getTestAtel(t, nil, c, nil, nil, nil)
	assert.False(t, a.enabled)
}

func TestEnableIfNotGovCloud(t *testing.T) {
	c := `
site: "datadoghq.eu"
agent_telemetry:
  enabled: true
`
	a := getTestAtel(t, nil, c, nil, nil, nil)
	assert.True(t, a.enabled)
}

func TestRun(t *testing.T) {
	r := newRunnerMock()
	a := getTestAtel(t, nil, getCommonYAMLConfig(true, "foo.bar"), nil, nil, r)
	assert.True(t, a.enabled)

	a.start()

	// Default configuration has 8 jobs with different schedules:
	fmt.Println(r.(*runnerMock).jobs)
	assert.Equal(t, 8, len(r.(*runnerMock).jobs))

	// Verify we have the expected number of profiles across all jobs
	totalProfiles := 0
	for _, job := range r.(*runnerMock).jobs {
		totalProfiles += len(job.profiles)
	}
	fmt.Println(totalProfiles)
	// Default config has 25 profiles total (par-phone-home, checks, logs-and-metrics, intake-routing, database, synthetics, connectivity, forwarder_stats, csi-driver, agent-performance, service-discovery, runtime-started, runtime-running, hostname, rtloader, otlp, procmgr, gpu, cluster-agent, injector, ebpf, autodiscovery-discovery-probe, data-plane-preflight-mode, config-schema, troubleshooting).
	// troubleshooting is scheduled like any other profile; it is skipped at
	// collection time while its remote flag is off.
	assert.Equal(t, 25, totalProfiles)
}

func TestReportMetricBasic(t *testing.T) {
	tel := makeTelMock(t)
	counter := tel.NewCounter("checks", "execution_time", []string{"check_name"}, "")
	counter.Inc("mycheck")

	c := newClientMock()
	r := newRunnerMock()
	a := getTestAtel(t, tel, getCommonYAMLConfig(true, "foo.bar"), nil, c, r)
	require.True(t, a.enabled)

	// run the runner to trigger the telemetry report
	a.start()
	r.(*runnerMock).run()

	assert.True(t, len(c.(*clientMock).body) > 0)
}

func TestNoTagSpecifiedAggregationCounter(t *testing.T) {
	c := `
    agent_telemetry:
      enabled: true
      profiles:
        - name: foo
          metric:
            metrics:
              - name: bar.zoo
                preserve_tags: []
  `

	// setup and initiate atel
	tel := makeTelMock(t)
	counter := tel.NewCounter("bar", "zoo", []string{"tag1", "tag2", "tag3"}, "")
	counter.AddWithTags(10, map[string]string{"tag1": "a1", "tag2": "b1", "tag3": "c1"})
	counter.AddWithTags(20, map[string]string{"tag1": "a2", "tag2": "b2", "tag3": "c2"})
	counter.AddWithTags(30, map[string]string{"tag1": "a3", "tag2": "b3", "tag3": "c3"})

	s := &senderMock{}
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	// run the runner to trigger the telemetry report
	a.start()
	r.(*runnerMock).run()

	// 1 metric sent
	assert.Equal(t, 1, len(s.sentMetrics))

	// aggregated to 10 + 20 + 30 = 60
	m := s.sentMetrics[0].metrics[0]
	assert.Equal(t, float64(60), m.Counter.GetValue())

	// only the mandatory emitter tag
	assert.Equal(t, map[string]string{"emitter": "agent"}, metricLabels(m))
}

func TestNoTagSpecifiedExplicitAggregationGauge(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: foo
          metric:
            metrics:
              - name: bar.zoo
                preserve_tags: []
  `

	// setup and initiate atel
	tel := makeTelMock(t)
	gauge := tel.NewGauge("bar", "zoo", []string{"tag1", "tag2", "tag3"}, "")
	gauge.WithTags(map[string]string{"tag1": "a1", "tag2": "b1", "tag3": "c1"}).Set(10)
	gauge.WithTags(map[string]string{"tag1": "a2", "tag2": "b2", "tag3": "c2"}).Set(20)
	gauge.WithTags(map[string]string{"tag1": "a3", "tag2": "b3", "tag3": "c3"}).Set(30)

	s := &senderMock{}
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	// run the runner to trigger the telemetry report
	a.start()
	r.(*runnerMock).run()

	// 1 metric sent
	assert.Equal(t, 1, len(s.sentMetrics))

	// aggregated to 10 + 20 + 30 = 60
	m := s.sentMetrics[0].metrics[0]
	assert.Equal(t, float64(60), m.Gauge.GetValue())

	// only the mandatory emitter tag
	assert.Equal(t, map[string]string{"emitter": "agent"}, metricLabels(m))
}

func TestNoTagSpecifiedImplicitAggregationGauge(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: foo
          metric:
            metrics:
              - name: bar.zoo
  `

	// setup and initiate atel
	tel := makeTelMock(t)
	gauge := tel.NewGauge("bar", "zoo", []string{"tag1", "tag2", "tag3"}, "")
	gauge.WithTags(map[string]string{"tag1": "a1", "tag2": "b1", "tag3": "c1"}).Set(10)
	gauge.WithTags(map[string]string{"tag1": "a2", "tag2": "b2", "tag3": "c2"}).Set(20)
	gauge.WithTags(map[string]string{"tag1": "a3", "tag2": "b3", "tag3": "c3"}).Set(30)

	s := &senderMock{}
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	// run the runner to trigger the telemetry report
	a.start()
	r.(*runnerMock).run()

	// 1 metric sent
	assert.Equal(t, 1, len(s.sentMetrics))

	// aggregated to 10 + 20 + 30 = 60
	m := s.sentMetrics[0].metrics[0]
	assert.Equal(t, float64(60), m.Gauge.GetValue())

	// only the mandatory emitter tag
	assert.Equal(t, map[string]string{"emitter": "agent"}, metricLabels(m))
}

func TestNoTagSpecifiedAggregationHistogram(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: foo
          metric:
            metrics:
              - name: bar.zoo
                preserve_tags: []
  `

	// setup and initiate atel
	tel := makeTelMock(t)
	buckets := []float64{10, 100, 1000, 10000}
	hist := tel.NewHistogram("bar", "zoo", []string{"tag1", "tag2", "tag3"}, "", buckets)
	hist.WithTags(map[string]string{"tag1": "a1", "tag2": "b1", "tag3": "c1"}).Observe(1001)
	hist.WithTags(map[string]string{"tag1": "a2", "tag2": "b2", "tag3": "c2"}).Observe(1002)
	hist.WithTags(map[string]string{"tag1": "a3", "tag2": "b3", "tag3": "c3"}).Observe(1003)

	s := &senderMock{}
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	// run the runner to trigger the telemetry report
	a.start()
	r.(*runnerMock).run()

	// 1 metric sent
	require.Equal(t, 1, len(s.sentMetrics))
	require.True(t, len(s.sentMetrics[0].metrics) > 0)

	// aggregated to 10 + 20 + 30 = 60
	m := s.sentMetrics[0].metrics[0]
	assert.Equal(t, uint64(3), m.Histogram.GetBucket()[3].GetCumulativeCount())

	// only the mandatory emitter tag
	assert.Equal(t, map[string]string{"emitter": "agent"}, metricLabels(m))
}

func TestMandatoryEmitterLocalFlavor(t *testing.T) {
	const clcRunnerYAML = "clc_runner_enabled: true\nconfig_providers:\n  - name: clusterchecks\n"
	for _, testCase := range []struct {
		name   string
		flavor string
		extra  string
		want   string
	}{
		{name: "normalizes underscores", flavor: "trace_agent", want: "trace-agent"},
		{name: "falls back for empty flavor", flavor: "", want: "agent"},
		{name: "cluster check runner", flavor: "agent", extra: clcRunnerYAML, want: "cluster-checks-runner"},
		{name: "clc_runner_enabled without clusterchecks provider", flavor: "agent", extra: "clc_runner_enabled: true\n", want: "agent"},
		{name: "clc config ignored for other flavors", flavor: "trace_agent", extra: clcRunnerYAML, want: "trace-agent"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			flavor.SetTestFlavor(t, testCase.flavor)
			provides := NewComponent(Requires{
				Config: configmock.NewFromYAML(t, "agent_telemetry:\n  enabled: false\n"+testCase.extra),
				Log:    makeLogMock(t),
			})
			a := provides.Comp.(*atel)

			metrics := a.aggregateMetricTags(&MetricConfig{}, dto.MetricType_GAUGE, []*dto.Metric{testGaugeMetric(1)})
			require.Len(t, metrics, 1)
			require.Equal(t, map[string]string{"emitter": testCase.want}, metricLabels(metrics[0]))
		})
	}
}

func TestMandatoryEmitterEffectiveIdentity(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		source     string
		hasEmitter bool
		want       string
	}{
		{name: "missing uses local", want: "agent"},
		{name: "empty uses local", hasEmitter: true, want: "agent"},
		{name: "non-empty is preserved", source: "source-agent", hasEmitter: true, want: "source-agent"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var labels []*dto.LabelPair
			if testCase.hasEmitter {
				labels = append(labels, testLabel("emitter", testCase.source))
			}

			metrics := (&atel{}).aggregateMetricTags(&MetricConfig{}, dto.MetricType_GAUGE, []*dto.Metric{testGaugeMetric(1, labels...)})
			require.Len(t, metrics, 1)
			require.Equal(t, map[string]string{"emitter": testCase.want}, metricLabels(metrics[0]))
		})
	}
}

func TestMandatoryEmitterPartitionsAggregation(t *testing.T) {
	metrics := (&atel{}).aggregateMetricTags(&MetricConfig{}, dto.MetricType_GAUGE, []*dto.Metric{
		testGaugeMetric(10, testLabel("emitter", "source-a"), testLabel("drop", "one")),
		testGaugeMetric(20, testLabel("emitter", "source-b"), testLabel("drop", "two")),
		testGaugeMetric(5, testLabel("emitter", "source-a"), testLabel("drop", "three")),
	})

	require.Len(t, metrics, 2)
	byLabels := makeStableMetricMap(metrics)
	require.Equal(t, float64(15), byLabels["emitter:source-a:"].Gauge.GetValue())
	require.Equal(t, float64(20), byLabels["emitter:source-b:"].Gauge.GetValue())
}

func TestMandatoryEmitterPreserveTagsRemainUserFilters(t *testing.T) {
	profile, metricConfig := compileTestMetric(t, []string{"emitter", "region"}, false)
	require.Equal(t, []string{"emitter", "region"}, metricConfig.PreserveTags)
	require.NotContains(t, metricConfig.preserveTagsMap, "emitter")
	require.Contains(t, metricConfig.preserveTagsMap, "region")
	require.True(t, metricConfig.preserveTagsExists)

	result := (&atel{}).transformMetricFamily(profile, testMetricFamily(dto.MetricType_GAUGE,
		testGaugeMetric(10, testLabel("emitter", "source-a"), testLabel("region", "east"), testLabel("drop", "one")),
		testGaugeMetric(20, testLabel("emitter", "source-b"), testLabel("drop", "two")),
	))

	require.NotNil(t, result)
	require.Len(t, result.metrics, 1)
	require.Equal(t, float64(10), result.metrics[0].Gauge.GetValue())
	require.Equal(t, map[string]string{"emitter": "source-a", "region": "east"}, metricLabels(result.metrics[0]))
}

func TestMandatoryEmitterTotalsArePerEmitter(t *testing.T) {
	_, metricConfig := compileTestMetric(t, []string{"emitter", "region"}, true)
	metrics := (&atel{}).aggregateMetricTags(metricConfig, dto.MetricType_GAUGE, []*dto.Metric{
		testGaugeMetric(10, testLabel("emitter", "source-a"), testLabel("region", "east")),
		testGaugeMetric(20, testLabel("emitter", "source-a"), testLabel("region", "west")),
		testGaugeMetric(7, testLabel("emitter", "source-b"), testLabel("region", "east")),
	})

	require.Len(t, metrics, 5)
	byLabels := makeStableMetricMap(metrics)
	require.Equal(t, float64(30), byLabels["emitter:source-a:total:2:"].Gauge.GetValue())
	require.Equal(t, float64(7), byLabels["emitter:source-b:total:1:"].Gauge.GetValue())
}

// This extends global-total delta coverage with independent per-emitter totals when one emitter gains a source series.
func TestMandatoryEmitterCounterDeltasSurviveSourceCountChange(t *testing.T) {
	profile, _ := compileTestMetric(t, []string{"emitter", "region"}, true)
	a := &atel{
		prevPromMetricCounterValues:   make(map[string]float64),
		prevPromMetricHistogramValues: make(map[string]uint64),
	}

	first := a.transformMetricFamily(profile, testMetricFamily(dto.MetricType_COUNTER,
		testCounterMetric(100, testLabel("emitter", "source-a"), testLabel("region", "east")),
		testCounterMetric(200, testLabel("emitter", "source-b"), testLabel("region", "east")),
	))
	require.NotNil(t, first)

	second := a.transformMetricFamily(profile, testMetricFamily(dto.MetricType_COUNTER,
		testCounterMetric(150, testLabel("emitter", "source-a"), testLabel("region", "east")),
		testCounterMetric(40, testLabel("emitter", "source-a"), testLabel("region", "west")),
		testCounterMetric(225, testLabel("emitter", "source-b"), testLabel("region", "east")),
	))
	require.NotNil(t, second)

	byLabels := makeStableMetricMap(second.metrics)
	require.Contains(t, byLabels, "emitter:source-a:total:2:")
	require.Contains(t, byLabels, "emitter:source-b:total:1:")
	require.Equal(t, float64(90), byLabels["emitter:source-a:total:2:"].Counter.GetValue())
	require.Equal(t, float64(25), byLabels["emitter:source-b:total:1:"].Counter.GetValue())
}

// TestAggregateTagsAliasBackwardCompat verifies that the deprecated aggregate_tags YAML key
// is accepted and behaves identically to preserve_tags for existing custom configurations.
func TestAggregateTagsAliasBackwardCompat(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: foo
          metric:
            metrics:
              - name: bar.zoo
                aggregate_tags:
                  - tag1
    `
	tel := makeTelMock(t)
	counter := tel.NewCounter("bar", "zoo", []string{"tag1", "tag2"}, "")
	counter.AddWithTags(10, map[string]string{"tag1": "a1", "tag2": "b1"})
	counter.AddWithTags(20, map[string]string{"tag1": "a1", "tag2": "b2"})
	counter.AddWithTags(30, map[string]string{"tag1": "a2", "tag2": "b3"})

	s := &senderMock{}
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	a.start()
	r.(*runnerMock).run()

	// aggregate_tags: [tag1] should aggregate by tag1, dropping tag2
	require.Equal(t, 1, len(s.sentMetrics))
	require.Equal(t, 2, len(s.sentMetrics[0].metrics))
	metrics := makeStableMetricMap(s.sentMetrics[0].metrics)

	require.Contains(t, metrics, "tag1:a1:")
	assert.Equal(t, float64(30), metrics["tag1:a1:"].Counter.GetValue())
	require.Contains(t, metrics, "tag1:a2:")
	assert.Equal(t, float64(30), metrics["tag1:a2:"].Counter.GetValue())
}

func TestTagSpecifiedAggregationCounter(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: foo
          metric:
            metrics:
              - name: bar.zoo
                preserve_tags:
                  - tag1
    `

	// setup and initiate atel
	tel := makeTelMock(t)
	counter := tel.NewCounter("bar", "zoo", []string{"tag1", "tag2", "tag3"}, "")

	// should generate 2 timeseries withj tag1:a1, tag1:a2
	counter.AddWithTags(10, map[string]string{"tag1": "a1", "tag2": "b1", "tag3": "c1"})
	counter.AddWithTags(20, map[string]string{"tag1": "a1", "tag2": "b2", "tag3": "c2"})
	counter.AddWithTags(30, map[string]string{"tag1": "a2", "tag2": "b3", "tag3": "c3"})

	s := &senderMock{}
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	// run the runner to trigger the telemetry report
	a.start()
	r.(*runnerMock).run()

	// 2 metric should be sent
	require.Equal(t, 1, len(s.sentMetrics))
	require.Equal(t, 2, len(s.sentMetrics[0].metrics))

	// order is not deterministic, use label key to identify the metrics
	metrics := makeStableMetricMap(s.sentMetrics[0].metrics)

	// aggregated
	require.Contains(t, metrics, "tag1:a1:")
	m1 := metrics["tag1:a1:"]
	assert.Equal(t, float64(30), m1.Counter.GetValue())

	require.Contains(t, metrics, "tag1:a2:")
	m2 := metrics["tag1:a2:"]
	assert.Equal(t, float64(30), m2.Counter.GetValue())
}

func TestAggregationPreservedTagKeyDoesNotCollideOnDelimiters(t *testing.T) {
	labelPair := func(name, value string) *dto.LabelPair {
		return &dto.LabelPair{Name: &name, Value: &value}
	}
	gaugeMetric := func(value float64, labels ...*dto.LabelPair) *dto.Metric {
		return &dto.Metric{Label: labels, Gauge: &dto.Gauge{Value: &value}}
	}
	mCfg := &MetricConfig{
		preserveTagsExists: true,
		preserveTagsMap: map[string]any{
			"a": struct{}{},
			"c": struct{}{},
			"d": struct{}{},
		},
	}
	metrics := []*dto.Metric{
		gaugeMetric(10, labelPair("a", "b:c"), labelPair("d", "e")),
		gaugeMetric(20, labelPair("a", "b"), labelPair("c", "d:e")),
	}

	results := (&atel{}).aggregateMetricTags(mCfg, dto.MetricType_GAUGE, metrics)

	require.Len(t, results, 2)
	labelsByValue := make(map[float64][]string, len(results))
	for _, result := range results {
		labels := make([]string, 0, len(result.GetLabel()))
		for _, label := range result.GetLabel() {
			if label.GetName() == emitterTagName && label.GetValue() == defaultEmitter {
				continue
			}
			labels = append(labels, label.GetName()+"="+label.GetValue())
		}
		labelsByValue[result.Gauge.GetValue()] = labels
	}
	require.Equal(t, []string{"a=b:c", "d=e"}, labelsByValue[10])
	require.Equal(t, []string{"a=b", "c=d:e"}, labelsByValue[20])
}

func TestCounterDeltaCacheLabelKeyDoesNotCollideOnDelimiters(t *testing.T) {
	const config = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: xxx
          metric:
            metrics:
              - name: foo.counter
                preserve_tags:
                  - a
                  - c
    `

	tel := makeTelMock(t)
	a := getTestAtel(t, tel, config, makeSenderImpl(t, nil, config), nil, newRunnerMock())
	require.True(t, a.enabled)

	counter := tel.NewCounter("foo", "counter", []string{"a", "c"}, "")
	firstTags := map[string]string{"a": "x:c:y", "c": "z"}
	secondTags := map[string]string{"a": "x", "c": "y:c:z"}
	firstPayloadTags := map[string]interface{}{"a": "x:c:y", "c": "z"}
	secondPayloadTags := map[string]interface{}{"a": "x", "c": "y:c:z"}

	assertDeltas := func(firstExpected, secondExpected float64) {
		metrics, ok := getPayloadFilteredMetricList(a, "foo.counter")
		require.True(t, ok)
		require.Len(t, metrics, 2)

		first, ok := getPayloadMetricByTagValues(metrics, firstPayloadTags)
		require.True(t, ok)
		second, ok := getPayloadMetricByTagValues(metrics, secondPayloadTags)
		require.True(t, ok)
		assert.Equal(t, firstExpected, first.Value)
		assert.Equal(t, secondExpected, second.Value)
	}

	counter.AddWithTags(10, firstTags)
	counter.AddWithTags(100, secondTags)
	assertDeltas(10, 100)

	counter.AddWithTags(3, firstTags)
	counter.AddWithTags(7, secondTags)
	assertDeltas(3, 7)
}

func TestHistogramDeltaCacheLabelKeyDoesNotCollideOnDelimiters(t *testing.T) {
	const config = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: xxx
          metric:
            metrics:
              - name: foo.histogram
                preserve_tags:
                  - a
                  - c
    `

	tel := makeTelMock(t)
	a := getTestAtel(t, tel, config, makeSenderImpl(t, nil, config), nil, newRunnerMock())
	require.True(t, a.enabled)

	histogram := tel.NewHistogram("foo", "histogram", []string{"a", "c"}, "", []float64{1})
	firstTags := map[string]string{"a": "x:c:y", "c": "z"}
	secondTags := map[string]string{"a": "x", "c": "y:c:z"}
	firstPayloadTags := map[string]interface{}{"a": "x:c:y", "c": "z"}
	secondPayloadTags := map[string]interface{}{"a": "x", "c": "y:c:z"}

	observe := func(tags map[string]string, explicitBucketCount, infBucketCount int) {
		for range explicitBucketCount {
			histogram.WithTags(tags).Observe(0.5)
		}
		for range infBucketCount {
			histogram.WithTags(tags).Observe(2)
		}
	}
	assertDeltas := func(firstExpected, secondExpected map[string]uint64) {
		payload, err := getPayload(a)
		require.NoError(t, err)
		payloads, ok := payload.Payload.([]Payload)
		require.True(t, ok)
		metrics := make([]*MetricPayload, 0, len(payloads))
		for _, payload := range payloads {
			agentMetrics, ok := payload.Payload.(AgentMetricsPayload)
			require.True(t, ok)
			metricValue, ok := agentMetrics.Metrics["foo.histogram"]
			require.True(t, ok)
			metric, ok := metricValue.(MetricPayload)
			require.True(t, ok)
			metrics = append(metrics, &metric)
		}
		require.Len(t, metrics, 2)

		first, ok := getPayloadMetricByTagValues(metrics, firstPayloadTags)
		require.True(t, ok)
		second, ok := getPayloadMetricByTagValues(metrics, secondPayloadTags)
		require.True(t, ok)
		assert.Equal(t, firstExpected, first.Buckets)
		assert.Equal(t, secondExpected, second.Buckets)
	}

	observe(firstTags, 1, 1)
	observe(secondTags, 4, 2)
	assertDeltas(
		map[string]uint64{"1": 1, "+Inf": 1},
		map[string]uint64{"1": 4, "+Inf": 2},
	)

	observe(firstTags, 2, 1)
	observe(secondTags, 3, 2)
	assertDeltas(
		map[string]uint64{"1": 2, "+Inf": 1},
		map[string]uint64{"1": 3, "+Inf": 2},
	)
}

func TestTagAggregateTotalCounter(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: foo
          metric:
            metrics:
              - name: bar.zoo
                aggregate_total: true
                preserve_tags:
                  - tag1
    `
	// setup and initiate atel
	tel := makeTelMock(t)
	counter := tel.NewCounter("bar", "zoo", []string{"tag1", "tag2", "tag3"}, "")

	// should generate 4 timeseries withj tag1:a1, tag1:a2, tag1:a3 and total:6
	counter.AddWithTags(10, map[string]string{"tag1": "a1", "tag2": "b1", "tag3": "c1"})
	counter.AddWithTags(20, map[string]string{"tag1": "a1", "tag2": "b2", "tag3": "c2"})
	counter.AddWithTags(30, map[string]string{"tag1": "a2", "tag2": "b3", "tag3": "c3"})
	counter.AddWithTags(40, map[string]string{"tag1": "a3", "tag2": "b4", "tag3": "c4"})
	counter.AddWithTags(50, map[string]string{"tag1": "a3", "tag2": "b5", "tag3": "c5"})
	counter.AddWithTags(60, map[string]string{"tag1": "a3", "tag2": "b6", "tag3": "c6"})

	s := &senderMock{}
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	// run the runner to trigger the telemetry report
	a.start()
	r.(*runnerMock).run()

	// 4 metric sent
	require.Equal(t, 1, len(s.sentMetrics))
	require.Equal(t, 4, len(s.sentMetrics[0].metrics))

	// order is not deterministic, use label key to identify the metrics
	metrics := makeStableMetricMap(s.sentMetrics[0].metrics)

	// aggregated
	require.Contains(t, metrics, "tag1:a1:")
	m1 := metrics["tag1:a1:"]
	assert.Equal(t, float64(30), m1.Counter.GetValue())

	require.Contains(t, metrics, "tag1:a2:")
	m2 := metrics["tag1:a2:"]
	assert.Equal(t, float64(30), m2.Counter.GetValue())

	require.Contains(t, metrics, "tag1:a3:")
	m3 := metrics["tag1:a3:"]
	assert.Equal(t, float64(150), m3.Counter.GetValue())

	require.Contains(t, metrics, "total:6:")
	m4 := metrics["total:6:"]
	assert.Equal(t, float64(210), m4.Counter.GetValue())
}

func TestAggregateTotalRejectsReservedTotalPreserveTag(t *testing.T) {
	const wantErr = "profile 'foo' metric 'bar.zoo' cannot preserve reserved tag 'total' when aggregate_total is enabled"

	for _, tt := range []struct {
		name                string
		aggregateTotal      bool
		tags                string
		wantErr             bool
		wantPreservedTags   []string
		wantUnpreservedTags []string
	}{
		{
			name:           "preserve_tags with aggregate total enabled",
			aggregateTotal: true,
			tags: `
            preserve_tags:
              - total`,
			wantErr: true,
		},
		{
			name: "preserve_tags with aggregate total disabled",
			tags: `
            preserve_tags:
              - total`,
			wantPreservedTags: []string{"total"},
		},
		{
			name:           "deprecated aggregate_tags with aggregate total enabled",
			aggregateTotal: true,
			tags: `
            aggregate_tags:
              - total`,
			wantErr: true,
		},
		{
			name:           "preserve_tags takes precedence over deprecated alias",
			aggregateTotal: true,
			tags: `
            preserve_tags:
              - tag1
            aggregate_tags:
              - total`,
			wantPreservedTags:   []string{"tag1"},
			wantUnpreservedTags: []string{"total"},
		},
		{
			name:           "empty preserve_tags falls back to deprecated alias",
			aggregateTotal: true,
			tags: `
            preserve_tags: []
            aggregate_tags:
              - total`,
			wantErr: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := configmock.NewFromYAML(t, fmt.Sprintf(`
agent_telemetry:
  enabled: true
  profiles:
    - name: foo
      metric:
        metrics:
          - name: bar.zoo
            aggregate_total: %t%s
`, tt.aggregateTotal, tt.tags))

			atelCfg, err := parseConfig(cfg)
			if tt.wantErr {
				require.EqualError(t, err, wantErr)
				return
			}

			require.NoError(t, err)
			mCfg := &atelCfg.Profiles[0].Metric.Metrics[0]
			for _, tag := range tt.wantPreservedTags {
				require.Contains(t, mCfg.preserveTagsMap, tag)
			}
			for _, tag := range tt.wantUnpreservedTags {
				require.NotContains(t, mCfg.preserveTagsMap, tag)
			}
		})
	}
}

// TestAggregateTotalDeltaStabilityOnTimeseriesCountChange verifies that the
// aggregate_total counter delta remains correct when the number of timeseries
// changes between collection cycles. This is a regression test for a bug where
// the "total" tag value encoded the timeseries count (e.g., total="2" then
// total="3"), causing unstable delta cache keys and inflated/incorrect totals.
func TestAggregateTotalDeltaStabilityOnTimeseriesCountChange(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: foo
          metric:
            exclude:
              zero_metric: true
            metrics:
              - name: bar.zoo
                aggregate_total: true
                preserve_tags:
                  - tag1
    `
	tel := makeTelMock(t)
	counter := tel.NewCounter("bar", "zoo", []string{"tag1", "tag2"}, "")

	// --- Cycle 1: only tag1=a1 has data (1 non-zero timeseries after filtering) ---
	counter.AddWithTags(100, map[string]string{"tag1": "a1", "tag2": "b1"})

	s := &senderMock{}
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	a.start()
	r.(*runnerMock).run()

	// First cycle: cumulative == delta (no previous cache)
	require.Equal(t, 1, len(s.sentMetrics))
	require.Equal(t, 2, len(s.sentMetrics[0].metrics)) // tag1:a1 + total

	metrics1 := makeStableMetricMap(s.sentMetrics[0].metrics)
	require.Contains(t, metrics1, "tag1:a1:")
	assert.Equal(t, float64(100), metrics1["tag1:a1:"].Counter.GetValue())

	// total should equal the partition sum (100)
	// The total tag value will be "1" (1 timeseries after zero filtering)
	require.Contains(t, metrics1, "total:1:")
	assert.Equal(t, float64(100), metrics1["total:1:"].Counter.GetValue())

	// --- Cycle 2: add a NEW timeseries tag1=a2 (now 2 timeseries) ---
	// Also increment a1 so both are non-zero
	counter.AddWithTags(50, map[string]string{"tag1": "a1", "tag2": "b1"})
	counter.AddWithTags(200, map[string]string{"tag1": "a2", "tag2": "b2"})

	// Reset sender to capture only cycle 2
	s.sentMetrics = nil
	r.(*runnerMock).run()

	require.Equal(t, 1, len(s.sentMetrics))
	require.Equal(t, 3, len(s.sentMetrics[0].metrics)) // tag1:a1 + tag1:a2 + total

	metrics2 := makeStableMetricMap(s.sentMetrics[0].metrics)

	// tag1:a1 delta should be 50 (cumulative went from 100 to 150)
	require.Contains(t, metrics2, "tag1:a1:")
	assert.Equal(t, float64(50), metrics2["tag1:a1:"].Counter.GetValue())

	// tag1:a2 delta should be 200 (new timeseries, no previous value)
	require.Contains(t, metrics2, "tag1:a2:")
	assert.Equal(t, float64(200), metrics2["tag1:a2:"].Counter.GetValue())

	// total tag value changed from "1" to "2" (timeseries count increased).
	// The total delta MUST equal the sum of partition deltas: 50 + 200 = 250.
	// Before the fix, this would be the full cumulative value (350) due to a
	// cache key miss when the total tag changed from total:"1" to total:"2".
	require.Contains(t, metrics2, "total:2:")
	totalValue := metrics2["total:2:"].Counter.GetValue()
	partitionSum := metrics2["tag1:a1:"].Counter.GetValue() + metrics2["tag1:a2:"].Counter.GetValue()
	assert.Equal(t, partitionSum, totalValue,
		"total delta (%v) must equal sum of partition deltas (%v); mismatch indicates unstable cache key bug",
		totalValue, partitionSum)
}

func TestTwoProfilesOnTheSameScheduleGenerateSinglePayload(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: foo
          metric:
            metrics:
              - name: bar.bar
                preserve_tags:
                  - tag1
        - name: bar
          metric:
            metrics:
              - name: foo.foo
                preserve_tags:
                  - tag1
    `
	// setup and initiate a tel
	tel := makeTelMock(t)
	counter1 := tel.NewCounter("bar", "bar", []string{"tag1", "tag2", "tag3"}, "")
	counter1.AddWithTags(10, map[string]string{"tag1": "a1", "tag2": "b1", "tag3": "c1"})
	counter2 := tel.NewCounter("foo", "foo", []string{"tag1", "tag2", "tag3"}, "")
	counter2.AddWithTags(20, map[string]string{"tag1": "a1", "tag2": "b1", "tag3": "c1"})

	s := makeSenderImpl(t, nil, c)
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	// Get payload
	payload, err := getPayload(a)
	require.NoError(t, err)

	// -----------------------
	// for 2 profiles there are 2 metrics, but 1 payload (test is currently payload schema dependent, improve in future)
	// Single payload whcich has sub-payloads for each metric
	// 2 metrics
	metrics := payload.Payload.(AgentMetricsPayload).Metrics
	assert.Contains(t, metrics, "bar.bar")
	assert.Contains(t, metrics, "foo.foo")
}

func TestOneProfileWithOneMetricMultipleContextsGenerateTwoPayloads(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: foo
          metric:
            metrics:
              - name: bar.bar
                preserve_tags:
                  - tag1
    `
	// setup and initiate atel
	tel := makeTelMock(t)
	counter1 := tel.NewCounter("bar", "bar", []string{"tag1", "tag2", "tag3"}, "")
	counter1.AddWithTags(10, map[string]string{"tag1": "a1", "tag2": "b1", "tag3": "c1"})
	counter1.AddWithTags(20, map[string]string{"tag1": "a2", "tag2": "b2", "tag3": "c2"})

	s := makeSenderImpl(t, nil, c)
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	payloadJSON, err := a.getAsJSON()
	require.NoError(t, err)
	var payload map[string]interface{}
	err = json.Unmarshal(payloadJSON, &payload)
	require.NoError(t, err)

	// -----------------------
	// for 1 profiles there are 2 metrics in 1 payload (test is currently payload schema dependent, improve in future)

	// One payloads each has the same metric (different tags)
	requestType, ok := payload["request_type"]
	require.True(t, ok)
	assert.Equal(t, "message-batch", requestType)
	metricPayloads, ok := payload["payload"].([]interface{})
	require.True(t, ok)

	// ---------
	// 2 metrics
	// 1-st
	payload1, ok := metricPayloads[0].(map[string]interface{})
	require.True(t, ok)
	requestType1, ok := payload1["request_type"]
	require.True(t, ok)
	assert.Equal(t, "agent-metrics", requestType1)
	metricsPayload1, ok := payload1["payload"].(map[string]interface{})
	require.True(t, ok)
	metrics1, ok := metricsPayload1["metrics"].(map[string]interface{})
	require.True(t, ok)
	_, ok11 := metrics1["bar.bar"]
	_, ok12 := metrics1["foo.foo"]
	assert.True(t, (ok11 && !ok12) || (!ok11 && ok12))

	// 2-nd
	payload2, ok := metricPayloads[1].(map[string]interface{})
	require.True(t, ok)
	requestType2, ok := payload2["request_type"]
	require.True(t, ok)
	assert.Equal(t, "agent-metrics", requestType2)
	metricsPayload2, ok := payload2["payload"].(map[string]interface{})
	require.True(t, ok)
	metrics2, ok := metricsPayload2["metrics"].(map[string]interface{})
	require.True(t, ok)
	_, ok21 := metrics2["bar.bar"]
	_, ok22 := metrics2["foo.foo"]
	assert.True(t, (ok21 && !ok22) || (!ok21 && ok22))

}

func TestOneProfileWithTwoMetricGenerateSinglePayloads(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: foobar
          metric:
            metrics:
              - name: bar.bar
                preserve_tags:
                  - tag1
              - name: foo.foo
                preserve_tags:
                  - tag1
    `
	// setup and initiate atel
	tel := makeTelMock(t)
	counter1 := tel.NewCounter("bar", "bar", []string{"tag1", "tag2", "tag3"}, "")
	counter1.AddWithTags(10, map[string]string{"tag1": "a1", "tag2": "b1", "tag3": "c1"})
	counter2 := tel.NewCounter("foo", "foo", []string{"tag1", "tag2", "tag3"}, "")
	counter2.AddWithTags(20, map[string]string{"tag1": "a1", "tag2": "b1", "tag3": "c1"})

	s := makeSenderImpl(t, nil, c)
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	// Get payload
	payload, err := getPayload(a)
	require.NoError(t, err)

	// -----------------------
	// for 2 profiles there are2 metrics, but 1 payload (test is currently payload schema dependent, improve in future)
	// 2 metrics
	metrics := payload.Payload.(AgentMetricsPayload).Metrics
	assert.Contains(t, metrics, "bar.bar")
	assert.Contains(t, metrics, "foo.foo")
}

func TestSenderConfigNoConfig(t *testing.T) {
	c := `
    agent_telemetry:
      enabled: true
    `
	sndr := makeSenderImpl(t, nil, c)

	url := buildURL(sndr.(*senderImpl).endpoints.Main)
	assert.Equal(t, "https://instrumentation-telemetry-intake.datadoghq.com./api/v2/apmtelemetry", url)
}

// TestSenderConfigSite tests that the site configuration is correctly used to build the endpoint URL
func TestSenderConfigOnlySites(t *testing.T) {
	ctemp := `
    site: %s
    agent_telemetry:
      enabled: true
    `
	// Probably overkill (since 2 should be sufficient), but let's test all the sites
	tests := []struct {
		site    string
		testURL string
	}{
		{"datadoghq.com", "https://instrumentation-telemetry-intake.datadoghq.com./api/v2/apmtelemetry"},
		{"datad0g.com", "https://instrumentation-telemetry-intake.datad0g.com./api/v2/apmtelemetry"},
		{"datadoghq.eu", "https://instrumentation-telemetry-intake.datadoghq.eu./api/v2/apmtelemetry"},
		{"us3.datadoghq.com", "https://instrumentation-telemetry-intake.us3.datadoghq.com./api/v2/apmtelemetry"},
		{"us5.datadoghq.com", "https://instrumentation-telemetry-intake.us5.datadoghq.com./api/v2/apmtelemetry"},
		{"ap1.datadoghq.com", "https://instrumentation-telemetry-intake.ap1.datadoghq.com./api/v2/apmtelemetry"},
	}

	for _, tt := range tests {
		c := fmt.Sprintf(ctemp, tt.site)
		sndr := makeSenderImpl(t, nil, c)
		url := buildURL(sndr.(*senderImpl).endpoints.Main)
		assert.Equal(t, tt.testURL, url)
	}
}

// TestSenderConfigAdditionalEndpoint tests that the additional endpoint configuration is correctly used to build the endpoint URL
func TestSenderConfigAdditionalEndpoint(t *testing.T) {
	c := `
    site: datadoghq.com
    api_key: foo
    agent_telemetry:
      enabled: true
      additional_endpoints:
        - api_key: bar
          host: instrumentation-telemetry-intake.us5.datadoghq.com.
    `
	sndr := makeSenderImpl(t, nil, c)
	assert.NotNil(t, sndr)

	assert.Len(t, sndr.(*senderImpl).endpoints.Endpoints, 2)
	url := buildURL(sndr.(*senderImpl).endpoints.Endpoints[0])
	assert.Equal(t, "https://instrumentation-telemetry-intake.datadoghq.com./api/v2/apmtelemetry", url)
	url = buildURL(sndr.(*senderImpl).endpoints.Endpoints[1])
	assert.Equal(t, "https://instrumentation-telemetry-intake.us5.datadoghq.com./api/v2/apmtelemetry", url)
}

// TestSenderConfigPartialDDUrl dd_url overrides alone
func TestSenderConfigPartialDDUrl(t *testing.T) {
	c := `
    site: datadoghq.com
    api_key: foo
    agent_telemetry:
      enabled: true
      dd_url: instrumentation-telemetry-intake.us5.datadoghq.com.
    `
	sndr := makeSenderImpl(t, nil, c)
	assert.NotNil(t, sndr)

	assert.Len(t, sndr.(*senderImpl).endpoints.Endpoints, 1)
	url := buildURL(sndr.(*senderImpl).endpoints.Endpoints[0])
	assert.Equal(t, "https://instrumentation-telemetry-intake.us5.datadoghq.com./api/v2/apmtelemetry", url)
}

// TestSenderConfigFullDDUrl dd_url overrides alone
func TestSenderConfigFullDDUrl(t *testing.T) {
	c := `
    site: datadoghq.com
    api_key: foo
    agent_telemetry:
      enabled: true
      dd_url: https://instrumentation-telemetry-intake.us5.datadoghq.com.
    `
	sndr := makeSenderImpl(t, nil, c)
	assert.NotNil(t, sndr)

	assert.Len(t, sndr.(*senderImpl).endpoints.Endpoints, 1)
	url := buildURL(sndr.(*senderImpl).endpoints.Endpoints[0])
	assert.Equal(t, "https://instrumentation-telemetry-intake.us5.datadoghq.com./api/v2/apmtelemetry", url)
}

// TestSenderConfigDDUrlWithAdditionalEndpoints dd_url overrides with additional endpoints
func TestSenderConfigDDUrlWithAdditionalEndpoints(t *testing.T) {
	c := `
    site: datadoghq.com
    api_key: foo
    agent_telemetry:
      enabled: true
      dd_url: instrumentation-telemetry-intake.us5.datadoghq.com.
      additional_endpoints:
        - api_key: bar
          host: instrumentation-telemetry-intake.us3.datadoghq.com.
    `
	sndr := makeSenderImpl(t, nil, c)
	assert.NotNil(t, sndr)

	assert.Len(t, sndr.(*senderImpl).endpoints.Endpoints, 2)
	url := buildURL(sndr.(*senderImpl).endpoints.Endpoints[0])
	assert.Equal(t, "https://instrumentation-telemetry-intake.us5.datadoghq.com./api/v2/apmtelemetry", url)
	url = buildURL(sndr.(*senderImpl).endpoints.Endpoints[1])
	assert.Equal(t, "https://instrumentation-telemetry-intake.us3.datadoghq.com./api/v2/apmtelemetry", url)
}

// TestSenderConfigDDUrlWithEmptyAdditionalPoint dd_url overrides with empty additional endpoints
func TestSenderConfigDDUrlWithEmptyAdditionalPoint(t *testing.T) {
	c := `
    site: datadoghq.com
    api_key: foo
    agent_telemetry:
      enabled: true
      dd_url: instrumentation-telemetry-intake.us5.datadoghq.com.
      additional_endpoints:
    `
	sndr := makeSenderImpl(t, nil, c)
	assert.NotNil(t, sndr)

	assert.Len(t, sndr.(*senderImpl).endpoints.Endpoints, 1)
	url := buildURL(sndr.(*senderImpl).endpoints.Endpoints[0])
	assert.Equal(t, "https://instrumentation-telemetry-intake.us5.datadoghq.com./api/v2/apmtelemetry", url)
}

// TestSenderConfigLogsNoSSL verifies that logs_no_ssl: true causes buildURL to
// produce an http:// URL. Previously buildURL hardcoded "https" and ignored
// Endpoint.UseSSL(), silently dropping all telemetry in no-SSL environments.
func TestSenderConfigLogsNoSSL(t *testing.T) {
	c := `
    api_key: foo
    agent_telemetry:
      enabled: true
      logs_dd_url: "localhost:19999"
      logs_no_ssl: true
    `
	sndr := makeSenderImpl(t, nil, c)
	assert.NotNil(t, sndr)

	assert.Len(t, sndr.(*senderImpl).endpoints.Endpoints, 1)
	url := buildURL(sndr.(*senderImpl).endpoints.Endpoints[0])
	assert.Equal(t, "http://localhost:19999/api/v2/apmtelemetry", url)
}

func TestGetAsJSONScrub(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: xxx
          metric:
            metrics:
              - name: foo.bar_auth
                preserve_tags:
                  - password
              - name: foo.bar_key
                preserve_tags:
                  - api_key
              - name: foo.bar_text
                preserve_tags:
                  - text
    `

	// setup and initiate atel
	tel := makeTelMock(t)
	counter1 := tel.NewCounter("foo", "bar_auth", []string{"password"}, "")
	counter2 := tel.NewCounter("foo", "bar_key", []string{"api_key"}, "")
	counter3 := tel.NewCounter("foo", "bar_text", []string{"text"}, "")

	// Default scrubber scrubs at least ...
	// api key, bearer key, app key, url, password, snmp, certificate
	counter1.AddWithTags(10, map[string]string{"password": "1234567890"})
	counter2.AddWithTags(11, map[string]string{"api_key": "1234567890"})
	counter3.AddWithTags(11, map[string]string{"text": "test"})

	s := makeSenderImpl(t, nil, c)
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	// Get payload
	payload, err := getPayload(a)
	require.NoError(t, err)

	// Check the scrubbing
	metrics := payload.Payload.(AgentMetricsPayload).Metrics

	metric, ok := metrics["foo.bar_auth"]
	require.True(t, ok)
	assert.Equal(t, "********", metric.(MetricPayload).Tags["password"])
	metric, ok = metrics["foo.bar_key"]
	require.True(t, ok)
	assert.Equal(t, "********90", metric.(MetricPayload).Tags["api_key"])
	metric, ok = metrics["foo.bar_text"]
	require.True(t, ok)
	assert.Equal(t, "test", metric.(MetricPayload).Tags["text"])
}

func TestAdjustPrometheusCounterValueMultipleTags(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: xxx
          metric:
            metrics:
              - name: foo.bar
                preserve_tags:
                  - tag1
                  - tag2
              - name: foo.cat
                preserve_tags:
                  - tag
              - name: zoo.bar
                preserve_tags:
                  - tag1
                  - tag2
              - name: zoo.cat
    `

	// setup and initiate atel
	tel := makeTelMock(t)
	s := makeSenderImpl(t, nil, c)
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	// setup metrics using few family names, metric names and tag- and tag-less counters
	// to test various scenarios
	counter1 := tel.NewCounter("foo", "bar", []string{"tag1", "tag2"}, "")
	counter2 := tel.NewCounter("foo", "cat", []string{"tag"}, "")
	counter3 := tel.NewCounter("zoo", "bar", []string{"tag1", "tag2"}, "")
	counter4 := tel.NewCounter("zoo", "cat", nil, "")

	// First addition (expected values should be the same as the added values)
	counter1.AddWithTags(1, map[string]string{"tag1": "tag1val", "tag2": "tag2val"})
	counter2.AddWithTags(2, map[string]string{"tag": "tagval"})
	counter3.AddWithTags(3, map[string]string{"tag1": "tag1val", "tag2": "tag2val"})
	counter4.Add(4)
	payload1, err1 := getPayload(a)
	require.NoError(t, err1)
	metrics1 := payload1.Payload.(AgentMetricsPayload).Metrics
	expecVals1 := map[string]float64{
		"foo.bar": 1.0,
		"foo.cat": 2.0,
		"zoo.bar": 3.0,
		"zoo.cat": 4.0,
	}
	for ek, ev := range expecVals1 {
		v, ok := metrics1[ek]
		require.True(t, ok)
		assert.Equal(t, ev, v.(MetricPayload).Value)
	}

	// Second addition (expected values should be the same as the added values)
	counter1.AddWithTags(10, map[string]string{"tag1": "tag1val", "tag2": "tag2val"})
	counter2.AddWithTags(20, map[string]string{"tag": "tagval"})
	counter3.AddWithTags(30, map[string]string{"tag1": "tag1val", "tag2": "tag2val"})
	counter4.Add(40)
	payload2, err2 := getPayload(a)
	require.NoError(t, err2)
	metrics2 := payload2.Payload.(AgentMetricsPayload).Metrics
	expecVals2 := map[string]float64{
		"foo.bar": 10.0,
		"foo.cat": 20.0,
		"zoo.bar": 30.0,
		"zoo.cat": 40.0,
	}
	for ek, ev := range expecVals2 {
		v, ok := metrics2[ek]
		require.True(t, ok)
		assert.Equal(t, ev, v.(MetricPayload).Value)
	}

	// Third and fourth addition (expected values should be the sum of 3rd and 4th values)
	counter1.AddWithTags(100, map[string]string{"tag1": "tag1val", "tag2": "tag2val"})
	counter2.AddWithTags(200, map[string]string{"tag": "tagval"})
	counter3.AddWithTags(300, map[string]string{"tag1": "tag1val", "tag2": "tag2val"})
	counter4.Add(400)
	counter1.AddWithTags(1000, map[string]string{"tag1": "tag1val", "tag2": "tag2val"})
	counter2.AddWithTags(2000, map[string]string{"tag": "tagval"})
	counter3.AddWithTags(3000, map[string]string{"tag1": "tag1val", "tag2": "tag2val"})
	counter4.Add(4000)
	payload34, err34 := getPayload(a)
	require.NoError(t, err34)
	metrics34 := payload34.Payload.(AgentMetricsPayload).Metrics
	expecVals34 := map[string]float64{
		"foo.bar": 1100.0,
		"foo.cat": 2200.0,
		"zoo.bar": 3300.0,
		"zoo.cat": 4400.0,
	}
	for ek, ev := range expecVals34 {
		v, ok := metrics34[ek]
		require.True(t, ok)
		assert.Equal(t, ev, v.(MetricPayload).Value)
	}

	// No addition (expected values should be zero)
	payload5, err5 := getPayload(a)
	require.NoError(t, err5)
	metrics5 := payload5.Payload.(AgentMetricsPayload).Metrics
	expecVals5 := map[string]float64{
		"foo.bar": 0.0,
		"foo.cat": 0.0,
		"zoo.bar": 0.0,
		"zoo.cat": 0.0,
	}
	for ek, ev := range expecVals5 {
		v, ok := metrics5[ek]
		require.True(t, ok)
		assert.Equal(t, ev, v.(MetricPayload).Value)
	}
}

func TestAdjustPrometheusCounterValueMultipleTagValues(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: xxx
          metric:
            metrics:
              - name: foo.bar
                preserve_tags:
                  - tag
    `

	// setup and initiate atel
	tel := makeTelMock(t)
	s := makeSenderImpl(t, nil, c)
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	// setup metrics using few family names, metric names and tag- and tag-less counters
	// to test various scenarios
	counter := tel.NewCounter("foo", "bar", []string{"tag"}, "")

	// First addition (expected values should be the same as the added values)
	counter.AddWithTags(1, map[string]string{"tag": "val1"})
	counter.AddWithTags(2, map[string]string{"tag": "val2"})

	ms, ok := getPayloadFilteredMetricList(a, "foo.bar")
	require.True(t, ok)
	m1, ok1 := getPayloadMetricByTagValues(ms, map[string]interface{}{"tag": "val1"})
	require.True(t, ok1)
	assert.Equal(t, m1.Value, 1.0)
	m2, ok2 := getPayloadMetricByTagValues(ms, map[string]interface{}{"tag": "val2"})
	require.True(t, ok2)
	assert.Equal(t, m2.Value, 2.0)

	// Second addition (expected values should be the same as the added values)
	counter.AddWithTags(10, map[string]string{"tag": "val1"})
	counter.AddWithTags(20, map[string]string{"tag": "val2"})
	ms, ok = getPayloadFilteredMetricList(a, "foo.bar")
	require.True(t, ok)
	m1, ok1 = getPayloadMetricByTagValues(ms, map[string]interface{}{"tag": "val1"})
	require.True(t, ok1)
	assert.Equal(t, m1.Value, 10.0)
	m2, ok2 = getPayloadMetricByTagValues(ms, map[string]interface{}{"tag": "val2"})
	require.True(t, ok2)
	assert.Equal(t, m2.Value, 20.0)

	// Third and fourth addition (expected values should be the sum of 3rd and 4th values)
	counter.AddWithTags(100, map[string]string{"tag": "val1"})
	counter.AddWithTags(200, map[string]string{"tag": "val2"})
	ms, ok = getPayloadFilteredMetricList(a, "foo.bar")
	require.True(t, ok)
	m1, ok1 = getPayloadMetricByTagValues(ms, map[string]interface{}{"tag": "val1"})
	require.True(t, ok1)
	assert.Equal(t, m1.Value, 100.0)
	m2, ok2 = getPayloadMetricByTagValues(ms, map[string]interface{}{"tag": "val2"})
	require.True(t, ok2)
	assert.Equal(t, m2.Value, 200.0)

	// No addition (expected values should be zero)
	ms, ok = getPayloadFilteredMetricList(a, "foo.bar")
	require.True(t, ok)
	m1, ok1 = getPayloadMetricByTagValues(ms, map[string]interface{}{"tag": "val1"})
	require.True(t, ok1)
	assert.Equal(t, m1.Value, 0.0)
	m2, ok2 = getPayloadMetricByTagValues(ms, map[string]interface{}{"tag": "val2"})
	require.True(t, ok2)
	assert.Equal(t, m2.Value, 0.0)
}

func TestAdjustPrometheusCounterValueTagless(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: xxx
          metric:
            metrics:
              - name: foo.bar
              - name: foo.cat
              - name: zoo.bar
              - name: zoo.cat
    `

	// setup and initiate atel
	tel := makeTelMock(t)
	s := makeSenderImpl(t, nil, c)
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	// setup metrics using few family names, metric names and tag- and tag-less counters
	// to test various scenarios
	counter1 := tel.NewCounter("foo", "bar", nil, "")
	counter2 := tel.NewCounter("foo", "cat", nil, "")
	counter3 := tel.NewCounter("zoo", "bar", nil, "")
	counter4 := tel.NewCounter("zoo", "cat", nil, "")

	// First addition (expected values should be the same as the added values)
	counter1.Add(1)
	counter2.Add(2)
	counter3.Add(3)
	counter4.Add(4)
	payload1, err1 := getPayload(a)
	require.NoError(t, err1)
	metrics1 := payload1.Payload.(AgentMetricsPayload).Metrics
	expecVals1 := map[string]float64{
		"foo.bar": 1.0,
		"foo.cat": 2.0,
		"zoo.bar": 3.0,
		"zoo.cat": 4.0,
	}
	for ek, ev := range expecVals1 {
		v, ok := metrics1[ek]
		require.True(t, ok)
		assert.Equal(t, ev, v.(MetricPayload).Value)
	}

	// Second addition (expected values should be the same as the added values)
	counter1.Add(10)
	counter2.Add(20)
	counter3.Add(30)
	counter4.Add(40)
	payload2, err2 := getPayload(a)
	require.NoError(t, err2)
	metrics2 := payload2.Payload.(AgentMetricsPayload).Metrics
	expecVals2 := map[string]float64{
		"foo.bar": 10.0,
		"foo.cat": 20.0,
		"zoo.bar": 30.0,
		"zoo.cat": 40.0,
	}
	for ek, ev := range expecVals2 {
		v, ok := metrics2[ek]
		require.True(t, ok)
		assert.Equal(t, ev, v.(MetricPayload).Value)
	}

	// Third and fourth addition (expected values should be the sum of 3rd and 4th values)
	counter1.Add(100)
	counter2.Add(200)
	counter3.Add(300)
	counter4.Add(400)
	counter1.Add(1000)
	counter2.Add(2000)
	counter3.Add(3000)
	counter4.Add(4000)
	payload34, err34 := getPayload(a)
	require.NoError(t, err34)
	metrics34 := payload34.Payload.(AgentMetricsPayload).Metrics
	expecVals34 := map[string]float64{
		"foo.bar": 1100.0,
		"foo.cat": 2200.0,
		"zoo.bar": 3300.0,
		"zoo.cat": 4400.0,
	}
	for ek, ev := range expecVals34 {
		v, ok := metrics34[ek]
		require.True(t, ok)
		assert.Equal(t, ev, v.(MetricPayload).Value)
	}

	// No addition (expected values should be zero)
	payload5, err5 := getPayload(a)
	require.NoError(t, err5)
	metrics5 := payload5.Payload.(AgentMetricsPayload).Metrics
	expecVals5 := map[string]float64{
		"foo.bar": 0.0,
		"foo.cat": 0.0,
		"zoo.bar": 0.0,
		"zoo.cat": 0.0,
	}
	for ek, ev := range expecVals5 {
		v, ok := metrics5[ek]
		require.True(t, ok)
		assert.Equal(t, ev, v.(MetricPayload).Value)
	}
}

func TestHistogramFloatUpperBoundNormalization(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: xxx
          metric:
            metrics:
              - name: foo.bar
    `

	// setup and initiate atel
	tel := makeTelMock(t)
	s := makeSenderImpl(t, nil, c)
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	// setup and initiate atel
	hist := tel.NewHistogram("foo", "bar", nil, "", []float64{1, 2, 5, 100})
	// bucket 0 - 5
	hist.Observe(1)
	hist.Observe(1)
	hist.Observe(1)
	hist.Observe(1)
	hist.Observe(1)
	// bucket 1 - 0
	// ..
	// bucket 2 - 3
	hist.Observe(5)
	hist.Observe(5)
	hist.Observe(5)
	// bucket 4 - 6
	hist.Observe(6)
	hist.Observe(100)
	hist.Observe(100)
	hist.Observe(100)
	hist.Observe(100)
	hist.Observe(100)
	// +inf - 2
	hist.Observe(10000)
	hist.Observe(20000)

	// Test payload1
	metric1, ok := getPayloadMetric(a, "foo.bar")
	require.True(t, ok)
	require.Len(t, metric1.Buckets, 5)
	expecVals1 := map[string]uint64{
		"1":    5,
		"2":    0,
		"5":    3,
		"100":  6,
		"+Inf": 2,
	}
	for k, b := range metric1.Buckets {
		assert.Equal(t, expecVals1[k], b)
	}

	// Test payload2 (no new observations, everything is reset)
	metric2, ok := getPayloadMetric(a, "foo.bar")
	require.True(t, ok)
	require.Len(t, metric2.Buckets, 5)
	expecVals2 := map[string]uint64{
		"1":    0,
		"2":    0,
		"5":    0,
		"100":  0,
		"+Inf": 0,
	}
	for k, b := range metric2.Buckets {
		assert.Equal(t, expecVals2[k], b)
	}

	// Repeat the same observation with the same results)
	// bucket 0 - 5
	hist.Observe(1)
	hist.Observe(1)
	hist.Observe(1)
	hist.Observe(1)
	hist.Observe(1)
	// bucket 1 - 0
	// ..
	// bucket 2 - 3
	hist.Observe(5)
	hist.Observe(5)
	hist.Observe(5)
	// bucket 4 - 6
	hist.Observe(6)
	hist.Observe(100)
	hist.Observe(100)
	hist.Observe(100)
	hist.Observe(100)
	hist.Observe(100)
	// +inf - 3
	hist.Observe(10000)
	hist.Observe(20000)
	hist.Observe(30000)

	// Test payload3
	metric3, ok := getPayloadMetric(a, "foo.bar")
	require.True(t, ok)
	require.Len(t, metric3.Buckets, 5)
	expecVals3 := map[string]uint64{
		"1":    5,
		"2":    0,
		"5":    3,
		"100":  6,
		"+Inf": 3,
	}
	for k, b := range metric3.Buckets {
		assert.Equal(t, expecVals3[k], b)
	}

	// Test raw buckets, they should be still accumulated
	rawHist := hist.WithTags(nil)
	expecVals4 := []uint64{10, 10, 16, 28}
	for i, b := range rawHist.Get().Buckets {
		assert.Equal(t, expecVals4[i], b.Count)
	}
}

// The same as above but with tags (to make sure that indexing with tags works)
func TestHistogramFloatUpperBoundNormalizationWithTags(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: xxx
          metric:
            metrics:
              - name: foo.bar
                preserve_tags:
                  - tag1
                  - tag2
    `

	// setup and initiate atel
	tel := makeTelMock(t)
	s := makeSenderImpl(t, nil, c)
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	// setup and initiate atel
	hist := tel.NewHistogram("foo", "bar", []string{"tag1", "tag2"}, "", []float64{1, 2, 5, 100})
	// bucket 0 - 5
	hist.Observe(1, "val1", "val2")
	hist.Observe(1, "val1", "val2")
	hist.Observe(1, "val1", "val2")
	hist.Observe(1, "val1", "val2")
	hist.Observe(1, "val1", "val2")
	// bucket 1 - 0
	// ..
	// bucket 2 - 3
	hist.Observe(5, "val1", "val2")
	hist.Observe(5, "val1", "val2")
	hist.Observe(5, "val1", "val2")
	// bucket 4 - 6
	hist.Observe(6, "val1", "val2")
	hist.Observe(100, "val1", "val2")
	hist.Observe(100, "val1", "val2")
	hist.Observe(100, "val1", "val2")
	hist.Observe(100, "val1", "val2")
	hist.Observe(100, "val1", "val2")

	// Test payload1
	metric1, ok := getPayloadMetric(a, "foo.bar")
	require.True(t, ok)
	require.Len(t, metric1.Buckets, 5)
	expecVals1 := map[string]uint64{
		"1":    5,
		"2":    0,
		"5":    3,
		"100":  6,
		"+inf": 0,
	}
	for k, b := range metric1.Buckets {
		assert.Equal(t, expecVals1[k], b)
	}

	// Test payload2 (no new observations, everything is reset)
	metric2, ok := getPayloadMetric(a, "foo.bar")
	require.True(t, ok)
	require.Len(t, metric2.Buckets, 5)
	expecVals2 := map[string]uint64{
		"1":    0,
		"2":    0,
		"5":    0,
		"100":  0,
		"+inf": 0,
	}
	for k, b := range metric2.Buckets {
		assert.Equal(t, expecVals2[k], b)
	}

	// Repeat the same observation with the same results)
	// bucket 0 - 5
	hist.Observe(1, "val1", "val2")
	hist.Observe(1, "val1", "val2")
	hist.Observe(1, "val1", "val2")
	hist.Observe(1, "val1", "val2")
	hist.Observe(1, "val1", "val2")
	// bucket 1 - 0
	// ..
	// bucket 2 - 3
	hist.Observe(5, "val1", "val2")
	hist.Observe(5, "val1", "val2")
	hist.Observe(5, "val1", "val2")
	// bucket 4 - 6
	hist.Observe(6, "val1", "val2")
	hist.Observe(100, "val1", "val2")
	hist.Observe(100, "val1", "val2")
	hist.Observe(100, "val1", "val2")
	hist.Observe(100, "val1", "val2")
	hist.Observe(100, "val1", "val2")
	// Test payload3
	metric3, ok := getPayloadMetric(a, "foo.bar")
	require.True(t, ok)
	require.Len(t, metric3.Buckets, 5)
	expecVals3 := map[string]uint64{
		"1":    5,
		"2":    0,
		"5":    3,
		"100":  6,
		"+inf": 0,
	}
	for k, b := range metric3.Buckets {
		assert.Equal(t, expecVals3[k], b)
	}

	// Test raw buckets, they should be still accumulated
	tags := map[string]string{"tag1": "val1", "tag2": "val2"}
	rawHist := hist.WithTags(tags)
	expecVals4 := []uint64{10, 10, 16, 28}
	for i, b := range rawHist.Get().Buckets {
		assert.Equal(t, expecVals4[i], b.Count)
	}
}

func TestHistogramFloatUpperBoundNormalizationWithMultivalueTags(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: xxx
          metric:
            metrics:
              - name: foo.bar
                preserve_tags:
                  - tag
    `

	// setup and initiate atel
	tel := makeTelMock(t)
	s := makeSenderImpl(t, nil, c)
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	// setup and initiate atel
	hist := tel.NewHistogram("foo", "bar", []string{"tag"}, "", []float64{1, 2, 5, 100})

	// bucket 0 - 5
	hist.Observe(1, "val1")
	hist.Observe(1, "val1")
	hist.Observe(1, "val1")
	hist.Observe(1, "val1")
	hist.Observe(1, "val1")
	// bucket 1 - 0
	// ..
	// bucket 2 - 3
	hist.Observe(5, "val1")
	hist.Observe(5, "val1")
	hist.Observe(5, "val1")
	// bucket 4 - 6
	hist.Observe(6, "val1")
	hist.Observe(100, "val1")
	hist.Observe(100, "val1")
	hist.Observe(100, "val1")
	hist.Observe(100, "val1")
	hist.Observe(100, "val1")
	// bucket +inf - 2
	hist.Observe(1000, "val1")
	hist.Observe(2000, "val1")

	// bucket 0 - 10
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	// bucket 1 - 5
	hist.Observe(2, "val2")
	hist.Observe(2, "val2")
	hist.Observe(2, "val2")
	hist.Observe(2, "val2")
	hist.Observe(2, "val2")
	// bucket 2 - 6
	hist.Observe(5, "val2")
	hist.Observe(5, "val2")
	hist.Observe(5, "val2")
	hist.Observe(5, "val2")
	hist.Observe(5, "val2")
	hist.Observe(5, "val2")
	// bucket 4 - 12
	hist.Observe(6, "val2")
	hist.Observe(6, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	// bucket +inf - 4
	hist.Observe(1000, "val2")
	hist.Observe(1000, "val2")
	hist.Observe(2000, "val2")
	hist.Observe(2000, "val2")

	// Test payload1
	metrics1, ok := getPayloadFilteredMetricList(a, "foo.bar")
	require.True(t, ok)
	require.Len(t, metrics1, 2)
	require.Len(t, metrics1[0].Buckets, 5)
	expecVals1 := map[string]struct {
		n1 uint64
		n2 uint64
	}{
		"1":    {5, 10},
		"2":    {0, 5},
		"5":    {3, 6},
		"100":  {6, 12},
		"+Inf": {2, 4},
	}
	metrics11, ok := getPayloadMetricByTagValues(metrics1, map[string]interface{}{"tag": "val1"})
	require.True(t, ok)
	for k, b := range metrics11.Buckets {
		assert.Equal(t, expecVals1[k].n1, b)
	}
	metrics12, ok := getPayloadMetricByTagValues(metrics1, map[string]interface{}{"tag": "val2"})
	require.True(t, ok)
	for k, b := range metrics12.Buckets {
		assert.Equal(t, expecVals1[k].n2, b)
	}

	// Test payload2 (no new observations, everything is reset)
	metrics2, ok := getPayloadFilteredMetricList(a, "foo.bar")
	require.True(t, ok)
	require.Len(t, metrics2, 2)
	require.Len(t, metrics2[0].Buckets, 5)
	require.Len(t, metrics2[1].Buckets, 5)
	expecVals2 := map[string]struct {
		n1 uint64
		n2 uint64
	}{
		"1":    {0, 0},
		"2":    {0, 0},
		"5":    {0, 0},
		"100":  {0, 0},
		"+Inf": {0, 0},
	}
	metrics21, ok := getPayloadMetricByTagValues(metrics2, map[string]interface{}{"tag": "val1"})
	require.True(t, ok)
	for k, b := range metrics21.Buckets {
		assert.Equal(t, expecVals2[k].n1, b)
	}
	metrics22, ok := getPayloadMetricByTagValues(metrics2, map[string]interface{}{"tag": "val2"})
	require.True(t, ok)
	for k, b := range metrics22.Buckets {
		assert.Equal(t, expecVals2[k].n2, b)
	}

	// Repeat the same observation with the same results)
	// bucket 0 - 5
	hist.Observe(1, "val1")
	hist.Observe(1, "val1")
	hist.Observe(1, "val1")
	hist.Observe(1, "val1")
	hist.Observe(1, "val1")
	// bucket 1 - 0
	// ..
	// bucket 2 - 3
	hist.Observe(5, "val1")
	hist.Observe(5, "val1")
	hist.Observe(5, "val1")
	// bucket 4 - 6
	hist.Observe(6, "val1")
	hist.Observe(100, "val1")
	hist.Observe(100, "val1")
	hist.Observe(100, "val1")
	hist.Observe(100, "val1")
	hist.Observe(100, "val1")
	// bucket +inf - 2
	hist.Observe(1000, "val1")
	hist.Observe(2000, "val1")

	// bucket 0 - 10
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	hist.Observe(1, "val2")
	// bucket 1 - 5
	hist.Observe(2, "val2")
	hist.Observe(2, "val2")
	hist.Observe(2, "val2")
	hist.Observe(2, "val2")
	hist.Observe(2, "val2")
	// bucket 2 - 6
	hist.Observe(5, "val2")
	hist.Observe(5, "val2")
	hist.Observe(5, "val2")
	hist.Observe(5, "val2")
	hist.Observe(5, "val2")
	hist.Observe(5, "val2")
	// bucket 4 - 12
	hist.Observe(6, "val2")
	hist.Observe(6, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	hist.Observe(100, "val2")
	// bucket +inf - 4
	hist.Observe(1000, "val2")
	hist.Observe(1000, "val2")
	hist.Observe(2000, "val2")
	hist.Observe(2000, "val2")

	// Test payload3
	metrics3, ok := getPayloadFilteredMetricList(a, "foo.bar")
	require.True(t, ok)
	require.Len(t, metrics3, 2)
	require.Len(t, metrics3[0].Buckets, 5)
	require.Len(t, metrics3[1].Buckets, 5)
	expecVals3 := map[string]struct {
		n1 uint64
		n2 uint64
	}{
		"1":    {5, 10},
		"2":    {0, 5},
		"5":    {3, 6},
		"100":  {6, 12},
		"+Inf": {2, 4},
	}
	metrics31, ok := getPayloadMetricByTagValues(metrics3, map[string]interface{}{"tag": "val1"})
	require.True(t, ok)
	for k, b := range metrics31.Buckets {
		assert.Equal(t, expecVals3[k].n1, b)
	}
	metrics32, ok := getPayloadMetricByTagValues(metrics3, map[string]interface{}{"tag": "val2"})
	require.True(t, ok)
	for k, b := range metrics32.Buckets {
		assert.Equal(t, expecVals3[k].n2, b)
	}

	// Test raw buckets, they should be still accumulated
	tags1 := map[string]string{"tag": "val1"}
	rawHist1 := hist.WithTags(tags1)
	expecVals41 := []uint64{10, 10, 16, 28}
	for i, b := range rawHist1.Get().Buckets {
		assert.Equal(t, expecVals41[i], b.Count)
	}
	tags2 := map[string]string{"tag": "val2"}
	rawHist2 := hist.WithTags(tags2)
	expecVals42 := []uint64{20, 30, 42, 66}
	for i, b := range rawHist2.Get().Buckets {
		assert.Equal(t, expecVals42[i], b.Count)
	}
}

func TestHistogramPercentile(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: xxx
          metric:
            metrics:
              - name: foo.bar
    `

	// setup and initiate atel
	tel := makeTelMock(t)
	s := makeSenderImpl(t, nil, c)
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	// setup and initiate atel
	hist := tel.NewHistogram("foo", "bar", nil, "", []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10})
	for i := 1; i <= 10; i++ {
		hist.Observe(1)
		hist.Observe(2)
		hist.Observe(3)
		hist.Observe(4)
		hist.Observe(5)
		hist.Observe(6)
		hist.Observe(7)
		hist.Observe(8)
		hist.Observe(9)
	}
	hist.Observe(10)
	hist.Observe(10)

	metric, ok := getPayloadMetric(a, "foo.bar")
	require.True(t, ok)
	require.NotNil(t, metric.P75)
	require.NotNil(t, metric.P95)
	require.NotNil(t, metric.P99)

	// 75% of 92 observations is 69.0 (upper bound of the 6th bucket - 7)
	// 95% of 92 observations is 87.0 (upper bound of the 8th bucket - 9)
	// 95% of 92 observations is 92.0 (upper bound of the 10th bucket - 10)
	assert.Equal(t, 7.0, *metric.P75)
	assert.Equal(t, 9.0, *metric.P95)
	assert.Equal(t, 10.0, *metric.P99)

	// Test percentile in +Inf upper bound (p75 in 10th bucket) and p95 and p99 in +Inf bucket)
	for i := 1; i <= 10; i++ {
		hist.Observe(10)
	}
	for i := 1; i <= 4; i++ {
		hist.Observe(11)
	}

	metric, ok = getPayloadMetric(a, "foo.bar")
	require.True(t, ok)
	require.NotNil(t, metric.P75)
	require.NotNil(t, metric.P95)
	require.NotNil(t, metric.P99)

	// For percentile point of view +Inf bucket upper boundary is 2x of last explicit upper boundary
	// maybe in the future it will be configurable
	assert.Equal(t, 10.0, *metric.P75)
	assert.Equal(t, 20.0, *metric.P95)
	assert.Equal(t, 20.0, *metric.P99)
}

func TestUsingPayloadCompressionInAgentTelemetrySender(t *testing.T) {
	// Run with compression (by default default)
	var cfg1 = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: xxx
          metric:
            metrics:
              - name: foo.bar
    `

	tel := makeTelMock(t)
	hist := tel.NewHistogram("foo", "bar", nil, "", []float64{1, 2, 5, 100})
	hist.Observe(1)
	hist.Observe(5)
	hist.Observe(6)
	hist.Observe(100)

	// setup and initiate atel
	cl1 := newClientMock()
	s1 := makeSenderImpl(t, cl1, cfg1)
	r1 := newRunnerMock()
	a1 := getTestAtel(t, tel, cfg1, s1, cl1, r1)
	require.True(t, a1.enabled)

	// run the runner to trigger the telemetry report
	a1.start()
	r1.(*runnerMock).run()
	assert.True(t, len(cl1.(*clientMock).body) > 0)

	// Run without compression
	var cfg2 = `
    agent_telemetry:
      use_compression: false
      enabled: true
      profiles:
        - name: xxx
          metric:
            metrics:
              - name: foo.bar
                preserve_tags:
    `

	// setup and initiate atel
	cl2 := newClientMock()
	s2 := makeSenderImpl(t, cl2, cfg2)
	r2 := newRunnerMock()
	a2 := getTestAtel(t, tel, cfg2, s2, cl2, r2)
	require.True(t, a2.enabled)

	// run the runner to trigger the telemetry report
	a2.start()
	r2.(*runnerMock).run()
	assert.True(t, len(cl2.(*clientMock).body) > 0)
	decompressBody, err := zstd.Decompress(nil, cl1.(*clientMock).body)
	require.NoError(t, err)
	require.NotZero(t, len(decompressBody))

	// we cannot compare body (time stamp different and internal
	// bucket serialization, but success above and significant size differences
	// should be suffient
	compressBodyLen := len(cl1.(*clientMock).body)
	nonCompressBodyLen := len(cl2.(*clientMock).body)
	assert.True(t, float64(nonCompressBodyLen)/float64(compressBodyLen) > 1.5)
}

func TestAggregatesCoreAndRemoteAgentSeriesOfSameMetric(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: points
          metric:
            metrics:
              - name: points.sent
                aggregate_tags:
                  - domain
    `

	// setup and initiate atel
	tel := makeTelMock(t)
	s := makeSenderImpl(t, nil, c)
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	corePointSent := tel.NewGauge("points", "sent", []string{"domain"}, "Number of points successfully sent to the intake")
	corePointSent.Set(5, "https://api.datadoghq.com")

	// Remote agent telemetry reaches the registry through an unchecked collector, which is how it can
	// carry a wider label set than the Core Agent's own series of the same metric family.
	tel.RegisterCollector(&constMetricCollector{
		desc: prometheus.NewDesc("points__sent", "Number of points successfully sent to the intake",
			[]string{"domain", "emitter"}, nil),
		value:       400,
		labelValues: []string{"https://api.datadoghq.com", "agent-data-plane"},
	})

	metrics, ok := getPayloadFilteredMetricList(a, "points.sent")
	require.True(t, ok)
	require.Len(t, metrics, 2)

	coreMetric, ok := getPayloadMetricByTagValues(metrics, map[string]interface{}{"domain": "https://api.datadoghq.com"})
	require.True(t, ok)
	assert.Equal(t, 5.0, coreMetric.Value)

	adpMetric, ok := getPayloadMetricByTagValues(metrics, map[string]interface{}{
		"domain":  "https://api.datadoghq.com",
		"emitter": "agent-data-plane",
	})
	require.True(t, ok)
	assert.Equal(t, 400.0, adpMetric.Value)
}

func TestExportsEveryMetricFamilyListedByAProfile(t *testing.T) {
	var c = `
    agent_telemetry:
      enabled: true
      profiles:
        - name: xxx
          metric:
            metrics:
              - name: foo.bar
              - name: bar.foo
    `

	// setup and initiate atel
	tel := makeTelMock(t)
	s := makeSenderImpl(t, nil, c)
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	gaugeFooBar := tel.NewGauge("foo", "bar", nil, "foo bar help")
	gaugeBarFoo := tel.NewGauge("bar", "foo", nil, "bar foo help")
	gaugeFooBar.Set(10)
	gaugeBarFoo.Set(20)

	// Test payload
	metrics := getPayloadMetricMap(a)
	require.Len(t, metrics, 2)
	m1, ok1 := metrics["foo.bar"]
	require.True(t, ok1)
	assert.Equal(t, 10.0, m1.Value)
	m2, ok2 := metrics["bar.foo"]
	require.True(t, ok2)
	assert.Equal(t, 20.0, m2.Value)
}

func TestDefaultProfilesExportRARClientByteCounters(t *testing.T) {
	config := getCommonYAMLConfig(true, "")
	tel := makeTelMock(t)
	counter := tel.NewCounter("dogstatsd_client", "bytes_sent", []string{"client", "client_transport", "emitter"}, "")
	counter.Add(100, "go", "uds", "agent-data-plane")

	sender := &senderMock{}
	runner := newRunnerMock()
	a := getTestAtel(t, tel, config, sender, nil, runner)
	require.True(t, a.enabled)

	a.start()
	runner.(*runnerMock).run()

	require.Len(t, sender.sentMetrics, 1)
	require.Equal(t, "dogstatsd_client.bytes_sent", sender.sentMetrics[0].name)
	require.Len(t, sender.sentMetrics[0].metrics, 1)
	metric := sender.sentMetrics[0].metrics[0]
	assert.Equal(t, 100.0, metric.GetCounter().GetValue())
	assert.Equal(t, map[string]string{"client": "go", "client_transport": "uds", "emitter": "agent-data-plane"}, metricLabels(metric))
}

func TestDefaultProfilesExportRARTransactionSuccessCounters(t *testing.T) {
	config := getCommonYAMLConfig(true, "")
	tel := makeTelMock(t)
	success := tel.NewCounter("transactions", "success", []string{"domain", "endpoint", "proto_version", "emitter"}, "")
	success.Add(42, "remote-config", "/v1/transactions", "v1", "agent-data-plane")
	successBytes := tel.NewCounter("transactions", "success_bytes", []string{"domain", "endpoint", "emitter"}, "")
	successBytes.Add(1024, "remote-config", "/v1/transactions", "agent-data-plane")

	sender := &senderMock{}
	runner := newRunnerMock()
	a := getTestAtel(t, tel, config, sender, nil, runner)
	require.True(t, a.enabled)

	a.start()
	runner.(*runnerMock).run()

	expectedMetrics := map[string]struct {
		value  float64
		labels map[string]string
	}{
		"transactions.success": {
			value: 42,
			labels: map[string]string{
				"domain":        "remote-config",
				"endpoint":      "/v1/transactions",
				"proto_version": "v1",
				"emitter":       "agent-data-plane",
			},
		},
		"transactions.success_bytes": {
			value: 1024,
			labels: map[string]string{
				"domain":   "remote-config",
				"endpoint": "/v1/transactions",
				"emitter":  "agent-data-plane",
			},
		},
	}

	require.Len(t, sender.sentMetrics, len(expectedMetrics))
	for _, payload := range sender.sentMetrics {
		expected, ok := expectedMetrics[payload.name]
		require.True(t, ok, payload.name)
		require.Len(t, payload.metrics, 1, payload.name)
		metric := payload.metrics[0]
		require.NotNil(t, metric.GetCounter(), payload.name)
		assert.Equal(t, expected.value, metric.GetCounter().GetValue(), payload.name)
		assert.Equal(t, expected.labels, metricLabels(metric), payload.name)
		delete(expectedMetrics, payload.name)
	}
	require.Empty(t, expectedMetrics)
}

// GPU telemetry is registered with nested subsystems (e.g. "gpu__collectors"), whose
// Prometheus names contain two "__" separators.
func TestDefaultProfilesExportGPUMetrics(t *testing.T) {
	config := getCommonYAMLConfig(true, "")
	tel := makeTelMock(t)

	// Tags registered by the GPU check collector telemetry (pkg/collector/corechecks/gpu/nvidia)
	collectorTags := []string{"collector", "gpu_device", "gpu_virtualization_mode", "gpu_architecture", "gpu_slicing_mode", "gpu_nvlink_capable", "gpu_nvlink_version", "gpu_driver_version"}
	withDevice := func(values ...string) []string {
		return append(values, "h100", "none", "hopper", "none", "true", "4", "550.54.15")
	}
	expectedCollectorLabels := func(collector string) map[string]string {
		return map[string]string{
			"collector":               collector,
			"gpu_device":              "h100",
			"gpu_virtualization_mode": "none",
			"gpu_architecture":        "hopper",
			"gpu_slicing_mode":        "none",
			"gpu_driver_version":      "550.54.15",
		}
	}

	deviceTotal := tel.NewGauge("gpu", "device_total", append([]string{"gpu_sharing_mode"}, collectorTags[1:]...), "")
	deviceTotal.Set(2, append([]string{"time-slicing"}, withDevice()...)...)
	created := tel.NewCounter("gpu__collectors", "created", append([]string{"status"}, collectorTags...), "")
	created.Add(2, withDevice("error", "device_events")...)
	created.Add(3, withDevice("success", "stateless")...)
	created.Add(5, withDevice("unsupported", "gpm")...)
	created.Add(7, withDevice("disabled", "ebpf")...)
	collectionRuns := tel.NewCounter("gpu__collectors", "collection_runs", collectorTags, "")
	collectionRuns.Add(10, withDevice("stateless")...)
	collectionErrors := tel.NewCounter("gpu__collectors", "collection_errors", collectorTags, "")
	collectionErrors.Add(1, withDevice("stateless")...)
	parseFailures := tel.NewCounter("gpu__driver_events", "parse_failures", []string{"reason"}, "")
	parseFailures.Add(4, "missing_pci_bus_id")
	mappingFailurePct := tel.NewGauge("gpu", "container_gpu_mapping_failure_pct", nil, "")
	mappingFailurePct.Set(0)

	sender := &senderMock{}
	runner := newRunnerMock()
	a := getTestAtel(t, tel, config, sender, nil, runner)
	require.True(t, a.enabled)

	a.start()
	runner.(*runnerMock).run()

	sent := make(map[string][]*dto.Metric)
	for _, payload := range sender.sentMetrics {
		sent[payload.name] = append(sent[payload.name], payload.metrics...)
	}

	labelsWithoutEmitter := func(metric *dto.Metric) map[string]string {
		labels := metricLabels(metric)
		delete(labels, emitterTagName)
		return labels
	}

	deviceMetrics := sent["gpu.device_total"]
	require.Len(t, deviceMetrics, 1)
	deviceLabels := expectedCollectorLabels("")
	delete(deviceLabels, "collector")
	deviceLabels["gpu_nvlink_capable"] = "true"
	deviceLabels["gpu_nvlink_version"] = "4"
	deviceLabels["gpu_sharing_mode"] = "time-slicing"
	assert.Equal(t, deviceLabels, labelsWithoutEmitter(deviceMetrics[0]))
	assert.Equal(t, 2.0, deviceMetrics[0].GetGauge().GetValue())

	createdMetrics := sent["gpu.collectors__created"]
	require.Len(t, createdMetrics, 2, "unsupported and disabled statuses must be excluded")
	expectedCreatedError := expectedCollectorLabels("device_events")
	expectedCreatedError["status"] = "error"
	expectedCreatedSuccess := expectedCollectorLabels("stateless")
	expectedCreatedSuccess["status"] = "success"
	createdByStatus := make(map[string]float64)
	createdLabelsByStatus := make(map[string]map[string]string)
	for _, metric := range createdMetrics {
		labels := labelsWithoutEmitter(metric)
		createdByStatus[labels["status"]] = metric.GetCounter().GetValue()
		createdLabelsByStatus[labels["status"]] = labels
	}
	assert.Equal(t, map[string]float64{"error": 2, "success": 3}, createdByStatus)
	assert.Equal(t, map[string]map[string]string{"error": expectedCreatedError, "success": expectedCreatedSuccess}, createdLabelsByStatus)

	for name, expectedValue := range map[string]float64{"gpu.collectors__collection_runs": 10, "gpu.collectors__collection_errors": 1} {
		metrics := sent[name]
		require.Len(t, metrics, 1, name)
		assert.Equal(t, expectedValue, metrics[0].GetCounter().GetValue(), name)
		assert.Equal(t, expectedCollectorLabels("stateless"), labelsWithoutEmitter(metrics[0]), name)
	}

	parseFailureMetrics := sent["gpu.driver_events__parse_failures"]
	require.Len(t, parseFailureMetrics, 1)
	assert.Equal(t, 4.0, parseFailureMetrics[0].GetCounter().GetValue())
	assert.Equal(t, map[string]string{"reason": "missing_pci_bus_id"}, labelsWithoutEmitter(parseFailureMetrics[0]))

	mappingMetrics := sent["gpu.container_gpu_mapping_failure_pct"]
	require.Len(t, mappingMetrics, 1, "zero values must be reported")
	assert.Equal(t, 0.0, mappingMetrics[0].GetGauge().GetValue())
}

func TestDefaultProfilesDoNotListMandatoryEmitter(t *testing.T) {
	cfg, err := parseConfig(configmock.NewFromYAML(t, defaultProfiles))
	require.NoError(t, err)

	metricsByName := make(map[string]*MetricConfig)
	for _, profile := range cfg.Profiles {
		if profile.Metric == nil {
			continue
		}
		for i := range profile.Metric.Metrics {
			metric := &profile.Metric.Metrics[i]
			require.NotContains(t, metric.PreserveTags, emitterTagName, metric.Name)
			metricsByName[metric.Name] = metric
		}
	}

	for _, testCase := range []struct {
		name           string
		preserveTags   []string
		aggregateTotal bool
	}{
		{name: "gpu.device_total", preserveTags: []string{"gpu_device", "gpu_virtualization_mode", "gpu_architecture", "gpu_slicing_mode", "gpu_nvlink_capable", "gpu_nvlink_version", "gpu_driver_version", "gpu_sharing_mode"}},
		{name: "dogstatsd.udp_packets_bytes"},
		{name: "dogstatsd.uds_packets_bytes"},
		{name: "dogstatsd_client.bytes_sent", preserveTags: []string{"client", "client_transport"}},
		{name: "dogstatsd_client.bytes_dropped", preserveTags: []string{"client", "client_transport"}},
		{name: "dogstatsd_client.bytes_dropped_queue", preserveTags: []string{"client", "client_transport"}},
		{name: "dogstatsd_client.bytes_dropped_writer", preserveTags: []string{"client", "client_transport"}},
		{name: "logs.bytes_sent", aggregateTotal: true},
		{name: "logs.encoded_bytes_sent", preserveTags: []string{"compression_kind"}, aggregateTotal: true},
		{name: "points.sent", preserveTags: []string{"domain"}},
		{name: "points.dropped", preserveTags: []string{"domain"}},
		{name: "transactions.input_count", preserveTags: []string{"domain", "endpoint"}},
		{name: "transactions.input_bytes", preserveTags: []string{"domain", "endpoint"}},
		{name: "transactions.success", preserveTags: []string{"domain", "endpoint", "proto_version"}, aggregateTotal: false},
		{name: "transactions.success_bytes", preserveTags: []string{"domain", "endpoint"}, aggregateTotal: false},
		{name: "transactions.http_errors", preserveTags: []string{"code", "endpoint"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			metric := metricsByName[testCase.name]
			require.NotNil(t, metric)
			require.Equal(t, testCase.preserveTags, metric.PreserveTags)
			require.Equal(t, testCase.aggregateTotal, metric.AggregateTotal)
		})
	}
}

func TestHealthPlatformMetricsInChecksProfile(t *testing.T) {
	cfg, err := parseConfig(configmock.NewFromYAML(t, defaultProfiles))
	require.NoError(t, err)

	var profile *Profile
	for _, candidate := range cfg.Profiles {
		if candidate.Name == "checks" {
			profile = candidate
			break
		}
	}
	require.NotNil(t, profile)
	require.NotNil(t, profile.Metric)
	metrics := make(map[string][]string, len(profile.Metric.Metrics))
	for _, metric := range profile.Metric.Metrics {
		metrics[metric.Name] = metric.PreserveTags
	}
	for name, tags := range map[string][]string{
		"health_platform.active_issues": {"issue_type", "severity"},
	} {
		require.Contains(t, metrics, name)
		assert.ElementsMatch(t, tags, metrics[name], name)
	}
	require.NotNil(t, profile.Schedule)
	assert.EqualValues(t, 900, profile.Schedule.Period)
}

func TestDefaultProfilesExportHealthPlatformMetrics(t *testing.T) {
	tel := makeTelMock(t)
	tel.NewGauge("health_platform", "active_issues", []string{"issue_type", "severity"}, "").Set(2, "test_issue", "ISSUE_SEVERITY_HIGH")
	// Register the removed counters with nonzero values: the profile must still
	// export only active_issues, so this fails if they are re-added to the profile.
	tel.NewCounter("health_platform", "reports_sent", []string{"status", "error_type"}, "").Inc("error", "http_4xx")
	tel.NewCounter("health_platform", "issues_resolved", []string{"issue_type"}, "").Inc("test_issue")
	tel.NewCounter("health_platform", "issues_detected", []string{"issue_type", "severity"}, "").Inc("test_issue", "critical")

	sender := &senderMock{}
	runner := newRunnerMock()
	a := getTestAtel(t, tel, getCommonYAMLConfig(true, ""), sender, nil, runner)
	require.True(t, a.enabled)
	a.start()
	runner.(*runnerMock).run()

	require.Len(t, sender.sentMetrics, 1)
	for _, payload := range sender.sentMetrics {
		require.Len(t, payload.metrics, 1, payload.name)
		metric := payload.metrics[0]
		labels := map[string]string{"issue_type": "test_issue", "emitter": "agent"}
		switch payload.name {
		case "health_platform.active_issues":
			assert.Equal(t, 2.0, metric.GetGauge().GetValue())
			labels = map[string]string{"issue_type": "test_issue", "severity": "ISSUE_SEVERITY_HIGH", "emitter": "agent"}
		default:
			t.Fatalf("unexpected metric: %s", payload.name)
		}
		assert.Equal(t, labels, metricLabels(metric), payload.name)
	}
}

func TestDefaultProfilesExportAppsecInjectorEnabledGauge(t *testing.T) {
	tel := makeTelMock(t)
	tel.NewGauge("appsec_injector", "enabled", []string{"proxy_type", "mode"}, "").Set(1, "envoy-gateway", "sidecar")

	sender := &senderMock{}
	runner := newRunnerMock()
	a := getTestAtel(t, tel, getCommonYAMLConfig(true, ""), sender, nil, runner)
	require.True(t, a.enabled)
	a.start()
	runner.(*runnerMock).run()

	require.Len(t, sender.sentMetrics, 1)
	require.Equal(t, "appsec_injector.enabled", sender.sentMetrics[0].name)
	require.Len(t, sender.sentMetrics[0].metrics, 1)
	metric := sender.sentMetrics[0].metrics[0]
	assert.Equal(t, 1.0, metric.GetGauge().GetValue())
	assert.Equal(t, map[string]string{"proxy_type": "envoy-gateway", "mode": "sidecar", "emitter": "agent"}, metricLabels(metric))
}

func TestDefaultProfilesExportAppsecInjectorWatchedChangesReasons(t *testing.T) {
	tel := makeTelMock(t)
	counter := tel.NewCounter("appsec_injector", "watched_changes", []string{"proxy_type", "operation", "success", "reason"}, "")
	counter.Inc("envoy-gateway", "added", "false", "Forbidden")
	counter.Add(2, "envoy-gateway", "added", "false", "Invalid")

	sender := &senderMock{}
	runner := newRunnerMock()
	a := getTestAtel(t, tel, getCommonYAMLConfig(true, ""), sender, nil, runner)
	require.True(t, a.enabled)
	a.start()
	runner.(*runnerMock).run()

	require.Len(t, sender.sentMetrics, 1)
	require.Equal(t, "appsec_injector.watched_changes", sender.sentMetrics[0].name)
	byReason := map[string]float64{}
	for _, metric := range sender.sentMetrics[0].metrics {
		labels := metricLabels(metric)
		assert.Equal(t, map[string]string{"proxy_type": "envoy-gateway", "operation": "added", "success": "false", "reason": labels["reason"], "emitter": "agent"}, labels)
		byReason[labels["reason"]] = metric.GetCounter().GetValue()
	}
	assert.Equal(t, map[string]float64{"Forbidden": 1, "Invalid": 2}, byReason)
}

func TestInstrumentationControllerMetricsInClusterAgentProfile(t *testing.T) {
	cfg, err := parseConfig(configmock.NewFromYAML(t, defaultProfiles))
	require.NoError(t, err)

	var profile *Profile
	for _, candidate := range cfg.Profiles {
		assert.NotEqual(t, "datadog-instrumentation", candidate.Name)
		if candidate.Name == "cluster-agent" {
			profile = candidate
		}
	}
	require.NotNil(t, profile)
	require.NotNil(t, profile.Metric)
	require.NotNil(t, profile.Metric.Exclude.ZeroMetric)
	assert.True(t, *profile.Metric.Exclude.ZeroMetric)

	metrics := make(map[string][]string, len(profile.Metric.Metrics))
	for _, metric := range profile.Metric.Metrics {
		metrics[metric.Name] = metric.PreserveTags
	}

	assert.Contains(t, metrics, "instrumentation_controller.resources")
	assert.ElementsMatch(t, []string{"section"}, metrics["instrumentation_controller.section_resources"])
	assert.NotContains(t, metrics, "instrumentation_controller.reconciliations")
}

func TestAgentPerformanceProfilePreservesContainerTags(t *testing.T) {
	cfg := configmock.NewFromYAML(t, defaultProfiles)
	atCfg, err := parseConfig(cfg)
	require.NoError(t, err)

	for _, profile := range atCfg.Profiles {
		if profile.Name != "agent-performance" {
			continue
		}
		require.NotNil(t, profile.Metric)
		terminatedMetricFound := false
		for _, metric := range profile.Metric.Metrics {
			assert.Contains(t, metric.PreserveTags, "container_name", metric.Name)
			if metric.Name == "agent_performance.container_terminated" {
				terminatedMetricFound = true
				assert.Contains(t, metric.PreserveTags, "exit_code")
			}
		}
		require.True(t, terminatedMetricFound)
		return
	}
	t.Fatal("agent-performance profile is missing")
}

// TestDataPlanePreflightModeProfile guards the Agent Data Plane preflight mode metrics.
//
// The pre-flight in comp/dataplane/preflightmode reports its outcome purely through these
// three metrics, and a metric missing from this allowlist is dropped rather than shipped.
// The label allowlists matter just as much: an unlisted label is stripped and its
// timeseries summed into the others, which would collapse every distinct finding into one
// meaningless number — and for source_file/source_line, every log site a finding was
// reported from into one, and for config_key/worker_name, every key or worker a log site
// named into one, and for spawn_stage/spawn_error, every way a spawn can fail into one. The
// matching tripwires on the producing side are TestFindingsAreAllowlisted and
// TestTelemetryNamesAreStable in comp/dataplane/preflightmode/impl.
func TestDataPlanePreflightModeProfile(t *testing.T) {
	cfg := configmock.NewFromYAML(t, defaultProfiles)
	atCfg, err := parseConfig(cfg)
	require.NoError(t, err)

	var profile *Profile
	for _, p := range atCfg.Profiles {
		if p.Name == "data-plane-preflight-mode" {
			profile = p
			break
		}
	}
	require.NotNil(t, profile, "the data-plane-preflight-mode profile is missing")
	require.NotNil(t, profile.Metric)

	wantTags := map[string][]string{
		"data_plane.preflight_mode_result":           {"result"},
		"data_plane.preflight_mode_finding":          {"finding", "source_file", "source_line", "config_key", "worker_name", "spawn_stage", "spawn_error"},
		"data_plane.preflight_mode_duration_seconds": nil,
	}

	got := make(map[string][]string, len(profile.Metric.Metrics))
	for _, m := range profile.Metric.Metrics {
		got[m.Name] = m.PreserveTags
	}

	for name, tags := range wantTags {
		preserved, ok := got[name]
		require.Truef(t, ok, "%s is not allowlisted, so it would never be sent", name)
		assert.ElementsMatchf(t, tags, preserved, "preserve_tags for %s", name)
	}

	require.NotNil(t, profile.Schedule)

	// The first flush must land after the run finishes, or it would report an empty run. The
	// shortest possible window is minPreflightModeDuration in comp/dataplane/preflightmode/impl
	// (90s; data_plane.preflight_mode_duration can only extend it, which the recurring schedule
	// below covers). This asserts the schedule keeps clear of the floor with margin. Raising that
	// constant past this bound should fail here.
	const preflightModeWindowSeconds = 90
	assert.Greater(t, int(profile.Schedule.StartAfter), preflightModeWindowSeconds,
		"the first flush must land after the preflight mode window closes")

	// The schedule also stays recurring, so a future change to the window cannot silently
	// strand the outcome. Safe because counters are delta-converted: the increment ships on
	// whichever flush first observes it, and later flushes send zero, which zero_metric drops.
	assert.Zero(t, int(profile.Schedule.Iterations),
		"the schedule must be recurring so a longer preflight mode window still reports")
	require.NotNil(t, profile.Metric.Exclude)
	require.NotNil(t, profile.Metric.Exclude.ZeroMetric)
	assert.True(t, *profile.Metric.Exclude.ZeroMetric,
		"zero_metric exclusion is what keeps the recurring schedule from re-shipping the same run")
}

// TestDataPlanePreflightModeFindingExport runs the preflight finding metric through the real
// default profile and the exporter, rather than only reading the allowlist. Two config keys
// logged from the same site, and a supervisor finding, must reach the payload as separate
// timeseries with their tags intact, alongside a spawn_failed finding carrying its spawn labels.
func TestDataPlanePreflightModeFindingExport(t *testing.T) {
	tel := makeTelMock(t)
	finding := tel.NewCounter("data_plane", "preflight_mode_finding",
		[]string{"finding", "source_file", "source_line", "config_key", "worker_name", "spawn_stage", "spawn_error"}, "")

	const compat = "lib/agent-data-plane-config-system/src/compatibility.rs"
	const supervisor = "lib/saluki-core/src/runtime/supervisor.rs"
	finding.Inc("errors_in_log", compat, "59", "heroku_dyno", "", "", "")
	finding.Inc("errors_in_log", compat, "59", "otlp_config.receiver.protocols.http.tls.cert_pem", "", "", "")
	finding.Inc("errors_in_log", supervisor, "1421", "", "ctrl-pln/privileged-api", "", "")
	finding.Inc("spawn_failed", "", "", "", "", "workdir", "read_only")

	// No profiles are configured, so the default profiles apply.
	s := &senderMock{}
	r := newRunnerMock()
	a := getTestAtel(t, tel, "agent_telemetry:\n  enabled: true\n", s, nil, r)
	require.True(t, a.enabled)
	a.start()
	r.(*runnerMock).run()

	var sent []*dto.Metric
	for _, m := range s.sentMetrics {
		if m.name == "data_plane.preflight_mode_finding" {
			sent = append(sent, m.metrics...)
		}
	}
	metrics := makeStableMetricMap(sent)
	require.Len(t, metrics, 4, "each config key, worker and spawn failure must be its own timeseries")

	key := func(f, file, line, configKey, workerName, stage, class string) string {
		return "config_key:" + configKey + ":finding:" + f + ":source_file:" + file +
			":source_line:" + line + ":spawn_error:" + class + ":spawn_stage:" + stage +
			":worker_name:" + workerName + ":"
	}
	assert.Contains(t, metrics, key("errors_in_log", compat, "59", "heroku_dyno", "", "", ""))
	assert.Contains(t, metrics, key("errors_in_log", compat, "59", "otlp_config.receiver.protocols.http.tls.cert_pem", "", "", ""))
	assert.Contains(t, metrics, key("errors_in_log", supervisor, "1421", "", "ctrl-pln/privileged-api", "", ""))
	assert.Contains(t, metrics, key("spawn_failed", "", "", "", "", "workdir", "read_only"))
}

func TestAgentTelemetryParseDefaultConfiguration(t *testing.T) {
	c := defaultProfiles
	cfg := configmock.NewFromYAML(t, c)
	atCfg, err := parseConfig(cfg)

	require.NoError(t, err)

	assert.True(t, len(atCfg.events) > 0)
	assert.True(t, len(atCfg.schedule) > 0)
	assert.True(t, len(atCfg.Profiles) > len(atCfg.events))
}

func TestAgentTelemetryEventConfiguration(t *testing.T) {
	// Use nearly full
	c := `
    agent_telemetry:
      enabled: true
      profiles:
      - name: checks
        metric:
          metrics:
            - name: checks.execution_time
              preserve_tags:
                - check_name
            - name: pymem.inuse
        schedule:
          start_after: 123
          iterations: 0
          period: 456
      - name: logs-and-metrics
        metric:
          exclude:
            zero_metric: true
          metrics:
            - name: dogstatsd.udp_packets_bytes
            - name: dogstatsd.uds_packets_bytes
        schedule:
          start_after: 30
          iterations: 0
          period: 900
      - name: ondemand
        events:
          - name: agentbsod
            request_type: agent-bsod
            payload_key: agent_bsod
            message: 'Agent BSOD'
          - name: foobar
            request_type: agent-foobar
            payload_key: agent_foobar
            message: 'Agent foobar'
      - name: ondemand2
        events:
          - name: agentbsod
            request_type: agent-bsod
            payload_key: agent_bsod
            message: 'Agent BSOD'
          - name: barfoo
            request_type: agent-barfoo
            payload_key: agent_barfoo
            message: 'Agent barfoo'
    `
	cfg := configmock.NewFromYAML(t, c)
	atCfg, err := parseConfig(cfg)

	require.NoError(t, err)

	// single event map keeps unique event names
	assert.Len(t, atCfg.events, 3)
	assert.Len(t, atCfg.schedule, 2)
	assert.Len(t, atCfg.Profiles, 4)
}

func TestAgentTelemetrySendRegisteredEvent(t *testing.T) {
	// Use nearly full
	var cfg = `
    agent_telemetry:
      enabled: true
      use_compression: false
      profiles:
      - name: xxx
        metric:
          metrics:
            - name: foo.bar
      - name: ondemand
        events:
          - name: agentbsod
            request_type: agent-bsod
            payload_key: agent_bsod
            message: 'Agent BSOD'
          - name: foobar
            request_type: agent-foobar
            payload_key: agent_foobar
            message: 'Agent foobar'
    `

	payloadObj := struct {
		Date     string `json:"date"`
		Offender string `json:"offender"`
		BugCheck string `json:"bugcheck"`
	}{
		Date:     "2024-30-02 17:31:12",
		Offender: "ddnpm+0x1a3",
		BugCheck: "0x7A",
	}
	// conert to json
	payload, err := json.Marshal(payloadObj)
	require.NoError(t, err)

	// setup and initiate atel
	cl := newClientMock()
	s := makeSenderImpl(t, cl, cfg)
	r := newRunnerMock()
	a := getTestAtel(t, nil, cfg, s, cl, r)
	require.True(t, a.enabled)

	a.start()
	err = a.SendEvent("agentbsod", payload)
	require.NoError(t, err)
	assert.True(t, len(cl.(*clientMock).body) > 0)

	//deserialize the payload of cl.(*clientMock).body
	var topPayload map[string]interface{}
	err = json.Unmarshal(cl.(*clientMock).body, &topPayload)
	require.NoError(t, err)
	fmt.Print(string(cl.(*clientMock).body))

	v, ok, err2 := jsonquery.RunSingleOutput(".payload.message", topPayload)
	require.NoError(t, err2)
	require.True(t, ok)
	assert.Equal(t, "Agent BSOD", v)

	v, ok, err2 = jsonquery.RunSingleOutput(".payload.agent_bsod.offender", topPayload)
	require.NoError(t, err2)
	require.True(t, ok)
	assert.Equal(t, "ddnpm+0x1a3", v)
}

const testAgentTerminationsConfig = `
agent_telemetry:
  enabled: true
  use_compression: false
`

// interceptClient delegates request recording to captureClient while allowing
// tests to synchronize on or cancel individual HTTP calls.
type interceptClient struct {
	captureClient
	onDo func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error)
}

func (c *interceptClient) Do(req *http.Request) (*http.Response, error) {
	if c.onDo != nil {
		return c.onDo(req, c.captureClient.Do)
	}
	return c.captureClient.Do(req)
}

func extractAgentTerminationPods(t *testing.T, bodies [][]byte) []string {
	t.Helper()
	pods := make([]string, 0, len(bodies))
	for _, b := range bodies {
		var top map[string]any
		require.NoError(t, json.Unmarshal(b, &top))
		term := top["payload"].(map[string]any)["agent_termination"].(map[string]any)
		pods = append(pods, term["pod_name"].(string))
	}
	return pods
}

func TestAgentTelemetrySendAgentTerminationsDefaultProfile(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"source":             "kubelet",
		"kind":               "agent",
		"pod_name":           "datadog-agent-abc12",
		"pod_uid":            "pod-uid-1",
		"container_name":     "system-probe",
		"reason":             "oomkilled",
		"exit_code":          137,
		"state":              "last",
		"finished_at":        1796721000,
		"memory_limit_bytes": 536870912,
	})
	require.NoError(t, err)

	cl := newClientMock()
	s := makeSenderImpl(t, cl, testAgentTerminationsConfig)
	r := stoppableRunner{&runnerMock{}}
	a := getTestAtel(t, nil, testAgentTerminationsConfig, s, cl, r)
	require.True(t, a.enabled)

	require.NoError(t, a.start())
	defer func() { _ = a.stop() }()

	err = a.SendEvent("agentterminations", payload)
	require.NoError(t, err)
	require.NotEmpty(t, cl.(*clientMock).body)

	var topPayload map[string]any
	require.NoError(t, json.Unmarshal(cl.(*clientMock).body, &topPayload))

	assert.Equal(t, "agent-terminations", topPayload["request_type"])

	msg, ok, err := jsonquery.RunSingleOutput(".payload.message", topPayload)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "Agent termination", msg)

	agentTermination, ok := topPayload["payload"].(map[string]any)["agent_termination"].(map[string]any)
	require.True(t, ok, "payload.agent_termination must be a JSON object")
	assert.Equal(t, "system-probe", agentTermination["container_name"])
	assert.Equal(t, float64(1796721000), agentTermination["finished_at"])
	assert.Equal(t, float64(536870912), agentTermination["memory_limit_bytes"])
	assert.Contains(t, agentTermination, "agent_metadata", "agent_metadata must be injected into agent_termination payload")
}

func TestAgentTelemetrySubmitEventAgentTerminationsDefaultProfileAndWorkerRestart(t *testing.T) {
	payload1, err := json.Marshal(map[string]any{
		"source":             "kubelet",
		"kind":               "agent",
		"pod_name":           "datadog-agent-abc12",
		"pod_uid":            "pod-uid-1",
		"container_name":     "system-probe",
		"reason":             "oomkilled",
		"exit_code":          137,
		"state":              "last",
		"finished_at":        1796721000,
		"memory_limit_bytes": 536870912,
	})
	require.NoError(t, err)

	flushed := make(chan struct{}, 2)
	cl := &interceptClient{
		onDo: func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			resp, err := next(req)
			flushed <- struct{}{}
			return resp, err
		},
	}
	s := makeSenderImpl(t, cl, testAgentTerminationsConfig)
	r := stoppableRunner{&runnerMock{}}
	a := getTestAtel(t, nil, testAgentTerminationsConfig, s, cl, r)
	require.True(t, a.enabled)

	// Submit before start() to verify pre-start buffering drains once started.
	a.SubmitEvent("agentterminations", payload1)
	require.NoError(t, a.start())
	defer func() { _ = a.stop() }()

	select {
	case <-flushed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first async agentterminations event flush")
	}

	// Wait for the lazy worker to observe an empty queue and exit, then submit
	// a second event to verify the worker restarts cleanly after going idle.
	require.Eventually(t, func() bool {
		a.lifecycleMu.Lock()
		defer a.lifecycleMu.Unlock()
		return !a.eventsWorkerRunning
	}, 5*time.Second, 5*time.Millisecond, "events worker should exit when queue drains")

	a.SubmitEvent("agentterminations", []byte(`{"pod_name":"datadog-agent-restart"}`))
	select {
	case <-flushed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for post-idle worker restart flush")
	}

	_, bodies := cl.snapshot()
	require.Len(t, bodies, 2)

	var topPayload map[string]any
	require.NoError(t, json.Unmarshal(bodies[0], &topPayload))
	assert.Equal(t, "agent-terminations", topPayload["request_type"])

	msg, ok, err := jsonquery.RunSingleOutput(".payload.message", topPayload)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "Agent termination", msg)

	agentTermination, ok := topPayload["payload"].(map[string]any)["agent_termination"].(map[string]any)
	require.True(t, ok, "payload.agent_termination must be a JSON object")
	assert.Equal(t, "system-probe", agentTermination["container_name"])
	assert.Equal(t, float64(1796721000), agentTermination["finished_at"])
	assert.Equal(t, float64(536870912), agentTermination["memory_limit_bytes"])
	assert.Contains(t, agentTermination, "agent_metadata", "agent_metadata must be injected into agent_termination payload")

	assert.Equal(t, []string{"datadog-agent-abc12", "datadog-agent-restart"}, extractAgentTerminationPods(t, bodies))
}

func TestAgentTelemetrySubmitEventNonBlockingOverflow(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var callMu sync.Mutex
	calls := 0

	cl := &interceptClient{
		onDo: func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			callMu.Lock()
			calls++
			isFirst := calls == 1
			callMu.Unlock()
			if isFirst {
				close(firstStarted)
				<-releaseFirst
			}
			return next(req)
		},
	}

	s := makeSenderImpl(t, cl, testAgentTerminationsConfig)
	r := stoppableRunner{&runnerMock{}}
	a := getTestAtel(t, nil, testAgentTerminationsConfig, s, cl, r)
	a.eventsCh = make(chan queuedEvent, 2)

	require.NoError(t, a.start())

	// First event starts the worker and blocks inside onDo; closing firstStarted
	// guarantees event 1 was already dequeued, leaving the 2-slot buffer empty.
	a.SubmitEvent("agentterminations", []byte(`{"pod_name":"p1"}`))
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first event flush to start")
	}

	// Next 2 events fill the bounded channel; the following 2 must drop without blocking.
	a.SubmitEvent("agentterminations", []byte(`{"pod_name":"p2"}`))
	a.SubmitEvent("agentterminations", []byte(`{"pod_name":"p3"}`))
	a.SubmitEvent("agentterminations", []byte(`{"pod_name":"p4-drop"}`))
	a.SubmitEvent("agentterminations", []byte(`{"pod_name":"p5-drop"}`))

	close(releaseFirst)
	require.NoError(t, a.stop())

	_, bodies := cl.snapshot()
	assert.Equal(t, []string{"p1", "p2", "p3"}, extractAgentTerminationPods(t, bodies))
}

func TestAgentTelemetrySubmitEventShutdownDrainAndPostStopDrop(t *testing.T) {
	firstStarted := make(chan struct{})
	var callMu sync.Mutex
	calls := 0

	cl := &interceptClient{
		onDo: func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			callMu.Lock()
			calls++
			isFirst := calls == 1
			callMu.Unlock()
			if isFirst {
				close(firstStarted)
				// Simulate a slow in-flight POST canceled when stop() calls a.cancel().
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			// Subsequent requests during stop() drain must receive a fresh, live context.
			if req.Context().Err() != nil {
				return nil, req.Context().Err()
			}
			return next(req)
		},
	}

	s := makeSenderImpl(t, cl, testAgentTerminationsConfig)
	r := stoppableRunner{&runnerMock{}}
	a := getTestAtel(t, nil, testAgentTerminationsConfig, s, cl, r)
	require.NoError(t, a.start())

	// Block worker on first event, then queue two more events while it is busy.
	a.SubmitEvent("agentterminations", []byte(`{"pod_name":"in-flight"}`))
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight event")
	}
	a.SubmitEvent("agentterminations", []byte(`{"pod_name":"queued-1"}`))
	a.SubmitEvent("agentterminations", []byte(`{"pod_name":"queued-2"}`))

	// stop() cancels the in-flight request, waits for the worker, then drains queued-1 and queued-2.
	require.NoError(t, a.stop())

	// Post-stop submissions must be dropped silently.
	a.SubmitEvent("agentterminations", []byte(`{"pod_name":"post-stop"}`))

	_, bodies := cl.snapshot()
	assert.Equal(t, []string{"queued-1", "queued-2"}, extractAgentTerminationPods(t, bodies))
}

func TestAgentTelemetrySubmitEventShutdownDrainTimeout(t *testing.T) {
	firstStarted := make(chan struct{})
	var callMu sync.Mutex
	calls := 0

	cl := &interceptClient{
		onDo: func(req *http.Request, _ func(*http.Request) (*http.Response, error)) (*http.Response, error) {
			callMu.Lock()
			calls++
			isFirst := calls == 1
			callMu.Unlock()
			if isFirst {
				close(firstStarted)
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		},
	}

	s := makeSenderImpl(t, cl, testAgentTerminationsConfig)
	r := stoppableRunner{&runnerMock{}}
	a := getTestAtel(t, nil, testAgentTerminationsConfig, s, cl, r)
	a.shutdownDrainTimeout = 50 * time.Millisecond
	require.NoError(t, a.start())

	a.SubmitEvent("agentterminations", []byte(`{"pod_name":"in-flight"}`))
	select {
	case <-firstStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight event")
	}
	a.SubmitEvent("agentterminations", []byte(`{"pod_name":"slow-1"}`))
	a.SubmitEvent("agentterminations", []byte(`{"pod_name":"slow-2"}`))

	start := time.Now()
	require.NoError(t, a.stop())
	assert.Less(t, time.Since(start), 2*time.Second, "stop() must honor shutdownDrainTimeout when intake stalls")

	_, bodies := cl.snapshot()
	assert.Empty(t, bodies)
}

func TestAgentTelemetrySubmitEventConcurrentCallers(t *testing.T) {
	cl := &interceptClient{}
	s := makeSenderImpl(t, cl, testAgentTerminationsConfig)
	r := stoppableRunner{&runnerMock{}}
	a := getTestAtel(t, nil, testAgentTerminationsConfig, s, cl, r)
	a.eventsCh = make(chan queuedEvent, 4)
	require.NoError(t, a.start())

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 20 {
				a.SubmitEvent("agentterminations", []byte(fmt.Sprintf(`{"pod_name":"p-%d-%d"}`, id, i)))
			}
		}(g)
	}
	wg.Wait()
	require.NoError(t, a.stop())

	_, bodies := cl.snapshot()
	assert.NotEmpty(t, bodies)
}

func TestAgentTelemetrySubmitEventInvalidInputsNoOp(t *testing.T) {
	// Zero/disabled atel must be a safe no-op.
	disabled := &atel{}
	assert.NotPanics(t, func() {
		disabled.SubmitEvent("agentterminations", []byte(`{"pod_name":"p"}`))
	})

	cl := &interceptClient{}
	s := makeSenderImpl(t, cl, testAgentTerminationsConfig)
	r := stoppableRunner{&runnerMock{}}
	a := getTestAtel(t, nil, testAgentTerminationsConfig, s, cl, r)
	require.NoError(t, a.start())

	a.SubmitEvent("unregistered_event", []byte(`{"pod_name":"p"}`))
	a.SubmitEvent("agentterminations", []byte(`not-json`))
	a.SubmitEvent("agentterminations", []byte(`null`))

	require.NoError(t, a.stop())
	_, bodies := cl.snapshot()
	assert.Empty(t, bodies)
}

func TestAgentTelemetrySendNonRegisteredEvent(t *testing.T) {
	// Use nearly full
	var cfg = `
    agent_telemetry:
      enabled: true
      use_compression: false
      profiles:
      - name: xxx
        metric:
          metrics:
            - name: foo.bar
      - name: ondemand
        events:
          - name: agentbsod
            request_type: agent-bsod
            payload_key: agentbsod
            message: 'Agent BSOD'
          - name: foobar
            request_type: agent-foobar
            payload_key: agentfoobar
            message: 'Agent foobar'
    `

	payloadObj := struct {
		Date     string `json:"date"`
		Offender string `json:"offender"`
		BugCheck string `json:"bugcheck"`
	}{
		Date:     "2024-30-02 17:31:12",
		Offender: "ddnpm+0x1a3",
		BugCheck: "0x7A",
	}
	// conert to json
	payload, err := json.Marshal(payloadObj)
	require.NoError(t, err)

	// setup and initiate atel
	cl := newClientMock()
	s := makeSenderImpl(t, cl, cfg)
	r := newRunnerMock()
	a := getTestAtel(t, nil, cfg, s, cl, r)
	require.True(t, a.enabled)

	a.start()
	err = a.SendEvent("agentbsod2", payload)
	require.Error(t, err)
}

// ---------------------------------------------------------------------------
// Remote flag gating
// ---------------------------------------------------------------------------

// Two profiles: one gated behind the troubleshooting remote flag, one not. The
// non-gated one is the control: it must be collected in every case below.
const remoteFlagYAMLConfig = `
agent_telemetry:
  enabled: true
  profiles:
    - name: gated
      remote_flag: troubleshooting_coat_bundle
      metric:
        metrics:
          - name: gatedgroup.gatedmetric
    - name: plain
      metric:
        metrics:
          - name: plaingroup.plainmetric
`

// getRemoteFlagTestAtel builds an atel over remoteFlagYAMLConfig with both
// metrics registered. createAtel does not attach the flag set (NewComponent
// does), so the test attaches it the same way.
func getRemoteFlagTestAtel(t *testing.T, sndr sender) *atel {
	t.Helper()

	tel := makeTelMock(t)
	tel.NewCounter("gatedgroup", "gatedmetric", []string{}, "").Inc()
	tel.NewCounter("plaingroup", "plainmetric", []string{}, "").Inc()

	a := getTestAtel(t, tel, remoteFlagYAMLConfig, sndr, nil, nil)
	require.True(t, a.enabled)
	a.flag = newRemoteFlagHandler(flagTroubleshooting, a.isHealthy)
	return a
}

// collectMetricNames runs one collection and returns the names of the metrics
// handed to the sender.
func collectMetricNames(t *testing.T, a *atel, sndr *senderMock) []string {
	t.Helper()

	sndr.sentMetrics = nil
	_, err := a.loadPayloads(a.atelCfg.Profiles)
	require.NoError(t, err)

	names := make([]string, 0, len(sndr.sentMetrics))
	for _, m := range sndr.sentMetrics {
		names = append(names, m.name)
	}
	return names
}

func TestRemoteFlagGatesProfile(t *testing.T) {
	sndr := &senderMock{}
	a := getRemoteFlagTestAtel(t, sndr)

	h := a.flag
	require.NotNil(t, h)

	// Off by default: nothing was received from Remote Config, so the gated
	// profile must behave exactly as it did before it existed.
	names := collectMetricNames(t, a, sndr)
	assert.NotContains(t, names, "gatedgroup.gatedmetric")
	assert.Contains(t, names, "plaingroup.plainmetric")

	// Enabled through Remote Config.
	require.NoError(t, h.OnChange(true))
	names = collectMetricNames(t, a, sndr)
	assert.Contains(t, names, "gatedgroup.gatedmetric")
	assert.Contains(t, names, "plaingroup.plainmetric")

	// RC targeting removed at the end of a debug session.
	h.OnNoConfig()
	names = collectMetricNames(t, a, sndr)
	assert.NotContains(t, names, "gatedgroup.gatedmetric")
	assert.Contains(t, names, "plaingroup.plainmetric")

	// Enabled again, then forced back to the safe state by the health monitor.
	require.NoError(t, h.OnChange(true))
	names = collectMetricNames(t, a, sndr)
	require.Contains(t, names, "gatedgroup.gatedmetric")

	h.SafeRecover(errors.New("unhealthy"), true)
	names = collectMetricNames(t, a, sndr)
	assert.NotContains(t, names, "gatedgroup.gatedmetric")
	assert.Contains(t, names, "plaingroup.plainmetric")

	// SafeRecover must be idempotent.
	h.SafeRecover(errors.New("unhealthy"), true)
	names = collectMetricNames(t, a, sndr)
	assert.NotContains(t, names, "gatedgroup.gatedmetric")
}

// A nil flag set — agent telemetry built outside NewComponent — must report
// every flag as off rather than panic.
func TestRemoteFlagNilSetKeepsGatedProfileOff(t *testing.T) {
	sndr := &senderMock{}
	a := getRemoteFlagTestAtel(t, sndr)
	a.flag = nil

	names := collectMetricNames(t, a, sndr)
	assert.NotContains(t, names, "gatedgroup.gatedmetric")
	assert.Contains(t, names, "plaingroup.plainmetric")
}

// flushFailingSender lets a test drive the flushSession error path that feeds
// the remote flag health signal.
type flushFailingSender struct {
	*senderMock
	fail bool
}

func (s *flushFailingSender) flushSession(_ *senderSession) error {
	if s.fail {
		return errors.New("flush failed")
	}
	return nil
}

func TestRemoteFlagHealthFollowsFlushFailures(t *testing.T) {
	sndr := &flushFailingSender{senderMock: &senderMock{}}
	a := getRemoteFlagTestAtel(t, sndr)

	h := a.flag
	require.NotNil(t, h)
	require.True(t, h.IsHealthy())

	// Fewer than maxConsecutiveFlushFailures failures: still healthy, so a
	// single transient intake error does not revert a debugging session.
	sndr.fail = true
	for i := 0; i < maxConsecutiveFlushFailures-1; i++ {
		a.run(a.atelCfg.Profiles)
		assert.True(t, h.IsHealthy(), "still healthy after %d failures", i+1)
	}

	a.run(a.atelCfg.Profiles)
	assert.False(t, h.IsHealthy())

	// A single success clears the streak.
	sndr.fail = false
	a.run(a.atelCfg.Profiles)
	assert.True(t, h.IsHealthy())
}

// The zero &atel{} createAtel returns on its disabled paths has no
// flushFailures counter: recording a result must not panic, and the component
// must report unhealthy so that enabling the flag on a host where agent
// telemetry is off does not silently look like it took effect.
func TestRemoteFlagHealthWhenComponentDisabled(t *testing.T) {
	a := &atel{}
	a.recordFlushResult(errors.New("boom"))
	assert.False(t, a.isHealthy())

	// Enabled but with no counter yet: healthy.
	a.enabled = true
	assert.True(t, a.isHealthy())
}

// A typo in remote_flag must fail config compilation rather than silently
// disable the profile forever.
func TestUnknownRemoteFlagRejected(t *testing.T) {
	cfg := configmock.NewFromYAML(t, `
agent_telemetry:
  enabled: true
  profiles:
    - name: typo
      remote_flag: troubleshooting_coat_bundel
      metric:
        metrics:
          - name: foogroup.foometric
`)
	_, err := parseConfig(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown remote flag")
}

// NewComponent must export the subscriber so the remoteflags component can
// pick it up through the fx group, including when agent telemetry is disabled.
// A disabled component subscribes only the profile flag.
func TestRemoteFlagSubscriberIsProvided(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		provides := NewComponent(Requires{
			Config: configmock.NewFromYAML(t, getCommonYAMLConfig(enabled, "")),
			Log:    makeLogMock(t),
			Lc:     compdef.NewTestLifecycle(t),
		})

		require.NotNil(t, provides.Subscriber)
		handlers := provides.Subscriber.Handlers()
		require.NotEmpty(t, handlers)
		assert.Equal(t, pkgremoteflags.FlagName(flagTroubleshooting), handlers[0].FlagName())
		if !enabled {
			require.Len(t, handlers, 1)
			continue
		}
		require.Len(t, handlers, 2)
		assert.Equal(t, pkgremoteflags.FlagName(flagErrortracking), handlers[1].FlagName())
	}
}

// The gating tests above use a synthetic config. This one exercises the
// profile actually shipped in defaultProfiles.yaml, so that a drift between
// the flagTroubleshooting constant and the YAML's remote_flag is caught here
// rather than silently disabling the profile.
func TestShippedTroubleshootingProfileIsGated(t *testing.T) {
	tel := makeTelMock(t)
	// Only in the gated "troubleshooting" profile.
	txErrors := tel.NewCounter("transactions", "errors", []string{"domain", "endpoint", "error_type"}, "")
	// Only in the non-gated "logs-and-metrics" profile: the control.
	txRetries := tel.NewCounter("transactions", "retries", []string{"domain", "endpoint"}, "")
	// Both profiles exclude zero metrics, which applies to per-flush deltas: increment before each
	// collection so the metrics have something to report.
	bump := func() {
		txErrors.Inc("d", "e", "dns")
		txRetries.Inc("d", "e")
	}

	sndr := &senderMock{}
	a := getTestAtel(t, tel, getCommonYAMLConfig(true, "foo.bar"), sndr, nil, nil)
	require.True(t, a.enabled, "default profiles must parse and compile")
	a.flag = newRemoteFlagHandler(flagTroubleshooting, a.isHealthy)

	bump()
	names := collectMetricNames(t, a, sndr)
	assert.NotContains(t, names, "transactions.errors")
	assert.Contains(t, names, "transactions.retries")

	require.NoError(t, a.flag.OnChange(true))
	bump()
	names = collectMetricNames(t, a, sndr)
	assert.Contains(t, names, "transactions.errors")
	assert.Contains(t, names, "transactions.retries")

	a.flag.OnNoConfig()
	bump()
	names = collectMetricNames(t, a, sndr)
	assert.NotContains(t, names, "transactions.errors")
	assert.Contains(t, names, "transactions.retries")
}

// TestShippedIntakeRoutingProfile checks that the shipped intake-routing profile collects every
// metric of comp/intakerouting, with its tags. The names and labels below must match
// comp/intakerouting/impl/telemetry.go.
func TestShippedIntakeRoutingProfile(t *testing.T) {
	tel := makeTelMock(t)
	tel.NewCounter("intake_routing", "queries", []string{"status"}, "").Inc("success")
	tel.NewCounter("intake_routing", "preflights", []string{"status"}, "").Inc("failure")
	tel.NewCounter("intake_routing", "switches", []string{"telemetry_type", "direction"}, "").Inc("logs", "to_enhanced")
	tel.NewCounter("intake_routing", "rejected_answers", []string{"telemetry_type", "reason"}, "").Inc("logs", "invalid_host")
	tel.NewCounter("intake_routing", "skipped_endpoints", []string{"telemetry_type", "reason"}, "").Inc("logs", "private_address")
	tel.NewGauge("intake_routing", "active_overrides", []string{"telemetry_type"}, "").Set(1, "logs")

	sndr := &senderMock{}
	a := getTestAtel(t, tel, getCommonYAMLConfig(true, "foo.bar"), sndr, nil, nil)
	require.True(t, a.enabled, "default profiles must parse and compile")

	sndr.sentMetrics = nil
	_, err := a.loadPayloads(a.atelCfg.Profiles)
	require.NoError(t, err)

	collected := make(map[string]map[string]string)
	for _, m := range sndr.sentMetrics {
		if !strings.HasPrefix(m.name, "intake_routing.") {
			continue
		}
		require.Len(t, m.metrics, 1, m.name)
		labels := metricLabels(m.metrics[0])
		delete(labels, "emitter")
		collected[m.name] = labels
	}
	assert.Equal(t, map[string]map[string]string{
		"intake_routing.queries":           {"status": "success"},
		"intake_routing.preflights":        {"status": "failure"},
		"intake_routing.switches":          {"telemetry_type": "logs", "direction": "to_enhanced"},
		"intake_routing.rejected_answers":  {"telemetry_type": "logs", "reason": "invalid_host"},
		"intake_routing.skipped_endpoints": {"telemetry_type": "logs", "reason": "private_address"},
		"intake_routing.active_overrides":  {"telemetry_type": "logs"},
	}, collected)
}

func TestDetectedFeatures(t *testing.T) {
	env.SetFeatures(t, env.Kubernetes, env.Docker, env.Containerd)
	assert.Equal(t, []string{"containerd", "docker", "kubernetes"}, detectedFeatures())

	env.SetFeatures(t)
	assert.Equal(t, []string{}, detectedFeatures())
}

// zeroMetricCountersConfig is a profile excluding zero metrics, with a counter keeping its "tag"
// tag (foo.bar) and one without tags (zoo.cat).
//
//go:embed testdata/zero_metric_counters.yaml
var zeroMetricCountersConfig string

// zeroMetricHistogramConfig is a profile excluding zero metrics, for a single metric foo.bar.
//
//go:embed testdata/zero_metric_histogram.yaml
var zeroMetricHistogramConfig string

// TestZeroMetricExcludesZeroDeltas checks that exclude.zero_metric applies to the per-period delta
// sent for a counter, not to its cumulative Prometheus value: a counter that was incremented once
// must not keep being reported with value 0 in every later payload.
func TestZeroMetricExcludesZeroDeltas(t *testing.T) {
	c := zeroMetricCountersConfig

	tel := makeTelMock(t)
	s := makeSenderImpl(t, nil, c)
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	idle := tel.NewCounter("foo", "bar", []string{"tag"}, "")
	busy := tel.NewCounter("zoo", "cat", nil, "")
	metricsOf := func() map[string]interface{} {
		payload, err := getPayload(a)
		require.NoError(t, err)
		return payload.Payload.(AgentMetricsPayload).Metrics
	}

	// Cycle 1: both counters move, both are reported.
	idle.AddWithTags(5, map[string]string{"tag": "a"})
	busy.Add(1)
	m1 := metricsOf()
	require.Contains(t, m1, "foo.bar")
	assert.Equal(t, 5.0, m1["foo.bar"].(MetricPayload).Value)
	assert.Equal(t, 1.0, m1["zoo.cat"].(MetricPayload).Value)

	// Cycle 2: only busy moves. idle has a cumulative value of 5 but a delta of 0: it must be excluded.
	busy.Add(1)
	m2 := metricsOf()
	assert.NotContains(t, m2, "foo.bar", "a counter with a zero delta must be excluded by zero_metric")
	assert.Equal(t, 1.0, m2["zoo.cat"].(MetricPayload).Value)

	// Cycle 3: idle moves again; its delta must account for the excluded cycle (7 - 5 = 2).
	idle.AddWithTags(2, map[string]string{"tag": "a"})
	busy.Add(1)
	m3 := metricsOf()
	require.Contains(t, m3, "foo.bar")
	assert.Equal(t, 2.0, m3["foo.bar"].(MetricPayload).Value)
}

// TestZeroMetricHistogramDeltas checks that exclude.zero_metric sees de-cumulated histogram buckets:
// a histogram whose new observations all landed in a lower bucket, or only in "+Inf", is reported,
// and a histogram with no new observations is excluded.
func TestZeroMetricHistogramDeltas(t *testing.T) {
	c := zeroMetricHistogramConfig

	tel := makeTelMock(t)
	s := makeSenderImpl(t, nil, c)
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	hist := tel.NewHistogram("foo", "bar", nil, "", []float64{1, 2, 5, 100})

	// Cycle 1: observations only in the first bucket; the last explicit bucket's delta is 0.
	hist.Observe(1)
	m1, ok := getPayloadMetric(a, "foo.bar")
	require.True(t, ok, "a histogram with observations only in a lower bucket must be reported")
	assert.Equal(t, uint64(1), m1.Buckets["1"])
	assert.Equal(t, uint64(0), m1.Buckets["100"])

	// Cycle 2: no new observations, the histogram must be excluded (the payload is then an empty batch).
	payload, err := getPayload(a)
	require.NoError(t, err)
	batch, isBatch := payload.Payload.([]Payload)
	require.True(t, isBatch, "expected an empty batch, got %T", payload.Payload)
	assert.Empty(t, batch, "a histogram with no new observations must be excluded by zero_metric")

	// Cycle 3: observations only above the largest bound.
	hist.Observe(1000)
	m3, ok := getPayloadMetric(a, "foo.bar")
	require.True(t, ok, "a histogram with observations only in +Inf must be reported")
	assert.Equal(t, uint64(1), m3.Buckets["+Inf"])
	assert.Equal(t, uint64(0), m3.Buckets["1"])
}

// TestHistogramDeltaHandlesReset checks that a histogram series whose cumulative counts go down (it
// was deleted and recreated) reports its current values as deltas instead of wrapping around uint64.
func TestHistogramDeltaHandlesReset(t *testing.T) {
	c := zeroMetricHistogramConfig

	tel := makeTelMock(t)
	s := makeSenderImpl(t, nil, c)
	r := newRunnerMock()
	a := getTestAtel(t, tel, c, s, nil, r)
	require.True(t, a.enabled)

	hist := tel.NewHistogram("foo", "bar", []string{"tag"}, "", []float64{1, 2})
	observe := func(value float64, times int) {
		for range times {
			hist.Observe(value, "a")
		}
	}
	requireBuckets := func(expected map[string]uint64) {
		t.Helper()
		m, ok := getPayloadMetric(a, "foo.bar")
		require.True(t, ok)
		assert.Equal(t, expected, m.Buckets)
	}

	// Period 1: cumulative buckets [5, 10], +Inf 12.
	observe(1, 5)
	observe(2, 5)
	observe(10, 2)
	requireBuckets(map[string]uint64{"1": 5, "2": 5, "+Inf": 2})

	// Period 2: the series is recreated with cumulative buckets [3, 12], +Inf 13. Bucket "1" went
	// down (5 -> 3) while the others went up: the whole series is reset, its values are the deltas.
	hist.Delete("a")
	observe(1, 3)
	observe(2, 9)
	observe(10, 1)
	requireBuckets(map[string]uint64{"1": 3, "2": 9, "+Inf": 1})

	// Period 3: deltas resume from the post-reset values, cumulative [4, 13], +Inf 15.
	observe(1, 1)
	observe(10, 1)
	requireBuckets(map[string]uint64{"1": 1, "2": 0, "+Inf": 1})
}
