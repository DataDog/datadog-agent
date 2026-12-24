// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package serializerexporter

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/exporter"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.uber.org/multierr"
	"go.uber.org/zap"

	"github.com/tinylib/msgp/msgp"

	taggertags "github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/exporter/serializerexporter/internal/metadata"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/attributes/source"
	otlpmetrics "github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/metrics"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/otel"
	"github.com/DataDog/datadog-agent/pkg/util/quantile"
)

var metricOriginsMappings = map[otlpmetrics.OriginProductDetail]metrics.MetricSource{
	otlpmetrics.OriginProductDetailUnknown:                   metrics.MetricSourceOpenTelemetryCollectorUnknown,
	otlpmetrics.OriginProductDetailDockerStatsReceiver:       metrics.MetricSourceOpenTelemetryCollectorDockerstatsReceiver,
	otlpmetrics.OriginProductDetailElasticsearchReceiver:     metrics.MetricSourceOpenTelemetryCollectorElasticsearchReceiver,
	otlpmetrics.OriginProductDetailExpVarReceiver:            metrics.MetricSourceOpenTelemetryCollectorExpvarReceiver,
	otlpmetrics.OriginProductDetailFileStatsReceiver:         metrics.MetricSourceOpenTelemetryCollectorFilestatsReceiver,
	otlpmetrics.OriginProductDetailFlinkMetricsReceiver:      metrics.MetricSourceOpenTelemetryCollectorFlinkmetricsReceiver,
	otlpmetrics.OriginProductDetailGitProviderReceiver:       metrics.MetricSourceOpenTelemetryCollectorGitproviderReceiver,
	otlpmetrics.OriginProductDetailHAProxyReceiver:           metrics.MetricSourceOpenTelemetryCollectorHaproxyReceiver,
	otlpmetrics.OriginProductDetailHostMetricsReceiver:       metrics.MetricSourceOpenTelemetryCollectorHostmetricsReceiver,
	otlpmetrics.OriginProductDetailHTTPCheckReceiver:         metrics.MetricSourceOpenTelemetryCollectorHttpcheckReceiver,
	otlpmetrics.OriginProductDetailIISReceiver:               metrics.MetricSourceOpenTelemetryCollectorIisReceiver,
	otlpmetrics.OriginProductDetailK8SClusterReceiver:        metrics.MetricSourceOpenTelemetryCollectorK8sclusterReceiver,
	otlpmetrics.OriginProductDetailKafkaMetricsReceiver:      metrics.MetricSourceOpenTelemetryCollectorKafkametricsReceiver,
	otlpmetrics.OriginProductDetailKubeletStatsReceiver:      metrics.MetricSourceOpenTelemetryCollectorKubeletstatsReceiver,
	otlpmetrics.OriginProductDetailMemcachedReceiver:         metrics.MetricSourceOpenTelemetryCollectorMemcachedReceiver,
	otlpmetrics.OriginProductDetailMongoDBAtlasReceiver:      metrics.MetricSourceOpenTelemetryCollectorMongodbatlasReceiver,
	otlpmetrics.OriginProductDetailMongoDBReceiver:           metrics.MetricSourceOpenTelemetryCollectorMongodbReceiver,
	otlpmetrics.OriginProductDetailMySQLReceiver:             metrics.MetricSourceOpenTelemetryCollectorMysqlReceiver,
	otlpmetrics.OriginProductDetailNginxReceiver:             metrics.MetricSourceOpenTelemetryCollectorNginxReceiver,
	otlpmetrics.OriginProductDetailNSXTReceiver:              metrics.MetricSourceOpenTelemetryCollectorNsxtReceiver,
	otlpmetrics.OriginProductDetailOracleDBReceiver:          metrics.MetricSourceOpenTelemetryCollectorOracledbReceiver,
	otlpmetrics.OriginProductDetailPodmanReceiver:            metrics.MetricSourceOpenTelemetryCollectorPodmanReceiver,
	otlpmetrics.OriginProductDetailPostgreSQLReceiver:        metrics.MetricSourceOpenTelemetryCollectorPostgresqlReceiver,
	otlpmetrics.OriginProductDetailPrometheusReceiver:        metrics.MetricSourceOpenTelemetryCollectorPrometheusReceiver,
	otlpmetrics.OriginProductDetailRabbitMQReceiver:          metrics.MetricSourceOpenTelemetryCollectorRabbitmqReceiver,
	otlpmetrics.OriginProductDetailRedisReceiver:             metrics.MetricSourceOpenTelemetryCollectorRedisReceiver,
	otlpmetrics.OriginProductDetailRiakReceiver:              metrics.MetricSourceOpenTelemetryCollectorRiakReceiver,
	otlpmetrics.OriginProductDetailSAPHANAReceiver:           metrics.MetricSourceOpenTelemetryCollectorSaphanaReceiver,
	otlpmetrics.OriginProductDetailSNMPReceiver:              metrics.MetricSourceOpenTelemetryCollectorSnmpReceiver,
	otlpmetrics.OriginProductDetailSnowflakeReceiver:         metrics.MetricSourceOpenTelemetryCollectorSnowflakeReceiver,
	otlpmetrics.OriginProductDetailSplunkEnterpriseReceiver:  metrics.MetricSourceOpenTelemetryCollectorSplunkenterpriseReceiver,
	otlpmetrics.OriginProductDetailSQLServerReceiver:         metrics.MetricSourceOpenTelemetryCollectorSqlserverReceiver,
	otlpmetrics.OriginProductDetailSSHCheckReceiver:          metrics.MetricSourceOpenTelemetryCollectorSshcheckReceiver,
	otlpmetrics.OriginProductDetailStatsDReceiver:            metrics.MetricSourceOpenTelemetryCollectorStatsdReceiver,
	otlpmetrics.OriginProductDetailVCenterReceiver:           metrics.MetricSourceOpenTelemetryCollectorVcenterReceiver,
	otlpmetrics.OriginProductDetailZookeeperReceiver:         metrics.MetricSourceOpenTelemetryCollectorZookeeperReceiver,
	otlpmetrics.OriginProductDetailActiveDirectoryDSReceiver: metrics.MetricSourceOpenTelemetryCollectorActiveDirectorydsReceiver,
	otlpmetrics.OriginProductDetailAerospikeReceiver:         metrics.MetricSourceOpenTelemetryCollectorAerospikeReceiver,
	otlpmetrics.OriginProductDetailApacheReceiver:            metrics.MetricSourceOpenTelemetryCollectorApacheReceiver,
	otlpmetrics.OriginProductDetailApacheSparkReceiver:       metrics.MetricSourceOpenTelemetryCollectorApachesparkReceiver,
	otlpmetrics.OriginProductDetailAzureMonitorReceiver:      metrics.MetricSourceOpenTelemetryCollectorAzuremonitorReceiver,
	otlpmetrics.OriginProductDetailBigIPReceiver:             metrics.MetricSourceOpenTelemetryCollectorBigipReceiver,
	otlpmetrics.OriginProductDetailChronyReceiver:            metrics.MetricSourceOpenTelemetryCollectorChronyReceiver,
	otlpmetrics.OriginProductDetailCouchDBReceiver:           metrics.MetricSourceOpenTelemetryCollectorCouchdbReceiver,
}

