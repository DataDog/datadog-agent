// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package report implements Versa metadata and metrics reporting
package report

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/versa/client"
	ndmsender "github.com/DataDog/datadog-agent/pkg/networkdevice/sender"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"go.uber.org/multierr"
)

const (
	defaultIPTag                  = "device_ip"
	versaMetricPrefix             = "versa."
	versaTimestampFormat          = "2006-01-02 15:04:05.0"
	alternateVersaTimestampFormat = "2006/01/02 15:04:05"
	timestampExpiration           = 6 * time.Hour
)

var (
	versaUptimeRegex = regexp.MustCompile(`(?i)(\S+)\s+(year?|days?|hours?|minutes?|seconds?)`)
)

type (
	// Sender implements methods for sending Versa metrics and metadata
	Sender struct {
		ndmsender.Sender
		namespace string
	}

	partition struct {
		Name      string
		Size      float64
		Free      float64
		UsedRatio float64
	}
)

// NewSender returns a new VersaSender
func NewSender(sender sender.Sender, namespace string) *Sender {
	return &Sender{
		Sender:    ndmsender.NewSender(sender, "versa", namespace),
		namespace: namespace,
	}
}

// SendDeviceMetrics sends device hardware metrics
func (s *Sender) SendDeviceMetrics(appliances []client.Appliance) {
	newTimestamps := make(map[string]float64)

	for _, appliance := range appliances {
		tags := s.GetDeviceTags(defaultIPTag, appliance.IPAddress)
		key := ndmsender.GetMetricKey("device_metrics", appliance.IPAddress)

		// Convert lastUpdatedTime to unix timestamp
		lastUpdatedTime, err := parseTimestamp(appliance.LastUpdatedTime)
		if err != nil {
			log.Warnf("Error parsing timestamp %s: %s. Sending device metrics...", appliance.LastUpdatedTime, err)
			lastUpdatedTime = float64(TimeNow().UnixMilli())
		} else if olderThanDedupeHorizon(lastUpdatedTime/1000, ndmsender.TimeNow()) {
			// Its watermark would expire on the next Commit, so a stale appliance would
			// be re-sent on every run.
			log.Debugf("Skipping device metrics for %s: last updated %s, older than the %s dedupe horizon", appliance.IPAddress, appliance.LastUpdatedTime, dedupeHorizon)
			continue
		}
		ts := lastUpdatedTime / 1000 // convert to seconds
		// The watermark is stored in seconds for the same reason as in bucketTimestamp:
		// expireTimeSent compares it against an epoch seconds cutoff.
		if !s.ShouldSendEntry(key, ts) {
			// If the timestamp is before the max timestamp already sent, do not re-send
			continue
		}
		ndmsender.SetNewSentTimestamp(newTimestamps, key, ts)

		cpuLoad := appliance.Hardware.CPULoad

		// Parse memory metrics
		sendMemUsage := true
		memFree, err := parseSize(appliance.Hardware.FreeMemory)
		if err != nil {
			log.Warnf("Error parsing FreeMemory %s: %s", appliance.Hardware.FreeMemory, err)
			sendMemUsage = false
			memFree = 0
		}
		memTotal, err := parseSize(appliance.Hardware.Memory)
		if err != nil {
			log.Warnf("Error parsing Memory %s: %s", appliance.Hardware.Memory, err)
			sendMemUsage = false
			memTotal = 1
		}
		memUsage := 100 - (memFree / memTotal * float64(100))

		// Parse disk metrics
		sendDiskUsage := true
		diskFree, err := parseSize(appliance.Hardware.FreeDisk)
		if err != nil {
			log.Warnf("Error parsing FreeDisk %s: %s", appliance.Hardware.FreeDisk, err)
			sendDiskUsage = false
			diskFree = 0
		}
		diskSize, err := parseSize(appliance.Hardware.DiskSize)
		if err != nil {
			log.Warnf("Error parsing DiskSize %s: %s", appliance.Hardware.DiskSize, err)
			sendDiskUsage = false
			diskSize = 1
		}
		diskUsage := 100 - (diskFree / diskSize * float64(100))

		s.GaugeWithTimestampWrapper(versaMetricPrefix+"cpu.usage", float64(cpuLoad), tags, ts) // Using CPUUserNew and CPUSystem (not new...) to match vManage UI
		if sendMemUsage {
			s.GaugeWithTimestampWrapper(versaMetricPrefix+"memory.usage", memUsage, tags, ts)
		}
		if sendDiskUsage {
			s.GaugeWithTimestampWrapper(versaMetricPrefix+"disk.usage", diskUsage, tags, ts)
		}
	}

	s.UpdateTimestamps(newTimestamps)
}

// SendDeviceStatusMetrics sends device status metrics
func (s *Sender) SendDeviceStatusMetrics(deviceStatus map[string]float64) {
	for device, status := range deviceStatus {
		tags := s.GetDeviceTags(defaultIPTag, device)
		s.Gauge(versaMetricPrefix+"device.reachable", status, "", tags)
		if status > 0 {
			s.Gauge(versaMetricPrefix+"device.unreachable", 0, "", tags)
		} else {
			s.Gauge(versaMetricPrefix+"device.unreachable", 1, "", tags)
		}
	}
}

// SendUptimeMetrics sends device uptime metrics
func (s *Sender) SendUptimeMetrics(uptimes map[string]float64) {
	for device, uptime := range uptimes {
		tags := s.GetDeviceTags(defaultIPTag, device)
		s.Gauge(versaMetricPrefix+"device.uptime", uptime, "", tags)
	}
}

