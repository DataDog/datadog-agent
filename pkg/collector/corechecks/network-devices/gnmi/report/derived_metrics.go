// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package report

import (
	"errors"
	"time"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/client"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
	devicemetadata "github.com/DataDog/datadog-agent/pkg/networkdevice/metadata"
	ndmutils "github.com/DataDog/datadog-agent/pkg/networkdevice/utils"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	pathInOctets    = "/openconfig/interfaces/interface/state/counters/in-octets"
	pathOutOctets   = "/openconfig/interfaces/interface/state/counters/out-octets"
	pathPortSpeed   = "/openconfig/interfaces/interface/ethernet/state/port-speed"
	pathMemoryUsed  = "/openconfig/components/component/state/memory/utilized"
	pathMemoryAvail = "/openconfig/components/component/state/memory/available"
)

const (
	metricBandwidthInUsage  = "snmp.ifBandwidthInUsage.rate"
	metricBandwidthOutUsage = "snmp.ifBandwidthOutUsage.rate"
	metricMemoryUsage       = "snmp.memory.usage"
	// metricSysUpTime matches the SNMP sysUpTime metric used by NDM for device uptime.
	metricSysUpTime = "snmp.sysUpTimeInstance"
)

// ReportDerivedMetrics emits evaluated NDM metrics such as interface utilization and memory usage.
func ReportDerivedMetrics(s Sender, cfg *config.CheckConfig, snapshot []client.CachedValue, bandwidthState BandwidthState) error {
	if s == nil {
		return errors.New("sender is nil")
	}
	if cfg == nil {
		return errors.New("check config is nil")
	}
	if bandwidthState == nil {
		return errors.New("bandwidth state is nil")
	}

	s = withMetricPrefix(s, cfg)
	baseTags := buildBaseTags(cfg, snapshot)
	deviceID := buildDeviceID(cfg)
	interfaceInventory := interfaceInventoryByName(deviceID, cfg.Profile, snapshot)

	reportCounterRates(s, cfg.Profile, baseTags, deviceID, snapshot, interfaceInventory, bandwidthState)
	reportInterfaceBandwidthUsage(s, baseTags, deviceID, cfg.Profile, snapshot, interfaceInventory, bandwidthState)
	reportMemoryUsage(s, cfg.Profile, snapshot, baseTags)
	reportSysUpTime(s, cfg.Profile, snapshot, baseTags)

	return nil
}

// reportSysUpTime emits snmp.sysUpTimeInstance in hundredths of a second, the
// SNMP sysUpTime unit. The device up_time path is preferred; otherwise uptime
// is derived from boot_time and the boot_time sample's device timestamp, which
// keeps agent/device clock skew out of the result. The agent clock is only used
// when the sample carries no timestamp.
func reportSysUpTime(s Sender, profile config.ProfileDefinition, snapshot []client.CachedValue, baseTags []string) {
	device := profile.Metadata.Resolved().Device
	index := indexSnapshot(snapshot)

	uptime, ok := uptimeFromUpTime(index, device.UpTime)
	if !ok {
		uptime, ok = uptimeFromBootTime(index, device.BootTime)
	}
	if !ok {
		return
	}
	s.Gauge(metricSysUpTime, uptime.Seconds()*100, "", ndmutils.CopyStrings(baseTags))
}

func uptimeFromUpTime(index snapshotIndex, path string) (time.Duration, bool) {
	cached, ok := firstDeviceNumericValue(index, path)
	if !ok {
		return 0, false
	}
	value, _ := decodeNumericValue(cached.Entry.Value)
	if value <= 0 {
		return 0, false
	}
	return time.Duration(value), true
}

func uptimeFromBootTime(index snapshotIndex, path string) (time.Duration, bool) {
	cached, ok := firstDeviceNumericValue(index, path)
	if !ok {
		return 0, false
	}
	value, _ := decodeNumericValue(cached.Entry.Value)
	bootTime, ok := epochFromBootTime(value)
	if !ok {
		return 0, false
	}
	now := cached.Entry.Timestamp
	if now.IsZero() {
		now = bandwidthTimeNow()
	}
	uptime := now.Sub(bootTime)
	if uptime <= 0 {
		return 0, false
	}
	return uptime, true
}

