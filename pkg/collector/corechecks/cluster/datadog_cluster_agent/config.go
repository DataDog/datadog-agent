// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datadogclusteragent

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"

	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/version"
)

type instanceConfig struct {
	URL                   string         `yaml:"prometheus_url"`
	Tags                  []string       `yaml:"tags"`
	MinCollectionInterval int            `yaml:"min_collection_interval"`
	Loader                string         `yaml:"loader"`
	ExecutionMetadata     map[string]any `yaml:"_datadog"`
}

func scrapeRequest(instance, initConfig integration.Data, agentConfig pkgconfigmodel.Reader) (*http.Request, string, error) {
	var initOptions map[string]any
	initErr := yaml.Unmarshal(initConfig, &initOptions)
	loader, _ := initOptions["loader"].(string)
	delete(initOptions, "loader")

	var cfg instanceConfig
	decoder := yaml.NewDecoder(bytes.NewReader(instance))
	decoder.KnownFields(true)
	instanceErr := decoder.Decode(&cfg)
	if cfg.Loader != "" {
		loader = cfg.Loader
	}

	// Match the scheduler's instance-level override. An explicitly selected
	// core loader must log unsupported configurations because Python cannot run.
	unsupported := func(reason string) (*http.Request, string, error) {
		if loader == core.GoCheckLoaderName {
			return nil, "", errors.New(reason)
		}
		return nil, "", fmt.Errorf("%w: %s", check.ErrSkipCheckInstance, reason)
	}

	if !agentConfig.GetBool("datadog_cluster_agent.use_core_loader") {
		return unsupported("the Cluster Agent Go check is disabled")
	}
	// Scrapes and redirects are restricted to HTTP.
	if proxy := agentConfig.GetProxies(); proxy != nil && proxy.HTTP != "" {
		return unsupported("the Cluster Agent Go check does not handle an Agent HTTP proxy")
	}
	if initErr != nil || len(initOptions) > 0 {
		return unsupported("custom Cluster Agent init_config")
	}
	if instanceErr != nil && !errors.Is(instanceErr, io.EOF) {
		return unsupported("unsupported Cluster Agent instance options")
	}

	req, err := http.NewRequest(http.MethodGet, cfg.URL, nil)
	if err != nil || req.URL.Scheme != "http" || req.URL.Hostname() == "" || req.URL.User != nil {
		return unsupported("expected a Cluster Agent HTTP endpoint")
	}
	av, _ := version.Agent()
	req.Header.Set("User-Agent", "Datadog Agent/"+av.GetNumber())
	req.Header.Set("Accept", "text/plain")
	return req, cfg.URL, nil
}