// SendSLAMetrics sends SLA metrics retrieved from Versa Analytics
func (s *Sender) SendSLAMetrics(tenant string, slaMetrics []client.SLAMetrics, deviceNameToIDMap map[string]string) {
	newTimestamps := make(map[string]float64)

	for _, slaMetricsResponse := range slaMetrics {
		var tags = []string{
			"local_site:" + slaMetricsResponse.LocalSite,
			"remote_site:" + slaMetricsResponse.RemoteSite,
			"local_access_circuit:" + slaMetricsResponse.LocalAccessCircuit,
			"remote_access_circuit:" + slaMetricsResponse.RemoteAccessCircuit,
			"forwarding_class:" + slaMetricsResponse.ForwardingClass,
		}
		if deviceIP, ok := deviceNameToIDMap[strings.ToLower(slaMetricsResponse.LocalSite)]; ok {
			tags = append(tags, s.GetDeviceTags(defaultIPTag, deviceIP)...)
		}

		ts, send := s.bucketTimestamp("sla_metrics", tenant, slaMetricsResponse.DrillKey, slaMetricsResponse.Timestamp, slaMetricsResponse.ClosedAt, newTimestamps)
		if !send {
			continue
		}

		s.sendBucketGauge("sla.delay", slaMetricsResponse.Delay, tags, ts)
		s.sendBucketGauge("sla.fwd_delay_var", slaMetricsResponse.FwdDelayVar, tags, ts)
		s.sendBucketGauge("sla.rev_delay_var", slaMetricsResponse.RevDelayVar, tags, ts)
		s.sendBucketGauge("sla.fwd_loss_ratio", slaMetricsResponse.FwdLossRatio, tags, ts)
		s.sendBucketGauge("sla.rev_loss_ratio", slaMetricsResponse.RevLossRatio, tags, ts)
		s.sendBucketGauge("sla.pdu_loss_ratio", slaMetricsResponse.PDULossRatio, tags, ts)
	}

	s.UpdateTimestamps(newTimestamps)
}

// SendTimeseriesFallbacks counts, as versa.timeseries.fallback, each timeseries call that
// was answered from tableData this run, tagged by tenant, query and reason, so a fallback
// can be monitored rather than only seen in the log.
func (s *Sender) SendTimeseriesFallbacks(fallbacks []client.Fallback) {
	for _, f := range fallbacks {
		s.Count(versaMetricPrefix+"timeseries.fallback", 1, "", []string{
			"tenant:" + f.Tenant,
			"query:" + f.Query,
			"reason:" + string(f.Reason),
		})
	}
}

// dedupeHorizon is how long the shared sender keeps a dedupe watermark.
const dedupeHorizon = ndmsender.TimestampExpiration

// settleWindow is how long after a bucket closes it is re-sent on every run. Versa
// Analytics can still add late data to a closed bucket, and a gauge re-sent at the same
// timestamp replaces the earlier value, so the corrected value wins. It is measured from
// the bucket's close, not its timestamp, which is the bucket's start: a 15 minute bucket's
// timestamp is already 15 minutes old when it closes.
const settleWindow = 10 * time.Minute

// olderThanDedupeHorizon reports whether a timestamp in epoch seconds is older than the
// dedupe horizon at now. Such an entry is not submitted: its watermark would expire on the
// next Commit, so the same entry would be admitted again on every run.
func olderThanDedupeHorizon(seconds float64, now time.Time) bool {
	return seconds < float64(now.Add(-dedupeHorizon).Unix())
}

// bucketTimestamp decides how one entry of a timeseries capable endpoint should be
// submitted. A zero entry timestamp means the row came from a tableData query, which
// aggregates the whole lookback window and carries no bucket time, so it is sent at
// collection time as it always has been. Otherwise the returned timestamp is in seconds
// for GaugeWithTimestamp, and the entry is skipped when that bucket has already been sent
// by an earlier run, which happens whenever the lookback window is longer than the check
// interval.
//
// A bucket that closed within the settle window is sent again even when the watermark
// covers it. closedAtMillis is zero when the close is unknown, and such a bucket is sent
// once and never re-sent. A close in the future, from clock skew, is not re-sent either.
func (s *Sender) bucketTimestamp(metric string, tenant string, drillKey string, timestampMillis int64, closedAtMillis int64, newTimestamps map[string]float64) (float64, bool) {
	if timestampMillis == 0 {
		return 0, true
	}
	// The tenant belongs in the key: Run calls the senders once per organization, each
	// call commits its timestamps, and templated site naming means two organizations can
	// produce the same drill key. Without it the second organization's buckets would look
	// like ones already sent and be dropped on every run.
	key := ndmsender.GetMetricKey(metric, tenant, drillKey)
	// Seconds, not milliseconds: IntegrationSender.expireTimeSent drops watermarks older
	// than six hours by comparing them against an epoch seconds cutoff, so a millisecond
	// watermark is always in the future and the key is never expired. Buckets are minutes
	// apart, so second resolution still tells two of them apart.
	seconds := float64(timestampMillis) / 1000
	// A bucket older than the dedupe horizon is not submitted: its watermark would expire
	// on the next Commit, so a stalled entity still inside a longer lookback window (DIA
	// queries a full day) would have the same bucket admitted again on every run.
	now := ndmsender.TimeNow()
	if olderThanDedupeHorizon(seconds, now) {
		return 0, false
	}
	if s.ShouldSendEntry(key, seconds) {
		ndmsender.SetNewSentTimestamp(newTimestamps, key, seconds)
		return seconds, true
	}
	if closedAtMillis != 0 && closedAtMillis >= now.Add(-settleWindow).UnixMilli() && closedAtMillis <= now.UnixMilli() {
		// Re-sent without touching newTimestamps: UpdateTimestamps overwrites, so recording
		// this older bucket would move the watermark back.
		return seconds, true
	}
	return 0, false
}

