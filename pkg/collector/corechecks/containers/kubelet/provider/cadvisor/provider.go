// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet

/*
Package cadvisor exposes a metric provider to handle metrics exposed by the /metrics/cadvisor kubelet endpoint
*/
package cadvisor

import (
	"math"
	"regexp"
	"strings"
	"time"

	taggercommon "github.com/DataDog/datadog-agent/comp/core/tagger/common"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/comp/core/tagger/utils"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadmetafilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/util/workloadmeta"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/containers/kubelet/common"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/containers/kubelet/provider/prometheus"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/kubelet"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	prom "github.com/DataDog/datadog-agent/pkg/util/prometheus"
)

var (
	ignoreMetrics = []string{
		"container_fs_inodes_free",
		"container_fs_inodes_total",
		"container_fs_io_current",
		"container_fs_io_time_seconds_total",
		"container_fs_io_time_weighted_seconds_total",
		"container_fs_read_seconds_total",
		"container_fs_reads_merged_total",
		"container_fs_reads_total",
		"container_fs_sector_reads_total",
		"container_fs_sector_writes_total",
		"container_fs_write_seconds_total",
		"container_fs_writes_merged_total",
		"container_fs_writes_total",
		"container_last_seen",
		"container_start_time_seconds",
		"container_scrape_error",
	}

	metricTypes = map[string]struct{}{
		"COUNTER": {},
		"GAUGE":   {},
		"SUMMARY": {},
	}

	// container-specific metrics should have all these labels
	pre116ContainerLabels  = []string{"namespace", "name", "image", "id", "container_name", "pod_name"}
	post116ContainerLabels = []string{"namespace", "name", "image", "id", "container", "pod"}

	maxMemoryRss = math.Pow(2, 63)
)

type uidFromLabelsFunc func(prom.Metric) string

type processCache struct {
	value float64
	tags  []string
}

// Provider provides the metrics related to data collected from the `/metrics/cadvisor` Kubelet endpoint
type Provider struct {
	podFilter               workloadfilter.FilterBundle
	containerFilter         workloadfilter.FilterBundle
	store                   workloadmeta.Component
	tagger                  tagger.Component
	podUtils                *common.PodUtils
	fsUsageBytes            map[string]*processCache
	memUsageBytes           map[string]*processCache
	swapUsageBytes          map[string]*processCache
	useStatsSummaryAsSource bool
	lastScrape              time.Time
	prometheus.Provider
}

