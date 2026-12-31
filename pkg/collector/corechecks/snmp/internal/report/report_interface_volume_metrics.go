// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package report

import (
	"fmt"
	"time"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/valuestore"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/profile/profiledefinition"
	"github.com/DataDog/datadog-agent/pkg/snmp/snmpintegration"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// TimeNow is the unix time to use for rate (delta) calculations
var TimeNow = time.Now

var bandwidthMetricNameToUsage = map[string]string{
	"ifHCInOctets":  "ifBandwidthInUsage",
	"ifHCOutOctets": "ifBandwidthOutUsage",
}

const ifHighSpeedOID = "1.3.6.1.2.1.31.1.1.1.15"

// sendInterfaceVolumeMetrics is responsible for handling special interface related metrics like:
//   - bandwidth usage metric
//   - if speed metrics based on custom interface speed and ifHighSpeed
func (ms *MetricSender) sendInterfaceVolumeMetrics(symbol profiledefinition.SymbolConfig, fullIndex string, values *valuestore.ResultValueStore, tags []string) {
	err := ms.sendBandwidthUsageMetric(symbol, fullIndex, values, tags)
	if err != nil {
		log.Debugf("failed to send bandwidth usage metric: %s", err)
	}

	ms.sendIfSpeedMetrics(symbol, fullIndex, values, tags)
}

func (ms *MetricSender) sendInterfaceVolumeMetricsWithSample(sample MetricSample, fullIndex string, values *valuestore.ResultValueStore, tags []string) {
	if _, ok := bandwidthMetricNameToUsage[sample.symbol.Name]; ok {
		octetsFloatValue, err := scaledSampleFloat64(sample)
		if err != nil {
			log.Debugf("failed to send bandwidth usage metric: failed to convert octetsValue to float64: %s", err)
		} else if err := ms.sendBandwidthUsageMetricForValue(sample.symbol.Name, octetsFloatValue, fullIndex, values, tags); err != nil {
			log.Debugf("failed to send bandwidth usage metric: %s", err)
		}
	}

	ms.sendIfSpeedMetrics(sample.symbol, fullIndex, values, tags)
}

/*
sendBandwidthUsageMetric evaluate and report input/output bandwidth usage.
If any of `ifHCInOctets`, `ifHCOutOctets`  or `ifHighSpeed` is missing then bandwidth will not be reported.

Bandwidth usage is:

interface[In|Out]Octets(t+dt) - interface[In|Out]Octets(t)
----------------------------------------------------------
dt*interfaceSpeed

Given:
* ifHCInOctets: the total number of octets received on the interface.
* ifHCOutOctets: The total number of octets transmitted out of the interface.
* ifHighSpeed: An estimate of the interface's current bandwidth in Mb/s (10^6 bits
per second). It is constant in time, can be overwritten by the system admin.
It is the total available bandwidth.
Bandwidth usage is evaluated as: ifHC[In|Out]Octets/ifHighSpeed and reported as *Rate*
*/
func (ms *MetricSender) sendBandwidthUsageMetric(symbol profiledefinition.SymbolConfig, fullIndex string, values *valuestore.ResultValueStore, tags []string) error {
	if _, ok := bandwidthMetricNameToUsage[symbol.Name]; !ok {
		return nil
	}
	ifSpeed, updatedTags, err := ms.resolveBandwidthInterfaceSpeed(symbol.Name, fullIndex, values, tags)
	if err != nil {
		return err
	}

	metricValues, err := getColumnValueFromSymbol(values, symbol)
	if err != nil {
		return fmt.Errorf("bandwidth usage: missing `%s` metric, skipping this row. fullIndex=%s", symbol.Name, fullIndex)
	}

	octetsValue, ok := metricValues[fullIndex]
	if !ok {
		return fmt.Errorf("bandwidth usage: missing value for `%s` metric, skipping this row. fullIndex=%s", symbol.Name, fullIndex)
	}

	octetsFloatValue, err := octetsValue.ToFloat64()
	if err != nil {
		return fmt.Errorf("failed to convert octetsValue to float64: %s", err)
	}
	if symbol.ScaleFactor != 0 {
		octetsFloatValue *= symbol.ScaleFactor
	}
	return ms.submitBandwidthUsageMetric(symbol.Name, octetsFloatValue, ifSpeed, fullIndex, updatedTags)
}

func (ms *MetricSender) sendBandwidthUsageMetricForValue(symbolName string, octetsFloatValue float64, fullIndex string, values *valuestore.ResultValueStore, tags []string) error {
	ifSpeed, updatedTags, err := ms.resolveBandwidthInterfaceSpeed(symbolName, fullIndex, values, tags)
	if err != nil {
		return err
	}
	return ms.submitBandwidthUsageMetric(symbolName, octetsFloatValue, ifSpeed, fullIndex, updatedTags)
}

func (ms *MetricSender) resolveBandwidthInterfaceSpeed(symbolName string, fullIndex string, values *valuestore.ResultValueStore, tags []string) (uint64, []string, error) {
	var ifSpeed uint64
	interfaceConfig, err := getInterfaceConfig(ms.interfaceConfigs, fullIndex, tags)
	if err == nil {
		switch symbolName {
		case "ifHCInOctets":
			ifSpeed = interfaceConfig.InSpeed
		case "ifHCOutOctets":
			ifSpeed = interfaceConfig.OutSpeed
		}
		tags = append(tags, interfaceConfig.Tags...)
	}
	if ifSpeed == 0 {
		ifHighSpeed, err := ms.getIfHighSpeed(fullIndex, values)
		if err != nil {
			return 0, nil, err
		}
		ifSpeed = ifHighSpeed
	}
	return ifSpeed, tags, nil
}

func (ms *MetricSender) submitBandwidthUsageMetric(symbolName string, octetsFloatValue float64, ifSpeed uint64, fullIndex string, tags []string) error {
	usageName, ok := bandwidthMetricNameToUsage[symbolName]
	if !ok {
		return nil
	}
	usageValue := ((octetsFloatValue * 8) / (float64(ifSpeed))) * 100.0

	rate, err := ms.interfaceBandwidthState.calculateBandwidthUsageRate(fullIndex, usageName, ifSpeed, usageValue)
	if err != nil {
		return err
	}
	sample := MetricSample{
		value:      valuestore.ResultValue{SubmissionType: profiledefinition.ProfileMetricTypeGauge, Value: rate},
		tags:       tags,
		symbol:     profiledefinition.SymbolConfig{Name: usageName + ".rate"},
		forcedType: profiledefinition.ProfileMetricTypeGauge,
		options:    profiledefinition.MetricsConfigOption{},
	}
	ms.sendMetric(sample)
	return nil
}

func (ms *MetricSender) sendIfSpeedMetrics(symbol profiledefinition.SymbolConfig, fullIndex string, values *valuestore.ResultValueStore, tags []string) {
	// We are piggybacking on presence of ifHCInOctets as a way to 1/ submit ifSpeed metrics only once, 2/ have corresponding fullIndex and 3/ tags.
	// If needed, we can improve (at cost of complexity) by sending ifSpeed metrics based on presence of multiple metrics like ifHCInOctets/ifHCOutOctets/ifHighSpeed.
	// I think it's reasonable for now, for simplify, to only rely on ifHCInOctets that should be present in the vast majority of cases.
	if symbol.Name != "ifHCInOctets" {
		return
	}
	interfaceConfig, err := getInterfaceConfig(ms.interfaceConfigs, fullIndex, tags)
	if err != nil {
		log.Tracef("continue with empty interfaceConfig: %s", err)
		interfaceConfig = snmpintegration.InterfaceConfig{}
	}
	tags = append(tags, interfaceConfig.Tags...)

	ifHighSpeed, err := ms.getIfHighSpeed(fullIndex, values)
	if err != nil {
		log.Tracef("continue with empty interfaceConfig: %s", err)
		ifHighSpeed = 0
	}
	ms.sendIfSpeedMetric("ifInSpeed", interfaceConfig.InSpeed, ifHighSpeed, tags)
	ms.sendIfSpeedMetric("ifOutSpeed", interfaceConfig.OutSpeed, ifHighSpeed, tags)
}

func (ms *MetricSender) sendIfSpeedMetric(symbolName string, customSpeed uint64, ifHighSpeed uint64, tags []string) {
	ifSpeed := customSpeed
	speedSource := "custom"
	if customSpeed == 0 {
		ifSpeed = ifHighSpeed
		speedSource = "device"
	}
	if ifSpeed == 0 {
		return
	}

	newTags := append([]string{"speed_source:" + speedSource}, tags...)
	ms.sendMetric(MetricSample{
		value:      valuestore.ResultValue{Value: float64(ifSpeed)},
		tags:       newTags,
		symbol:     profiledefinition.SymbolConfig{Name: symbolName},
		forcedType: profiledefinition.ProfileMetricTypeGauge,
		options:    profiledefinition.MetricsConfigOption{},
	})
}

// getIfHighSpeed returns getIfHighSpeed collected via SNMP
func (ms *MetricSender) getIfHighSpeed(fullIndex string, values *valuestore.ResultValueStore) (uint64, error) {
	ifHighSpeedValues, err := values.GetColumnValues(ifHighSpeedOID)
	if err != nil {
		return 0, fmt.Errorf("bandwidth usage: missing `ifHighSpeed` metric, skipping metric. fullIndex=%s", fullIndex)
	}
	ifHighSpeedValue, ok := ifHighSpeedValues[fullIndex]
	if !ok {
		return 0, fmt.Errorf("bandwidth usage: missing value for `ifHighSpeed`, skipping this row. fullIndex=%s", fullIndex)
	}

	ifHighSpeedFloatValue, err := ifHighSpeedValue.ToFloat64()
	if err != nil {
		return 0, fmt.Errorf("failed to convert ifHighSpeedValue to float64: %s", err)
	}
	if ifHighSpeedFloatValue == 0.0 {
		return 0, fmt.Errorf("bandwidth usage: zero or invalid value for ifHighSpeed, skipping this row. fullIndex=%s, ifHighSpeedValue=%#v", fullIndex, ifHighSpeedValue)
	}
	return uint64(ifHighSpeedFloatValue) * (1e6), nil
}