// minPlausibleBootTime rejects boot instants that cannot be real, such as a
// counter misread as an epoch timestamp.
var minPlausibleBootTime = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// epochFromBootTime converts an openconfig-system boot-time to an instant.
// The model specifies nanoseconds since the Unix epoch, but some targets
// (IOS-XE 17.18) report seconds. Any boot after 2001 is at least 1e18 in
// nanoseconds and below 1e11 in seconds, so the magnitude selects the unit
// unambiguously.
func epochFromBootTime(value float64) (time.Time, bool) {
	var bootTime time.Time
	switch {
	case value <= 0:
		return time.Time{}, false
	case value < 1e11:
		bootTime = time.Unix(0, int64(value*float64(time.Second)))
	case value < 1e14:
		bootTime = time.Unix(0, int64(value*float64(time.Millisecond)))
	case value < 1e17:
		bootTime = time.Unix(0, int64(value*float64(time.Microsecond)))
	default:
		bootTime = time.Unix(0, int64(value))
	}
	if bootTime.Before(minPlausibleBootTime) {
		return time.Time{}, false
	}
	return bootTime, true
}

func firstDeviceNumericValue(index snapshotIndex, path string) (client.CachedValue, bool) {
	if path == "" {
		return client.CachedValue{}, false
	}
	for _, cached := range selectSnapshotValues(index, path) {
		if _, ok := decodeNumericValue(cached.Entry.Value); ok {
			return cached, true
		}
	}
	return client.CachedValue{}, false
}

type interfaceBandwidthMetrics struct {
	inOctets  config.MetricConfig
	outOctets config.MetricConfig
	portSpeed config.MetricConfig
}

func interfaceBandwidthMetricsFromProfile(profile config.ProfileDefinition) interfaceBandwidthMetrics {
	var metrics interfaceBandwidthMetrics
	for _, metric := range profile.Metrics {
		switch metric.Metric {
		case "snmp.ifHCInOctets":
			metrics.inOctets = metric
		case "snmp.ifHCOutOctets":
			metrics.outOctets = metric
		case "snmp.ifInSpeed":
			metrics.portSpeed = metric
		case "snmp.ifOutSpeed":
			if metrics.portSpeed.Path == "" {
				metrics.portSpeed = metric
			}
		}
	}
	return metrics
}

func metricKeyValue(keys map[string]string, metric config.MetricConfig, segment, fallback string) string {
	keyName := metric.SubscriptionKeys()[segment]
	if keyName == "" {
		keyName = fallback
	}
	return keys[keyName]
}

// reportCounterRates emits <metric>.rate for every monotonic_count profile metric.
// Rates are computed from device sample timestamps (see counterRate) rather than
// with the sender's Rate type, which would time them by check runs.
func reportCounterRates(
	s Sender,
	profile config.ProfileDefinition,
	baseTags []string,
	deviceID string,
	snapshot []client.CachedValue,
	inventory map[string]devicemetadata.InterfaceMetadata,
	rates BandwidthState,
) {
	byPath := indexSnapshotByPath(snapshot)
	for _, metric := range profile.Metrics {
		if metric.Type != config.MetricTypeMonotonicCount {
			continue
		}
		for _, cached := range selectSnapshotValues(byPath, metric.Path) {
			value, ok := decodeMetricValue(cached.Entry.Value, metric.ValueMap)
			if !ok {
				continue
			}
			seriesID := "rate\x00" + metric.Metric + "\x00" + normalizeProfilePath(metric.Path) + "\x00" + cached.Key.KeysIdentity()
			rate, err := rates.counterRate(seriesID, 0, value, cached.Entry.Timestamp)
			if err != nil {
				log.Tracef("skip %s.rate: %s", metric.Metric, err)
				continue
			}
			tags := buildMetricTags(baseTags, metric, cached.Key.Keys)
			tags = enrichInterfaceMetricTags(tags, deviceID, metric, cached.Key.Keys, inventory)
			s.Gauge(metric.Metric+".rate", rate, "", tags)
		}
	}
}