// sendBucketGauge sends a gauge at the given bucket timestamp, or at collection time when
// the timestamp is zero.
func (s *Sender) sendBucketGauge(name string, value float64, tags []string, ts float64) {
	if ts == 0 {
		s.Gauge(versaMetricPrefix+name, value, "", tags)
		return
	}
	s.GaugeWithTimestampWrapper(versaMetricPrefix+name, value, tags, ts)
}

// SendLinkUsageMetrics sends link usage metrics retrieved from Versa Analytics
func (s *Sender) SendLinkUsageMetrics(tenant string, linkUsageMetrics []client.LinkUsageMetrics, deviceNameToIDMap map[string]string) {
	newTimestamps := make(map[string]float64)

	for _, linkMetric := range linkUsageMetrics {
		var tags = []string{
			"interface:" + linkMetric.Site,
			"site:" + linkMetric.Site,
			"access_circuit:" + linkMetric.AccessCircuit,
			"type:" + linkMetric.Type,
			"media:" + linkMetric.Media,
			"ip:" + linkMetric.IP,
			"isp:" + linkMetric.ISP,
		}
		if deviceIP, ok := deviceNameToIDMap[strings.ToLower(linkMetric.Site)]; ok {
			tags = append(tags, s.GetDeviceTags(defaultIPTag, deviceIP)...)
		}

		ts, send := s.bucketTimestamp("link_usage_metrics", tenant, linkMetric.DrillKey, linkMetric.Timestamp, linkMetric.ClosedAt, newTimestamps)
		if !send {
			continue
		}

		s.sendBucketGauge("link.volume_tx", linkMetric.VolumeTx, tags, ts)
		s.sendBucketGauge("link.volume_rx", linkMetric.VolumeRx, tags, ts)
		s.sendBucketGauge("link.bandwidth_tx", linkMetric.BandwidthTx, tags, ts)
		s.sendBucketGauge("link.bandwidth_rx", linkMetric.BandwidthRx, tags, ts)
	}

	s.UpdateTimestamps(newTimestamps)
}

// SendSiteMetrics sends site metrics retrieved from Versa Analytics
func (s *Sender) SendSiteMetrics(tenant string, siteMetrics []client.SiteMetrics, deviceNameToIDMap map[string]string) {
	newTimestamps := make(map[string]float64)

	for _, siteMetric := range siteMetrics {
		var tags = []string{
			"site:" + siteMetric.Site,
			"address:" + siteMetric.Address,
			"latitude:" + siteMetric.Latitude,
			"longitude:" + siteMetric.Longitude,
			"location_source:" + siteMetric.LocationSource,
		}
		if deviceIP, ok := deviceNameToIDMap[strings.ToLower(siteMetric.Site)]; ok {
			tags = append(tags, s.GetDeviceTags(defaultIPTag, deviceIP)...)
		}

		// Site metrics have no drill key column; the site name is the entity key.
		ts, send := s.bucketTimestamp("site_metrics", tenant, siteMetric.Site, siteMetric.Timestamp, siteMetric.ClosedAt, newTimestamps)
		if !send {
			continue
		}
		s.sendBucketGauge("site.volume_tx", siteMetric.VolumeTx, tags, ts)
		s.sendBucketGauge("site.volume_rx", siteMetric.VolumeRx, tags, ts)
		s.sendBucketGauge("site.bandwidth_tx", siteMetric.BandwidthTx, tags, ts)
		s.sendBucketGauge("site.bandwidth_rx", siteMetric.BandwidthRx, tags, ts)
		s.sendBucketGauge("site.availability", siteMetric.Availability, tags, ts)
	}

	s.UpdateTimestamps(newTimestamps)
}

// SendLinkStatusMetrics sends link status metrics retrieved from Versa Analytics
func (s *Sender) SendLinkStatusMetrics(tenant string, linkStatusMetrics []client.LinkStatusMetrics, deviceNameToIDMap map[string]string) {
	newTimestamps := make(map[string]float64)

	for _, linkMetric := range linkStatusMetrics {
		var tags = []string{
			"site:" + linkMetric.Site,
			"access_circuit:" + linkMetric.AccessCircuit,
		}
		if deviceIP, ok := deviceNameToIDMap[strings.ToLower(linkMetric.Site)]; ok {
			tags = append(tags, s.GetDeviceTags(defaultIPTag, deviceIP)...)
		}

		ts, send := s.bucketTimestamp("link_status_metrics", tenant, linkMetric.DrillKey, linkMetric.Timestamp, linkMetric.ClosedAt, newTimestamps)
		if !send {
			continue
		}
		s.sendBucketGauge("link.availability", linkMetric.Availability, tags, ts)
	}

	s.UpdateTimestamps(newTimestamps)
}