// NewProvider creates and returns a new Provider, configured based on the values passed in.
func NewProvider(filterStore workloadfilter.Component, config *common.KubeletConfig, store workloadmeta.Component, podUtils *common.PodUtils, tagger tagger.Component) (*Provider, error) {
	// clone instance configuration so we can set our default metrics
	cadvisorConfig := *config

	cadvisorConfig.IgnoreMetrics = ignoreMetrics

	useStatsSummaryAsSource := common.UseStatsSummaryAsSource(config)

	provider := &Provider{
		podFilter:               filterStore.GetPodSharedMetricFilters(),
		containerFilter:         filterStore.GetContainerSharedMetricFilters(),
		store:                   store,
		tagger:                  tagger,
		podUtils:                podUtils,
		fsUsageBytes:            map[string]*processCache{},
		memUsageBytes:           map[string]*processCache{},
		swapUsageBytes:          map[string]*processCache{},
		useStatsSummaryAsSource: useStatsSummaryAsSource,
	}

	transformers := prometheus.Transformers{
		"container_cpu_usage_seconds_total":                provider.containerCPUUsageSecondsTotal,
		"container_cpu_load_average_10s":                   provider.containerCPULoadAverage10s,
		"container_cpu_system_seconds_total":               provider.containerCPUSystemSecondsTotal,
		"container_cpu_user_seconds_total":                 provider.containerCPUUserSecondsTotal,
		"container_cpu_cfs_periods_total":                  provider.containerCPUCfsPeriodsTotal,
		"container_cpu_cfs_throttled_periods_total":        provider.containerCPUCfsThrottledPeriodsTotal,
		"container_cpu_cfs_throttled_seconds_total":        provider.containerCPUCfsThrottledSecondsTotal,
		"container_fs_reads_bytes_total":                   provider.containerFsReadsBytesTotal,
		"container_fs_writes_bytes_total":                  provider.containerFsWritesBytesTotal,
		"container_network_receive_bytes_total":            provider.containerNetworkReceiveBytesTotal,
		"container_network_transmit_bytes_total":           provider.containerNetworkTransmitBytesTotal,
		"container_network_receive_errors_total":           provider.containerNetworkReceiveErrorsTotal,
		"container_network_transmit_errors_total":          provider.containerNetworkTransmitErrorsTotal,
		"container_network_transmit_packets_dropped_total": provider.containerNetworkTransmitPacketsDroppedTotal,
		"container_network_receive_packets_dropped_total":  provider.containerNetworkReceivePacketsDroppedTotal,
		"container_fs_usage_bytes":                         provider.containerFsUsageBytes,
		"container_fs_limit_bytes":                         provider.containerFsLimitBytes,
		"container_memory_usage_bytes":                     provider.containerMemoryUsageBytes,
		"container_memory_working_set_bytes":               provider.containerMemoryWorkingSetBytes,
		"container_memory_cache":                           provider.containerMemoryCache,
		"container_memory_rss":                             provider.containerMemoryRss,
		"container_memory_swap":                            provider.containerMemorySwap,
		"container_spec_memory_limit_bytes":                provider.containerSpecMemoryLimitBytes,
		"container_spec_memory_swap_limit_bytes":           provider.containerSpecMemorySwapLimitBytes,
	}

	// When use_stats_summary_as_source is enabled, the summary provider emits
	// the same series for these metrics from /stats/summary. Drop their
	// cAdvisor transformers here to avoid double-counting: keeping both
	// sources active produced roughly 2x sums on kubernetes.cpu.usage.total
	// and kubernetes.memory.* (issue #50544).
	//
	// Notes:
	// - container_memory_usage_bytes is NOT dropped: its transformer still
	//   needs to populate memUsageBytes so kubernetes.memory.usage_pct can
	//   be derived from container_spec_memory_limit_bytes (the summary
	//   provider does not emit memory.usage_pct). The transformer suppresses
	//   the kubernetes.memory.usage emission via useStatsSummaryAsSource.
	// - container_fs_limit_bytes is dropped because the summary provider
	//   already emits both filesystem.usage and filesystem.usage_pct.
	if useStatsSummaryAsSource {
		for _, name := range []string{
			"container_cpu_usage_seconds_total",
			"container_memory_working_set_bytes",
			"container_fs_usage_bytes",
			"container_fs_limit_bytes",
			"container_network_receive_bytes_total",
			"container_network_transmit_bytes_total",
		} {
			delete(transformers, name)
		}
	}

	scraperConfig := &prometheus.ScraperConfig{
		Path:                "/metrics/cadvisor",
		TextFilterBlacklist: []string{"pod_name=\"\"", "pod=\"\""},
	}

	promProvider, err := prometheus.NewProvider(&cadvisorConfig, transformers, scraperConfig)
	if err != nil {
		return nil, err
	}
	provider.Provider = promProvider
	return provider, nil
}

// Provide records successful collections so the next run can identify new pods.
func (p *Provider) Provide(kc kubelet.KubeUtilInterface, s sender.Sender) error {
	if err := p.Provider.Provide(kc, s); err != nil {
		return err
	}
	p.lastScrape = time.Now()
	return nil
}