type interfaceBandwidthData struct {
	name      string
	inSeries  string
	outSeries string
	inOctets  float64
	outOctets float64
	inTs      time.Time
	outTs     time.Time
	speed     uint64
	inTags    []string
	outTags   []string
}

func reportInterfaceBandwidthUsage(
	s Sender,
	baseTags []string,
	deviceID string,
	profile config.ProfileDefinition,
	snapshot []client.CachedValue,
	inventory map[string]devicemetadata.InterfaceMetadata,
	bandwidthState BandwidthState,
) {
	interfaces := collectInterfaceBandwidthData(baseTags, deviceID, profile, snapshot, inventory)
	for _, iface := range interfaces {
		if iface.speed == 0 {
			continue
		}
		if iface.inOctets >= 0 && len(iface.inTags) > 0 {
			emitBandwidthUsageRate(s, bandwidthState, iface.inSeries, "ifBandwidthInUsage", iface.speed, iface.inOctets, iface.inTs, iface.inTags)
		}
		if iface.outOctets >= 0 && len(iface.outTags) > 0 {
			emitBandwidthUsageRate(s, bandwidthState, iface.outSeries, "ifBandwidthOutUsage", iface.speed, iface.outOctets, iface.outTs, iface.outTags)
		}
	}
}

func collectInterfaceBandwidthData(
	baseTags []string,
	deviceID string,
	profile config.ProfileDefinition,
	snapshot []client.CachedValue,
	inventory map[string]devicemetadata.InterfaceMetadata,
) map[string]*interfaceBandwidthData {
	byPath := indexSnapshotByPath(snapshot)
	metrics := interfaceBandwidthMetricsFromProfile(profile)
	metricConfigs := [...]config.MetricConfig{metrics.inOctets, metrics.outOctets, metrics.portSpeed}
	interfaces := make(map[string]*interfaceBandwidthData)

	for metricIndex, metric := range metricConfigs {
		for _, cached := range selectSnapshotValues(byPath, metric.Path) {
			keysID := cached.Key.KeysIdentity()
			if keysID == "" {
				continue
			}

			scopeID := keysID
			if path, err := config.ParsePath(metric.Path, nil); err == nil && path.Origin != "" && path.Origin != "openconfig" {
				scopeID = path.Origin + "\x00" + keysID
			}
			entry := interfaces[scopeID]
			if metricIndex == 2 {
				if entry == nil {
					continue
				}
				value, ok := decodeMetricValue(cached.Entry.Value, metric.ValueMap)
				if ok && value > 0 {
					entry.speed = uint64(value)
				}
				continue
			}

			value, ok := decodeNumericValue(cached.Entry.Value)
			if !ok {
				continue
			}
			if entry == nil {
				interfaceName := metricKeyValue(cached.Key.Keys, metric, "interface", "name")
				if interfaceName == "" {
					continue
				}
				entry = &interfaceBandwidthData{name: interfaceName, inOctets: -1, outOctets: -1}
				interfaces[scopeID] = entry
			}
			tags := interfaceBandwidthTags(baseTags, deviceID, entry.name, inventory)
			if metricIndex == 0 {
				entry.inSeries = normalizeProfilePath(metric.Path) + "\x00" + keysID
				entry.inOctets = value
				entry.inTs = cached.Entry.Timestamp
				entry.inTags = tags
			} else {
				entry.outSeries = normalizeProfilePath(metric.Path) + "\x00" + keysID
				entry.outOctets = value
				entry.outTs = cached.Entry.Timestamp
				entry.outTags = tags
			}
		}
	}

	return interfaces
}