// SendApplicationsByApplianceMetrics sends applications by appliance metrics retrieved from Versa Analytics
func (s *Sender) SendApplicationsByApplianceMetrics(appsByApplianceMetrics []client.ApplicationsByApplianceMetrics, deviceNameToIDMap map[string]string) {
	for _, appMetric := range appsByApplianceMetrics {
		var tags = []string{
			"site:" + appMetric.Site,
			"app_id:" + appMetric.AppID,
		}
		if deviceIP, ok := deviceNameToIDMap[strings.ToLower(appMetric.Site)]; ok {
			tags = append(tags, s.GetDeviceTags(defaultIPTag, deviceIP)...)
		}
		s.Gauge(versaMetricPrefix+"app.sessions", appMetric.Sessions, "", tags)
		s.Gauge(versaMetricPrefix+"app.volume_tx", appMetric.VolumeTx, "", tags)
		s.Gauge(versaMetricPrefix+"app.volume_rx", appMetric.VolumeRx, "", tags)
		s.Gauge(versaMetricPrefix+"app.bandwidth_tx", appMetric.BandwidthTx, "", tags)
		s.Gauge(versaMetricPrefix+"app.bandwidth_rx", appMetric.BandwidthRx, "", tags)
		s.Gauge(versaMetricPrefix+"app.bandwidth", appMetric.Bandwidth, "", tags)
	}
}

// SendTopUserMetrics sends applications by appliance metrics retrieved from Versa Analytics
// TODO: should the prefix for these metrics differ from the other application metrics?
func (s *Sender) SendTopUserMetrics(topUserMetrics []client.TopUserMetrics, deviceNameToIDMap map[string]string) {
	for _, topUser := range topUserMetrics {
		var tags = []string{
			"site:" + topUser.Site,
			"user:" + topUser.User,
		}
		if deviceIP, ok := deviceNameToIDMap[strings.ToLower(topUser.Site)]; ok {
			tags = append(tags, s.GetDeviceTags(defaultIPTag, deviceIP)...)
		}
		s.Gauge(versaMetricPrefix+"user.sessions", topUser.Sessions, "", tags)
		s.Gauge(versaMetricPrefix+"user.volume_tx", topUser.VolumeTx, "", tags)
		s.Gauge(versaMetricPrefix+"user.volume_rx", topUser.VolumeRx, "", tags)
		s.Gauge(versaMetricPrefix+"user.bandwidth_tx", topUser.BandwidthTx, "", tags)
		s.Gauge(versaMetricPrefix+"user.bandwidth_rx", topUser.BandwidthRx, "", tags)
		s.Gauge(versaMetricPrefix+"user.bandwidth", topUser.Bandwidth, "", tags)
	}
}

// SendTunnelMetrics sends tunnel metrics retrieved from Versa Analytics
func (s *Sender) SendTunnelMetrics(tenant string, tunnelMetrics []client.TunnelMetrics, deviceNameToIDMap map[string]string) {
	newTimestamps := make(map[string]float64)

	for _, tunnelMetric := range tunnelMetrics {
		var tags = []string{
			"appliance:" + tunnelMetric.Appliance,
			"local_ip:" + tunnelMetric.LocalIP,
			"remote_ip:" + tunnelMetric.RemoteIP,
			"vpn_prof_name:" + tunnelMetric.VpnProfName,
		}
		if deviceIP, ok := deviceNameToIDMap[strings.ToLower(tunnelMetric.Appliance)]; ok {
			tags = append(tags, s.GetDeviceTags(defaultIPTag, deviceIP)...)
		}

		ts, send := s.bucketTimestamp("tunnel_metrics", tenant, tunnelMetric.DrillKey, tunnelMetric.Timestamp, tunnelMetric.ClosedAt, newTimestamps)
		if !send {
			continue
		}
		s.sendBucketGauge("tunnel.volume_tx", tunnelMetric.VolumeTx, tags, ts)
		s.sendBucketGauge("tunnel.volume_rx", tunnelMetric.VolumeRx, tags, ts)
	}

	s.UpdateTimestamps(newTimestamps)
}

// SendPathQoSMetrics sends QoS (Class of Service) metrics retrieved from Versa Analytics
func (s *Sender) SendPathQoSMetrics(tenant string, qosMetrics []client.QoSMetrics, deviceNameToIDMap map[string]string) {
	newTimestamps := make(map[string]float64)

	for _, qosMetric := range qosMetrics {
		var tags = []string{
			"local_site:" + qosMetric.LocalSiteName,
			"remote_site:" + qosMetric.RemoteSiteName,
		}
		if deviceIP, ok := deviceNameToIDMap[strings.ToLower(qosMetric.LocalSiteName)]; ok {
			tags = append(tags, s.GetDeviceTags(defaultIPTag, deviceIP)...)
		}

		ts, send := s.bucketTimestamp("path_qos_metrics", tenant, qosMetric.DrillKey, qosMetric.Timestamp, qosMetric.ClosedAt, newTimestamps)
		if !send {
			continue
		}

		// Send byte-based metrics
		s.sendBucketGauge("qos.best_effort_tx", qosMetric.BestEffortTx, tags, ts)
		s.sendBucketGauge("qos.best_effort_tx_drop", qosMetric.BestEffortTxDrop, tags, ts)
		s.sendBucketGauge("qos.expedited_forward_tx", qosMetric.ExpeditedForwardTx, tags, ts)
		s.sendBucketGauge("qos.expedited_forward_drop", qosMetric.ExpeditedForwardDrop, tags, ts)
		s.sendBucketGauge("qos.assured_forward_tx", qosMetric.AssuredForwardTx, tags, ts)
		s.sendBucketGauge("qos.assured_forward_drop", qosMetric.AssuredForwardDrop, tags, ts)
		s.sendBucketGauge("qos.network_control_tx", qosMetric.NetworkControlTx, tags, ts)
		s.sendBucketGauge("qos.network_control_drop", qosMetric.NetworkControlDrop, tags, ts)

		// Send bandwidth metrics (bps)
		s.sendBucketGauge("qos.best_effort_bandwidth", qosMetric.BestEffortBandwidth, tags, ts)
		s.sendBucketGauge("qos.expedited_forward_bw", qosMetric.ExpeditedForwardBW, tags, ts)
		s.sendBucketGauge("qos.assured_forward_bw", qosMetric.AssuredForwardBW, tags, ts)
		s.sendBucketGauge("qos.network_control_bw", qosMetric.NetworkControlBW, tags, ts)

		// Send aggregate metrics
		s.sendBucketGauge("qos.volume_tx", qosMetric.VolumeTx, tags, ts)
		s.sendBucketGauge("qos.total_drop", qosMetric.TotalDrop, tags, ts)
		if !qosMetric.PercentDropUnset {
			s.sendBucketGauge("qos.percent_drop", qosMetric.PercentDrop, tags, ts)
		}
		s.sendBucketGauge("qos.bandwidth", qosMetric.Bandwidth, tags, ts)
	}

	s.UpdateTimestamps(newTimestamps)
}