func (p *Provider) processContainerMetric(metricType, metricName string, metricFam *prom.MetricFamily, labels []string, sender sender.Sender) {
	if _, ok := metricTypes[metricFam.Type]; !ok {
		log.Errorf("Metric type %s unsupported for metric %s", metricFam.Type, metricFam.Name)
		return
	}

	samples := p.latestValueByContext(metricFam, p.getEntityIDIfContainerMetric)
	for containerID, sample := range samples {
		var tags []string

		// TODO we are forced to do that because the Kubelet PodList isn't updated
		//      for static pods, see https://github.com/kubernetes/kubernetes/pull/59948
		pod := p.getPodByMetricLabel(sample.Metric)
		if pod != nil && p.podUtils.IsStaticPendingPod(pod.ID) {
			podTags, _ := p.tagger.Tag(taggercommon.BuildTaggerEntityID(pod.GetID()), types.HighCardinality)
			if len(podTags) == 0 {
				continue
			}
			containerName := p.getKubeContainerNameTag(sample.Metric)
			if containerName != "" {
				podTags = append(podTags, containerName)
			}
			tags = podTags
		} else {
			cID, _ := kubelet.KubeContainerIDToTaggerEntityID(containerID)
			tags, _ = p.tagger.Tag(cID, types.HighCardinality)

			// The pod can be nil here if it's deleted from wmeta after getting
			// the samples
			if pod != nil {
				tags = common.AppendKubeStaticCPUsTag(p.store, pod.QOSClass, cID, tags)
			}
		}

		if len(tags) == 0 {
			continue
		}
		tags = utils.ConcatenateTags(tags, p.Config.Tags)

		for _, label := range labels {
			if value, ok := sample.Metric[label]; ok {
				tags = append(tags, label+":"+value)
			}
		}

		switch metricType {
		case "rate":
			sender.Rate(metricName, sample.Value, "", tags)
		case "gauge":
			sender.Gauge(metricName, sample.Value, "", tags)
		default:
			log.Debugf("Unsupported metric type %s for metric %s", metricType, metricName)
		}
	}
}

// Kubelet uses /pod<uid>/ with cgroupfs and -pod<uid>.slice/ with
// systemd. Static pods use a 32-character hash instead of a UUID.
var podCgroup = regexp.MustCompile(`(?:^|/)(?:[^/]+-)?pod([0-9a-f]{8}(?:[-_][0-9a-f]{4}){3}[-_][0-9a-f]{12}|[0-9a-f]{32})(?:\.slice)?(?:/|$)`)

func (p *Provider) processPodRate(metricName string, metricFam *prom.MetricFamily, labels []string, sender sender.Sender) {
	if _, ok := metricTypes[metricFam.Type]; !ok {
		log.Errorf("Metric type %s unsupported for metric %s", metricFam.Type, metricFam.Name)
		return
	}

	networkBytes := metricName == common.KubeletMetricsPrefix+"network.rx_bytes" || metricName == common.KubeletMetricsPrefix+"network.tx_bytes"
	unverified := make(map[string]bool)
	samples := p.sumValuesByContext(metricFam, func(labels prom.Metric) string {
		uid := p.getPodUIDIfPodMetric(labels)
		if uid == "" || !networkBytes {
			return uid
		}

		// A name can already resolve to a replacement pod. Check every
		// interface before summing, since only the first row's labels survive.
		match := podCgroup.FindStringSubmatch(labels["id"])
		if match == nil || len(match[1]) != len(uid) {
			// Unknown layout or static pod hash paired with an API mirror UID.
			// Preserve normal rates but don't infer a zero baseline.
			unverified[uid] = true
		} else if strings.ReplaceAll(match[1], "_", "-") != uid {
			return ""
		}
		return uid
	})
	for podUID, sample := range samples {
		pod := p.getPodByUID(podUID)
		if pod == nil {
			continue
		}
		filterablePod := workloadmetafilter.CreatePod(pod)
		if p.podFilter.IsExcluded(filterablePod) {
			continue
		}
		if strings.Contains(metricName, ".network.") && p.podUtils.IsHostNetworkedPod(podUID) {
			continue
		}
		entityID := taggercommon.BuildTaggerEntityID(pod.GetID())
		tags, _ := p.tagger.Tag(entityID, types.HighCardinality)
		if len(tags) == 0 {
			continue
		}
		tags = utils.ConcatenateTags(tags, p.Config.Tags)

		for _, label := range labels {
			if value, ok := sample.Metric[label]; ok {
				tags = append(tags, label+":"+value)
			}
		}

		if networkBytes && !unverified[podUID] {
			common.PodNetworkRate(sender, pod, p.lastScrape, metricName, sample.Value, tags)
			continue
		}
		sender.Rate(metricName, sample.Value, "", tags)
	}
}

