// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package serverimpl

import (
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/tagger/origindetection"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/comp/dogstatsd/constants"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	metricsevent "github.com/DataDog/datadog-agent/pkg/metrics/event"
	"github.com/DataDog/datadog-agent/pkg/metrics/metricname"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	taggertypes "github.com/DataDog/datadog-agent/pkg/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/util/infratags"
)

var (
	hostTagPrefix        = "host:"
	entityIDTagPrefix    = "dd.internal.entity_id:"
	CardinalityTagPrefix = constants.CardinalityTagPrefix
	jmxCheckNamePrefix   = "dd.internal.jmx_check_name:"

	tlmFilteredPoints = telemetryimpl.GetCompatComponent().NewSimpleCounter("dogstatsd", "listener_filtered_points", "How many points were filtered out")
)

// enrichConfig contains static parameters used in various enrichment
// procedures for metrics, events and service checks.
type enrichConfig struct {
	// TODO(remy): this metric prefix / prefix filter list
	// is independent from the metric names filter list, that's
	// confusing and should be merged in the same implemnetation instead.
	metricPrefix              string
	metricPrefixBlacklist     []string
	defaultHostname           string
	entityIDPrecedenceEnabled bool
	serverlessMode            bool
	infraTagger               *infratags.MetricTagger
	enableTimingUnit          bool
}

// extractTagsMetadata returns tags (client tags + host tag), information needed to query the tagger
// (origins, cardinality), and the JMX check name extracted from dd.internal.jmx_check_name (empty
// string if absent). The JMX check name is returned so callers can pass it directly to
// AppendJMXDogstatsdInfraTags without re-scanning the tag slice.
func extractTagsMetadata(tags []string, originFromUDS string, processID uint32, localData origindetection.LocalData, externalData origindetection.ExternalData, cardinality string, conf enrichConfig) ([]string, string, taggertypes.OriginInfo, metrics.MetricSource, string) {
	host := conf.defaultHostname
	metricSource := GetDefaultMetricSource()
	jmxCheckName := ""

	// Add Origin Detection metadata
	origin := taggertypes.OriginInfo{
		ContainerIDFromSocket: originFromUDS,
		LocalData:             localData,
		ExternalData:          externalData,
		ProductOrigin:         origindetection.ProductOriginDogStatsD,
		Cardinality:           cardinality,
	}
	origin.LocalData.ProcessID = processID

	n := 0
	for _, tag := range tags {
		if after, ok := strings.CutPrefix(tag, hostTagPrefix); ok {
			host = after
			continue
		} else if after, ok := strings.CutPrefix(tag, entityIDTagPrefix); ok {
			origin.LocalData.PodUID = after
			continue
		} else if after, ok := strings.CutPrefix(tag, CardinalityTagPrefix); ok && origin.Cardinality == "" {
			origin.Cardinality = after
			continue
		} else if after, ok := strings.CutPrefix(tag, jmxCheckNamePrefix); ok {
			jmxCheckName = after
			metricSource = metrics.JMXCheckNameToMetricSource(jmxCheckName)
			continue
		}
		tags[n] = tag
		n++
	}

	tags = tags[:n]

	return tags, host, origin, metricSource, jmxCheckName
}

// serverlessSourceCustomToRuntime converts Serverless custom metric source to its corresponding runtime metric source
func serverlessSourceCustomToRuntime(metricSource metrics.MetricSource) metrics.MetricSource {
	switch metricSource {
	case metrics.MetricSourceAzureAppServiceCustom:
		metricSource = metrics.MetricSourceAzureAppServiceRuntime
	case metrics.MetricSourceAzureContainerAppCustom:
		metricSource = metrics.MetricSourceAzureContainerAppRuntime
	case metrics.MetricSourceGoogleCloudRunCustom:
		metricSource = metrics.MetricSourceGoogleCloudRunRuntime
	case metrics.MetricSourceAWSMicroVMCustom:
		metricSource = metrics.MetricSourceAWSMicroVMRuntime
	}
	return metricSource
}

func enrichMetricType(dogstatsdMetricType metricType) metrics.MetricType {
	switch dogstatsdMetricType {
	case gaugeType:
		return metrics.GaugeType
	case countType:
		return metrics.CounterType
	case distributionType:
		return metrics.DistributionType
	case histogramType:
		return metrics.HistogramType
	case setType:
		return metrics.SetType
	case timingType:
		return metrics.HistogramType
	}
	return metrics.GaugeType
}

// unitFromMetricType returns the Datadog unit string for a dogstatsd metric type.
// Only timingType carries an implicit unit ("millisecond"), when enabled by
// dogstatsd_set_timing_unit; all other types return an empty string.
func unitFromMetricType(mt metricType, enableTimingUnit bool) string {
	if mt == timingType && enableTimingUnit {
		return metrics.UnitMilliseconds
	}
	return ""
}

func isExcluded(metricName, namespace string, excludedNamespaces []string) bool {
	if namespace != "" {
		for _, prefix := range excludedNamespaces {
			if strings.HasPrefix(metricName, prefix) {
				return true
			}
		}
	}

	return false
}

func tsToFloatForSamples(ts time.Time) float64 {
	if ts.IsZero() { // avoid a conversion
		// for on-time samples, we don't want to write any value in there
		return 0.0
	}
	return float64(ts.Unix())
}

