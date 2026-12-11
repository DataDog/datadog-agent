// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet

package providers

import (
	"context"
	stderrors "errors"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/types"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/telemetry"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/errors"
	"github.com/DataDog/datadog-agent/pkg/util/clusteragent"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/kubelet"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// EndpointsChecksConfigProvider implements the ConfigProvider interface
// for the endpoints check feature.
type EndpointsChecksConfigProvider struct {
	dcaClient        clusteragent.DCAClientInterface
	degradedDuration time.Duration
	heartbeat        time.Time
	nodeName         string
	flushedConfigs   bool
}

// NewEndpointsChecksConfigProvider returns a new ConfigProvider collecting
// endpoints check configurations from the cluster-agent.
// Connectivity is not checked at this stage to allow for retries, Collect will do it.
func NewEndpointsChecksConfigProvider(providerConfig *constants.ConfigurationProviders, _ *telemetry.Store) (types.ConfigProvider, error) {
	c := &EndpointsChecksConfigProvider{
		degradedDuration: defaultDegradedDeadline,
	}

	if providerConfig.DegradedDeadlineMinutes > 0 {
		c.degradedDuration = time.Duration(providerConfig.DegradedDeadlineMinutes) * time.Minute
	}

	// The kubelet may not be reachable yet when the Agent starts. Don't fail
	// here: the provider would never be registered. Collect retries.
	err := c.initNodeName(context.TODO())
	if err != nil {
		log.Warnf("Cannot get node name, will retry: %v", err)
	}
	err = c.initClient()
	if err != nil {
		log.Warnf("Cannot get dca client: %v", err)
	}
	return c, nil
}

// String returns a string representation of the EndpointsChecksConfigProvider
func (c *EndpointsChecksConfigProvider) String() string {
	return names.EndpointsChecks
}

// IsUpToDate updates the list of AD templates versions in the Agent's cache and checks the list is up to date compared to Kubernetes's data.
func (c *EndpointsChecksConfigProvider) IsUpToDate(_ context.Context) (bool, error) {
	return false, nil
}

func (c *EndpointsChecksConfigProvider) withinDegradedModePeriod() bool {
	return withinDegradedModePeriod(c.heartbeat, c.degradedDuration)
}

// Collect retrieves endpoints checks configurations the cluster-agent dispatched to this agent
func (c *EndpointsChecksConfigProvider) Collect(ctx context.Context) ([]integration.Config, error) {
	if c.nodeName == "" {
		err := c.initNodeName(ctx)
		if err != nil {
			return nil, err
		}
	}
	if c.dcaClient == nil {
		err := c.initClient()
		if err != nil {
			return nil, err
		}
	}
	reply, err := c.dcaClient.GetEndpointsCheckConfigs(ctx, c.nodeName)
	if err != nil {
		if (errors.IsRemoteService(err) || errors.IsTimeout(err)) && c.withinDegradedModePeriod() {
			// Degraded mode: return true to keep the configs scheduled
			// during a Cluster Agent / network outage
			return nil, err
		}

		if !c.flushedConfigs {
			// On first error after grace period, mask the error once
			// to delete the configurations and de-schedule the checks
			// Returning nil, nil here unschedules the checks when the
			// the degraded mode deadline is exceeded.
			c.flushedConfigs = true
			return nil, nil
		}

		return nil, err
	}

	c.flushedConfigs = false
	c.heartbeat = time.Now()

	return reply.Configs, nil
}

// getNodename retrieves current node name from kubelet (if running on Kubernetes)
// or bosh ID of current node (if running on Cloud Foundry).
func getNodename(ctx context.Context) (string, error) {
	if pkgconfigsetup.Datadog().GetBool("cloud_foundry") {
		boshID := pkgconfigsetup.Datadog().GetString("bosh_id")
		if boshID == "" {
			return "", stderrors.New("configuration variable cloud_foundry is set to true, but bosh_id is empty, can't retrieve node name")
		}
		return boshID, nil
	}
	ku, err := kubelet.GetKubeUtil()
	if err != nil {
		log.Errorf("Cannot get kubeUtil object: %s", err)
		return "", err
	}
	return ku.GetNodename(ctx)
}

// initNodeName sets the node name that endpoints checks are dispatched to.
func (c *EndpointsChecksConfigProvider) initNodeName(ctx context.Context) error {
	nodeName, err := getNodename(ctx)
	if err == nil {
		c.nodeName = nodeName
	}
	return err
}

// initClient initializes a cluster agent client.
func (c *EndpointsChecksConfigProvider) initClient() error {
	dcaClient, err := clusteragent.GetClusterAgentClient()
	if err == nil {
		c.dcaClient = dcaClient
	}
	return err
}

// GetConfigErrors is not implemented for the EndpointsChecksConfigProvider
func (c *EndpointsChecksConfigProvider) GetConfigErrors() map[string]types.ErrorMsgSet {
	return make(map[string]types.ErrorMsgSet)
}