var (
	_ otlpmetrics.Consumer               = (*serializerConsumer)(nil)
	_ otlpmetrics.MetricMetadataConsumer = (*serializerConsumer)(nil)
)

// SerializerConsumer is a consumer that consumes OTLP metrics.
type SerializerConsumer interface {
	otlpmetrics.Consumer
	Send(s serializer.MetricSerializer) error
	addRuntimeTelemetryMetric(hostname string, languageTags []string)
	addTelemetryMetric(hostname string, params exporter.Settings, coatUsageMetric telemetry.Gauge, wi workloadIdentity)
	addGatewayUsage(hostname string, params exporter.Settings, gatewayUsage otel.GatewayUsage, coatGwUsageMetric telemetry.Gauge)
	addRunningMetric(hostname string, wi workloadIdentity)
	metricMetadata() []metadata.Metadata
}

type serializerConsumer struct {
	extraTags       []string
	series          metrics.Series
	sketches        metrics.SketchSeriesList
	distributions   []metrics.Distribution
	apmstats        []io.Reader
	apmReceiverAddr string
	ipath           ingestionPath
	hosts           map[string]struct{}
	fargateTagSets  map[tagSetKey][]string
	// containerTagSets holds the container tag sets seen in this flush, keyed for
	// dedup. Only filled for standalone DDOT, see ConsumeTagSet.
	containerTagSets map[tagSetKey][]string
	buildInfo        component.BuildInfo
	// standalone reports whether otel-agent is running standalone (DD_OTEL_STANDALONE=true),
	// as opposed to embedded/connected to the core Agent. Gates addRunningMetric, and whether
	// ConsumeTagSet keeps container tag sets.
	standalone bool
	// sawMetric reports whether this flush contained any real (non-APM-stats)
	// metric, set from ConsumeTimeSeries/ConsumeSketch. Used to gate
	// addRunningMetric so that an APM-stats-only flush never emits the running
	// billing metric.
	sawMetric bool
	metadata  []metadata.Metadata
}

// ingestionPath specifies which ingestion path is using the serializer exporter
type ingestionPath int

const (
	ossCollector ingestionPath = iota
	ddot
	agentOTLPIngest
)

var invalidHistogramLogLimit = log.NewLogLimit(10, 10*time.Minute)