func (p *Provider) processUsageMetric(metricName string, metricFam *prom.MetricFamily, cache map[string]*processCache, labels []string, sender sender.Sender) {
	// track containers that still exist in the cache
	seenKeys := map[string]bool{}
	for k := range cache {
		seenKeys[k] = false
	}

	samples := p.sumValuesByContext(metricFam, p.getEntityIDIfContainerMetric)
	for containerID, sample := range samples {
		containerName := sample.Metric["name"]
		if containerName == "" {
			continue
		}

		cID, _ := kubelet.KubeContainerIDToTaggerEntityID(containerID)
		tags, _ := p.tagger.Tag(cID, types.HighCardinality)
		if len(tags) == 0 {
			continue
		}
		tags = utils.ConcatenateTags(tags, p.Config.Tags)

		// TODO we are forced to do that because the Kubelet PodList isn"t updated
		//      for static pods, see https://github.com/kubernetes/kubernetes/pull/59948
		pod := p.getPodByMetricLabel(sample.Metric)
		if pod != nil && p.podUtils.IsStaticPendingPod(pod.ID) {
			entityID := taggercommon.BuildTaggerEntityID(pod.EntityID)
			podTags, _ := p.tagger.Tag(entityID, types.HighCardinality)
			if len(podTags) == 0 {
				continue
			}
			containerNameTag := p.getKubeContainerNameTag(sample.Metric)
			if containerNameTag != "" {
				podTags = append(podTags, containerNameTag)
			}
			tags = utils.ConcatenateTags(tags, podTags)
		}

		for _, label := range labels {
			if value, ok := sample.Metric[label]; ok {
				tags = append(tags, label+":"+value)
			}
		}

		cache[containerName] = &processCache{
			value: sample.Value,
			tags:  tags,
		}
		seenKeys[containerName] = true

		// Empty metricName: cache-only path, mirrors processLimitMetric.
		if metricName != "" {
			sender.Gauge(metricName, sample.Value, "", tags)
		}
	}

	for k, seen := range seenKeys {
		if !seen {
			delete(cache, k)
		}
	}
}

// isContainerMemoryLimitSet checks if the memory limit is set on the container level.
// Returns True if this is the case, False otherwise.
func isContainerMemoryLimitSet(pod *workloadmeta.KubernetesPod, containerName string) bool {
	for _, c := range pod.GetAllContainers() {
		if c.Name == containerName {
			return c.Resources.MemoryLimit != nil && *c.Resources.MemoryLimit > 0
		}
	}

	return false
}

// shouldSendMemoryLimits checks if the metric should be processed.
// It checks:
// - if the container name for that metric has a pod associated with it
// - if the memory limit is set on the container level
// Then it returns true if the metric should be processed, false otherwise.
func (p *Provider) shouldSendMemoryLimits(pod *workloadmeta.KubernetesPod, sample *prom.Sample) bool {
	// no pod, skip the metric
	if pod == nil {
		return false
	}

	// no container name, skip the metric
	containerName := p.getContainerName(sample.Metric)
	if containerName == "" {
		return false
	}

	// The memory limit is set on the container level, so we should send the metric.
	return isContainerMemoryLimitSet(pod, containerName)
}