// SendCircuitQoSMetrics sends per access circuit QoS (Class of Service) metrics retrieved
// from Versa Analytics. These are the branch side counterpart to SendPathQoSMetrics: the
// same four forwarding classes, reported for each access circuit of a site rather than for
// a pair of sites.
func (s *Sender) SendCircuitQoSMetrics(tenant string, qosMetrics []client.CircuitQoSMetrics, deviceNameToIDMap map[string]string) {
	newTimestamps := make(map[string]float64)

	for _, qosMetric := range qosMetrics {
		var tags = []string{
			"site:" + qosMetric.Site,
			"access_circuit:" + qosMetric.AccessCircuit,
		}
		if deviceIP, ok := deviceNameToIDMap[strings.ToLower(qosMetric.Site)]; ok {
			tags = append(tags, s.GetDeviceTags(defaultIPTag, deviceIP)...)
		}

		ts, send := s.bucketTimestamp("circuit_qos_metrics", tenant, qosMetric.DrillKey, qosMetric.Timestamp, qosMetric.ClosedAt, newTimestamps)
		if !send {
			continue
		}

		// Send byte-based metrics
		s.sendBucketGauge("circuit_qos.best_effort_tx", qosMetric.BestEffortTx, tags, ts)
		s.sendBucketGauge("circuit_qos.best_effort_tx_drop", qosMetric.BestEffortTxDrop, tags, ts)
		s.sendBucketGauge("circuit_qos.expedited_forward_tx", qosMetric.ExpeditedForwardTx, tags, ts)
		s.sendBucketGauge("circuit_qos.expedited_forward_drop", qosMetric.ExpeditedForwardDrop, tags, ts)
		s.sendBucketGauge("circuit_qos.assured_forward_tx", qosMetric.AssuredForwardTx, tags, ts)
		s.sendBucketGauge("circuit_qos.assured_forward_drop", qosMetric.AssuredForwardDrop, tags, ts)
		s.sendBucketGauge("circuit_qos.network_control_tx", qosMetric.NetworkControlTx, tags, ts)
		s.sendBucketGauge("circuit_qos.network_control_drop", qosMetric.NetworkControlDrop, tags, ts)

		// Send bandwidth metrics (bps)
		s.sendBucketGauge("circuit_qos.best_effort_bandwidth", qosMetric.BestEffortBandwidth, tags, ts)
		s.sendBucketGauge("circuit_qos.expedited_forward_bw", qosMetric.ExpeditedForwardBW, tags, ts)
		s.sendBucketGauge("circuit_qos.assured_forward_bw", qosMetric.AssuredForwardBW, tags, ts)
		s.sendBucketGauge("circuit_qos.network_control_bw", qosMetric.NetworkControlBW, tags, ts)

		// Send aggregate metrics
		s.sendBucketGauge("circuit_qos.volume_tx", qosMetric.VolumeTx, tags, ts)
		s.sendBucketGauge("circuit_qos.total_drop", qosMetric.TotalDrop, tags, ts)
		if !qosMetric.PercentDropUnset {
			s.sendBucketGauge("circuit_qos.percent_drop", qosMetric.PercentDrop, tags, ts)
		}
		s.sendBucketGauge("circuit_qos.bandwidth", qosMetric.Bandwidth, tags, ts)
	}

	s.UpdateTimestamps(newTimestamps)
}

// SendDIAMetrics sends DIA (Direct Internet Access) metrics retrieved from Versa Analytics
func (s *Sender) SendDIAMetrics(tenant string, diaMetrics []client.DIAMetrics, deviceNameToIDMap map[string]string) {
	newTimestamps := make(map[string]float64)

	for _, diaMetric := range diaMetrics {
		var tags = []string{
			"site:" + diaMetric.Site,
			"access_circuit:" + diaMetric.AccessCircuit,
			"ip:" + diaMetric.IP,
		}
		if deviceIP, ok := deviceNameToIDMap[strings.ToLower(diaMetric.Site)]; ok {
			tags = append(tags, s.GetDeviceTags(defaultIPTag, deviceIP)...)
		}

		ts, send := s.bucketTimestamp("dia_metrics", tenant, diaMetric.DrillKey, diaMetric.Timestamp, diaMetric.ClosedAt, newTimestamps)
		if !send {
			continue
		}

		// Send volume metrics
		s.sendBucketGauge("dia.volume_tx", diaMetric.VolumeTx, tags, ts)
		s.sendBucketGauge("dia.volume_rx", diaMetric.VolumeRx, tags, ts)

		// Send bandwidth metrics
		s.sendBucketGauge("dia.bandwidth_tx", diaMetric.BandwidthTx, tags, ts)
		s.sendBucketGauge("dia.bandwidth_rx", diaMetric.BandwidthRx, tags, ts)
	}

	s.UpdateTimestamps(newTimestamps)
}