// otelExplicitHistogramSeries is one OTel explicit bucket histogram point, sent as is.
type otelExplicitHistogramSeries struct {
	metrics.DistributionMetadata
	ts                        int64
	haveMin, haveMax, haveSum bool
	min, max, sum             float64
	count                     uint64
	bounds                    []float64
	counts                    []uint64
}

var _ metrics.Distribution = (*otelExplicitHistogramSeries)(nil)
var _ metrics.OtelExplicitHistogramPoints = (*otelExplicitHistogramSeries)(nil)

// GetName returns the metric name.
func (s *otelExplicitHistogramSeries) GetName() string {
	return s.Name
}

// WriteTo emits the OTel explicit bucket histogram flavor of this series.
func (s *otelExplicitHistogramSeries) WriteTo(w metrics.DistributionWriter) error {
	return w.WriteOtelExplicitHistogram(s.DistributionMetadata, 1, s)
}

// GetOtelExplicitHistogramPoint returns the only point of the series. It panics if i != 0.
func (s *otelExplicitHistogramSeries) GetOtelExplicitHistogramPoint(i int) (ts int64, haveMin, haveMax, haveSum bool, min, max, sum float64, cnt uint64, bounds []float64, counts []uint64) {
	checkSinglePointIndex(i)
	return s.ts, s.haveMin, s.haveMax, s.haveSum, s.min, s.max, s.sum, s.count, s.bounds, s.counts
}

// otelExponentialHistogramSeries is one OTel exponential histogram point, sent as is.
type otelExponentialHistogramSeries struct {
	metrics.DistributionMetadata
	ts                        int64
	haveMin, haveMax, haveSum bool
	min, max, sum             float64
	zeroThreshold             float64
	count, zeroCount          uint64
	scale                     int32
	posOffset, negOffset      int32
	posCounts, negCounts      []uint64
}

var _ metrics.Distribution = (*otelExponentialHistogramSeries)(nil)
var _ metrics.OtelExponentialHistogramPoints = (*otelExponentialHistogramSeries)(nil)

// GetName returns the metric name.
func (s *otelExponentialHistogramSeries) GetName() string {
	return s.Name
}

// WriteTo emits the OTel exponential histogram flavor of this series.
func (s *otelExponentialHistogramSeries) WriteTo(w metrics.DistributionWriter) error {
	return w.WriteOtelExponentialHistogram(s.DistributionMetadata, 1, s)
}

// GetOtelExponentialHistogramPoint returns the only point of the series. It panics if i != 0.
func (s *otelExponentialHistogramSeries) GetOtelExponentialHistogramPoint(i int) (ts int64, haveMin, haveMax, haveSum bool, min, max, sum, zeroThr float64, cnt, zeroCnt uint64, scale, posOffs, negOffs int32, posCnt, negCnt []uint64) {
	checkSinglePointIndex(i)
	return s.ts, s.haveMin, s.haveMax, s.haveSum, s.min, s.max, s.sum, s.zeroThreshold, s.count, s.zeroCount, s.scale, s.posOffset, s.negOffset, s.posCounts, s.negCounts
}

// checkSinglePointIndex panics on any index but 0: each series holds exactly one point.
func checkSinglePointIndex(i int) {
	if i != 0 {
		panic(fmt.Sprintf("OTel histogram series has a single point, got index %d", i))
	}
}

// maxBucketCount is the per-bucket limit of the OTLP metrics intake (ddoghq/dd-source#3197).
// The v3 intake accepts larger counts; the limit is kept to match the OTLP intake.
const maxBucketCount = math.MaxInt32

const bucketCountTooHigh = "bucket counts must not exceed 2147483647"

// invalidExplicitHistogram returns why the point breaks the OtelExplicitHistogramPoints
// contract or maxBucketCount, or "" if it doesn't.
func invalidExplicitHistogram(bounds []float64, counts []uint64) string {
	if len(bounds) == 0 && len(counts) == 0 {
		return ""
	}
	if len(bounds)+1 != len(counts) {
		return "bucket counts must be one more than explicit bounds"
	}
	for i, b := range bounds {
		if math.IsNaN(b) || math.IsInf(b, 0) {
			return "explicit bounds must be finite"
		}
		if i > 0 && b <= bounds[i-1] {
			return "explicit bounds must be strictly increasing"
		}
	}
	for _, c := range counts {
		if c > maxBucketCount {
			return bucketCountTooHigh
		}
	}
	return ""
}

// invalidExponentialHistogram returns why the point breaks the OtelExponentialHistogramPoints
// contract or maxBucketCount, zero bucket included, or "" if it doesn't.
func invalidExponentialHistogram(p pmetric.ExponentialHistogramDataPoint) string {
	if zt := p.ZeroThreshold(); math.IsInf(zt, 0) || !(zt >= 0) {
		return "zero threshold must be finite and non-negative"
	}
	if p.ZeroCount() > maxBucketCount {
		return bucketCountTooHigh
	}
	for _, b := range [2]pmetric.ExponentialHistogramDataPointBuckets{p.Positive(), p.Negative()} {
		if n := b.BucketCounts().Len(); n > 0 && int64(b.Offset())+int64(n)-1 > math.MaxInt32 {
			return "bucket index overflows int32"
		}
		for _, c := range b.BucketCounts().All() {
			if c > maxBucketCount {
				return bucketCountTooHigh
			}
		}
	}
	return ""
}

