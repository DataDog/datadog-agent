// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package report

import (
	"errors"
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	"github.com/DataDog/datadog-agent/pkg/util/log"

	"github.com/DataDog/datadog-agent/pkg/networkdevice/profile/profiledefinition"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/utils"
	"github.com/DataDog/datadog-agent/pkg/snmp/snmpintegration"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/checkconfig"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/valuestore"
)

// MetricSender is a wrapper around sender.Sender
type MetricSender struct {
	sender                  sender.Sender
	hostname                string
	submittedMetrics        int
	interfaceConfigs        []snmpintegration.InterfaceConfig
	interfaceBandwidthState InterfaceBandwidthState
	uptimeState             *UptimeState
}

// MetricSample is a collected metric sample with its metadata, ready to be submitted through the metric sender
type MetricSample struct {
	value      valuestore.ResultValue
	tags       []string
	symbol     profiledefinition.SymbolConfig
	forcedType profiledefinition.ProfileMetricType
	options    profiledefinition.MetricsConfigOption
}

// NewMetricSender create a new MetricSender
func NewMetricSender(sender sender.Sender, hostname string, interfaceConfigs []snmpintegration.InterfaceConfig, interfaceBandwidthState InterfaceBandwidthState) *MetricSender {
	return &MetricSender{
		sender:                  sender,
		hostname:                hostname,
		interfaceConfigs:        interfaceConfigs,
		interfaceBandwidthState: interfaceBandwidthState,
	}
}

// SetUptimeState attaches per-device uptime state that persists across check runs.
func (ms *MetricSender) SetUptimeState(state *UptimeState) {
	ms.uptimeState = state
}

// ReportMetrics reports metrics using Sender
func (ms *MetricSender) ReportMetrics(metrics []profiledefinition.MetricsConfig, values *valuestore.ResultValueStore, tags []string, deviceID string) {
	scalarSamples := make(map[string]MetricSample)
	columnSamples := make(map[string]map[string]MetricSample)
	explicitUptimeSeen := false

	for _, metric := range metrics {
		if metric.IsScalar() {
			if metric.Symbol.Name == checkconfig.UptimeMetricName {
				if explicitUptimeSeen {
					continue
				}
				explicitUptimeSeen = true
			}
			sample, err := ms.reportScalarMetrics(metric, values, tags)
			if err != nil {
				continue
			}
			if _, ok := EvaluatedSampleDependencies[sample.symbol.Name]; !ok {
				continue
			}
			scalarSamples[sample.symbol.Name] = sample
		} else if metric.IsColumn() {
			samples := ms.reportColumnMetrics(metric, values, tags, deviceID)

			for name, sampleRows := range samples {
				if _, ok := EvaluatedSampleDependencies[name]; !ok {
					continue
				}
				columnSamples[name] = sampleRows
			}
		}
	}

	if !explicitUptimeSeen {
		ms.reportUptime(values, tags)
	}

	err := ms.tryReportMemoryUsage(scalarSamples, columnSamples)
	if err != nil {
		log.Debugf("error reporting memory usage : %v", err)
	}
}

// GetCheckInstanceMetricTags returns check instance metric tags
func (ms *MetricSender) GetCheckInstanceMetricTags(metricTags []profiledefinition.MetricTagConfig, values *valuestore.ResultValueStore) []string {
	var globalTags []string

	for _, metricTag := range metricTags {
		value, err := values.GetScalarValue(metricTag.Symbol.OID)
		if err != nil {
			continue
		}
		newValue, err := processValueUsingSymbolConfig(value, profiledefinition.SymbolConfig(metricTag.Symbol))
		if err != nil {
			log.Debugf("error processing value using symbol config (%#v) to string : %v", value, err)
			continue
		}
		strValue, err := newValue.ToString()
		if err != nil {
			log.Debugf("error converting value (%#v) to string : %v", newValue, err)
			continue
		}
		globalTags = append(globalTags, checkconfig.BuildMetricTagsFromValue(&metricTag, strValue)...)
	}
	return globalTags
}

