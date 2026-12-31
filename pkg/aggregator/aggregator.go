// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//nolint:revive // TODO(AML) Fix revive linter
package aggregator

import (
	"errors"
	"expvar"
	"fmt"
	"slices"
	"sync"
	"time"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	filterlist "github.com/DataDog/datadog-agent/comp/filterlist/def"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	haagent "github.com/DataDog/datadog-agent/comp/haagent/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/internal/tags"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/metrics/event"
	"github.com/DataDog/datadog-agent/pkg/metrics/metricname"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/sort"
	"github.com/DataDog/datadog-agent/pkg/version"
)

const (
	// DefaultFlushInterval aggregator default flush interval
	DefaultFlushInterval = 15 * time.Second // flush interval
	bucketSize           = 10               // fixed for now
	// MetricSamplePoolBatchSize is the batch size of the metric sample pool.
	MetricSamplePoolBatchSize = 32
)

// tagsetTlm handles telemetry for large tagsets.
var tagsetTlm *tagsetTelemetry

// Stats stores a statistic from several past flushes allowing computations like median or percentiles
type Stats struct {
	Flushes    [32]int64 // circular buffer of recent flushes stat
	FlushIndex int       // last flush position in circular buffer
	LastFlush  int64     // most recent flush stat, provided for convenience
	Name       string
	m          sync.Mutex
}

var (
	stateOk    = "ok"
	stateError = "error"
)

func (s *Stats) add(stat int64) {
	s.m.Lock()
	defer s.m.Unlock()

	s.FlushIndex = (s.FlushIndex + 1) % 32
	s.Flushes[s.FlushIndex] = stat
	s.LastFlush = stat
}

func (s *Stats) copy() *Stats {
	s.m.Lock()
	defer s.m.Unlock()

	return &Stats{
		Flushes:    s.Flushes,
		FlushIndex: s.FlushIndex,
		LastFlush:  s.LastFlush,
		Name:       s.Name,
	}
}

// flushTelemetryNames maps the expvar names of the flush stats (aggregator/Flush/<name> and
// aggregator/FlushCount/<name>) to the snake_case value used for the flush_type label of their
// telemetry counterparts.
var flushTelemetryNames = map[string]string{
	// Flush times.
	"ChecksMetricSampleFlushTime": "checks_metric_sample",
	"ServiceCheckFlushTime":       "service_check",
	"EventFlushTime":              "event",
	"MainFlushTime":               "main",
	"MetricSketchFlushTime":       "metric_sketch",
	"ManifestsTime":               "manifests",
	// Flush counts.
	"ServiceChecks": "service_checks",
	"Series":        "series",
	"Events":        "events",
	"Sketches":      "sketches",
	"Manifests":     "manifests",
}

func newFlushTimeStats(name string) {
	flushTimeStats[name] = &Stats{Name: name, FlushIndex: -1}
}

func addFlushTime(name string, value int64) {
	flushTimeStats[name].add(value)
	if flushType, ok := flushTelemetryNames[name]; ok {
		tlmFlushTime.Set(float64(value), flushType)
	}
}

func newFlushCountStats(name string) {
	flushCountStats[name] = &Stats{Name: name, FlushIndex: -1}
}

func addFlushCount(name string, value int64) {
	flushCountStats[name].add(value)
	if flushType, ok := flushTelemetryNames[name]; ok {
		tlmFlushCount.Set(float64(value), flushType)
	}
}

func expStatsMap(statsMap map[string]*Stats) func() interface{} {
	return func() interface{} {
		res := make(map[string]*Stats, len(statsMap))
		for k, v := range statsMap {
			res[k] = v.copy()
		}
		return res
	}
}

func expMetricTags() interface{} {
	return tagsetTlm.exp()
}

func timeNowNano() float64 {
	return float64(time.Now().UnixNano()) / float64(time.Second) // Unix time with nanosecond precision
}