func warnInvalidHistogram(name, reason string) {
	if invalidHistogramLogLimit.ShouldLog() {
		log.Warnf("Dropping OTel histogram point of %q: %s", name, reason)
	}
}

// ConsumeExplicitBoundHistogram buffers delta explicit bucket histogram points.
// The translator only passes delta points here.
func (c *serializerConsumer) ConsumeExplicitBoundHistogram(_ context.Context, dimensions *otlpmetrics.Dimensions, pts pmetric.HistogramDataPointSlice) {
	for i := 0; i < pts.Len(); i++ {
		p := pts.At(i)
		if p.Flags().NoRecordedValue() {
			continue
		}
		bounds := p.ExplicitBounds().AsRaw()
		counts := p.BucketCounts().AsRaw()
		if reason := invalidExplicitHistogram(bounds, counts); reason != "" {
			warnInvalidHistogram(dimensions.Name(), reason)
			continue
		}
		c.sawMetric = true
		c.distributions = append(c.distributions, &otelExplicitHistogramSeries{
			DistributionMetadata: c.distributionMetadata(dimensions.WithAttributeMap(p.Attributes()), 0),
			ts:                   int64(p.Timestamp() / 1e9),
			haveMin:              p.HasMin(),
			haveMax:              p.HasMax(),
			haveSum:              p.HasSum(),
			min:                  p.Min(),
			max:                  p.Max(),
			sum:                  p.Sum(),
			count:                p.Count(),
			bounds:               bounds,
			counts:               counts,
		})
	}
}

// ConsumeExponentialHistogram buffers delta exponential histogram points.
// The translator only passes delta points here.
func (c *serializerConsumer) ConsumeExponentialHistogram(_ context.Context, dimensions *otlpmetrics.Dimensions, pts pmetric.ExponentialHistogramDataPointSlice) {
	for i := 0; i < pts.Len(); i++ {
		p := pts.At(i)
		if p.Flags().NoRecordedValue() {
			continue
		}
		if reason := invalidExponentialHistogram(p); reason != "" {
			warnInvalidHistogram(dimensions.Name(), reason)
			continue
		}
		c.sawMetric = true
		c.distributions = append(c.distributions, &otelExponentialHistogramSeries{
			DistributionMetadata: c.distributionMetadata(dimensions.WithAttributeMap(p.Attributes()), 0),
			ts:                   int64(p.Timestamp() / 1e9),
			haveMin:              p.HasMin(),
			haveMax:              p.HasMax(),
			haveSum:              p.HasSum(),
			min:                  p.Min(),
			max:                  p.Max(),
			sum:                  p.Sum(),
			zeroThreshold:        p.ZeroThreshold(),
			count:                p.Count(),
			zeroCount:            p.ZeroCount(),
			scale:                p.Scale(),
			posOffset:            p.Positive().Offset(),
			negOffset:            p.Negative().Offset(),
			posCounts:            p.Positive().BucketCounts().AsRaw(),
			negCounts:            p.Negative().BucketCounts().AsRaw(),
		})
	}
}

func (c *serializerConsumer) ConsumeAPMStats(ss *pb.ClientStatsPayload) {
	log.Tracef("Serializing %d client stats buckets.", len(ss.Stats))
	ss.Tags = append(ss.Tags, c.extraTags...)
	body := new(bytes.Buffer)
	if err := msgp.Encode(body, ss); err != nil {
		log.Errorf("Error encoding ClientStatsPayload: %v", err)
		return
	}
	c.apmstats = append(c.apmstats, body)
}

// seriesTags pairs the exporter's extra tags with the translator's per-point tags without
// copying either: tagset.CompositeTags holds both by reference and every marshaller walks
// them in order (extraTags first), so the emitted tags match a concatenation. Both slices
// are read-only from here on, and nothing retains them past serializer.Send.
func seriesTags(extraTags []string, dimensions *otlpmetrics.Dimensions) tagset.CompositeTags {
	return tagset.NewCompositeTags(extraTags, dimensions.Tags())
}

func (c *serializerConsumer) distributionMetadata(dimensions *otlpmetrics.Dimensions, interval int64) metrics.DistributionMetadata {
	msrc, ok := metricOriginsMappings[dimensions.OriginProductDetail()]
	if !ok {
		msrc = metrics.MetricSourceOpenTelemetryCollectorUnknown
	}
	return metrics.DistributionMetadata{
		Name:     dimensions.Name(),
		Tags:     seriesTags(c.extraTags, dimensions),
		Host:     dimensions.Host(),
		Interval: interval,
		Source:   msrc,
	}
}