func interfaceBandwidthTags(baseTags []string, deviceID string, interfaceName string, inventory map[string]devicemetadata.InterfaceMetadata) []string {
	tags := append(ndmutils.CopyStrings(baseTags), "interface:"+interfaceName)
	iface, ok := inventory[interfaceName]
	if !ok || iface.Name == "" {
		return tags
	}

	if iface.Description != "" {
		tags = append(tags, "interface_alias:"+iface.Description)
	}
	return append(tags, internalInterfaceResourceTag(deviceID, iface.Name))
}

func emitBandwidthUsageRate(
	s Sender,
	bandwidthState BandwidthState,
	interfaceName string,
	usageName string,
	ifSpeed uint64,
	octets float64,
	sampleTime time.Time,
	tags []string,
) {
	usageValue := ((octets * 8) / float64(ifSpeed)) * 100.0
	interfaceID := interfaceName + "." + usageName
	rate, err := bandwidthState.calculateUsageRate(interfaceID, ifSpeed, usageValue, sampleTime)
	if err != nil {
		log.Tracef("skip bandwidth usage metric %s for %s: %s", usageName, interfaceName, err)
		return
	}

	metricName := "snmp." + usageName + ".rate"
	if usageName == "ifBandwidthInUsage" {
		metricName = metricBandwidthInUsage
	} else if usageName == "ifBandwidthOutUsage" {
		metricName = metricBandwidthOutUsage
	}
	s.Gauge(metricName, rate, "", tags)
}

func reportMemoryUsage(s Sender, profile config.ProfileDefinition, snapshot []client.CachedValue, baseTags []string) {
	usedMetric, freeMetric, ok := memoryMetricsFromProfile(profile)
	if !ok {
		return
	}

	usedPath := normalizeProfilePath(usedMetric.Path)
	freePath := normalizeProfilePath(freeMetric.Path)
	if _, ok := pathsShareParent(usedPath, freePath); !ok {
		log.Tracef("skip memory usage metric: %s and %s do not share the same parent path", usedPath, freePath)
		return
	}

	byPath := indexSnapshotByPath(snapshot)
	freeByKeys := indexCachedValuesByKeys(selectSnapshotValues(byPath, freeMetric.Path))

	for _, usedCached := range sortCachedValues(selectSnapshotValues(byPath, usedMetric.Path)) {
		keys := usedCached.Key.Keys
		if len(keys) == 0 {
			continue
		}

		freeCached, ok := freeByKeys[usedCached.Key.KeysIdentity()]
		if !ok {
			continue
		}

		used, ok := decodeNumericValue(usedCached.Entry.Value)
		if !ok {
			continue
		}
		free, ok := decodeNumericValue(freeCached.Entry.Value)
		if !ok {
			continue
		}

		usage, err := evaluateMemoryUsage(used, used+free)
		if err != nil {
			log.Tracef("skip memory usage metric for %s: %s", cacheKeysID(keys), err)
			continue
		}

		tags := buildMetricTags(baseTags, usedMetric, keys)
		s.Gauge(metricMemoryUsage, usage, "", tags)
	}
}

func memoryMetricsFromProfile(profile config.ProfileDefinition) (used config.MetricConfig, free config.MetricConfig, ok bool) {
	var foundUsed bool
	var foundFree bool
	for _, metric := range profile.Metrics {
		switch metric.Metric {
		case "snmp.memory.used":
			used = metric
			foundUsed = true
		case "snmp.memory.free":
			free = metric
			foundFree = true
		}
	}
	return used, free, foundUsed && foundFree
}

func evaluateMemoryUsage(memoryUsed float64, memoryTotal float64) (float64, error) {
	if memoryTotal == 0 {
		return 0, errors.New("cannot evaluate memory usage, total memory is 0")
	}
	if memoryUsed < 0 {
		return 0, errors.New("cannot evaluate memory usage, memory used is < 0")
	}
	return (memoryUsed / memoryTotal) * 100, nil
}