var (
	aggregatorExpvars = expvar.NewMap("aggregator")
	flushTimeStats    = make(map[string]*Stats)
	flushCountStats   = make(map[string]*Stats)

	aggregatorSeriesFlushed                    = expvar.Int{}
	aggregatorSeriesFlushErrors                = expvar.Int{}
	aggregatorServiceCheckFlushErrors          = expvar.Int{}
	aggregatorServiceCheckFlushed              = expvar.Int{}
	aggregatorSketchesFlushErrors              = expvar.Int{}
	aggregatorSketchesFlushed                  = expvar.Int{}
	aggregatorEventsFlushErrors                = expvar.Int{}
	aggregatorEventsFlushed                    = expvar.Int{}
	aggregatorNumberOfFlush                    = expvar.Int{}
	aggregatorDogstatsdMetricSample            = expvar.Int{}
	aggregatorChecksMetricSample               = expvar.Int{}
	aggregatorCheckHistogramBucketMetricSample = expvar.Int{}
	aggregatorServiceCheck                     = expvar.Int{}
	aggregatorEvent                            = expvar.Int{}
	aggregatorOrchestratorMetadata             = expvar.Int{}
	aggregatorOrchestratorMetadataErrors       = expvar.Int{}
	aggregatorOrchestratorManifests            = expvar.Int{}
	aggregatorOrchestratorManifestsErrors      = expvar.Int{}
	aggregatorDogstatsdContexts                = expvar.Int{}
	aggregatorDogstatsdContextsByMtype         = []expvar.Int{}
	aggregatorEventPlatformEvents              = expvar.Map{}
	aggregatorEventPlatformEventsErrors        = expvar.Map{}

	tlmFlush = telemetryimpl.GetCompatComponent().NewCounter("aggregator", "flush",
		[]string{"data_type", "state"}, "Number of metrics/service checks/events flushed")
	tlmFlushTime = telemetryimpl.GetCompatComponent().NewGauge("aggregator", "flush_time",
		[]string{"flush_type"}, "Duration in nanoseconds of the last flush, by flush type")
	tlmFlushCount = telemetryimpl.GetCompatComponent().NewGauge("aggregator", "flush_count",
		[]string{"flush_type"}, "Number of items handled by the last flush, by flush type")
	tlmNumberOfFlush = telemetryimpl.GetCompatComponent().NewSimpleCounter("aggregator", "number_of_flush",
		"Number of flushes done by the aggregator")

	tlmChannelSize = telemetryimpl.GetCompatComponent().NewGauge("aggregator", "channel_size",
		[]string{"shard"}, "Size of the aggregator channel")
	tlmProcessed = telemetryimpl.GetCompatComponent().NewCounter("aggregator", "processed",
		[]string{"shard", "data_type"}, "Amount of metrics/services_checks/events processed by the aggregator")
	tlmProcessedMetrics         = tlmProcessed.WithValues("", "metrics")
	tlmProcessedHistogramBucket = tlmProcessed.WithValues("", "histogram_bucket")
	tlmDogstatsdTimeBuckets     = telemetryimpl.GetCompatComponent().NewGauge("aggregator", "dogstatsd_time_buckets",
		[]string{"shard"}, "Number of time buckets in the dogstatsd sampler")
	tlmDogstatsdContexts = telemetryimpl.GetCompatComponent().NewGauge("aggregator", "dogstatsd_contexts",
		[]string{"shard"}, "Count the number of dogstatsd contexts in the aggregator")
	tlmDogstatsdContextsByMtype = telemetryimpl.GetCompatComponent().NewGauge("aggregator", "dogstatsd_contexts_by_mtype",
		[]string{"shard", "metric_type"}, "Count the number of dogstatsd contexts in the aggregator, by metric type")
	tlmDogstatsdContextsBytesByMtype = telemetryimpl.GetCompatComponent().NewGauge("aggregator", "dogstatsd_contexts_bytes_by_mtype",
		[]string{"shard", "metric_type", tags.BytesKindTelemetryKey}, "Estimated count of bytes taken by contexts in the aggregator, by metric type")
	tlmDogstatsdTypeMismatch = telemetryimpl.GetCompatComponent().NewSimpleCounter("aggregator", "dogstatsd_type_mismatch", "Count of dogstatsd samples whose metric type differs from the existing metric for their context")
	// Dogstatsd doesn't use metric types that have isStateful()==true, so we don't have telemetry metrics related to that (Total/Stateful/Stateless).
	dogstatsdAddSampleTelemetry = &metrics.AddSampleTelemetry{TypeMismatch: tlmDogstatsdTypeMismatch}
	tlmDogstatsdFilteredMetrics = telemetryimpl.GetCompatComponent().NewSimpleCounter("aggregator", "dogstatsd_filtered_metrics", "How many metrics were filtered in the time samplers")
	tlmChecksFilteredMetrics    = telemetryimpl.GetCompatComponent().NewSimpleCounter("aggregator", "checks_filtered_metrics", "How many metrics were filtered in the check samplers")
	tlmFilteredTags             = telemetryimpl.GetCompatComponent().NewSimpleCounter("aggregator", "filtered_tags", "How many tags were filtered from a metric sample")
	tlmFilteredTagsCacheHit     = telemetryimpl.GetCompatComponent().NewSimpleCounter("aggregator", "filtered_tags_cache_hit", "How many times we hit the cache on filtering tags")
	tlmFilteredTagsCacheMiss    = telemetryimpl.GetCompatComponent().NewSimpleCounter("aggregator", "filtered_tags_cache_miss", "How many times we missed the cache on filtering tags")
	tlmFilteredTagsCacheEvict   = telemetryimpl.GetCompatComponent().NewSimpleCounter("aggregator", "filtered_tags_cache_evict", "How many times an entry was evicted from the tag filter cache")
	tlmChecksContexts           = telemetryimpl.GetCompatComponent().NewGauge("aggregator", "checks_contexts",
		[]string{"shard"}, "Count the number of checks contexts in the check aggregator")
	tlmChecksContextsByMtype = telemetryimpl.GetCompatComponent().NewGauge("aggregator", "checks_contexts_by_mtype",
		[]string{"shard", "metric_type"}, "Count the number of checks contexts in the check aggregator, by metric type")
	tlmChecksContextsBytesByMtype = telemetryimpl.GetCompatComponent().NewGauge("aggregator", "checks_contexts_bytes_by_mtype",
		[]string{"shard", "metric_type", tags.BytesKindTelemetryKey}, "Estimated count of bytes taken by contexts in the check aggregator, by metric type")

	// Hold series to be added to aggregated series on each flush
	recurrentSeries     metrics.Series
	recurrentSeriesLock sync.Mutex
)

func init() {
	newFlushTimeStats("ChecksMetricSampleFlushTime")
	newFlushTimeStats("ServiceCheckFlushTime")
	newFlushTimeStats("EventFlushTime")
	newFlushTimeStats("MainFlushTime")
	newFlushTimeStats("MetricSketchFlushTime")
	newFlushTimeStats("ManifestsTime")
	aggregatorExpvars.Set("Flush", expvar.Func(expStatsMap(flushTimeStats)))

	newFlushCountStats("ServiceChecks")
	newFlushCountStats("Series")
	newFlushCountStats("Events")
	newFlushCountStats("Sketches")
	newFlushCountStats("Manifests")
	aggregatorExpvars.Set("FlushCount", expvar.Func(expStatsMap(flushCountStats)))

	aggregatorExpvars.Set("SeriesFlushed", &aggregatorSeriesFlushed)
	aggregatorExpvars.Set("SeriesFlushErrors", &aggregatorSeriesFlushErrors)
	aggregatorExpvars.Set("ServiceCheckFlushErrors", &aggregatorServiceCheckFlushErrors)
	aggregatorExpvars.Set("ServiceCheckFlushed", &aggregatorServiceCheckFlushed)
	aggregatorExpvars.Set("SketchesFlushErrors", &aggregatorSketchesFlushErrors)
	aggregatorExpvars.Set("SketchesFlushed", &aggregatorSketchesFlushed)
	aggregatorExpvars.Set("EventsFlushErrors", &aggregatorEventsFlushErrors)
	aggregatorExpvars.Set("EventsFlushed", &aggregatorEventsFlushed)
	aggregatorExpvars.Set("NumberOfFlush", &aggregatorNumberOfFlush)
	aggregatorExpvars.Set("DogstatsdMetricSample", &aggregatorDogstatsdMetricSample)
	aggregatorExpvars.Set("ChecksMetricSample", &aggregatorChecksMetricSample)
	aggregatorExpvars.Set("ChecksHistogramBucketMetricSample", &aggregatorCheckHistogramBucketMetricSample)
	aggregatorExpvars.Set("ServiceCheck", &aggregatorServiceCheck)
	aggregatorExpvars.Set("Event", &aggregatorEvent)
	aggregatorExpvars.Set("OrchestratorMetadata", &aggregatorOrchestratorMetadata)
	aggregatorExpvars.Set("OrchestratorMetadataErrors", &aggregatorOrchestratorMetadataErrors)
	aggregatorExpvars.Set("OrchestratorManifests", &aggregatorOrchestratorManifests)
	aggregatorExpvars.Set("OrchestratorManifestsErrors", &aggregatorOrchestratorManifestsErrors)
	aggregatorExpvars.Set("DogstatsdContexts", &aggregatorDogstatsdContexts)
	aggregatorExpvars.Set("EventPlatformEvents", &aggregatorEventPlatformEvents)
	aggregatorExpvars.Set("EventPlatformEventsErrors", &aggregatorEventPlatformEventsErrors)

	contextsByMtypeMap := expvar.Map{}
	aggregatorDogstatsdContextsByMtype = make([]expvar.Int, int(metrics.NumMetricTypes))
	for i := range int(metrics.NumMetricTypes) {
		mtype := metrics.MetricType(i).String()
		aggregatorDogstatsdContextsByMtype[i] = expvar.Int{}
		contextsByMtypeMap.Set(mtype, &aggregatorDogstatsdContextsByMtype[i])
	}
	aggregatorExpvars.Set("DogstatsdContextsByMtype", &contextsByMtypeMap)

	tagsetTlm = newTagsetTelemetry([]uint64{90, 100})

	aggregatorExpvars.Set("MetricTags", expvar.Func(expMetricTags))
}