func (ms *MetricSender) reportScalarMetrics(metric profiledefinition.MetricsConfig, values *valuestore.ResultValueStore, tags []string) (MetricSample, error) {
	value, err := getScalarValueFromSymbol(values, metric.Symbol)
	if err != nil {
		log.Debugf("report scalar: error getting scalar value: %v", err)
		return MetricSample{}, err
	}

	scalarTags := utils.CopyStrings(tags)
	scalarTags = append(scalarTags, metric.GetSymbolTags()...)
	sample := MetricSample{
		value:      value,
		tags:       scalarTags,
		symbol:     metric.Symbol,
		forcedType: metric.MetricType,
		options:    metric.Options,
	}
	ms.sendMetric(sample)
	return sample, nil
}

func (ms *MetricSender) reportColumnMetrics(metricConfig profiledefinition.MetricsConfig, values *valuestore.ResultValueStore, tags []string, deviceID string) map[string]map[string]MetricSample {
	rowTagsCache := make(map[string][]string)
	skippedInterfaceIndexes := make(map[string]bool)
	var missingOIDs []*valuestore.OIDNotFoundError

	samples := map[string]map[string]MetricSample{}

	for _, symbol := range metricConfig.Symbols {
		var metricValues map[string]valuestore.ResultValue

		if symbol.ConstantValueOne {
			metricValues = getConstantMetricValues(metricConfig.MetricTags, values)
		} else {
			var err error
			metricValues, err = getColumnValueFromSymbol(values, symbol)
			if err != nil {
				var oidErr *valuestore.OIDNotFoundError
				if errors.As(err, &oidErr) {
					missingOIDs = append(missingOIDs, oidErr)
				} else {
					log.Debugf("report column: error getting column value: %v", err)
				}
				continue
			}
		}
		for fullIndex, value := range metricValues {
			_, skip := skippedInterfaceIndexes[fullIndex]
			if skip && isInterfaceTableMetric(symbol.OID) {
				continue
			}

			// cache row tags by fullIndex to avoid rebuilding it for every column rows
			if _, ok := rowTagsCache[fullIndex]; !ok {
				tmpTags := utils.CopyStrings(tags)
				tmpTags = append(tmpTags, metricConfig.StaticTags...)
				tmpTags = append(tmpTags, getTagsFromMetricTagConfigList(metricConfig.MetricTags, fullIndex, values)...)
				if isInterfaceTableMetric(symbol.OID) {
					interfaceCfg, err := getInterfaceConfig(ms.interfaceConfigs, fullIndex, tmpTags)
					if err != nil {
						log.Tracef("unable to tag snmp.%s metric with interface_config data: %s", symbol.Name, err.Error())
					}
					if interfaceCfg.Disabled {
						skippedInterfaceIndexes[fullIndex] = true
						continue
					}
					tmpTags = append(tmpTags, interfaceCfg.Tags...)

					tmpTags = addInternalResourceTag(tmpTags, fmt.Sprintf("ndm_interface:%s:%s", deviceID, fullIndex))
				}
				rowTagsCache[fullIndex] = tmpTags
			}
			rowTags := rowTagsCache[fullIndex]
			sample := MetricSample{
				value:      value,
				tags:       rowTags,
				symbol:     symbol,
				forcedType: metricConfig.MetricType,
				options:    metricConfig.Options,
			}
			ms.sendMetric(sample)
			if _, ok := samples[sample.symbol.Name]; !ok {
				samples[sample.symbol.Name] = make(map[string]MetricSample)
			}
			samples[sample.symbol.Name][fullIndex] = sample
			ms.sendInterfaceVolumeMetrics(symbol, fullIndex, values, rowTags)
		}
	}
	if len(missingOIDs) > 0 {
		log.Debugf("report column: missing OIDs: %v", valuestore.ListOIDs(missingOIDs))
	}
	return samples
}