// SendAnalyticsInterfaceMetrics sends analytics interface metrics retrieved from Versa Analytics
func (s *Sender) SendAnalyticsInterfaceMetrics(tenant string, analyticsInterfaceMetrics []client.AnalyticsInterfaceMetrics, deviceNameToIDMap map[string]string) {
	newTimestamps := make(map[string]float64)

	for _, ifaceMetric := range analyticsInterfaceMetrics {
		var tags = []string{
			"site:" + ifaceMetric.Site,
			"access_circuit:" + ifaceMetric.AccessCkt,
			"interface:" + ifaceMetric.Interface,
		}
		if deviceIP, ok := deviceNameToIDMap[strings.ToLower(ifaceMetric.Site)]; ok {
			tags = append(tags, s.GetDeviceTags(defaultIPTag, deviceIP)...)
		}

		ts, send := s.bucketTimestamp("analytics_interface_metrics", tenant, ifaceMetric.DrillKey, ifaceMetric.Timestamp, ifaceMetric.ClosedAt, newTimestamps)
		if !send {
			continue
		}

		// Send bandwidth utilization metrics
		s.sendBucketGauge("interface.rx_util", ifaceMetric.RxUtil, tags, ts)
		s.sendBucketGauge("interface.tx_util", ifaceMetric.TxUtil, tags, ts)

		// Send volume metrics
		s.sendBucketGauge("interface.volume_rx", ifaceMetric.VolumeRx, tags, ts)
		s.sendBucketGauge("interface.volume_tx", ifaceMetric.VolumeTx, tags, ts)
		s.sendBucketGauge("interface.volume", ifaceMetric.Volume, tags, ts)

		// Send bandwidth metrics
		s.sendBucketGauge("interface.bandwidth_rx", ifaceMetric.BandwidthRx, tags, ts)
		s.sendBucketGauge("interface.bandwidth_tx", ifaceMetric.BandwidthTx, tags, ts)
		s.sendBucketGauge("interface.bandwidth", ifaceMetric.Bandwidth, tags, ts)
	}

	s.UpdateTimestamps(newTimestamps)
}

// SendInterfaceMetrics sends interface metrics
func (s *Sender) SendInterfaceMetrics(interfaceMetricsByDevice map[string][]client.InterfaceMetrics) {
	for deviceIP, interfaceMetrics := range interfaceMetricsByDevice {
		deviceTags := s.GetDeviceTags(defaultIPTag, deviceIP)

		for _, metric := range interfaceMetrics {
			interfaceTags := []string{
				"interface:" + metric.Interface,
				"vrf:" + metric.VRF,
				"host_inf:" + metric.HostInf,
				fmt.Sprintf("dd.internal.resource:ndm_interface:%s:%s:versa_interface-%s", s.namespace, deviceIP, metric.Interface),
			}

			tags := append(deviceTags, interfaceTags...)

			// Convert string values to float64 for metrics
			// RX metrics
			if rxPackets, err := parseMetricValue(metric.RxPackets); err == nil {
				s.Gauge(versaMetricPrefix+"interface.rx_packets", rxPackets, "", tags)
			}
			if rxErrors, err := parseMetricValue(metric.RxErrors); err == nil {
				s.Gauge(versaMetricPrefix+"interface.rx_errors", rxErrors, "", tags)
			}
			if rxBytes, err := parseMetricValue(metric.RxBytes); err == nil {
				s.Gauge(versaMetricPrefix+"interface.rx_bytes", rxBytes, "", tags)
			}
			if rxBps, err := parseMetricValue(metric.RxBps); err == nil {
				s.Gauge(versaMetricPrefix+"interface.rx_bps", rxBps, "", tags)
			}
			if rxPps, err := parseMetricValue(metric.RxPps); err == nil {
				s.Gauge(versaMetricPrefix+"interface.rx_pps", rxPps, "", tags)
			}

			// TX metrics
			if txPackets, err := parseMetricValue(metric.TxPackets); err == nil {
				s.Gauge(versaMetricPrefix+"interface.tx_packets", txPackets, "", tags)
			}
			if txErrors, err := parseMetricValue(metric.TxErrors); err == nil {
				s.Gauge(versaMetricPrefix+"interface.tx_errors", txErrors, "", tags)
			}
			if txBytes, err := parseMetricValue(metric.TxBytes); err == nil {
				s.Gauge(versaMetricPrefix+"interface.tx_bytes", txBytes, "", tags)
			}
			if txBps, err := parseMetricValue(metric.TxBps); err == nil {
				s.Gauge(versaMetricPrefix+"interface.tx_bps", txBps, "", tags)
			}
			if txPps, err := parseMetricValue(metric.TxPps); err == nil {
				s.Gauge(versaMetricPrefix+"interface.tx_pps", txPps, "", tags)
			}
		}
	}
}

