// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package providers

import (
	"context"
	"errors"
	"time"

	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	providerTypes "github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/types"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/telemetry"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	"github.com/DataDog/datadog-agent/pkg/config/helper"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	ddErrors "github.com/DataDog/datadog-agent/pkg/errors"
	"github.com/DataDog/datadog-agent/pkg/util/clusteragent"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	defaultGraceDuration = 60 * time.Second
	postStatusTimeout    = time.Duration(5 * time.Second)
	// namespaceLoadReportInterval spaces out the namespace load reports of
	// hash-sharded KSM, which are larger than a plain status.
	namespaceLoadReportInterval = time.Minute
)

// ClusterChecksConfigProvider implements the ConfigProvider interface
// for the cluster check feature.
type ClusterChecksConfigProvider struct {
	dcaClient        clusteragent.DCAClientInterface
	graceDuration    time.Duration
	degradedDuration time.Duration
	heartbeat        *atomic.Time
	lastChange       int64
	identifier       string
	flushedConfigs   bool
	nodeType         types.NodeType
	group            string
	getClient        func() (clusteragent.DCAClientInterface, error)
	// lastNamespaceLoadReport is when the namespace load was last sent.
	lastNamespaceLoadReport time.Time
	getLoadExchanger        func() types.NamespaceLoadExchanger
}

// NewClusterChecksConfigProvider returns a new ConfigProvider collecting
// cluster check configurations from the cluster-agent.
// Connectivity is not checked at this stage to allow for retries, Collect will do it.
func NewClusterChecksConfigProvider(providerConfig *constants.ConfigurationProviders, _ *telemetry.Store) (providerTypes.ConfigProvider, error) {
	getClient := func() (clusteragent.DCAClientInterface, error) { return clusteragent.GetClusterAgentClient() }
	return newClusterChecksConfigProvider(context.Background(), clusterChecksNodeName(), getClient, providerConfig), nil
}

func clusterChecksNodeName() string {
	identifier := pkgconfigsetup.Datadog().GetString("clc_runner_id")
	if identifier == "" {
		identifier, _ = hostname.Get(context.TODO())
		if pkgconfigsetup.Datadog().GetBool("cloud_foundry") {
			boshID := pkgconfigsetup.Datadog().GetString("bosh_id")
			if boshID == "" {
				log.Warn("configuration variable cloud_foundry is set to true, but bosh_id is empty, can't retrieve node name")
			} else {
				identifier = boshID
			}
		}
	}
	return identifier
}

func newClusterChecksConfigProvider(heartbeatCtx context.Context, identifier string, getClient func() (clusteragent.DCAClientInterface, error), providerConfig *constants.ConfigurationProviders) *ClusterChecksConfigProvider {
	if providerConfig == nil {
		providerConfig = &constants.ConfigurationProviders{}
	}

	c := &ClusterChecksConfigProvider{
		graceDuration:    defaultGraceDuration,
		degradedDuration: defaultDegradedDeadline,
		heartbeat:        atomic.NewTime(time.Now()),
		nodeType:         types.NodeTypeCLCRunner,
		identifier:       identifier,
		getClient:        getClient,
		getLoadExchanger: types.GetNamespaceLoadExchanger,
	}

	// Set nodeType based on config
	if helper.IsCLCRunner(pkgconfigsetup.Datadog()) {
		c.nodeType = types.NodeTypeCLCRunner
	} else {
		c.nodeType = types.NodeTypeNodeAgent
	}

	c.group = pkgconfigsetup.Datadog().GetString("clc_runner_group")
	if c.group != "" {
		log.Infof("Advertising cluster checks runner group %q", c.group)
	}

	if providerConfig.GraceTimeSeconds > 0 {
		c.graceDuration = time.Duration(providerConfig.GraceTimeSeconds) * time.Second
	}

	if providerConfig.DegradedDeadlineMinutes > 0 {
		c.degradedDuration = time.Duration(providerConfig.DegradedDeadlineMinutes) * time.Minute
	}

	// Register in the cluster agent as soon as possible
	_, _ = c.IsUpToDate(context.TODO())

	// Start the heartbeat sender background loop
	go c.heartbeatSender(heartbeatCtx)

	return c
}

func (c *ClusterChecksConfigProvider) initClient() error {
	dcaClient, err := c.getClient()
	if err == nil {
		c.dcaClient = dcaClient
	}
	return err
}

// String returns a string representation of the ClusterChecksConfigProvider
func (c *ClusterChecksConfigProvider) String() string {
	return names.ClusterChecks
}

func (c *ClusterChecksConfigProvider) withinGracePeriod() bool {
	return c.heartbeat.Load().Add(c.graceDuration).After(time.Now())
}

func (c *ClusterChecksConfigProvider) withinDegradedModePeriod() bool {
	return withinDegradedModePeriod(c.heartbeat.Load(), c.degradedDuration)
}

