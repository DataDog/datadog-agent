// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package report

import (
	"math"

	"github.com/DataDog/datadog-agent/pkg/networkdevice/profile/profiledefinition"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/utils"
	"github.com/DataDog/datadog-agent/pkg/util/log"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/checkconfig"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/valuestore"
)

const (
	// snmpEngineTimeScaleFactor converts snmpEngineTime (seconds) to centiseconds to match sysUpTime.
	snmpEngineTimeScaleFactor = 100.0
	// uptimeComparisonToleranceCS is the 1-second tolerance (in centiseconds) within which sysUpTime
	// is preferred over snmpEngineTime to preserve centisecond precision on unwrapped devices.
	uptimeComparisonToleranceCS = 100.0
)

func readUptimeCandidate(values *valuestore.ResultValueStore, oid string, scaleFactor float64) (float64, bool) {
	if values == nil {
		return 0, false
	}
	rawVal, err := values.GetScalarValue(oid)
	if err != nil {
		return 0, false
	}
	floatVal, err := rawVal.ToFloat64()
	if err != nil {
		log.Debugf("uptime candidate OID %s: failed to convert value (%#v) to float64: %v", oid, rawVal.Value, err)
		return 0, false
	}
	if math.IsNaN(floatVal) || math.IsInf(floatVal, 0) || floatVal < 0 {
		log.Debugf("uptime candidate OID %s: ignoring invalid value %v", oid, floatVal)
		return 0, false
	}
	scaled := floatVal * scaleFactor
	if math.IsInf(scaled, 0) {
		log.Debugf("uptime candidate OID %s: ignoring overflowed scaled value %v", oid, scaled)
		return 0, false
	}
	return scaled, true
}

func selectBestUptime(values *valuestore.ResultValueStore) (float64, bool) {
	if values == nil {
		return 0, false
	}
	sysUpTimeCS, hasSysUpTime := readUptimeCandidate(values, checkconfig.SysUpTimeOID, 1)
	engineTimeCS, hasEngineTime := readUptimeCandidate(values, checkconfig.SnmpEngineTimeOID, snmpEngineTimeScaleFactor)

	if hasSysUpTime && hasEngineTime {
		if engineTimeCS > sysUpTimeCS+uptimeComparisonToleranceCS {
			return engineTimeCS, true
		}
		return sysUpTimeCS, true
	}
	if hasSysUpTime {
		return sysUpTimeCS, true
	}
	if hasEngineTime {
		return engineTimeCS, true
	}
	return 0, false
}

func (ms *MetricSender) reportUptime(values *valuestore.ResultValueStore, tags []string) {
	uptimeCS, ok := selectBestUptime(values)
	if !ok {
		return
	}
	sample := MetricSample{
		value:      valuestore.ResultValue{Value: uptimeCS},
		tags:       utils.CopyStrings(tags),
		symbol:     profiledefinition.SymbolConfig{Name: checkconfig.UptimeMetricName},
		forcedType: profiledefinition.ProfileMetricTypeGauge,
	}
	ms.sendMetric(sample)
}