// SendDirectorUptimeMetrics sends director uptime metrics
func (s *Sender) SendDirectorUptimeMetrics(director *client.DirectorStatus) {
	ipAddress, err := director.IPAddress()
	if err != nil {
		log.Errorf("Error getting director IP address: %s", err)
		return
	}
	tags := s.GetDeviceTags(defaultIPTag, ipAddress)

	appUptime, err := parseUptimeString(director.SystemUpTime.ApplicationUpTime)
	if err != nil {
		log.Errorf("error parsing director application uptime: %v", err)
	} else {
		s.Gauge(versaMetricPrefix+"device.uptime", appUptime, "", append(tags, "type:application"))
	}

	sysUptime, err := parseUptimeString(director.SystemUpTime.SysProcUptime)
	if err != nil {
		log.Errorf("error parsing director system uptime: %v", err)
	} else {
		s.Gauge(versaMetricPrefix+"device.uptime", sysUptime, "", append(tags, "type:sys_proc"))
	}
}

// SendDirectorStatus sends the director status metric
func (s *Sender) SendDirectorStatus(director *client.DirectorStatus) {
	ipAddress, err := director.IPAddress()
	if err != nil {
		log.Errorf("Error getting director IP address: %s", err)
		return
	}
	tags := s.GetDeviceTags(defaultIPTag, ipAddress)

	s.Gauge(versaMetricPrefix+"device.reachable", 1, "", tags)
	s.Gauge(versaMetricPrefix+"device.unreachable", 0, "", tags)
}

// SendDirectorDeviceMetrics sends director device metrics like CPU, memory, and disk usage
func (s *Sender) SendDirectorDeviceMetrics(director *client.DirectorStatus) {
	ipAddress, err := director.IPAddress()
	if err != nil {
		log.Errorf("Error getting director IP address, skipping device metrics: %s", err)
		return
	}
	tags := s.GetDeviceTags(defaultIPTag, ipAddress)

	// Convert lastUpdatedTime to unix timestamp
	lastUpdatedTime := float64(TimeNow().UnixMilli())

	ts := lastUpdatedTime / 1000 // convert to seconds
	cpuLoadString := director.SystemDetails.CPULoad
	cpuLoad, err := strconv.ParseFloat(cpuLoadString, 64)
	if err != nil {
		log.Errorf("Error parsing CPULoad %q for director %q, skipping versa.cpu.usage: %s", cpuLoadString, ipAddress, err)
	} else {
		s.GaugeWithTimestampWrapper(versaMetricPrefix+"cpu.usage", cpuLoad, tags, ts)
	}

	// Parse memory metrics
	sendMemory := true
	memFree, err := parseSize(director.SystemDetails.MemoryFree)
	if err != nil {
		log.Errorf("Error parsing FreeMemory %q for director %q, skipping versa.memory.usage: %s", director.SystemDetails.MemoryFree, ipAddress, err)
		sendMemory = false
	}
	memTotal, err := parseSize(director.SystemDetails.Memory)
	if err != nil {
		log.Errorf("Error parsing Memory %q for director %q, skipping versa.memory.usage: %s", director.SystemDetails.Memory, ipAddress, err)
		sendMemory = false
	}
	if sendMemory {
		memUsage := 100 - (memFree / memTotal * float64(100))
		s.GaugeWithTimestampWrapper(versaMetricPrefix+"memory.usage", memUsage, tags, ts)
	}

	// Parse disk metrics
	diskPartitions, err := parseDiskUsage(director.SystemDetails.DiskUsage)
	if err != nil {
		log.Errorf("Error parsing DiskUsage %q for director %q: %s", director.SystemDetails.DiskUsage, ipAddress, err)
	}
	// loop over diskPartitions no matter what,
	// we may have been able to parse some metrics
	for _, partition := range diskPartitions {
		s.GaugeWithTimestampWrapper(versaMetricPrefix+"disk.usage", partition.UsedRatio, append(tags, "partition:"+partition.Name), ts)
	}
}

// SendInterfaceStatus sends interface status metrics
func (s *Sender) SendInterfaceStatus(interfaces []client.Interface, deviceNameToIPMap map[string]string) {
	for _, iface := range interfaces {
		// Get device IP from the deviceNameToIPMap
		deviceIP, ok := deviceNameToIPMap[strings.ToLower(iface.DeviceName)]
		if !ok {
			log.Warnf("device IP not found for device %s, skipping interface status", iface.DeviceName)
			continue
		}

		deviceTags := s.GetDeviceTags(defaultIPTag, deviceIP)
		interfaceTags := []string{
			"interface:" + iface.Name,
			"tenant:" + iface.TenantName,
			"admin_status:" + iface.IfAdminStatus,
			"oper_status:" + iface.IfOperStatus,
		}

		tags := append(deviceTags, interfaceTags...)
		s.Gauge(versaMetricPrefix+"interface.status", 1, "", tags)
	}
}

// parseTimestamp parses a timestamp string in the Versa formats and returns the unix timestamp in milliseconds
// If the timestamp is invalid, it returns the current time in milliseconds
func parseTimestamp(timestamp string) (float64, error) {
	t, err := time.Parse(versaTimestampFormat, timestamp)
	if err != nil {
		// If parsing fails, try the alternate format
		t, err = time.Parse(alternateVersaTimestampFormat, timestamp)
		if err != nil {
			return float64(TimeNow().UnixMilli()), fmt.Errorf("error parsing timestamp: %w", err)
		}
	}
	return float64(t.UnixMilli()), nil
}