// BufferedAggregator aggregates metrics in buckets for dogstatsd Metrics
type BufferedAggregator struct {
	bufferedServiceCheckIn chan []*servicecheck.ServiceCheck
	bufferedEventIn        chan []*event.Event

	eventIn        chan event.Event
	serviceCheckIn chan servicecheck.ServiceCheck

	checkItems             chan senderItem
	orchestratorMetadataIn chan senderOrchestratorMetadata
	orchestratorManifestIn chan senderOrchestratorManifest
	eventPlatformIn        chan senderEventPlatformEvent

	// metricSamplePool is a pool of slices of metric sample to avoid allocations.
	// Used by the Dogstatsd Batcher.
	MetricSamplePool *metrics.MetricSamplePool

	tagsStore              *tags.Store
	checkSamplers          map[checkid.ID]*CheckSampler
	filteredIdentities     *filteredIdentityTable
	checkOutputMerger      *checkOutputMerger
	tagFilterEnabled       bool
	serviceChecks          servicecheck.ServiceChecks
	events                 event.Events
	manifests              []*senderOrchestratorManifest
	flushInterval          time.Duration
	mu                     sync.Mutex // to protect the checkSamplers field
	flushMutex             sync.Mutex // to start multiple flushes in parallel
	serializer             serializer.MetricSerializer
	eventPlatformForwarder eventplatform.Component
	haAgent                haagent.Component
	configID               string
	hostname               string
	flushChan              chan flushTrigger

	stopChan  chan chan struct{}
	health    *health.Handle
	agentName string // Name of the agent for telemetry metrics

	tlmContainerTagsEnabled     bool                                         // Whether we should call the tagger to tag agent telemetry metrics
	agentTags                   func(types.TagCardinality) ([]string, error) // This function gets the agent tags from the tagger (defined as a struct field to ease testing)
	globalTags                  func(types.TagCardinality) ([]string, error) // This function gets global tags from the tagger when host tags are not available
	tagger                      tagger.Component
	flushAndSerializeInParallel FlushAndSerializeInParallel

	// observerHandle is set at startup and copied into newly created CheckSamplers.
	observerHandle observer.Handle

	// periodicFlushChecks holds the names of the checks whose CheckSamplers commit on every flush.
	periodicFlushChecks map[string]struct{}

	// use this chan to trigger a filterList reconfiguration
	filterListChan  chan metricname.Matcher
	flushFilterList metricname.Matcher

	tagFilterListChan chan metricname.TagMatcher
	tagFilterList     metricname.TagMatcher
}

// FlushAndSerializeInParallel contains options for flushing metrics and serializing in parallel.
type FlushAndSerializeInParallel struct {
	ChannelSize int
	BufferSize  int
}

// NewFlushAndSerializeInParallel creates a new instance of FlushAndSerializeInParallel.
func NewFlushAndSerializeInParallel(config model.Config) FlushAndSerializeInParallel {
	return FlushAndSerializeInParallel{
		BufferSize:  config.GetInt("aggregator_flush_metrics_and_serialize_in_parallel_buffer_size"),
		ChannelSize: config.GetInt("aggregator_flush_metrics_and_serialize_in_parallel_chan_size"),
	}
}

