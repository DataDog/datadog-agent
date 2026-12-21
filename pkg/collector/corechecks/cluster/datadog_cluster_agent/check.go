// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package datadogclusteragent implements the Cluster Agent self-monitoring check run by node Agents.
package datadogclusteragent

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/internal/openmetrics"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	httputil "github.com/DataDog/datadog-agent/pkg/util/http"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/prometheus"
)

const (
	// CheckName is the name of the existing Cluster Agent integration.
	CheckName = "datadog_cluster_agent"

	namespace     = "datadog.cluster_agent."
	healthCheck   = namespace + "prometheus.health"
	leaderMetric  = "leader_election_is_leader"
	leaderLabel   = "is_leader"
	maxScrapeSize = 32 * 1024 * 1024

	// Match the Python check's state retention.
	counterExpiration = 25 * time.Hour
)

type counterKey struct {
	name string
	tags string
}

type counterValue struct {
	value    float64
	lastSeen time.Time
}

// Check scrapes the Cluster Agent metrics endpoint.
type Check struct {
	core.CheckBase
	client   *http.Client
	request  *http.Request
	endpoint string
	counters map[counterKey]counterValue
	leader   string
	warmedUp bool
}

// Factory returns the factory for the node Agent's Cluster Agent check.
func Factory() option.Option[func() check.Check] {
	return option.New(func() check.Check {
		return &Check{CheckBase: core.NewCheckBase(CheckName)}
	})
}

// Configure handles the default Autodiscovery template and lets Python handle other configurations.
func (c *Check) Configure(sm sender.SenderManager, digest uint64, instance, initConfig integration.Data, source, provider string) error {
	agentConfig := pkgconfigsetup.Datadog()
	req, endpoint, err := scrapeRequest(instance, initConfig, agentConfig)
	if err != nil {
		return err
	}
	c.BuildID(digest, instance, initConfig)
	if err := c.CheckBase.Configure(sm, digest, instance, initConfig, source, provider); err != nil {
		return err
	}
	c.client = &http.Client{
		Timeout:   10 * time.Second,
		Transport: httputil.CreateHTTPTransport(agentConfig),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "http" {
				return fmt.Errorf("Cluster Agent scrape redirect to %s is unsupported", req.URL.Scheme)
			}
			// Match the Python check's redirect limit.
			if len(via) > 30 {
				return errors.New("stopped after 30 redirects")
			}
			return nil
		},
	}
	c.request = req
	c.endpoint = endpoint
	c.counters = make(map[counterKey]counterValue)
	return nil
}

// Cancel closes idle connections when the check is unscheduled.
func (c *Check) Cancel() {
	if c.client != nil {
		c.client.CloseIdleConnections()
	}
}

// Run submits endpoint health and the metrics selected by the Cluster Agent integration.
func (c *Check) Run() error {
	s, err := c.GetSender()
	if err != nil {
		return err
	}
	defer s.Commit()

	families, err := openmetrics.Scrape(c.client, c.request, maxScrapeSize)
	status := servicecheck.ServiceCheckOK
	// The Python health check reports whether the HTTP endpoint is reachable.
	var bodyErr *openmetrics.BodyError
	if err != nil && !errors.As(err, &bodyErr) {
		status = servicecheck.ServiceCheckCritical
	}
	s.ServiceCheck(healthCheck, status, "", []string{"endpoint:" + c.endpoint}, "")
	if err != nil {
		return err
	}

	now := time.Now()
	for key, previous := range c.counters {
		if now.Sub(previous.lastSeen) > counterExpiration {
			delete(c.counters, key)
		}
	}
	for _, family := range families {
		if family.Name == leaderMetric {
			for _, sample := range family.Samples {
				if leader, ok := sample.Metric[leaderLabel]; ok && sample.Value == 1 {
					c.leader = leader
				}
			}
		}
		// The first successful scrape populates the leader label without emitting metrics.
		if c.warmedUp {
			c.submitFamily(s, family, now)
		}
	}
	c.warmedUp = true
	return nil
}

func (c *Check) submitFamily(s sender.Sender, family prometheus.MetricFamily, now time.Time) {
	// The legacy Python scraper looks up the exact family name. For example,
	// go_memstats_alloc_bytes and go_memstats_alloc_bytes_total are different metrics.
	mapping, ok := metricNames[family.Name]
	if !ok {
		return
	}

	for _, sample := range family.Samples {
		if math.IsNaN(sample.Value) || math.IsInf(sample.Value, 0) {
			continue
		}

		name := namespace + mapping
		var extraTag string
		count := family.Type == "COUNTER"
		switch family.Type {
		case "HISTOGRAM", "SUMMARY":
			count = true
			switch sampleName := sample.Metric["__name__"]; {
			case strings.HasSuffix(sampleName, "_sum"):
				name += ".sum"
			case strings.HasSuffix(sampleName, "_count"):
				name += ".count"
				if family.Type == "HISTOGRAM" {
					extraTag = "upper_bound:none"
				}
			case family.Type == "HISTOGRAM" && strings.HasSuffix(sampleName, "_bucket"):
				bound, ok := numericLabel(sample.Metric["le"])
				if !ok {
					continue
				}
				name += ".count"
				extraTag = "upper_bound:" + bound
			case family.Type == "SUMMARY":
				quantile, ok := numericLabel(sample.Metric["quantile"])
				if !ok {
					continue
				}
				name += ".quantile"
				extraTag = "quantile:" + quantile
				count = false
			default:
				continue
			}
		case "GAUGE", "COUNTER":
		default:
			continue
		}

		tags := make([]string, 0, len(sample.Metric)+2)
		for label, value := range sample.Metric {
			if label == "__name__" || label == leaderLabel || label == "le" ||
				(family.Type == "SUMMARY" && label == "quantile") {
				continue
			}
			tags = append(tags, label+":"+value)
		}
		if extraTag != "" {
			tags = append(tags, extraTag)
		}

		leader, hasLeader := sample.Metric[leaderLabel]
		if c.leader != "" {
			leader, hasLeader = c.leader, true
		}

		if count {
			// Keep the same series identity across changes to the emitted is_leader tag.
			slices.Sort(tags)
			key := counterKey{name: name, tags: fmt.Sprintf("%q", tags)}
			value := sample.Value
			if previous, ok := c.counters[key]; ok && value >= previous.value {
				value -= previous.value
			}
			c.counters[key] = counterValue{value: sample.Value, lastSeen: now}
			if hasLeader {
				tags = append(tags, leaderLabel+":"+leader)
			}
			s.Count(name, value, "", tags)
		} else {
			if hasLeader {
				tags = append(tags, leaderLabel+":"+leader)
			}
			s.Gauge(name, sample.Value, "", tags)
		}
	}
}

// numericLabel formats bucket bounds and quantiles as the Python check does.
func numericLabel(raw string) (string, bool) {
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsInf(value, 0) || math.IsNaN(value) {
		return "", false
	}
	if abs := math.Abs(value); abs != 0 && (abs < 1e-4 || abs >= 1e16) {
		return strconv.FormatFloat(value, 'e', -1, 64), true
	}
	label := strconv.FormatFloat(value, 'f', -1, 64)
	if !strings.Contains(label, ".") {
		label += ".0"
	}
	return label, true
}