// parseSize parses a size string and returns the size in bytes
// Supported formats are: "1KiB", "1MiB", "1GiB", "1Tib", "1Pib", "1Eib" and "1B"
func parseSize(sizeString string) (float64, error) {
	// bytes will be checked for separately
	units := map[string]float64{
		"b":   1,
		"kib": 1 << 10,
		"mib": 1 << 20,
		"gib": 1 << 30,
		"tib": 1 << 40,
		"pib": 1 << 50,
		"eib": 1 << 60,
		"kb":  1e3,
		"mb":  1e6,
		"gb":  1e9,
		"tb":  1e12,
		"pb":  1e15,
		"eb":  1e18,
	}

	normalizedSize := strings.TrimSpace(strings.ToLower(sizeString))
	longestUnit := ""
	largestFactor := 1.0
	for unit, factor := range units {
		if strings.HasSuffix(normalizedSize, unit) {
			if len(unit) > len(longestUnit) {
				longestUnit = unit
				largestFactor = factor
			}
		}
	}
	// Remove the unit from the size string
	size, err := strconv.ParseFloat(normalizedSize[:len(normalizedSize)-len(longestUnit)], 64)
	if err != nil {
		return 0, fmt.Errorf("error parsing size %q: %w", sizeString, err)
	}
	return size * largestFactor, nil
}

func parseUptimeString(uptime string) (float64, error) {
	uptime = strings.TrimSuffix(uptime, ".") // Remove the trailing period
	matches := versaUptimeRegex.FindAllStringSubmatch(uptime, -1)

	if len(matches) == 0 {
		return 0, fmt.Errorf("no valid time components found in uptime string: %s", uptime)
	}

	var total time.Duration
	for _, match := range matches {
		if len(match) < 3 {
			return 0, fmt.Errorf("invalid uptime format: %s", uptime)
		}
		valueStr := match[1]
		unit := strings.ToLower(match[2])

		// Check if the value string contains any non-digit characters
		for _, char := range valueStr {
			if !strings.ContainsRune("0123456789", char) {
				return 0, fmt.Errorf("invalid numeric value %q in uptime component: contains non-digit character", valueStr)
			}
		}

		value, err := strconv.Atoi(valueStr)
		if err != nil {
			return 0, fmt.Errorf("invalid number %s: %v", valueStr, err)
		}

		switch unit {
		// not clear if we will ever get years from the API, but if we do
		// use 365 days as an estimate.
		case "year", "years":
			total += time.Duration(value) * 365 * 24 * time.Hour
		case "day", "days":
			total += time.Duration(value) * 24 * time.Hour
		case "hour", "hours":
			total += time.Duration(value) * time.Hour
		case "minute", "minutes":
			total += time.Duration(value) * time.Minute
		case "second", "seconds":
			total += time.Duration(value) * time.Second
		}
	}

	return math.Round(float64(total) / float64(time.Millisecond) / 10), nil // In hundredths of a second, to match SNMP
}

// parseDiskUsage takes a Versa director disk usage string and parses it
// per parition.
// e.g. partition=root,size=50GB,free=10GB,usedRatio=20.0;partition=opt,size=30GB,free=15GB,usedRatio=50.0
func parseDiskUsage(diskUsage string) ([]partition, error) {
	var partitions []partition
	entries := strings.Split(diskUsage, ";")
	if diskUsage == "" || len(entries) == 0 {
		return nil, fmt.Errorf("failed to parse diskUsage string: %s", diskUsage)
	}

	var partialParseErrs error
	partialParseErrCount := 0
	for _, entry := range entries {
		fields := strings.Split(entry, ",")
		p := partition{}
		for _, field := range fields {
			kv := strings.SplitN(field, "=", 2)
			if len(kv) != 2 {
				partialParseErrs = multierr.Append(partialParseErrs, fmt.Errorf("failed to parse diskUsage partition: %s", field))
				partialParseErrCount++
				continue
			}
			key, value := kv[0], kv[1]
			switch key {
			case "partition":
				if value == "" {
					partialParseErrs = multierr.Append(partialParseErrs, fmt.Errorf("failed to parse parition name: %q", value))
					partialParseErrCount++
					continue
				}
				p.Name = value
			case "size":
				size, err := parseSize(value)
				if err != nil {
					partialParseErrs = multierr.Append(partialParseErrs, fmt.Errorf("failed to parse disk size: %s", value))
					partialParseErrCount++
					continue
				}
				p.Size = size
			case "free":
				free, err := parseSize(value)
				if err != nil {
					partialParseErrs = multierr.Append(partialParseErrs, fmt.Errorf("failed to parse disk free: %s", value))
					partialParseErrCount++
					continue
				}
				p.Free = free
			case "usedRatio":
				usedRatio, err := strconv.ParseFloat(value, 64)
				if err != nil {
					partialParseErrs = multierr.Append(partialParseErrs, fmt.Errorf("failed to parse disk used ratio: %s", value))
					partialParseErrCount++
					continue
				}
				p.UsedRatio = usedRatio
			}
		}
		partitions = append(partitions, p)
	}
	if partialParseErrCount == len(entries) {
		return nil, fmt.Errorf("no valid partitions found in diskUsage string: %s", diskUsage)
	}

	return partitions, partialParseErrs
}

// parseMetricValue parses a string metric value to float64
func parseMetricValue(value string) (float64, error) {
	if value == "" {
		return 0, errors.New("empty metric value")
	}
	return strconv.ParseFloat(value, 64)
}