func (p *Provider) processLimitMetric(metricName string, metricFam *prom.MetricFamily, cache map[string]*processCache, pctMetricName string, sender sender.Sender) {
	samples := p.latestValueByContext(metricFam, p.getEntityIDIfContainerMetric)
	for containerID, sample := range samples {
		cID, _ := kubelet.KubeContainerIDToTaggerEntityID(containerID)
		tags, _ := p.tagger.Tag(cID, types.HighCardinality)
		if len(tags) == 0 {
			continue
		}
		tags = utils.ConcatenateTags(tags, p.Config.Tags)

		if metricName != "" {
			// This is necessary because this metric (kubernetes.memory.limits)
			// is reported by this provider AND the kubelet provider.
			// Without this tag it reports as two series;
			// one with kube_static_cpus:N/A and one with kube_static_cpus:true/false
			// --------------------------------------------------------------
			// The cAdvisor provider reports the metric when the memory limit is set on the pod level only.
			// We only want to send the metric if the memory limit is set on the container level.
			if metricName == "kubernetes.memory.limits" {
				pod := p.getPodByMetricLabel(sample.Metric)
				if p.shouldSendMemoryLimits(pod, sample) {
					// shouldSendMemoryLimits checks if pod != nil, it's safe to use here.
					tags = common.AppendKubeStaticCPUsTag(p.store, pod.QOSClass, cID, tags)
					sender.Gauge(metricName, sample.Value, "", tags)
				}
			} else {
				sender.Gauge(metricName, sample.Value, "", tags)
			}

		}

		if pctMetricName != "" && sample.Value > 0 {
			containerName := sample.Metric["name"]
			if containerName == "" {
				continue
			}

			if cached, ok := cache[containerName]; ok {
				sender.Gauge(pctMetricName, cached.value/sample.Value, "", cached.tags)
			} else {
				log.Debugf("No corresponding usage found for metric %s and container %s, skipping usage_pct for now.", pctMetricName, containerName)
			}
		}
	}
}

func (p *Provider) sumValuesByContext(metricFam *prom.MetricFamily, uidFromLabelsFunc uidFromLabelsFunc) map[string]*prom.Sample {
	seen := map[string]*prom.Sample{}
	for i := range metricFam.Samples {
		sample := &metricFam.Samples[i]
		uid := uidFromLabelsFunc(sample.Metric)
		if uid == "" {
			continue
		}
		// Sum the counter value across all contexts
		if _, ok := seen[uid]; !ok {
			seen[uid] = sample
		} else {
			seen[uid].Value += sample.Value
		}
	}

	return seen
}

func (p *Provider) latestValueByContext(metricFam *prom.MetricFamily, uidFromLabelsFunc uidFromLabelsFunc) map[string]*prom.Sample {
	seen := map[string]*prom.Sample{}
	for i := range metricFam.Samples {
		sample := &metricFam.Samples[i]
		uid := uidFromLabelsFunc(sample.Metric)
		if uid == "" {
			continue
		}
		seen[uid] = sample
	}

	return seen
}

func (p *Provider) getEntityIDIfContainerMetric(labels prom.Metric) string {
	if isContainerMetric(labels) {
		pod := p.getPodByMetricLabel(labels)
		if pod != nil && p.podUtils.IsStaticPendingPod(pod.ID) {
			// If the pod is static, ContainerStatus is unavailable.
			// Return the pod UID so that we can collect metrics from it later on.
			return p.getPodUID(labels)
		}
		cID, _ := common.GetContainerID(p.store, labels, p.containerFilter)
		return types.NewEntityID(types.ContainerID, cID).String()
	}
	return ""
}

func (p *Provider) getPodUIDIfPodMetric(labels prom.Metric) string {
	if isPodMetric(labels) {
		return p.getPodUID(labels)
	}
	return ""
}

func (p *Provider) getPodUID(labels prom.Metric) string {
	if pod := p.getPodByMetricLabel(labels); pod != nil {
		return pod.ID
	}
	return ""
}

func (p *Provider) getPodByMetricLabel(labels prom.Metric) *workloadmeta.KubernetesPod {
	namespace := labels["namespace"]
	podName, ok := labels["pod"]
	if !ok {
		podName = labels["pod_name"]
	}
	if pod, err := p.store.GetKubernetesPodByName(podName, namespace); err == nil {
		filterablePod := workloadmetafilter.CreatePod(pod)
		if !p.podFilter.IsExcluded(filterablePod) {
			return pod
		}
	}
	return nil
}