// IsUpToDate queries the cluster-agent to update its status and
// query if new configurations are available
func (c *ClusterChecksConfigProvider) IsUpToDate(ctx context.Context) (bool, error) {
	if c.dcaClient == nil {
		err := c.initClient()
		if err != nil {
			return false, err
		}
	}

	status := types.NodeStatus{
		LastChange: c.lastChange,
		NodeType:   c.nodeType,
		Group:      c.group,
	}
	exchanger := c.namespaceLoadExchangerToReport()
	if exchanger != nil {
		status.NamespaceLoad = exchanger.NamespaceLoadReport()
	}

	reply, err := c.dcaClient.PostClusterCheckStatus(ctx, c.identifier, status)
	if exchanger != nil && status.NamespaceLoad != nil {
		// An older Cluster Agent or an error returns no merged load; the
		// exchanger then falls back to local load once the last one expires.
		exchanger.SetClusterNamespaceLoad(reply.NamespaceLoad)
	}
	if err != nil {
		if c.withinGracePeriod() {
			// Return true to keep the configs during the grace period
			log.Debugf("Catching error during grace period: %s", err)
			return true, nil
		}
		// Return false, the next Collect will flush the configs
		return false, err
	}

	c.heartbeat.Store(time.Now())
	if reply.IsUpToDate {
		log.Tracef("Up to date with change %d", c.lastChange)
	} else {
		log.Infof("Not up to date with change %d", c.lastChange)
	}
	return reply.IsUpToDate, nil
}

// namespaceLoadExchangerToReport returns the namespace load exchanger when a
// report is due, and records the report time. Without hash-sharded KSM no
// exchanger is registered and the status is unchanged.
func (c *ClusterChecksConfigProvider) namespaceLoadExchangerToReport() types.NamespaceLoadExchanger {
	exchanger := c.getLoadExchanger()
	if exchanger == nil || time.Since(c.lastNamespaceLoadReport) < namespaceLoadReportInterval {
		return nil
	}
	c.lastNamespaceLoadReport = time.Now()
	return exchanger
}

// Collect retrieves configurations the cluster-agent dispatched to this agent
func (c *ClusterChecksConfigProvider) Collect(ctx context.Context) ([]integration.Config, error) {
	if c.dcaClient == nil {
		err := c.initClient()
		if err != nil {
			return nil, err
		}
	}

	reply, err := c.dcaClient.GetClusterCheckConfigs(ctx, c.identifier)
	if err != nil {
		if (ddErrors.IsRemoteService(err) || ddErrors.IsTimeout(err)) && c.withinDegradedModePeriod() {
			// Degraded mode: return the error to keep the configs scheduled
			// during a Cluster Agent / network outage
			return nil, err
		}

		if !c.flushedConfigs {
			// On first error after grace period, mask the error once
			// to delete the configurations and de-schedule the checks
			// Returning nil, nil here unschedules the checks when the grace period
			// and the degraded mode deadline are both exceeded.
			c.flushedConfigs = true
			return nil, nil
		}

		return nil, err
	}

	c.flushedConfigs = false
	c.lastChange = reply.LastChange
	c.heartbeat.Store(time.Now())
	log.Tracef("Storing last change %d", c.lastChange)

	return reply.Configs, nil
}

// hearbeatSender sends extra heartbeat to DCA in case main loop is blocked.
// This usually happens when scheduling a lot of checks on a CLC, especially larger checks
// with `Configure()` implemented, like KSM Core and Orchestrator checks
func (c *ClusterChecksConfigProvider) heartbeatSender(ctx context.Context) {
	expirationTimeout := time.Duration(pkgconfigsetup.Datadog().GetInt("cluster_checks.node_expiration_timeout")) * time.Second
	heartTicker := time.NewTicker(time.Second)
	defer heartTicker.Stop()

	var extraHeartbeatTime time.Time
	for {
		select {
		case <-heartTicker.C:
			currentTime := time.Now()
			// We send an extra heartbeat if main loop
			if c.heartbeat.Load().Add(expirationTimeout).Add(-postStatusTimeout).Before(currentTime) &&
				extraHeartbeatTime.Add(expirationTimeout).Add(-postStatusTimeout).Before(currentTime) {
				postCtx, cancel := context.WithTimeout(ctx, postStatusTimeout)
				defer cancel()
				if err := c.postHeartbeat(postCtx); err == nil {
					log.Infof("Sent extra heartbeat at: %v", currentTime)
				} else {
					log.Warnf("Unable to send extra heartbeat to Cluster Agent, err: %v", err)
				}
				extraHeartbeatTime = currentTime
			}

		case <-ctx.Done():
			return
		}
	}
}

func (c *ClusterChecksConfigProvider) postHeartbeat(ctx context.Context) error {
	if c.dcaClient == nil {
		return errors.New("DCA Client not initialized by main provider yet, cannot post heartbeat, wait for init completion")
	}

	status := types.NodeStatus{
		LastChange: types.ExtraHeartbeatLastChangeValue,
		NodeType:   c.nodeType,
		Group:      c.group,
	}

	_, err := c.dcaClient.PostClusterCheckStatus(ctx, c.identifier, status)
	return err
}

// GetConfigErrors is not implemented for the ClusterChecksConfigProvider
func (c *ClusterChecksConfigProvider) GetConfigErrors() map[string]providerTypes.ErrorMsgSet {
	return make(map[string]providerTypes.ErrorMsgSet)
}