// NewBufferedAggregator instantiates a BufferedAggregator
func NewBufferedAggregator(s serializer.MetricSerializer, eventPlatformForwarder eventplatform.Component, haAgent haagent.Component, tagger tagger.Component, hostname string, flushInterval time.Duration, filterList filterlist.Component) *BufferedAggregator {
	bufferSize := pkgconfigsetup.Datadog().GetInt("aggregator_buffer_size")

	agentName := flavor.GetFlavor()
	if pkgconfigsetup.Datadog().GetBool("heroku_dyno") {
		// Override the agentName if this Agent is configured to report as Heroku Dyno
		agentName = flavor.HerokuAgent
	}

	if pkgconfigsetup.Datadog().GetBool("djm_config.enabled") {
		AddRecurrentSeries(&metrics.Serie{
			Name:   "datadog.djm.agent_host",
			Points: []metrics.Point{{Value: 1.0}},
			MType:  metrics.APIGaugeType,
		})
	}

	// configID can only change on agent restart, and will only change if the configuration applied by Fleet Automation changes
	configID := pkgconfigsetup.Datadog().GetString("config_id")

	tagsStore := tags.NewStore("aggregator")

	aggregator := &BufferedAggregator{
		bufferedServiceCheckIn: make(chan []*servicecheck.ServiceCheck, bufferSize),
		bufferedEventIn:        make(chan []*event.Event, bufferSize),

		serviceCheckIn: make(chan servicecheck.ServiceCheck, bufferSize),
		eventIn:        make(chan event.Event, bufferSize),

		checkItems: make(chan senderItem, bufferSize),

		orchestratorMetadataIn: make(chan senderOrchestratorMetadata, bufferSize),
		orchestratorManifestIn: make(chan senderOrchestratorManifest, bufferSize),
		eventPlatformIn:        make(chan senderEventPlatformEvent, bufferSize),

		tagsStore:                   tagsStore,
		checkSamplers:               make(map[checkid.ID]*CheckSampler),
		filteredIdentities:          newFilteredIdentityTable(),
		checkOutputMerger:           newCheckOutputMerger(),
		tagFilterEnabled:            tagFilterEnabled(pkgconfigsetup.Datadog()),
		flushInterval:               flushInterval,
		serializer:                  s,
		eventPlatformForwarder:      eventPlatformForwarder,
		haAgent:                     haAgent,
		configID:                    configID,
		hostname:                    hostname,
		flushChan:                   make(chan flushTrigger),
		stopChan:                    make(chan chan struct{}),
		health:                      health.RegisterLiveness("aggregator"),
		agentName:                   agentName,
		tlmContainerTagsEnabled:     pkgconfigsetup.Datadog().GetBool("basic_telemetry_add_container_tags"),
		agentTags:                   tagger.AgentTags,
		globalTags:                  tagger.GlobalTags,
		tagger:                      tagger,
		flushAndSerializeInParallel: NewFlushAndSerializeInParallel(pkgconfigsetup.Datadog()),
		periodicFlushChecks:         newPeriodicFlushChecks(pkgconfigsetup.Datadog().GetStringSlice("check_sampler_periodic_flush_checks")),

		filterListChan:    make(chan metricname.Matcher),
		flushFilterList:   filterList.GetMetricFilterList(),
		tagFilterListChan: make(chan metricname.TagMatcher),
		tagFilterList:     filterList.GetTagFilterList(),
	}

	return aggregator
}

func (agg *BufferedAggregator) addOrchestratorManifest(manifests *senderOrchestratorManifest) {
	agg.manifests = append(agg.manifests, manifests)
}

// getOrchestratorManifests grabs the manifests from the queue and clears it
func (agg *BufferedAggregator) getOrchestratorManifests() []*senderOrchestratorManifest {
	agg.mu.Lock()
	defer agg.mu.Unlock()
	manifests := agg.manifests
	agg.manifests = nil
	return manifests
}

func (agg *BufferedAggregator) sendOrchestratorManifests(start time.Time, senderManifests []*senderOrchestratorManifest) {
	for _, senderManifest := range senderManifests {
		err := agg.serializer.SendOrchestratorManifests(
			senderManifest.msgs,
			agg.hostname,
			senderManifest.clusterID,
		)
		if err != nil {
			log.Warnf("Error flushing events: %v", err)
			aggregatorOrchestratorMetadataErrors.Add(1)
		}
		aggregatorOrchestratorManifests.Add(1)
		addFlushTime("ManifestsTime", int64(time.Since(start)))

	}
}

// flushOrchestratorManifests serializes and forwards events in a separate goroutine
func (agg *BufferedAggregator) flushOrchestratorManifests(start time.Time, waitForSerializer bool) {
	manifests := agg.getOrchestratorManifests()
	if len(manifests) == 0 {
		return
	}
	addFlushCount("Manifests", int64(len(manifests)))

	if waitForSerializer {
		agg.sendOrchestratorManifests(start, manifests)
	} else {
		go agg.sendOrchestratorManifests(start, manifests)
	}
}

// AddRecurrentSeries adds a serie to the series that are sent at every flush
func AddRecurrentSeries(newSerie *metrics.Serie) {
	recurrentSeriesLock.Lock()
	defer recurrentSeriesLock.Unlock()
	recurrentSeries = append(recurrentSeries, newSerie)
}

// IsInputQueueEmpty returns true if every input channel for the aggregator are
// empty. This is mainly useful for tests and benchmark
func (agg *BufferedAggregator) IsInputQueueEmpty() bool {
	return len(agg.checkItems)+len(agg.serviceCheckIn)+len(agg.eventIn)+len(agg.eventPlatformIn) == 0
}

// GetBufferedChannels returns a channel which can be subsequently used to send Event or ServiceCheck.
func (agg *BufferedAggregator) GetBufferedChannels() (chan []*event.Event, chan []*servicecheck.ServiceCheck) {
	return agg.bufferedEventIn, agg.bufferedServiceCheckIn
}

// GetEventPlatformForwarder returns a event platform forwarder
func (agg *BufferedAggregator) GetEventPlatformForwarder() (eventplatform.Forwarder, error) {
	forwarder, found := agg.eventPlatformForwarder.Get()
	if !found {
		return nil, errors.New("event platform forwarder not initialized")
	}
	return forwarder, nil
}

func (agg *BufferedAggregator) registerSender(id checkid.ID) error {
	agg.checkItems <- &registerSampler{id}
	return nil
}

func (agg *BufferedAggregator) deregisterSender(id checkid.ID) {
	// Use the same channel as metrics, so that the drop happens only
	// after we handle all the metrics sent so far.
	agg.checkItems <- &deregisterSampler{id}
}

func (agg *BufferedAggregator) handleSenderSample(ss senderMetricSample) {
	agg.mu.Lock()
	defer agg.mu.Unlock()

	aggregatorChecksMetricSample.Add(1)
	tlmProcessedMetrics.Inc()

	if checkSampler, ok := agg.checkSamplers[ss.id]; ok {
		if ss.commit {
			checkSampler.commit(timeNowNano(), &agg.flushFilterList)
		} else {
			ss.metricSample.Tags = sort.UniqInPlace(ss.metricSample.Tags)
			checkSampler.addSample(ss.metricSample, agg.tagFilterList)
		}
	} else {
		log.Debugf("CheckSampler with ID '%s' doesn't exist, can't handle senderMetricSample", ss.id)
	}
}

func (agg *BufferedAggregator) handleSenderBucket(checkBucket senderHistogramBucket) {
	agg.mu.Lock()
	defer agg.mu.Unlock()

	aggregatorCheckHistogramBucketMetricSample.Add(1)
	tlmProcessedHistogramBucket.Inc()

	if checkSampler, ok := agg.checkSamplers[checkBucket.id]; ok {
		checkBucket.bucket.Tags = sort.UniqInPlace(checkBucket.bucket.Tags)
		checkSampler.addBucket(checkBucket.bucket, agg.tagFilterList)
	} else {
		log.Debugf("CheckSampler with ID '%s' doesn't exist, can't handle histogram bucket", checkBucket.id)
	}
}