func (p *Provider) getContainerName(labels prom.Metric) string {
	containerName := labels["container"]
	if containerName == "" {
		containerName = labels["container_name"]
	}
	return containerName
}

func (p *Provider) getKubeContainerNameTag(labels prom.Metric) string {
	containerName := p.getContainerName(labels)
	if containerName != "" {
		return "kube_container_name:" + containerName
	}
	return ""
}

// reportGVisorPodUsage falls back to the pod cgroup when runsc exposes no
// usable application counters. Do this per family, before filtering containers:
// excluding a container must never cause its usage to reappear in a pod total.
func (p *Provider) reportGVisorPodUsage(metricName string, family *prom.MetricFamily, report func(string, float64, string, []string)) {
	if p.useStatsSummaryAsSource {
		return
	}
	if _, ok := metricTypes[family.Type]; !ok {
		return
	}

	type podKey struct{ namespace, name string }
	// A nil entry rules out fallback, regardless of sample order.
	candidates := make(map[podKey]*prom.Sample)
	for i := range family.Samples {
		sample := &family.Samples[i]
		labels := sample.Metric
		key := podKey{labels["namespace"], labels["pod"]}
		if key.namespace == "" || key.name == "" {
			continue
		}
		// Prefer even small nonzero container readings on each scrape. If they
		// come and go, the pod and container series both have gaps and CPU
		// rates can span multiple scrape intervals.
		if isContainerMetric(labels) && sample.Value != 0 {
			candidates[key] = nil
			continue
		}
		// The pause container also has an empty container label, but has
		// a name and image. Never add its usage to the parent cgroup.
		if labels["container"] != "" || labels["name"] != "" || labels["image"] != "" || labels["id"] == "" {
			continue
		}
		if _, seen := candidates[key]; seen {
			candidates[key] = nil
		} else {
			candidates[key] = sample
		}
	}

	for key, sample := range candidates {
		if sample == nil {
			delete(candidates, key)
			continue
		}
		pod := p.getPodByMetricLabel(sample.Metric)
		if pod == nil || !p.canReportGVisorPod(pod) {
			delete(candidates, key)
			continue
		}
		tags, err := p.tagger.Tag(taggercommon.BuildTaggerEntityID(pod.GetID()), types.HighCardinality)
		if err != nil || len(tags) == 0 {
			delete(candidates, key)
			continue
		}
		report(metricName, sample.Value, "", utils.ConcatenateTags(tags, p.Config.Tags))
	}

	// Zero-valued container series would dilute averages of the pod metric.
	if len(candidates) > 0 {
		remaining := family.Samples[:0]
		for _, sample := range family.Samples {
			if candidates[podKey{sample.Metric["namespace"], sample.Metric["pod"]}] == nil {
				remaining = append(remaining, sample)
			}
		}
		family.Samples = remaining
	}
}

func (p *Provider) canReportGVisorPod(pod *workloadmeta.KubernetesPod) bool {
	// RuntimeClass names are user-defined. Use the actual runtime flavor
	// recorded by containerd, and respect container-level exclusions.
	filterablePod := workloadmetafilter.CreatePod(pod)
	confirmed := false
	for _, ctr := range pod.GetAllContainers() {
		if p.containerFilter.IsExcluded(workloadmetafilter.CreateContainerFromOrch(&ctr, filterablePod)) {
			return false
		}
		if !confirmed && ctr.ID != "" {
			c, err := p.store.GetContainer(ctr.ID)
			confirmed = err == nil && c != nil && c.RuntimeFlavor == workloadmeta.ContainerRuntimeFlavorGVisor
		}
	}
	return confirmed
}

func (p *Provider) containerCPUUsageSecondsTotal(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "cpu.usage.total"
	for i := range metricFam.Samples {
		// Replace sample value to convert cores to nano cores
		metricFam.Samples[i].Value *= math.Pow10(9)
	}
	p.reportGVisorPodUsage(metricName, metricFam, sender.Rate)
	p.processContainerMetric("rate", metricName, metricFam, nil, sender)
}