func (ms *MetricSender) sendMetric(metricSample MetricSample) {
	metricFullName := "snmp." + metricSample.symbol.Name
	forcedType := metricSample.forcedType
	if metricSample.symbol.MetricType != "" {
		forcedType = metricSample.symbol.MetricType
	}
	if forcedType == "" {
		if metricSample.value.SubmissionType != "" {
			forcedType = metricSample.value.SubmissionType
		} else {
			forcedType = profiledefinition.ProfileMetricTypeGauge
		}
	} else if forcedType == "flag_stream" {
		strValue, err := metricSample.value.ToString()
		if err != nil {
			log.Debugf("error converting value (%#v) to string : %v", metricSample.value, err)
			return
		}
		options := metricSample.options
		floatValue, err := getFlagStreamValue(options.Placement, strValue)
		if err != nil {
			log.Debugf("metric `%s`: failed to get flag stream value: %s", metricFullName, err)
			return
		}
		metricFullName = metricFullName + "." + options.MetricSuffix
		metricSample.value = valuestore.ResultValue{Value: floatValue}
		forcedType = profiledefinition.ProfileMetricTypeGauge
	}

	floatValue, err := metricSample.value.ToFloat64()
	if err != nil {
		log.Debugf("metric `%s`: failed to convert to float64: %s", metricFullName, err)
		return
	}

	scaleFactor := metricSample.symbol.ScaleFactor
	if scaleFactor != 0 {
		floatValue *= scaleFactor
	}

	switch forcedType {
	case profiledefinition.ProfileMetricTypeGauge:
		ms.Gauge(metricFullName, floatValue, metricSample.tags)
		ms.submittedMetrics++
	case profiledefinition.ProfileMetricTypeCounter, profiledefinition.ProfileMetricTypeRate:
		ms.Rate(metricFullName, floatValue, metricSample.tags)
		ms.submittedMetrics++
	case profiledefinition.ProfileMetricTypePercent:
		ms.Rate(metricFullName, floatValue*100, metricSample.tags)
		ms.submittedMetrics++
	case profiledefinition.ProfileMetricTypeMonotonicCount:
		ms.MonotonicCount(metricFullName, floatValue, metricSample.tags)
		ms.submittedMetrics++
	case profiledefinition.ProfileMetricTypeMonotonicCountAndRate:
		ms.MonotonicCount(metricFullName, floatValue, metricSample.tags)
		ms.Rate(metricFullName+".rate", floatValue, metricSample.tags)
		ms.submittedMetrics += 2
	default:
		log.Debugf("metric `%s`: unsupported forcedType: %s", metricFullName, forcedType)
		return
	}
}

// Gauge wraps Sender.Gauge
func (ms *MetricSender) Gauge(metric string, value float64, tags []string) {
	ms.sender.Gauge(metric, value, ms.hostname, tags)
}

// Rate wraps Sender.Rate
func (ms *MetricSender) Rate(metric string, value float64, tags []string) {
	ms.sender.Rate(metric, value, ms.hostname, tags)
}

// MonotonicCount wraps Sender.MonotonicCount
func (ms *MetricSender) MonotonicCount(metric string, value float64, tags []string) {
	ms.sender.MonotonicCount(metric, value, ms.hostname, tags)
}

// ServiceCheck wraps Sender.ServiceCheck
func (ms *MetricSender) ServiceCheck(CheckName string, status servicecheck.ServiceCheckStatus, tags []string, message string) {
	ms.sender.ServiceCheck(CheckName, status, ms.hostname, tags, message)
}

// GetSubmittedMetrics returns submitted metrics count
func (ms *MetricSender) GetSubmittedMetrics() int {
	return ms.submittedMetrics
}

func getFlagStreamValue(placement uint, strValue string) (float64, error) {
	index := placement - 1
	if int(index) >= len(strValue) {
		return 0, fmt.Errorf("flag stream index `%d` not found in `%s`", index, strValue)
	}
	charAtIndex := strValue[index]
	floatValue := 0.0
	if charAtIndex == '1' {
		floatValue = 1.0
	}
	return floatValue, nil
}