func (agg *BufferedAggregator) handleEventPlatformEvent(event senderEventPlatformEvent) error {
	forwarder, found := agg.eventPlatformForwarder.Get()
	if !found {
		return errors.New("event platform forwarder not initialized")
	}
	m := message.NewMessage(event.rawEvent, nil, "", 0)
	// eventPlatformForwarder is threadsafe so no locking needed here
	return forwarder.SendEventPlatformEvent(m, event.eventType)
}

// addServiceCheck adds the service check to the slice of current service checks
func (agg *BufferedAggregator) addServiceCheck(sc servicecheck.ServiceCheck) {
	if sc.Ts == 0 {
		sc.Ts = time.Now().Unix()
	}
	tb := tagset.NewHashlessTagsAccumulatorFromSlice(sc.Tags)
	agg.tagger.EnrichTags(tb, sc.OriginInfo)

	tb.SortUniq()
	sc.Tags = tb.Get()

	agg.serviceChecks = append(agg.serviceChecks, &sc)
}

// addEvent adds the event to the slice of current events
func (agg *BufferedAggregator) addEvent(e event.Event) {
	if e.Ts == 0 {
		e.Ts = time.Now().Unix()
	}
	tb := tagset.NewHashlessTagsAccumulatorFromSlice(e.Tags)
	agg.tagger.EnrichTags(tb, e.OriginInfo)

	tb.SortUniq()
	e.Tags = tb.Get()

	agg.events = append(agg.events, &e)
}

// SetObserverHandle sets the observer handle for mirroring check metrics.
// The handle is propagated to newly created CheckSamplers.
func (agg *BufferedAggregator) SetObserverHandle(h observer.Handle) {
	agg.observerHandle = h
}

// GetSeriesAndSketches grabs all the series & sketches from the queue and clears the queue
// The parameter `before` is used as an end interval while retrieving series and sketches
// from the time sampler. Metrics and sketches before this timestamp should be returned.
func (agg *BufferedAggregator) GetSeriesAndSketches(before time.Time) (metrics.Series, metrics.SketchSeriesList) {
	var series metrics.Series
	var sketches metrics.SketchSeriesList
	agg.getSeriesAndSketches(before, &series, &sketches)
	agg.drainCheckOutputs(&series, &sketches)
	return series, sketches
}

// getSeriesAndSketches grabs all the series & sketches from the queue and clears the queue
// The parameter `before` is used as an end interval while retrieving series and sketches
// from the time sampler. Metrics and sketches before this timestamp should be returned.
// Check output that merges across sources goes to the check output merger instead.
func (agg *BufferedAggregator) getSeriesAndSketches(
	_ time.Time,
	seriesSink metrics.SerieSink,
	sketchesSink metrics.SketchesSink,
) {
	agg.mu.Lock()
	defer agg.mu.Unlock()

	//nolint:revive // TODO(AML) Fix revive linter
	for checkId, checkSampler := range agg.checkSamplers {
		checkSeries, sketches := checkSampler.flush()
		for _, s := range checkSeries {
			seriesSink.Append(s)
		}

		for _, sk := range sketches {
			sketchesSink.Append(sk)
		}

		mergeableSeries, mergeableSketches := checkSampler.flushMergeable()
		agg.checkOutputMerger.mergeSeries(mergeableSeries)
		agg.checkOutputMerger.mergeSketches(mergeableSketches)

		if checkSampler.deregistered {
			checkSampler.release()
			delete(agg.checkSamplers, checkId)
		}
	}
}

func updateSerieTelemetry(start time.Time, serieCount uint64, err error) {
	state := stateOk
	if err != nil {
		log.Warnf("Error flushing series: %v", err)
		aggregatorSeriesFlushErrors.Add(1)
		state = stateError
	}
	// NOTE(remy): that's historical but this one actually contains both metric series + dsd series
	addFlushTime("ChecksMetricSampleFlushTime", int64(time.Since(start)))
	aggregatorSeriesFlushed.Add(int64(serieCount))
	tlmFlush.Add(float64(serieCount), "series", state)
}

func updateSketchTelemetry(start time.Time, sketchesCount uint64, err error) {
	state := stateOk
	if err != nil {
		log.Warnf("Error flushing sketch: %v", err)
		aggregatorSketchesFlushErrors.Add(1)
		state = stateError
	}
	addFlushTime("MetricSketchFlushTime", int64(time.Since(start)))
	aggregatorSketchesFlushed.Add(int64(sketchesCount))
	tlmFlush.Add(float64(sketchesCount), "sketches", state)
}

func (agg *BufferedAggregator) appendDefaultSeries(start time.Time, series metrics.SerieSink) {
	recurrentSeriesLock.Lock()
	// Adding recurrentSeries to the flushed ones
	for _, extra := range recurrentSeries {
		if extra.Host == "" {
			extra.Host = agg.hostname
		}
		if extra.SourceTypeName == "" {
			extra.SourceTypeName = "System"
		}

		tags := tagset.CombineCompositeTagsAndSlice(extra.Tags, agg.tags(false))
		newSerie := &metrics.Serie{
			Name:           extra.Name,
			Tags:           tags,
			Host:           extra.Host,
			MType:          extra.MType,
			SourceTypeName: extra.SourceTypeName,
		}

		// Updating Ts for every points
		updatedPoints := []metrics.Point{}
		for _, point := range extra.Points {
			updatedPoints = append(updatedPoints,
				metrics.Point{
					Value: point.Value,
					Ts:    float64(start.Unix()),
				})
		}
		newSerie.Points = updatedPoints
		series.Append(newSerie)
	}
	recurrentSeriesLock.Unlock()

	// Send along a metric that showcases that this Agent is running (internally, in backend,
	// a `datadog.`-prefixed metric allows identifying this host as an Agent host, used for dogbone icon)
	series.Append(&metrics.Serie{
		Name:           fmt.Sprintf("datadog.%s.running", agg.agentName),
		Points:         []metrics.Point{{Value: 1, Ts: float64(start.Unix())}},
		Tags:           tagset.CompositeTagsFromSlice(slices.Concat(agg.tags(true), agg.configIDTags())),
		Host:           agg.hostname,
		MType:          metrics.APIGaugeType,
		SourceTypeName: "System",
	})

	if agg.haAgent.Enabled() {
		haAgentTags := slices.Concat(agg.tags(false),
			agg.configIDTags(),
			[]string{"ha_agent_state:" + string(agg.haAgent.GetState())},
		)
		// Send along a metric to show if HA Agent is running with ha_agent_state tag.
		// datadog.agent.ha_agent.running is currently used in dashboard to monitor HA Agent state (active/standby)
		// This metric is not intended to be used as replacement for datadog.agent.running
		series.Append(&metrics.Serie{
			Name:           fmt.Sprintf("datadog.%s.ha_agent.running", agg.agentName),
			Points:         []metrics.Point{{Value: float64(1), Ts: float64(start.Unix())}},
			Tags:           tagset.CompositeTagsFromSlice(haAgentTags),
			Host:           agg.hostname,
			MType:          metrics.APIGaugeType,
			SourceTypeName: "System",
		})
	}
}