func (c *serializerConsumer) ConsumeSketch(_ context.Context, dimensions *otlpmetrics.Dimensions, ts uint64, interval int64, qsketch *quantile.Sketch) {
	c.sawMetric = true
	c.sketches = append(c.sketches, &metrics.SketchSeries{
		DistributionMetadata: c.distributionMetadata(dimensions, interval),
		Points: []metrics.SketchPoint{{
			Ts:     int64(ts / 1e9),
			Sketch: qsketch,
		}},
	})
}

func apiTypeFromTranslatorType(typ otlpmetrics.DataType) metrics.APIMetricType {
	switch typ {
	case otlpmetrics.Count:
		return metrics.APICountType
	case otlpmetrics.Gauge:
		return metrics.APIGaugeType
	case otlpmetrics.Rate:
		return metrics.APIRateType
	}
	panic(fmt.Sprintf("unreachable: received unexpected metric type: %d", typ))
}

func (c *serializerConsumer) ConsumeTimeSeries(_ context.Context, dimensions *otlpmetrics.Dimensions, typ otlpmetrics.DataType, ts uint64, interval int64, value float64) {
	c.sawMetric = true
	msrc, ok := metricOriginsMappings[dimensions.OriginProductDetail()]
	if !ok {
		msrc = metrics.MetricSourceOpenTelemetryCollectorUnknown
	}
	c.series = append(c.series,
		&metrics.Serie{
			Name:     dimensions.Name(),
			Points:   []metrics.Point{{Ts: float64(ts / 1e9), Value: value}},
			Tags:     seriesTags(c.extraTags, dimensions),
			Host:     dimensions.Host(),
			MType:    apiTypeFromTranslatorType(typ),
			Interval: interval,
			Source:   msrc,
			Unit:     dimensions.Unit(),
		},
	)
}

// ConsumeMetricMetadata implements [otlpmetrics.MetricMetadataConsumer].
func (c *serializerConsumer) ConsumeMetricMetadata(name, description, unit string) {
	c.metadata = append(c.metadata, metadata.Metadata{Name: name, Description: description, Unit: unit})
}

func (c *serializerConsumer) metricMetadata() []metadata.Metadata {
	return c.metadata
}

// addTelemetryMetric to know if an Agent is using OTLP metrics.
func (c *serializerConsumer) addTelemetryMetric(agentHostname string, params exporter.Settings, coatUsageMetric telemetry.Gauge, _ workloadIdentity) {
	timestamp := float64(time.Now().Unix())
	c.series = append(c.series, &metrics.Serie{
		Name:           "datadog.agent.otlp.metrics",
		Points:         []metrics.Point{{Value: 1, Ts: timestamp}},
		Tags:           tagset.CompositeTagsFromSlice([]string{}),
		Host:           agentHostname,
		MType:          metrics.APIGaugeType,
		SourceTypeName: "System",
	})

	if coatUsageMetric == nil {
		return
	}

	buildInfo := params.BuildInfo
	switch c.ipath {
	case ddot:
		for host := range c.hosts {
			coatUsageMetric.Set(1.0, buildInfo.Version, buildInfo.Command, host, "")
		}
		for _, tags := range c.fargateTagSets {
			prefix := string(source.AWSECSFargateKind) + ":"
			idx := slices.IndexFunc(tags, func(t string) bool { return strings.HasPrefix(t, prefix) })
			if idx == -1 {
				continue
			}
			taskArn := strings.TrimPrefix(tags[idx], prefix)
			coatUsageMetric.Set(1.0, buildInfo.Version, buildInfo.Command, "", taskArn)
		}
	case agentOTLPIngest:
		coatUsageMetric.Set(1.0, buildInfo.Version, buildInfo.Command, agentHostname)
	case ossCollector:
		params.Logger.Fatal("wrong consumer implementation used in OSS datadog exporter, should use collectorConsumer")
	default:
		params.Logger.Fatal("ingestion path unset or unknown", zap.Int("ingestion path enum", int(c.ipath)))
	}
}

// addRuntimeTelemetryMetric to know if an Agent is using OTLP runtime metrics.
func (c *serializerConsumer) addRuntimeTelemetryMetric(hostname string, languageTags []string) {
	for _, lang := range languageTags {
		c.series = append(c.series, &metrics.Serie{
			Name:           "datadog.agent.otlp.runtime_metrics",
			Points:         []metrics.Point{{Value: 1, Ts: float64(time.Now().Unix())}},
			Tags:           tagset.CompositeTagsFromSlice([]string{fmt.Sprintf("language:%v", lang)}),
			Host:           hostname,
			MType:          metrics.APIGaugeType,
			SourceTypeName: "System",
		})
	}
}