func enrichMetricSample(dest []metrics.MetricSample, ddSample dogstatsdMetricSample, origin string, processID uint32, listenerID string, conf enrichConfig, filterList *metricname.Matcher) []metrics.MetricSample {
	metricName := ddSample.name
	tags, hostnameFromTags, extractedOrigin, metricSource, jmxCheckName := extractTagsMetadata(ddSample.tags, origin, processID, ddSample.localData, ddSample.externalData, ddSample.cardinality, conf)
	if conf.infraTagger.IsCheckEligible(jmxCheckName) {
		tags = conf.infraTagger.AppendTags(tags)
	}

	if !isExcluded(metricName, conf.metricPrefix, conf.metricPrefixBlacklist) {
		metricName = conf.metricPrefix + metricName
	}

	mtype := enrichMetricType(ddSample.metricType)

	if filterList != nil {
		// Histograms and timings are stored under aggregate names (`.avg`, `.max`,
		// ...). Drop them here only when no exception can re-allow an aggregate;
		// otherwise leave them to the time sampler.
		var blocked bool
		if mtype == metrics.HistogramType {
			blocked = filterList.TestHistogramBase(metricName)
		} else {
			blocked = filterList.Test(metricName)
		}
		if blocked {
			tlmFilteredPoints.Inc()
			return []metrics.MetricSample{}
		}
	}

	if conf.serverlessMode { // we don't want to set the host while running in serverless mode
		hostnameFromTags = ""
	}

	// if 'ddSample.values' contains values we're enriching a multi-value
	// dogstatsd message and will create a MetricSample per value. If not
	// we will use 'ddSample.value'and return a single MetricSample
	unit := unitFromMetricType(ddSample.metricType, conf.enableTimingUnit)

	if len(ddSample.values) > 0 {
		for idx := range ddSample.values {
			dest = append(dest,
				metrics.MetricSample{
					Host:       hostnameFromTags,
					Name:       metricName,
					Tags:       tags,
					Mtype:      mtype,
					Value:      ddSample.values[idx],
					SampleRate: ddSample.sampleRate,
					RawValue:   ddSample.setValue,
					Timestamp:  tsToFloatForSamples(ddSample.ts),
					OriginInfo: extractedOrigin,
					ListenerID: listenerID,
					Source:     metricSource,
					Unit:       unit,
				})
		}
		return dest
	}

	// only one value contained, simple append it
	return append(dest, metrics.MetricSample{
		Host:       hostnameFromTags,
		Name:       metricName,
		Tags:       tags,
		Mtype:      mtype,
		Value:      ddSample.value,
		SampleRate: ddSample.sampleRate,
		RawValue:   ddSample.setValue,
		Timestamp:  tsToFloatForSamples(ddSample.ts),
		OriginInfo: extractedOrigin,
		ListenerID: listenerID,
		Source:     metricSource,
		Unit:       unit,
	})
}

func enrichEventPriority(priority eventPriority) metricsevent.Priority {
	switch priority {
	case priorityNormal:
		return metricsevent.PriorityNormal
	case priorityLow:
		return metricsevent.PriorityLow
	}
	return metricsevent.PriorityNormal
}

func enrichEventAlertType(dogstatsdAlertType alertType) metricsevent.AlertType {
	switch dogstatsdAlertType {
	case alertTypeSuccess:
		return metricsevent.AlertTypeSuccess
	case alertTypeInfo:
		return metricsevent.AlertTypeInfo
	case alertTypeWarning:
		return metricsevent.AlertTypeWarning
	case alertTypeError:
		return metricsevent.AlertTypeError
	}
	return metricsevent.AlertTypeSuccess
}

func enrichEvent(event dogstatsdEvent, origin string, processID uint32, conf enrichConfig) *metricsevent.Event {
	tags, hostnameFromTags, extractedOrigin, _, _ := extractTagsMetadata(event.tags, origin, processID, event.localData, event.externalData, event.cardinality, conf)

	enrichedEvent := &metricsevent.Event{
		Title:          event.title,
		Text:           event.text,
		Ts:             event.timestamp,
		Priority:       enrichEventPriority(event.priority),
		Tags:           tags,
		AlertType:      enrichEventAlertType(event.alertType),
		AggregationKey: event.aggregationKey,
		SourceTypeName: event.sourceType,
		OriginInfo:     extractedOrigin,
	}

	if len(event.hostname) != 0 {
		enrichedEvent.Host = event.hostname
	} else {
		enrichedEvent.Host = hostnameFromTags
	}
	return enrichedEvent
}

func enrichServiceCheckStatus(status serviceCheckStatus) servicecheck.ServiceCheckStatus {
	switch status {
	case serviceCheckStatusUnknown:
		return servicecheck.ServiceCheckUnknown
	case serviceCheckStatusOk:
		return servicecheck.ServiceCheckOK
	case serviceCheckStatusWarning:
		return servicecheck.ServiceCheckWarning
	case serviceCheckStatusCritical:
		return servicecheck.ServiceCheckCritical
	}
	return servicecheck.ServiceCheckUnknown
}

func enrichServiceCheck(serviceCheck dogstatsdServiceCheck, origin string, processID uint32, conf enrichConfig) *servicecheck.ServiceCheck {
	tags, hostnameFromTags, extractedOrigin, _, _ := extractTagsMetadata(serviceCheck.tags, origin, processID, serviceCheck.localData, serviceCheck.externalData, serviceCheck.cardinality, conf)

	enrichedServiceCheck := &servicecheck.ServiceCheck{
		CheckName:  serviceCheck.name,
		Ts:         serviceCheck.timestamp,
		Status:     enrichServiceCheckStatus(serviceCheck.status),
		Message:    serviceCheck.message,
		Tags:       tags,
		OriginInfo: extractedOrigin,
	}

	if len(serviceCheck.hostname) != 0 {
		enrichedServiceCheck.Host = serviceCheck.hostname
	} else {
		enrichedServiceCheck.Host = hostnameFromTags
	}
	return enrichedServiceCheck
}