func (agg *BufferedAggregator) flushSeriesAndSketches(trigger flushTrigger) {
	agg.getSeriesAndSketches(trigger.time, trigger.seriesSink, trigger.sketchesSink)
	if trigger.forceFlushAll || trigger.final {
		agg.drainCheckOutputs(trigger.seriesSink, trigger.sketchesSink)
	} else {
		agg.flushCheckOutputs(trigger.time, trigger.seriesSink, trigger.sketchesSink)
	}
	agg.appendDefaultSeries(trigger.time, trigger.seriesSink)
}

// flushCheckOutputs sends the merged outputs of tag-filtered check metrics from timestamps before the flush, holding
// the others for a later flush.
func (agg *BufferedAggregator) flushCheckOutputs(now time.Time, seriesSink metrics.SerieSink, sketchesSink metrics.SketchesSink) {
	agg.mu.Lock()
	defer agg.mu.Unlock()
	agg.checkOutputMerger.flush(now.Unix(), seriesSink, sketchesSink)
}

// drainCheckOutputs sends every merged output of tag-filtered check metrics, for when no flush follows.
func (agg *BufferedAggregator) drainCheckOutputs(seriesSink metrics.SerieSink, sketchesSink metrics.SketchesSink) {
	agg.mu.Lock()
	defer agg.mu.Unlock()
	agg.checkOutputMerger.drain(seriesSink, sketchesSink)
}

// GetServiceChecks grabs all the service checks from the queue and clears the queue
func (agg *BufferedAggregator) GetServiceChecks() servicecheck.ServiceChecks {
	agg.mu.Lock()
	defer agg.mu.Unlock()
	// Clear the current service check slice
	serviceChecks := agg.serviceChecks
	agg.serviceChecks = nil
	return serviceChecks
}

func (agg *BufferedAggregator) sendServiceChecks(start time.Time, serviceChecks servicecheck.ServiceChecks) {
	log.Debugf("Flushing %d service checks to the forwarder", len(serviceChecks))
	state := stateOk
	if err := agg.serializer.SendServiceChecks(serviceChecks); err != nil {
		log.Warnf("Error flushing service checks: %v", err)
		aggregatorServiceCheckFlushErrors.Add(1)
		state = stateError
	}
	addFlushTime("ServiceCheckFlushTime", int64(time.Since(start)))
	aggregatorServiceCheckFlushed.Add(int64(len(serviceChecks)))
	tlmFlush.Add(float64(len(serviceChecks)), "service_checks", state)
}

func (agg *BufferedAggregator) flushServiceChecks(start time.Time, waitForSerializer bool) {
	// Add a simple service check for the Agent status
	agg.addServiceCheck(servicecheck.ServiceCheck{
		CheckName: fmt.Sprintf("datadog.%s.up", agg.agentName),
		Status:    servicecheck.ServiceCheckOK,
		Tags:      agg.tags(false),
		Host:      agg.hostname,
	})

	serviceChecks := agg.GetServiceChecks()
	addFlushCount("ServiceChecks", int64(len(serviceChecks)))

	// For debug purposes print out all serviceCheck/tag combinations
	if pkgconfigsetup.Datadog().GetBool("log_payloads") {
		log.Debug("Flushing the following Service Checks:")
		for _, sc := range serviceChecks {
			log.Debugf("%s", sc)
		}
	}

	if waitForSerializer {
		agg.sendServiceChecks(start, serviceChecks)
	} else {
		go agg.sendServiceChecks(start, serviceChecks)
	}
}

// GetEvents grabs the events from the queue and clears it
func (agg *BufferedAggregator) GetEvents() event.Events {
	agg.mu.Lock()
	defer agg.mu.Unlock()
	events := agg.events
	agg.events = nil
	return events
}

// GetEventPlatformEvents grabs the event platform events from the queue and clears them.
// Note that this works only if using the 'noop' event platform forwarder
func (agg *BufferedAggregator) GetEventPlatformEvents() map[string][]*message.Message {
	forwarder, found := agg.eventPlatformForwarder.Get()
	if !found {
		return nil
	}
	return forwarder.Purge()
}

func (agg *BufferedAggregator) sendEvents(start time.Time, events event.Events) {
	log.Debugf("Flushing %d events to the forwarder", len(events))
	err := agg.serializer.SendEvents(events)
	state := stateOk
	if err != nil {
		log.Warnf("Error flushing events: %v", err)
		aggregatorEventsFlushErrors.Add(1)
		state = stateError
	}
	addFlushTime("EventFlushTime", int64(time.Since(start)))
	aggregatorEventsFlushed.Add(int64(len(events)))
	tlmFlush.Add(float64(len(events)), "events", state)
}

// flushEvents serializes and forwards events in a separate goroutine
func (agg *BufferedAggregator) flushEvents(start time.Time, waitForSerializer bool) {
	// Serialize and forward in a separate goroutine
	events := agg.GetEvents()
	if len(events) == 0 {
		return
	}
	addFlushCount("Events", int64(len(events)))

	// For debug purposes print out all Event/tag combinations
	if pkgconfigsetup.Datadog().GetBool("log_payloads") {
		log.Debug("Flushing the following Events:")
		for _, event := range events {
			log.Debugf("%s", event)
		}
	}

	if waitForSerializer {
		agg.sendEvents(start, events)
	} else {
		go agg.sendEvents(start, events)
	}
}

