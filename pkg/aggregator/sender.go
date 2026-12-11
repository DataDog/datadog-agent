// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package aggregator

import (
	"errors"
	"sync"
	"time"

	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	"github.com/DataDog/datadog-agent/pkg/collector/check/stats"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/metrics/event"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	"github.com/DataDog/datadog-agent/pkg/serializer/types"
	"github.com/DataDog/datadog-agent/pkg/util/infratags"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// RawSender interface to submit samples to aggregator directly
type RawSender interface {
	SendRawMetricSample(sample *metrics.MetricSample)
	SendRawServiceCheck(sc *servicecheck.ServiceCheck)
	Event(e event.Event)
}

// checkSender implements Sender
type checkSender struct {
	id                      checkid.ID
	metricSource            metrics.MetricSource
	defaultHostname         string
	defaultHostnameDisabled bool
	metricStats             stats.SenderStats
	priormetricStats        stats.SenderStats
	statsLock               sync.RWMutex
	itemsOut                chan<- senderItem
	serviceCheckOut         chan<- servicecheck.ServiceCheck
	eventOut                chan<- event.Event
	orchestratorMetadataOut chan<- senderOrchestratorMetadata
	orchestratorManifestOut chan<- senderOrchestratorManifest
	eventPlatformOut        chan<- senderEventPlatformEvent
	// eventPlatformForwarder, when set, lets TryEventPlatformEvent send genresources events directly.
	eventPlatformForwarder eventplatform.Component
	checkTags              []string
	service                string
	noIndex                bool
	infraTagger            *infratags.MetricTagger // nil = no infra mode tagging
	// infraModeEventTags is `infra_mode:<mode>` for marked modes, else nil.
	// Resolved at construction and appended on Event only. Kept separate from
	// infraTagger so event marking does not use the metrics allowlist.
	infraModeEventTags []string
}

// senderItem knows how the aggregator should handle it
type senderItem interface {
	handle(agg *BufferedAggregator)
}

type senderMetricSample struct {
	id           checkid.ID
	metricSample *metrics.MetricSample
	commit       bool
}

func (s *senderMetricSample) handle(agg *BufferedAggregator) {
	agg.handleSenderSample(*s)
}

type senderHistogramBucket struct {
	id     checkid.ID
	bucket *metrics.HistogramBucket
}

func (s *senderHistogramBucket) handle(agg *BufferedAggregator) {
	agg.handleSenderBucket(*s)
}

type senderEventPlatformEvent struct {
	id        checkid.ID
	rawEvent  []byte
	eventType string
}

type senderOrchestratorMetadata struct {
	msgs        []types.ProcessMessageBody
	clusterID   string
	payloadType int
}

type senderOrchestratorManifest struct {
	msgs      []types.ProcessMessageBody
	clusterID string
}

type checkSenderPool struct {
	agg     *BufferedAggregator
	senders map[checkid.ID]sender.Sender
	m       sync.Mutex
}

func newCheckSender(
	id checkid.ID,
	defaultHostname string,
	itemsOut chan<- senderItem,
	serviceCheckOut chan<- servicecheck.ServiceCheck,
	eventOut chan<- event.Event,
	orchestratorMetadataOut chan<- senderOrchestratorMetadata,
	orchestratorManifestOut chan<- senderOrchestratorManifest,
	eventPlatformOut chan<- senderEventPlatformEvent,
) *checkSender {
	return &checkSender{
		id:                      id,
		metricSource:            metrics.CheckNameToMetricSource(checkid.IDToCheckName(id)),
		defaultHostname:         defaultHostname,
		itemsOut:                itemsOut,
		serviceCheckOut:         serviceCheckOut,
		eventOut:                eventOut,
		metricStats:             stats.NewSenderStats(),
		priormetricStats:        stats.NewSenderStats(),
		orchestratorMetadataOut: orchestratorMetadataOut,
		orchestratorManifestOut: orchestratorManifestOut,
		eventPlatformOut:        eventPlatformOut,
		infraModeEventTags:      configutils.MarkedInfraModeTags(pkgconfigsetup.Datadog()),
	}
}

// DisableDefaultHostname allows check to override the default hostname that will be injected
// when no hostname is specified at submission (for metrics, events and service checks).
func (s *checkSender) DisableDefaultHostname(disable bool) {
	s.defaultHostnameDisabled = disable
}

// SetCheckCustomTags stores the tags set in the check configuration file.
// They will be appended to each send (metric, event and service)
func (s *checkSender) SetCheckCustomTags(tags []string) {
	s.checkTags = tags
}

// SetInfraTagger sets the MetricTagger that appends infra_mode tags to every metric sample.
func (s *checkSender) SetInfraTagger(tagger *infratags.MetricTagger) {
	s.infraTagger = tagger
}

// SetCheckService appends the service as a tag for metrics, events, and service checks
// This may be called any number of times, though the only the last call will have an effect
func (s *checkSender) SetCheckService(service string) {
	s.service = service
}

// FinalizeCheckServiceTag appends the service as a tag for metrics, events, and service checks
func (s *checkSender) FinalizeCheckServiceTag() {
	if s.service != "" {
		s.checkTags = append(s.checkTags, "service:"+s.service)
	}
}

func (s *checkSender) SetNoIndex(noIndex bool) {
	s.noIndex = noIndex
}

// Commit commits the metric samples & histogram buckets that were added during a check run
// Should be called at the end of every check run
func (s *checkSender) Commit() {
	// we use a metric sample to commit both for metrics & sketches
	s.itemsOut <- &senderMetricSample{s.id, &metrics.MetricSample{}, true}
	s.cyclemetricStats()
}

func (s *checkSender) GetSenderStats() (metricStats stats.SenderStats) {
	s.statsLock.RLock()
	defer s.statsLock.RUnlock()
	return s.priormetricStats.Copy()
}

func (s *checkSender) cyclemetricStats() {
	s.statsLock.Lock()
	defer s.statsLock.Unlock()
	s.priormetricStats = s.metricStats.Copy()
	s.metricStats = stats.NewSenderStats()
}

// SendRawMetricSample sends the raw sample
// Useful for testing - submitting precomputed samples.
func (s *checkSender) SendRawMetricSample(sample *metrics.MetricSample) {
	s.itemsOut <- &senderMetricSample{s.id, sample, false}
}

func (s *checkSender) sendMetricSample(
	metric string,
	value float64,
	hostname string,
	tags []string,
	mType metrics.MetricType,
	flushFirstValue bool,
	noIndex bool,
	timestamp float64,
) {
	tags = append(tags, s.checkTags...)
	// add infra tags only for metrics
	tags = s.infraTagger.AppendTags(tags)

	if log.ShouldLog(log.TraceLvl) {
		log.Trace(mType.String(), " sample: ", metric, ": ", value, " for hostname: ", hostname, " tags: ", tags)
	}

	if timestamp == 0 {
		timestamp = timeNowNano()
	}

	metricSample := &metrics.MetricSample{
		Name:            metric,
		Value:           value,
		Mtype:           mType,
		Tags:            tags,
		Host:            hostname,
		SampleRate:      1,
		Timestamp:       timestamp,
		FlushFirstValue: flushFirstValue,
		NoIndex:         s.noIndex || noIndex,
		Source:          s.metricSource,
	}

	if hostname == "" && !s.defaultHostnameDisabled {
		metricSample.Host = s.defaultHostname
	}

	s.itemsOut <- &senderMetricSample{s.id, metricSample, false}

	s.statsLock.Lock()
	s.metricStats.MetricSamples++
	s.statsLock.Unlock()
}

// Gauge should be used to send a simple gauge value to the aggregator. Only the last value sampled is kept at commit time.
func (s *checkSender) Gauge(metric string, value float64, hostname string, tags []string) {
	s.sendMetricSample(metric, value, hostname, tags, metrics.GaugeType, false, false, 0)
}

// GaugeNoIndex should be used to send a simple gauge value to the aggregator. Only the last value sampled is kept at commit time.
// This value is not indexed by the backend.
func (s *checkSender) GaugeNoIndex(metric string, value float64, hostname string, tags []string) {
	s.sendMetricSample(metric, value, hostname, tags, metrics.GaugeType, false, true, 0)
}

// Rate should be used to track the rate of a metric over each check run
func (s *checkSender) Rate(metric string, value float64, hostname string, tags []string) {
	s.sendMetricSample(metric, value, hostname, tags, metrics.RateType, false, false, 0)
}

// Count should be used to count a number of events that occurred during the check run
func (s *checkSender) Count(metric string, value float64, hostname string, tags []string) {
	s.sendMetricSample(metric, value, hostname, tags, metrics.CountType, false, false, 0)
}

// MonotonicCount should be used to track the increase of a monotonic raw counter
func (s *checkSender) MonotonicCount(metric string, value float64, hostname string, tags []string) {
	s.sendMetricSample(metric, value, hostname, tags, metrics.MonotonicCountType, false, false, 0)
}

// MonotonicCountWithFlushFirstValue should be used to track the increase of a monotonic raw counter,
// and allows specifying whether the aggregator should flush the first sampled value as-is.
func (s *checkSender) MonotonicCountWithFlushFirstValue(metric string, value float64, hostname string, tags []string, flushFirstValue bool) {
	s.sendMetricSample(metric, value, hostname, tags, metrics.MonotonicCountType, flushFirstValue, false, 0)
}

// Counter is DEPRECATED and only implemented to preserve backward compatibility with python checks. Prefer using either:
// * `Gauge` if you're counting states
// * `Count` if you're counting events
func (s *checkSender) Counter(metric string, value float64, hostname string, tags []string) {
	s.sendMetricSample(metric, value, hostname, tags, metrics.CounterType, false, false, 0)
}

// Histogram should be used to track the statistical distribution of a set of values during a check run
// Should be called multiple times on the same (metric, hostname, tags) so that a distribution can be computed
func (s *checkSender) Histogram(metric string, value float64, hostname string, tags []string) {
	s.sendMetricSample(metric, value, hostname, tags, metrics.HistogramType, false, false, 0)
}

// HistogramBucket should be called to send pre-aggregated histogram observations as a sketch,
// providing compact, aggregatable representation for histograms with bounded error.
//
// value is the number of observations that fall between lowerBound and upperBound. Observations
// will be spread proportionally over a range of sketch buckets.
//
// lowerBound and upperBound specify the range of observations counted by the bucket. To record
// number of observations for a discrete number (e.g. a count itself), use the same value for both
// bounds.
//
// monotonic flag indicates that value increases monotonically between calls, and a separate delta
// for each bucket will be computed. First value for each bucket will not be reported because no
// previous value to compute from, unless flushFirstValue is supplied (e.g. if caller knows that the
// histogram started from zero recently).
func (s *checkSender) HistogramBucket(metric string, value int64, lowerBound, upperBound float64, monotonic bool, hostname string, tags []string, flushFirstValue bool) {
	s.sendHistogramBucket(metric, value, lowerBound, upperBound, monotonic, hostname, tags, flushFirstValue, true)
}

// OpenmetricsBucket should be called to directly send raw buckets to be submitted as distribution metrics.
// It assumes a single bucket per (metric name, tags) context, as produced by Openmetrics/Prometheus
// integrations that encode bucket bounds in the `lower_bound` tag.
func (s *checkSender) OpenmetricsBucket(metric string, value int64, lowerBound, upperBound float64, monotonic bool, hostname string, tags []string, flushFirstValue bool) {
	s.sendHistogramBucket(metric, value, lowerBound, upperBound, monotonic, hostname, tags, flushFirstValue, false)
}

func (s *checkSender) sendHistogramBucket(metric string, value int64, lowerBound, upperBound float64, monotonic bool, hostname string, tags []string, flushFirstValue, multipleBuckets bool) {
	tags = append(tags, s.checkTags...)
	// add infra tags only for metrics (same as sendMetricSample)
	tags = s.infraTagger.AppendTags(tags)

	if log.ShouldLog(log.TraceLvl) {
		log.Tracef(
			"Histogram Bucket %s submitted: %v [%f-%f] monotonic: %v for host %s tags: %v",
			metric,
			value,
			lowerBound,
			upperBound,
			monotonic,
			hostname,
			tags,
		)
	}

	histogramBucket := &metrics.HistogramBucket{
		Name:            metric,
		Value:           value,
		LowerBound:      lowerBound,
		UpperBound:      upperBound,
		Monotonic:       monotonic,
		Host:            hostname,
		Tags:            tags,
		Timestamp:       timeNowNano(),
		FlushFirstValue: flushFirstValue,
		MultipleBuckets: multipleBuckets,
		Source:          s.metricSource,
	}

	if hostname == "" && !s.defaultHostnameDisabled {
		histogramBucket.Host = s.defaultHostname
	}

	s.itemsOut <- &senderHistogramBucket{s.id, histogramBucket}

	s.statsLock.Lock()
	s.metricStats.HistogramBuckets++
	s.statsLock.Unlock()
}

// Historate should be used to create a histogram metric for "rate" like metrics.
// Warning this doesn't use the harmonic mean, beware of what it means when using it.
func (s *checkSender) Historate(metric string, value float64, hostname string, tags []string) {
	s.sendMetricSample(metric, value, hostname, tags, metrics.HistorateType, false, false, 0)
}

func (s *checkSender) Distribution(metric string, value float64, hostname string, tags []string) {
	s.sendMetricSample(metric, value, hostname, tags, metrics.DistributionType, false, false, 0)
}

// GaugeWithTimestamp reports a new gauge value to the intake with the given timestamp.
// Gauge time series measure a simple value over time.
// Unlike Gauge(), each submitted value will be passed to the intake as is, without aggregation. Each time series can have only one value per timestamp.
// The timestamp is in seconds since epoch (accepts fractional seconds)
func (s *checkSender) GaugeWithTimestamp(metric string, value float64, hostname string, tags []string, timestamp float64) error {
	if timestamp <= 0 {
		return errors.New("invalid timestamp")
	}
	s.sendMetricSample(metric, value, hostname, tags, metrics.GaugeWithTimestampType, false, false, timestamp)
	return nil
}

// CountWithTimestamp reports a new count value to the intake with the given timestamp.
// Count time series measure how many times something happened in some time period.
// Unlike Count(), each submitted value will be passed to the intake as is, without aggregation. Each time series can have only one value per timestamp.
// The timestamp is in seconds since epoch (accepts fractional seconds)
func (s *checkSender) CountWithTimestamp(metric string, value float64, hostname string, tags []string, timestamp float64) error {
	if timestamp <= 0 {
		return errors.New("invalid timestamp")
	}
	s.sendMetricSample(metric, value, hostname, tags, metrics.CountWithTimestampType, false, false, timestamp)
	return nil
}

// SendRawServiceCheck sends the raw service check
// Useful for testing - submitting precomputed service check.
func (s *checkSender) SendRawServiceCheck(sc *servicecheck.ServiceCheck) {
	s.serviceCheckOut <- *sc
}

// ServiceCheck submits a service check
func (s *checkSender) ServiceCheck(checkName string, status servicecheck.ServiceCheckStatus, hostname string, tags []string, message string) {
	if log.ShouldLog(log.TraceLvl) {
		log.Trace("Service check submitted: ", checkName, ": ", status.String(), " for hostname: ", hostname, " tags: ", tags)
	}
	serviceCheck := servicecheck.ServiceCheck{
		CheckName: checkName,
		Status:    status,
		Host:      hostname,
		Ts:        time.Now().Unix(),
		Tags:      append(tags, s.checkTags...),
		Message:   message,
	}

	if hostname == "" && !s.defaultHostnameDisabled {
		serviceCheck.Host = s.defaultHostname
	}

	s.serviceCheckOut <- serviceCheck

	s.statsLock.Lock()
	s.metricStats.ServiceChecks++
	s.statsLock.Unlock()
}

// Event submits an event
func (s *checkSender) Event(e event.Event) {
	e.Tags = append(e.Tags, s.checkTags...)
	e.Tags = append(e.Tags, s.infraModeEventTags...)

	if log.ShouldLog(log.TraceLvl) {
		log.Trace("Event submitted: ", e.Title, " for hostname: ", e.Host, " tags: ", e.Tags)
	}

	if e.Host == "" && !s.defaultHostnameDisabled {
		e.Host = s.defaultHostname
	}

	s.eventOut <- e

	s.statsLock.Lock()
	s.metricStats.Events++
	s.statsLock.Unlock()
}

// Event submits an event
func (s *checkSender) EventPlatformEvent(rawEvent []byte, eventType string) {
	s.eventPlatformOut <- senderEventPlatformEvent{
		id:        s.id,
		rawEvent:  rawEvent,
		eventType: eventType,
	}
	s.statsLock.Lock()
	defer s.statsLock.Unlock()
	s.metricStats.EventPlatformEvents[eventType] = s.metricStats.EventPlatformEvents[eventType] + 1
}

// TryEventPlatformEvent submits an event platform event without blocking and reports whether it was accepted.
// genresources events are sent straight to the forwarder from the caller's goroutine, so a full pipeline
// is reported to the check (which can retry) instead of being dropped in the aggregator loop.
// Other event types go through EventPlatformEvent and always return nil.
func (s *checkSender) TryEventPlatformEvent(rawEvent []byte, eventType string) error {
	if eventType != eventplatform.EventTypeGenResources || s.eventPlatformForwarder == nil {
		s.EventPlatformEvent(rawEvent, eventType)
		return nil
	}
	err := errors.New("event platform forwarder not initialized")
	if forwarder, found := s.eventPlatformForwarder.Get(); found {
		err = forwarder.SendEventPlatformEvent(message.NewMessage(rawEvent, nil, "", 0), eventType)
	}
	if errors.Is(err, eventplatform.ErrPipelineFull) {
		// Not lost yet: the caller is expected to retry. Count it apart from errors.
		aggregatorEventPlatformEventsFull.Add(eventType, 1)
		return err
	}
	tlmProcessed.Inc("", eventType)
	aggregatorEventPlatformEvents.Add(eventType, 1)
	state := stateOk
	if err != nil {
		state = stateError
		aggregatorEventPlatformEventsErrors.Add(eventType, 1)
		log.Debugf("error submitting event platform event: %s", err)
	}
	tlmFlush.Add(1, eventType, state)
	s.statsLock.Lock()
	s.metricStats.EventPlatformEvents[eventType]++
	s.statsLock.Unlock()
	return err
}

// OrchestratorMetadata submit orchestrator metadata messages
func (s *checkSender) OrchestratorMetadata(msgs []types.ProcessMessageBody, clusterID string, nodeType int) {
	om := senderOrchestratorMetadata{
		msgs:        msgs,
		clusterID:   clusterID,
		payloadType: nodeType,
	}
	s.orchestratorMetadataOut <- om
}

func (s *checkSender) OrchestratorManifest(msgs []types.ProcessMessageBody, clusterID string) {
	om := senderOrchestratorManifest{
		msgs:      msgs,
		clusterID: clusterID,
	}
	s.orchestratorManifestOut <- om
}

func (sp *checkSenderPool) getSender(id checkid.ID) (sender.Sender, error) {
	sp.m.Lock()
	defer sp.m.Unlock()

	if sender, ok := sp.senders[id]; ok {
		return sender, nil
	}
	return nil, errors.New("Sender not found")
}

func (sp *checkSenderPool) mkSender(id checkid.ID) (sender.Sender, error) {
	sp.m.Lock()
	defer sp.m.Unlock()

	err := sp.agg.registerSender(id)
	sender := newCheckSender(
		id,
		sp.agg.hostname,
		sp.agg.checkItems,
		sp.agg.serviceCheckIn,
		sp.agg.eventIn,
		sp.agg.orchestratorMetadataIn,
		sp.agg.orchestratorManifestIn,
		sp.agg.eventPlatformIn,
	)
	sender.eventPlatformForwarder = sp.agg.eventPlatformForwarder
	sp.senders[id] = sender
	return sender, err
}

func (sp *checkSenderPool) setSender(sender sender.Sender, id checkid.ID) error {
	sp.m.Lock()
	defer sp.m.Unlock()

	if _, ok := sp.senders[id]; ok {
		sp.agg.deregisterSender(id)
	}
	err := sp.agg.registerSender(id)
	sp.senders[id] = sender

	return err
}

func (sp *checkSenderPool) removeSender(id checkid.ID) {
	sp.m.Lock()
	defer sp.m.Unlock()

	delete(sp.senders, id)
	sp.agg.deregisterSender(id)
}