func (c *serializerConsumer) addGatewayUsage(hostname string, params exporter.Settings,
	gatewayUsage otel.GatewayUsage, coatGwUsageMetric telemetry.Gauge) {
	buildInfo := params.BuildInfo
	value, enabled := gatewayUsage.Gauge()
	gateWayEnvVar := gatewayUsage.EnvVarValue()
	if enabled {
		c.series = append(c.series, &metrics.Serie{
			Name:           "datadog.otel.gateway",
			Points:         []metrics.Point{{Value: value, Ts: float64(time.Now().Unix())}},
			Tags:           tagset.CompositeTagsFromSlice([]string{}),
			Host:           hostname,
			MType:          metrics.APIGaugeType,
			SourceTypeName: "System",
		})
	} else {
		value = 0
	}

	c.series = append(c.series, &metrics.Serie{
		Name:           "datadog.otel.gateway.configured",
		Points:         []metrics.Point{{Value: gateWayEnvVar, Ts: float64(time.Now().Unix())}},
		Tags:           tagset.CompositeTagsFromSlice([]string{}),
		Host:           hostname,
		MType:          metrics.APIGaugeType,
		SourceTypeName: "System",
	})

	if coatGwUsageMetric == nil {
		return
	}

	switch c.ipath {
	case ddot:
		coatGwUsageMetric.Set(value, buildInfo.Version, buildInfo.Command)
	case agentOTLPIngest:
		params.Logger.Info("unexpected GW operation at OTLP Ingest, will not export COAT metric")
	case ossCollector:
		params.Logger.Fatal("wrong consumer implementation used in OSS datadog exporter, should use collectorConsumer")
	default:
		params.Logger.Fatal("ingestion path unset or unknown", zap.Int("ingestion path enum", int(c.ipath)))
	}
}

// Send exports all data recorded by the consumer. It does not reset the consumer.
func (c *serializerConsumer) Send(s serializer.MetricSerializer) error {
	var serieErr, sketchesErr error
	sketches := metrics.NewIterableSketches(func(_ *metrics.SketchSeries) {}, 200, 4000)
	metrics.Serialize(
		metrics.NewIterableSeries(func(_ *metrics.Serie) {}, 200, 4000),
		sketches,
		// Serialize hands sketches back as the sketches sink; it is used directly
		// because only IterableSketches accepts non-DDSketch distributions.
		func(seriesSink metrics.SerieSink, _ metrics.SketchesSink) {
			for _, serie := range c.series {
				seriesSink.Append(serie)
			}
			for _, sketch := range c.sketches {
				sketches.Append(sketch)
			}
			for _, d := range c.distributions {
				sketches.AppendDistribution(d)
			}
		},
		func(serieSource metrics.SerieSource) {
			serieErr = s.SendIterableSeries(serieSource)
		},
		func(sketchesSource metrics.SketchesSource) {
			sketchesErr = s.SendSketch(sketchesSource)
		},
	)
	apmErr := c.sendAPMStats()
	return multierr.Combine(serieErr, sketchesErr, apmErr)
}