func (p *Provider) containerCPULoadAverage10s(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "cpu.load.10s.avg"
	p.processContainerMetric("gauge", metricName, metricFam, nil, sender)
}

func (p *Provider) containerCPUSystemSecondsTotal(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "cpu.system.total"
	p.processContainerMetric("rate", metricName, metricFam, nil, sender)
}

func (p *Provider) containerCPUUserSecondsTotal(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "cpu.user.total"
	p.processContainerMetric("rate", metricName, metricFam, nil, sender)
}

func (p *Provider) containerCPUCfsPeriodsTotal(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "cpu.cfs.periods"
	p.processContainerMetric("rate", metricName, metricFam, nil, sender)
}

func (p *Provider) containerCPUCfsThrottledPeriodsTotal(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "cpu.cfs.throttled.periods"
	p.processContainerMetric("rate", metricName, metricFam, nil, sender)
}

func (p *Provider) containerCPUCfsThrottledSecondsTotal(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "cpu.cfs.throttled.seconds"
	p.processContainerMetric("rate", metricName, metricFam, nil, sender)
}

func (p *Provider) containerFsReadsBytesTotal(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "io.read_bytes"
	labels := []string{"device"}
	p.processContainerMetric("rate", metricName, metricFam, labels, sender)
}

func (p *Provider) containerFsWritesBytesTotal(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "io.write_bytes"
	labels := []string{"device"}
	p.processContainerMetric("rate", metricName, metricFam, labels, sender)
}

func (p *Provider) containerNetworkReceiveBytesTotal(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "network.rx_bytes"
	labels := []string{"interface"}
	p.processPodRate(metricName, metricFam, labels, sender)
}

func (p *Provider) containerNetworkTransmitBytesTotal(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "network.tx_bytes"
	labels := []string{"interface"}
	p.processPodRate(metricName, metricFam, labels, sender)
}

func (p *Provider) containerNetworkReceiveErrorsTotal(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "network.rx_errors"
	labels := []string{"interface"}
	p.processPodRate(metricName, metricFam, labels, sender)
}

func (p *Provider) containerNetworkTransmitErrorsTotal(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "network.tx_errors"
	labels := []string{"interface"}
	p.processPodRate(metricName, metricFam, labels, sender)
}

func (p *Provider) containerNetworkTransmitPacketsDroppedTotal(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "network.tx_dropped"
	labels := []string{"interface"}
	p.processPodRate(metricName, metricFam, labels, sender)
}

func (p *Provider) containerNetworkReceivePacketsDroppedTotal(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "network.rx_dropped"
	labels := []string{"interface"}
	p.processPodRate(metricName, metricFam, labels, sender)
}

func (p *Provider) containerFsUsageBytes(metricFam *prom.MetricFamily, sender sender.Sender) {
	if _, ok := metricTypes[metricFam.Type]; !ok {
		log.Errorf("Metric type %s unsupported for metric %s", metricFam.Type, metricFam.Name)
		return
	}
	metricName := common.KubeletMetricsPrefix + "filesystem.usage"
	labels := []string{"device"}
	p.processUsageMetric(metricName, metricFam, p.fsUsageBytes, labels, sender)
}

func (p *Provider) containerFsLimitBytes(metricFam *prom.MetricFamily, sender sender.Sender) {
	if _, ok := metricTypes[metricFam.Type]; !ok {
		log.Errorf("Metric type %s unsupported for metric %s", metricFam.Type, metricFam.Name)
		return
	}
	pctName := common.KubeletMetricsPrefix + "filesystem.usage_pct"
	p.processLimitMetric("", metricFam, p.fsUsageBytes, pctName, sender)
}