// Flush flushes the data contained in the BufferedAggregator into the Forwarder.
// This method can be called from multiple routines.
func (agg *BufferedAggregator) Flush(trigger flushTrigger) {
	agg.flushMutex.Lock()
	defer agg.flushMutex.Unlock()
	agg.commitDecomposableCheckMetrics()
	agg.flushSeriesAndSketches(trigger)
	// notify the triggerer that we're done flushing the series and sketches
	if trigger.blockChan != nil {
		trigger.blockChan <- struct{}{}
	}
	agg.flushServiceChecks(trigger.time, trigger.waitForSerializer)
	agg.flushEvents(trigger.time, trigger.waitForSerializer)
	agg.flushOrchestratorManifests(trigger.time, trigger.waitForSerializer)
	agg.updateChecksTelemetry()
}

// commitDecomposableCheckMetrics commits the decomposable metrics of the checks with periodic
// flush enabled, so that long check runs don't have to hold all their metrics until they finish.
func (agg *BufferedAggregator) commitDecomposableCheckMetrics() {
	if len(agg.periodicFlushChecks) == 0 {
		return
	}

	agg.mu.Lock()
	defer agg.mu.Unlock()

	// Taken under agg.mu like check commit timestamps, so that commits are stamped in the
	// order they run (see CheckSampler.commitDecomposable).
	now := timeNowNano()
	for _, checkSampler := range agg.checkSamplers {
		if checkSampler.periodicFlush {
			checkSampler.commitDecomposable(now, &agg.flushFilterList)
		}
	}
}

func newPeriodicFlushChecks(names []string) map[string]struct{} {
	checks := make(map[string]struct{}, len(names))
	for _, name := range names {
		checks[name] = struct{}{}
	}
	return checks
}

// Stop stops the aggregator, blocking until the run() goroutine exits.
func (agg *BufferedAggregator) Stop() {
	stop := make(chan struct{})
	agg.stopChan <- stop
	<-stop
}

func (agg *BufferedAggregator) handleEvent(e event.Event) {
	aggregatorEvent.Add(1)
	tlmProcessed.Inc("", "events")
	agg.addEvent(e)
}

func (agg *BufferedAggregator) handleEvents(events []*event.Event) {
	aggregatorEvent.Add(int64(len(events)))
	tlmProcessed.Add(float64(len(events)), "", "events")
	for _, e := range events {
		agg.addEvent(*e)
	}
}

func (agg *BufferedAggregator) handleServiceCheck(serviceCheck servicecheck.ServiceCheck) {
	aggregatorServiceCheck.Add(1)
	tlmProcessed.Inc("", "service_checks")
	agg.addServiceCheck(serviceCheck)
}

func (agg *BufferedAggregator) handleServiceChecks(serviceChecks []*servicecheck.ServiceCheck) {
	aggregatorServiceCheck.Add(int64(len(serviceChecks)))
	tlmProcessed.Add(float64(len(serviceChecks)), "", "service_checks")
	for _, serviceCheck := range serviceChecks {
		agg.addServiceCheck(*serviceCheck)
	}
}

// drainQueuedInputs processes the check items, events, service checks and
// orchestrator manifests already queued on the input channels. It only takes what is queued when it is
// called, so it can't be starved by producers that keep sending. Must only be
// called from run(), the channels' sole receiver.
func (agg *BufferedAggregator) drainQueuedInputs() {
	for n := len(agg.checkItems); n > 0; n-- {
		(<-agg.checkItems).handle(agg)
	}
	for n := len(agg.eventIn); n > 0; n-- {
		agg.handleEvent(<-agg.eventIn)
	}
	for n := len(agg.bufferedEventIn); n > 0; n-- {
		agg.handleEvents(<-agg.bufferedEventIn)
	}
	for n := len(agg.serviceCheckIn); n > 0; n-- {
		agg.handleServiceCheck(<-agg.serviceCheckIn)
	}
	for n := len(agg.bufferedServiceCheckIn); n > 0; n-- {
		agg.handleServiceChecks(<-agg.bufferedServiceCheckIn)
	}
	for n := len(agg.orchestratorManifestIn); n > 0; n-- {
		orchestratorManifest := <-agg.orchestratorManifestIn
		agg.addOrchestratorManifest(&orchestratorManifest)
	}
}

func (agg *BufferedAggregator) run() {
	// ensures event platform errors are logged at most once per flush
	aggregatorEventPlatformErrorLogged := false

	for {
		select {
		case stop := <-agg.stopChan:
			log.Info("Stopping aggregator")
			agg.health.Deregister() //nolint:errcheck
			close(stop)
			return
		case trigger := <-agg.flushChan:
			if trigger.final {
				// select picks randomly among ready cases, so inputs already queued
				// could otherwise miss the last flush before shutdown.
				agg.drainQueuedInputs()
			}
			agg.Flush(trigger)

			// Do this here, rather than in the Flush():
			// - make sure Shrink doesn't happen concurrently with sample processing.
			// - we don't need to Shrink() on stop
			agg.tagsStore.Shrink()

			aggregatorEventPlatformErrorLogged = false

		case matcher := <-agg.filterListChan:
			agg.flushFilterList = matcher
		case matcher := <-agg.tagFilterListChan:
			agg.setFilterList(matcher)
		case <-agg.health.C:
		case checkItem := <-agg.checkItems:
			checkItem.handle(agg)
		case event := <-agg.eventIn:
			agg.handleEvent(event)
		case serviceCheck := <-agg.serviceCheckIn:
			agg.handleServiceCheck(serviceCheck)
		case serviceChecks := <-agg.bufferedServiceCheckIn:
			agg.handleServiceChecks(serviceChecks)
		case events := <-agg.bufferedEventIn:
			agg.handleEvents(events)
		case orchestratorMetadata := <-agg.orchestratorMetadataIn:
			aggregatorOrchestratorMetadata.Add(1)
			// each resource has its own payload so we cannot aggregate
			// use a routine to avoid blocking the aggregator
			go func(orchestratorMetadata senderOrchestratorMetadata) {
				err := agg.serializer.SendOrchestratorMetadata(
					orchestratorMetadata.msgs,
					agg.hostname,
					orchestratorMetadata.clusterID,
					orchestratorMetadata.payloadType,
				)
				if err != nil {
					aggregatorOrchestratorMetadataErrors.Add(1)
					log.Errorf("Error submitting orchestrator data: %s", err)
				}
			}(orchestratorMetadata)
		case orchestratorManifest := <-agg.orchestratorManifestIn:
			// each resource send manifests but as it's the same message
			// we can use the aggregator to buffer them
			agg.addOrchestratorManifest(&orchestratorManifest)
		case event := <-agg.eventPlatformIn:
			state := stateOk
			tlmProcessed.Inc("", event.eventType)
			aggregatorEventPlatformEvents.Add(event.eventType, 1)
			err := agg.handleEventPlatformEvent(event)
			if err != nil {
				state = stateError
				aggregatorEventPlatformEventsErrors.Add(event.eventType, 1)
				log.Debugf("error submitting event platform event: %s", err)
				if !aggregatorEventPlatformErrorLogged {
					log.Warnf("Failed to process some event platform events. error='%s' eventCounts=%s errorCounts=%s", err, aggregatorEventPlatformEvents.String(), aggregatorEventPlatformEventsErrors.String())
					aggregatorEventPlatformErrorLogged = true
				}
			}
			tlmFlush.Add(1, event.eventType, state)
		}
	}
}