func (c *serializerConsumer) sendAPMStats() error {
	log.Debugf("Exporting %d APM stats payloads", len(c.apmstats))
	for _, body := range c.apmstats {
		if err := func() error {
			resp, err := http.Post(c.apmReceiverAddr, "application/msgpack", body)
			if err != nil {
				return fmt.Errorf("could not flush StatsPayload: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				peek := make([]byte, 1024)
				n, _ := io.ReadFull(resp.Body, peek)
				return fmt.Errorf("could not flush StatsPayload: HTTP Status code == %s %s", resp.Status, string(peek[:n]))
			}
			return nil
		}(); err != nil {
			return err
		}
	}
	return nil
}

// ConsumeHost implements the metrics.HostConsumer interface.
func (c *serializerConsumer) ConsumeHost(host string) {
	c.hosts[host] = struct{}{}
}

// ConsumeTagSet implements the metrics.TagSetConsumer interface. Fargate tag
// sets attribute coatUsageMetric to individual ECS Fargate tasks sharing a
// gateway. Container tag sets feed otel.ddot_collector.metrics.running.container,
// so they're only kept when that metric can be sent: on the ddot path in
// standalone mode. Other workload types don't need per-task attribution.
func (c *serializerConsumer) ConsumeTagSet(metricSuffix string, tags []string) {
	switch metricSuffix {
	case "fargate":
		key, sorted := newTagSetKey(metricSuffix, tags)
		c.fargateTagSets[key] = sorted
	case containerMetricSuffix:
		if c.ipath != ddot || !c.standalone {
			return
		}
		if c.containerTagSets == nil {
			c.containerTagSets = make(map[tagSetKey][]string)
		}
		key, sorted := newTagSetKey(metricSuffix, tags)
		c.containerTagSets[key] = sorted
	}
}

// addRunningMetric emits the otel.ddot_collector.metrics.running billing metric,
// mirroring otel.datadog_exporter.metrics.running (emitted for the ossCollector
// path by collectorConsumer), but only for the ddot ingestion path while
// otel-agent is running standalone (DD_OTEL_STANDALONE=true). Connected-mode DDOT
// and agentOTLPIngest never emit this, since the core/cluster Agent already
// reports its own running state.
//
// hostname is the Agent's own resolved hostname (from the hostname component),
// not a host derived from OTel resource attributes: c.hosts is only used here
// as a signal that some host-attributed metric was seen this cycle, never as
// the tag value, so the billing host tag stays stable regardless of what
// hostname OTel telemetry happens to report.
//
// On ECS Fargate, Azure Container Apps, an Azure App Service web app
// or Cloud Run (service or function), wi identifies the workload and the metric
// is tagged with the workload's identity instead of a hostname, since those
// workloads have no host identity. An incomplete identity falls back to the
// host-attributed metric. Those variants are
// deliberately emitted without consulting c.hosts: such a workload reports a
// tag set rather than a host, so ConsumeHost is never called for it and
// gating on c.hosts would suppress the metric entirely.
//
// wi is derived from the local environment, independent of payload content,
// so c.sawMetric additionally gates all variants: without it, a flush that
// contains only APM stats (no real metrics) would still emit the running
// metric purely because the workload identity happened to be detected.
//
// Each container tag set seen in the flush also produces one
// otel.ddot_collector.metrics.running.container series. Unlike wi, those come
// from the payloads' resource attributes: a single otel-agent receives
// telemetry from many containers. They're sent in addition to the host or
// workload series, never instead of one, since the tag set already names the
// host the container runs on.
func (c *serializerConsumer) addRunningMetric(hostname string, wi workloadIdentity) {
	if c.ipath != ddot || !c.standalone || !c.sawMetric {
		return
	}
	timestamp := float64(time.Now().Unix())
	buildTags := tagsFromBuildInfo(c.buildInfo)

	for _, tags := range c.containerTagSets {
		allTags := append(slices.Clone(buildTags), tags...)
		c.series = append(c.series, ddotContainerRunningMetric(timestamp, allTags))
	}

	var workloadSerie *metrics.Serie
	switch {
	case wi.fargateTaskARN != "":
		workloadSerie = ddotFargateRunningMetric(wi.fargateTaskARN, timestamp, buildTags)
	case wi.aca != nil:
		workloadSerie = ddotAzureContainerAppsRunningMetric(wi.aca, timestamp, buildTags)
	case wi.azureAppService != nil:
		workloadSerie = ddotAzureAppServiceRunningMetric(wi.azureAppService, timestamp, buildTags)
	case wi.gcpServerless != nil:
		workloadSerie = ddotGCPServerlessRunningMetric(wi.gcpServerless, timestamp, buildTags)
	}
	if workloadSerie != nil {
		c.series = append(c.series, workloadSerie)
		return
	}

	// Only the host-attributed metric needs a host: c.hosts must not gate the
	// hostless workload variants above, since a hostless workload never
	// produces a ConsumeHost call at all.
	if len(c.hosts) == 0 {
		return
	}
	c.series = append(c.series, ddotRunningMetric(hostname, timestamp, buildTags))
}

// ddotRunningMetric creates a built-in metric to report that the DDOT collector
// (otel-agent in standalone mode) is running. Mirrors exporterDefaultMetrics for
// the ossCollector path, under the "otel.ddot_collector.metrics.running" name.
func ddotRunningMetric(hostname string, timestamp float64, tags []string) *metrics.Serie {
	return &metrics.Serie{
		Name:   "otel.ddot_collector.metrics.running",
		Points: []metrics.Point{{Ts: timestamp, Value: 1.0}},
		Host:   hostname,
		MType:  metrics.APIGaugeType,
		Tags:   tagset.CompositeTagsFromSlice(tags),
		Source: metrics.MetricSourceOpenTelemetryCollectorUnknown,
	}
}

// ddotContainerRunningMetric creates a built-in metric to report a container
// whose telemetry the DDOT collector received. The container and its host are
// identified by tags, so the series has no host of its own, like
// otel.datadog_exporter.metrics.running.container on the ossCollector path.
func ddotContainerRunningMetric(timestamp float64, tags []string) *metrics.Serie {
	return &metrics.Serie{
		Name:   "otel.ddot_collector.metrics.running." + containerMetricSuffix,
		Points: []metrics.Point{{Ts: timestamp, Value: 1.0}},
		MType:  metrics.APIGaugeType,
		Tags:   tagset.CompositeTagsFromSlice(tags),
		Source: metrics.MetricSourceOpenTelemetryCollectorUnknown,
	}
}

// ddotFargateRunningMetric creates a built-in metric to report that the DDOT
// collector is running in an ECS Fargate task. The task is identified by its ARN
// rather than a hostname, since Fargate tasks have no host identity.
func ddotFargateRunningMetric(taskARN string, timestamp float64, tags []string) *metrics.Serie {
	allTags := append([]string{taggertags.TaskARN + ":" + taskARN}, tags...)
	return &metrics.Serie{
		Name:   "otel.ddot_collector.metrics.running.fargate",
		Points: []metrics.Point{{Ts: timestamp, Value: 1.0}},
		MType:  metrics.APIGaugeType,
		Tags:   tagset.CompositeTagsFromSlice(allTags),
		Source: metrics.MetricSourceOpenTelemetryCollectorUnknown,
	}
}

// ddotAzureContainerAppsRunningMetric creates a built-in metric tagged with the Azure
// Container Apps replica, app name, subscription ID and resource group instead of a
// hostname, since Azure Container Apps replicas have no host identity. Tag keys match
// the ones used by the community DD exporter's
// otel.datadog_exporter.metrics.running.azurecontainerapps metric.
// It returns nil unless name, subscriptionID, resourceGroup, and replica are all
// present, matching the DD exporter's behavior of never emitting this billing
// metric for a partially-identified resource (see
// https://datadoghq.atlassian.net/wiki/x/VglyrgE).
func ddotAzureContainerAppsRunningMetric(aca *acaIdentity, timestamp float64, tags []string) *metrics.Serie {
	if aca.name == "" || aca.subscriptionID == "" || aca.resourceGroup == "" || aca.replica == "" {
		return nil
	}

	allTags := append([]string{
		"name:" + aca.name,
		"subscription_id:" + aca.subscriptionID,
		"resource_group:" + aca.resourceGroup,
		"replica:" + aca.replica,
	}, tags...)

	return &metrics.Serie{
		Name:   "otel.ddot_collector.metrics.running.azurecontainerapps",
		Points: []metrics.Point{{Ts: timestamp, Value: 1.0}},
		MType:  metrics.APIGaugeType,
		Tags:   tagset.CompositeTagsFromSlice(allTags),
		Source: metrics.MetricSourceOpenTelemetryCollectorUnknown,
	}
}

// ddotAzureAppServiceRunningMetric creates a built-in metric for an Azure App
// Service web app, tagged with the app name, subscription ID, resource group and
// instance (COMPUTERNAME). The first three match the community DD exporter's
// otel.datadog_exporter.metrics.running.azureappservices. The exporter doesn't
// have instance yet only because OTel resource detectors don't emit it
// (SVLS-9901); it's the instance identity App Service billing uses and
// serverless-init reports. It returns nil unless all four are present.
func ddotAzureAppServiceRunningMetric(app *azureAppServiceIdentity, timestamp float64, tags []string) *metrics.Serie {
	if app.name == "" || app.subscriptionID == "" || app.resourceGroup == "" || app.instance == "" {
		return nil
	}

	allTags := append([]string{
		"name:" + app.name,
		"subscription_id:" + app.subscriptionID,
		"resource_group:" + app.resourceGroup,
		"instance:" + app.instance,
	}, tags...)

	return &metrics.Serie{
		Name:   "otel.ddot_collector.metrics.running.azureappservices",
		Points: []metrics.Point{{Ts: timestamp, Value: 1.0}},
		MType:  metrics.APIGaugeType,
		Tags:   tagset.CompositeTagsFromSlice(allTags),
		Source: metrics.MetricSourceOpenTelemetryCollectorUnknown,
	}
}

// ddotGCPServerlessRunningMetric creates a built-in metric for a Cloud Run
// service (.cloudrun) or Cloud Run function (.cloudrunfunctions) instance,
// tagged with the instance ID, service name, project ID and location. Tag keys
// match the community DD exporter's otel.datadog_exporter.metrics.running.cloudrun
// and .cloudrunfunctions metrics, which also leave out the revision. It returns
// nil unless all four are present.
func ddotGCPServerlessRunningMetric(gcp *gcpServerlessIdentity, timestamp float64, tags []string) *metrics.Serie {
	if gcp.instance == "" || gcp.serviceName == "" || gcp.projectID == "" || gcp.location == "" {
		return nil
	}

	name := "otel.ddot_collector.metrics.running.cloudrun"
	if gcp.isFunction {
		name = "otel.ddot_collector.metrics.running.cloudrunfunctions"
	}
	allTags := append([]string{
		"instance:" + gcp.instance,
		"service_name:" + gcp.serviceName,
		"project_id:" + gcp.projectID,
		"location:" + gcp.location,
	}, tags...)

	return &metrics.Serie{
		Name:   name,
		Points: []metrics.Point{{Ts: timestamp, Value: 1.0}},
		MType:  metrics.APIGaugeType,
		Tags:   tagset.CompositeTagsFromSlice(allTags),
		Source: metrics.MetricSourceOpenTelemetryCollectorUnknown,
	}
}