func (p *Provider) containerMemoryUsageBytes(metricFam *prom.MetricFamily, sender sender.Sender) {
	if _, ok := metricTypes[metricFam.Type]; !ok {
		log.Errorf("Metric type %s unsupported for metric %s", metricFam.Type, metricFam.Name)
		return
	}
	metricName := common.KubeletMetricsPrefix + "memory.usage"
	// Suppress emission when the summary provider is the source of truth, but
	// keep populating memUsageBytes so memory.usage_pct can still be computed
	// from container_spec_memory_limit_bytes.
	if p.useStatsSummaryAsSource {
		metricName = ""
	}
	p.reportGVisorPodUsage(metricName, metricFam, sender.Gauge)
	p.processUsageMetric(metricName, metricFam, p.memUsageBytes, nil, sender)
}

func (p *Provider) containerMemoryWorkingSetBytes(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "memory.working_set"
	p.reportGVisorPodUsage(metricName, metricFam, sender.Gauge)
	p.processContainerMetric("gauge", metricName, metricFam, nil, sender)
}

func (p *Provider) containerMemoryCache(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "memory.cache"
	p.processContainerMetric("gauge", metricName, metricFam, nil, sender)
}

func (p *Provider) containerMemoryRss(metricFam *prom.MetricFamily, sender sender.Sender) {
	metricName := common.KubeletMetricsPrefix + "memory.rss"
	// Filter out aberrant values
	filteredSamples := []prom.Sample{}
	for i := range metricFam.Samples {
		if metricFam.Samples[i].Value < maxMemoryRss {
			filteredSamples = append(filteredSamples, metricFam.Samples[i])
		}
	}
	metricFam.Samples = filteredSamples
	p.processContainerMetric("gauge", metricName, metricFam, nil, sender)
}

func (p *Provider) containerMemorySwap(metricFam *prom.MetricFamily, sender sender.Sender) {
	if _, ok := metricTypes[metricFam.Type]; !ok {
		log.Errorf("Metric type %s unsupported for metric %s", metricFam.Type, metricFam.Name)
		return
	}
	metricName := common.KubeletMetricsPrefix + "memory.swap"
	p.processUsageMetric(metricName, metricFam, p.swapUsageBytes, nil, sender)
}

func (p *Provider) containerSpecMemoryLimitBytes(metricFam *prom.MetricFamily, sender sender.Sender) {
	if _, ok := metricTypes[metricFam.Type]; !ok {
		log.Errorf("Metric type %s unsupported for metric %s", metricFam.Type, metricFam.Name)
		return
	}
	metricName := common.KubeletMetricsPrefix + "memory.limits"
	pctName := common.KubeletMetricsPrefix + "memory.usage_pct"
	p.processLimitMetric(metricName, metricFam, p.memUsageBytes, pctName, sender)
}

func (p *Provider) containerSpecMemorySwapLimitBytes(metricFam *prom.MetricFamily, sender sender.Sender) {
	if _, ok := metricTypes[metricFam.Type]; !ok {
		log.Errorf("Metric type %s unsupported for metric %s", metricFam.Type, metricFam.Name)
		return
	}
	metricName := common.KubeletMetricsPrefix + "memory.sw_limit"
	pctName := common.KubeletMetricsPrefix + "memory.sw_in_use"
	p.processLimitMetric(metricName, metricFam, p.swapUsageBytes, pctName, sender)
}

func (p *Provider) getPodByUID(podUID string) *workloadmeta.KubernetesPod {
	if pod, err := p.store.GetKubernetesPod(podUID); err == nil {
		return pod
	}
	return nil
}

func isContainerMetric(labels prom.Metric) bool {
	if metricContainsLabels(labels, post116ContainerLabels) {
		return labels["container"] != "" && labels["container"] != "POD"
	} else if metricContainsLabels(labels, pre116ContainerLabels) {
		return labels["container_name"] != "" && labels["container_name"] != "POD"
	}
	return false
}

func isPodMetric(labels prom.Metric) bool {
	return labels["container"] == "POD" ||
		labels["container_name"] == "POD" ||
		(labels["container"] == "" && labels["pod"] != "") ||
		(labels["container_name"] == "" && labels["pod_name"] != "")
}

func metricContainsLabels(metric prom.Metric, labels []string) bool {
	for _, label := range labels {
		if _, ok := metric[label]; !ok {
			return false
		}
	}
	return true
}