// setFilterList applies new metric_tag_filterlist rules: check samplers refilter their contexts.
func (agg *BufferedAggregator) setFilterList(matcher metricname.TagMatcher) {
	agg.mu.Lock()
	defer agg.mu.Unlock()
	agg.tagFilterList = matcher
	if !agg.tagFilterEnabled {
		return
	}
	for _, cs := range agg.checkSamplers {
		cs.refilter(matcher)
	}
}

// tags returns the list of tags that should be added to the agent telemetry metrics
// Container agent tags may be missing in the first seconds after agent startup
func (agg *BufferedAggregator) tags(withVersion bool) []string {
	var tags []string

	var err error
	tags, err = agg.globalTags(types.ChecksConfigCardinality)
	if err != nil {
		log.Debugf("Couldn't get Global tags: %v", err)
	}

	if agg.tlmContainerTagsEnabled {
		agentTags, err := agg.agentTags(types.ChecksConfigCardinality)
		if err == nil {
			if tags == nil {
				tags = agentTags
			} else {
				tags = append(tags, agentTags...)
			}
		} else {
			log.Debugf("Couldn't get Agent tags: %v", err)
		}
	}
	if withVersion {
		tags = append(tags, "version:"+version.AgentVersion)
		if version.AgentPackageVersion != "" {
			tags = append(tags, "package_version:"+version.AgentPackageVersion)
		}
	}
	// nil to empty string
	// This is expected by other components/tests
	if tags == nil {
		tags = []string{}
	}
	return tags
}

// configIDTags returns the config_id tag for agent telemetry metrics.
// the result is returned as list of string to ease processing.
func (agg *BufferedAggregator) configIDTags() []string {
	var tag []string
	if agg.configID != "" {
		tag = append(tag, "config_id:"+agg.configID)
	}
	return tag
}

func (agg *BufferedAggregator) updateChecksTelemetry() {
	agg.mu.Lock()
	defer agg.mu.Unlock()

	t := metrics.CheckMetricsTelemetryAccumulator{}
	for _, sampler := range agg.checkSamplers {
		t.VisitCheckMetrics(&sampler.metrics)
	}
	t.Flush()
}

// deregisterSampler is an item sent internally by the aggregator to
// signal that the sender will no longer will be used for a given
// checkid.ID.
//
// 1. A check is unscheduled while running.
//
// 2. Check sends metrics, sketches and eventually a commit, using the
// sender to the senderItems channel.
//
// 3. Check collector calls deregisterSampler() immediately as check's
// Run() completes.
//
// 4. Metrics are still in the channel, we can't drop the
// sampler. Instead we add another message to the channel (this type)
// to indicate that the sampler will no longer be in use once all the
// metrics are handled.
//
// 5. Aggregator handles metrics and the commit message. Sampler now
// contains metrics from the check.
//
// 6. Aggragator handles this message. We can't drop the sender now
// since it still contains metrics from the last run. Instead, we set
// a flag that the sampler can be dropped after the next flush.
//
// 7. Aggregator flushes metrics from the sampler and can now remove
// it: we know for sure that no more metrics will arrive.
type deregisterSampler struct {
	id checkid.ID
}

func (s *deregisterSampler) handle(agg *BufferedAggregator) {
	agg.handleDeregisterSampler(s.id)
}

func (agg *BufferedAggregator) handleDeregisterSampler(id checkid.ID) {
	agg.mu.Lock()
	defer agg.mu.Unlock()
	if cs, ok := agg.checkSamplers[id]; ok {
		cs.deregistered = true
	}
}

// registerSampler is an item sent internally by the aggregator to
// register a new sampler or re-use an existing one.
//
// This handles a situation when a check is descheduled and then
// immediately re-scheduled again, within one Flush interval.
//
// We cannot immediately remove `deregistered` flag from the sampler,
// since the deregisterSampler message may still be in the queue when
// the check is re-scheduled. If registerSampler is called before
// the check runs, we will have a sampler for it one way or another.
type registerSampler struct {
	id checkid.ID
}

func (s *registerSampler) handle(agg *BufferedAggregator) {
	agg.handleRegisterSampler(s.id)
}

func (agg *BufferedAggregator) handleRegisterSampler(id checkid.ID) {
	agg.mu.Lock()
	defer agg.mu.Unlock()

	if cs, ok := agg.checkSamplers[id]; ok {
		cs.deregistered = false
		log.Debugf("Sampler with ID '%s' has already been registered, will use existing sampler", id)
		return
	}
	cs := newCheckSampler(
		pkgconfigsetup.Datadog().GetInt("check_sampler_bucket_commits_count_expiry"),
		pkgconfigsetup.Datadog().GetBool("check_sampler_expire_metrics"),
		pkgconfigsetup.Datadog().GetBool("check_sampler_context_metrics"),
		pkgconfigsetup.Datadog().GetDuration("check_sampler_stateful_metric_expiration_time"),
		pkgconfigsetup.Datadog().GetBool("check_sampler_allow_sketch_bucket_reset"),
		pkgconfigsetup.Datadog().GetBool("check_sampler_sketches_at_commit"),
		agg.tagsStore,
		id,
		agg.tagger,
		agg.filteredIdentities,
	)
	if agg.observerHandle != nil {
		cs.SetObserverHandle(agg.observerHandle)
	}
	_, cs.periodicFlush = agg.periodicFlushChecks[checkid.IDToCheckName(id)]
	agg.checkSamplers[id] = cs
}
