// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package dogtelextensionimpl

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/cenkalti/backoff/v7"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	"github.com/DataDog/datadog-agent/pkg/serializer/marshaler"
	"github.com/DataDog/datadog-agent/pkg/util/cloudproviders"
	"github.com/DataDog/datadog-agent/pkg/util/ec2"
)

// The schedule mirrors the core Agent's host metadata provider
// (comp/metadata/host), and reads the same "metadata_providers" entry: a first
// payload at startup, then jittered intervals growing from the early interval
// to the steady-state one.
const (
	hostAliasesProviderName    = "host"
	defaultHostAliasesInterval = 1800 * time.Second
	defaultHostAliasesEarly    = 300 * time.Second
	minHostAliasesInterval     = 60 * time.Second
	maxHostAliasesInterval     = 14400 * time.Second
	hostAliasesJitter          = 0.2
	hostAliasesMultiplier      = 3.0

	// hostAliasesPodsRetry is how long to wait for workloadmeta to know the
	// pods of this node before checking again for a core Agent pod.
	hostAliasesPodsRetry = 30 * time.Second
	// hostAliasesPodsWarnAfter is how many retries without any pod of this
	// node in workloadmeta make the otel-agent warn that it sends no host
	// aliases.
	hostAliasesPodsWarnAfter = 10
	// hostAliasesTimeout bounds one collection: the cloud providers' metadata
	// endpoints can take seconds to answer, or to time out.
	hostAliasesTimeout = time.Minute

	// agentComponentLabel is the label the Datadog Helm chart and the Datadog
	// Operator set on node Agent pods, with the value agentComponentNodeAgent.
	agentComponentLabel     = "agent.datadoghq.com/component"
	agentComponentNodeAgent = "agent"
)

// agentContainerNames are the names both give the core Agent's container in
// those pods: "agent", or "unprivileged-single-agent" with the Operator's
// single container strategy.
var agentContainerNames = []string{"agent", "unprivileged-single-agent"}

// hostAliasesPayload is a host metadata payload ("/intake/") with only the
// agent's hostname and the other names of the host, as the core Agent computes
// them: its host aliases and, on EC2, its instance ID and hostname, which the
// backend adds to the host's aliases too. It ties the otel-agent's hostname to
// the other names telemetry can carry for the same host, such as the EC2
// instance ID that resource attributes map to.
//
// The backend keeps one alias set per host and replaces it with each payload,
// and it overwrites each metadata field with the latest value it receives.
// This payload carries no other field, so it overwrites nothing else another
// sender reports about the host. Only node collectors have this extension, one
// per node, and on Kubernetes it leaves the host to a core Agent of the node.
type hostAliasesPayload struct {
	InternalHostname string          `json:"internalHostname"`
	Meta             hostAliasesMeta `json:"meta"`
}

type hostAliasesMeta struct {
	Hostname    string   `json:"hostname"`
	HostAliases []string `json:"host_aliases"`
	InstanceID  string   `json:"instance-id,omitempty"`
	EC2Hostname string   `json:"ec2-hostname,omitempty"`
	// AgentHostname is the hostname, when it comes from the configuration and
	// hostname_force_config_as_canonical is set.
	AgentHostname string `json:"agent-hostname,omitempty"`
}

var _ marshaler.TypedJSONMarshaler = (*hostAliasesPayload)(nil)

// PayloadType implements marshaler.TypedJSONMarshaler. It's a subset of the
// core Agent's v5 host metadata payload, sent to the same endpoint.
func (p *hostAliasesPayload) PayloadType() marshaler.MetadataPayloadType {
	return marshaler.MetadataPayloadTypeHostV5
}

// MarshalJSON implements marshaler.JSONMarshaler.
func (p *hostAliasesPayload) MarshalJSON() ([]byte, error) {
	type payload hostAliasesPayload // no MarshalJSON method, so no recursion
	return json.Marshal((*payload)(p))
}

// hostAliasesSender periodically sends a hostAliasesPayload, unless a core
// Agent runs on the same Kubernetes node: that Agent sends the host's aliases
// itself, with its full host metadata, and a second sender would make the
// host's alias set flip between the two payloads.
type hostAliasesSender struct {
	log        log.Component
	hostname   hostnameinterface.Component
	serializer serializer.MetricSerializer

	// Replaced in tests
	isKubernetes func() bool
	listPods     func() []*workloadmeta.KubernetesPod
	getContainer func(id string) (*workloadmeta.Container, error)
	getCloudHost func(context.Context) cloudHostNames

	backoff     *backoff.ExponentialBackOff
	stopTimeout time.Duration // how long stop waits for a payload being sent
	// forceConfigHostname is hostname_force_config_as_canonical.
	forceConfigHostname bool
	agentOnNode         string // name of the core Agent pod last seen on this node
	podsWaits           int    // consecutive checks without any pod of this node
	noAliases           bool   // whether the last collection found no alias to send
	noHostname          bool   // whether the last collection found no hostname

	cancel  context.CancelFunc
	done    chan struct{}
	sending atomic.Bool // whether a payload is being sent
}

// cloudHostNames are the other names of the host the core Agent's host
// metadata reports (comp/metadata/host/impl/utils.getMeta).
type cloudHostNames struct {
	aliases     []string
	instanceID  string
	ec2Hostname string
}

// cloudHost returns the other names of the host, as the core Agent gets them.
// Replaced in tests, which can't query cloud providers.
var cloudHost = func(ctx context.Context) cloudHostNames {
	aliases, _ := cloudproviders.GetHostAliases(ctx)
	instanceID, _ := ec2.GetInstanceID(ctx)
	ec2Hostname, _ := ec2.GetHostname(ctx)
	return cloudHostNames{aliases: aliases, instanceID: instanceID, ec2Hostname: ec2Hostname}
}

func newHostAliasesSender(cfg coreconfig.Component, logger log.Component, hostname hostnameinterface.Component, s serializer.MetricSerializer, wmeta workloadmeta.Component) *hostAliasesSender {
	early, interval := hostAliasesIntervals(cfg, logger)
	bo := &backoff.ExponentialBackOff{
		InitialInterval:     early,
		RandomizationFactor: hostAliasesJitter,
		Multiplier:          hostAliasesMultiplier,
		MaxInterval:         interval,
	}
	bo.Reset()
	// The extension always gets workloadmeta, except in some tests.
	listPods := func() []*workloadmeta.KubernetesPod { return nil }
	getContainer := func(string) (*workloadmeta.Container, error) { return nil, errors.New("no workloadmeta") }
	if wmeta != nil {
		listPods = wmeta.ListKubernetesPods
		getContainer = wmeta.GetContainer
	}
	return &hostAliasesSender{
		log:                 logger,
		hostname:            hostname,
		serializer:          s,
		isKubernetes:        func() bool { return env.IsFeaturePresent(env.Kubernetes) },
		listPods:            listPods,
		getContainer:        getContainer,
		getCloudHost:        cloudHost,
		backoff:             bo,
		stopTimeout:         cfg.GetDuration("metadata_provider_stop_timeout"),
		forceConfigHostname: cfg.GetBool("hostname_force_config_as_canonical"),
	}
}

// hostAliasesIntervals returns the early and the steady-state intervals, from
// the "host" entry of "metadata_providers" when it's valid.
func hostAliasesIntervals(cfg coreconfig.Component, logger log.Component) (early, interval time.Duration) {
	early, interval = defaultHostAliasesEarly, defaultHostAliasesInterval
	providers, err := configutils.GetMetadataProviders(cfg)
	if err != nil {
		logger.Errorf("Error parsing metadata provider configuration, falling back to default host aliases intervals: %s", err)
		return early, interval
	}
	for _, p := range providers {
		if p.Name != hostAliasesProviderName {
			continue
		}
		// Like comp/metadata/host, the configured values are in seconds.
		configured := p.Interval * time.Second
		if configured < minHostAliasesInterval || configured > maxHostAliasesInterval {
			logger.Errorf("Ignoring host metadata interval: %v is outside of accepted values (min: %v, max: %v)", configured, minHostAliasesInterval, maxHostAliasesInterval)
			return early, interval
		}
		interval = configured
		early = min(early, interval)
		if p.EarlyInterval > 0 {
			configuredEarly := p.EarlyInterval * time.Second
			if configuredEarly >= minHostAliasesInterval && configuredEarly <= interval {
				early = configuredEarly
			} else {
				logger.Errorf("Ignoring host metadata early interval: %v must be between %v and the interval %v", configuredEarly, minHostAliasesInterval, interval)
			}
		}
		return early, interval
	}
	return early, interval
}

func (s *hostAliasesSender) start() {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.done = make(chan struct{})
	go s.run(ctx)
}

// stop waits for a collection in progress to end, for at most
// metadata_provider_stop_timeout, as the core Agent's metadata runner does,
// or until ctx is done: a payload being sent can't be interrupted, and with
// the synchronous forwarder its submission can take up to forwarder_timeout
// per destination. The otel-agent shuts its extensions down with a context
// that has no deadline.
func (s *hostAliasesSender) stop(ctx context.Context) {
	if s.cancel == nil {
		return
	}
	s.cancel()
	timeout := time.NewTimer(s.stopTimeout)
	defer timeout.Stop()
	select {
	case <-s.done:
		return
	case <-timeout.C:
	case <-ctx.Done():
	}
	// Otherwise the collection loop is about to return.
	if s.sending.Load() {
		s.log.Warn("Stopped waiting for the host aliases being sent")
	}
}

func (s *hostAliasesSender) run(ctx context.Context) {
	defer close(s.done)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		timer.Reset(s.collect(ctx))
	}
}

// collect sends the payload if it should, and returns the delay until the
// next collection.
func (s *hostAliasesSender) collect(ctx context.Context) time.Duration {
	sendCtx, cancel := context.WithTimeout(ctx, hostAliasesTimeout)
	defer cancel()
	hostnameData, err := s.hostname.GetWithProvider(sendCtx)
	if err != nil {
		// No warning when Shutdown interrupted the collection.
		if ctx.Err() == nil {
			s.log.Warnf("Unable to send host aliases: %s", err)
		}
		return s.nextInterval()
	}
	// Checked before the pods, which sidecars may not see.
	if hostnameData.Hostname == "" {
		// No host to tie aliases to, as in sidecar mode (e.g. Fargate), where
		// the otel-agent's telemetry has no hostname either.
		if !s.noHostname {
			s.log.Info("Not sending host aliases: the otel-agent has no hostname, as in sidecar mode")
		}
		s.noHostname = true
		return s.nextInterval()
	}
	s.noHostname = false

	if s.isKubernetes() {
		pods := s.listPods()
		// The otel-agent runs in a pod of this node, so until workloadmeta
		// lists at least that one, it can't tell whether a core Agent runs here.
		if len(pods) == 0 {
			s.podsWaits++
			switch s.podsWaits {
			case 1:
				s.log.Info("Not sending host aliases yet: waiting for workloadmeta to list the pods of this node")
			case 1 + hostAliasesPodsWarnAfter:
				s.log.Warnf("Not sending host aliases: workloadmeta still lists no pod of this node after %v, so the otel-agent can't tell whether a core Agent runs here. Check that it can list the pods of its node.", hostAliasesPodsWarnAfter*hostAliasesPodsRetry)
			default:
				s.log.Debug("Not sending host aliases yet: workloadmeta doesn't know the pods of this node")
			}
			return hostAliasesPodsRetry
		}
		s.podsWaits = 0
		if agent := s.readyNodeAgentPod(pods); agent != "" {
			if agent != s.agentOnNode {
				s.log.Infof("Not sending host aliases: the core Agent pod %s runs on this node and sends them", agent)
			}
			s.agentOnNode = agent
			return s.nextInterval()
		}
		if s.agentOnNode != "" {
			s.log.Infof("The core Agent pod %s no longer runs on this node, or isn't ready: sending host aliases", s.agentOnNode)
			s.agentOnNode = ""
		}
	}

	// No warning when Shutdown interrupted the collection.
	if err := s.send(sendCtx, hostnameData); err != nil && ctx.Err() == nil {
		s.log.Warnf("Unable to send host aliases: %s", err)
	}
	return s.nextInterval()
}

func (s *hostAliasesSender) send(ctx context.Context, hostnameData hostnameinterface.Data) error {
	hostname := hostnameData.Hostname
	// Like the core Agent, ask the backend to keep a configured hostname as
	// the host's name, even an EC2 default one (ip-...), when told to.
	var agentHostname string
	if s.forceConfigHostname && hostnameData.FromConfiguration() {
		agentHostname = hostname
	}
	names := s.getCloudHost(ctx)
	aliases := []string{} // never null, like the core Agent's
	for _, alias := range names.aliases {
		if alias != "" && alias != hostname && !slices.Contains(aliases, alias) {
			aliases = append(aliases, alias)
		}
	}
	if ctx.Err() != nil {
		// The cloud providers' lookups were cut short, by the timeout or by
		// Shutdown, so the names may be missing some. Since each payload
		// replaces the host's alias set, sending them could remove some.
		return ctx.Err()
	}
	otherName := func(name string) bool { return name != "" && name != hostname }
	if len(aliases) == 0 && !otherName(names.instanceID) && !otherName(names.ec2Hostname) {
		// Nothing to tie to the hostname. Sending would only make the host
		// exist, under the name the otel-agent's own telemetry already uses.
		if !s.noAliases {
			s.log.Infof("Not sending host aliases: none found besides the hostname %q", hostname)
		}
		s.noAliases = true
		return nil
	}
	s.noAliases = false
	slices.Sort(aliases)
	s.log.Debugf("Sending host aliases %v, instance ID %q and EC2 hostname %q for hostname %q", aliases, names.instanceID, names.ec2Hostname, hostname)
	s.sending.Store(true)
	defer s.sending.Store(false)
	return s.serializer.SendHostMetadata(&hostAliasesPayload{
		InternalHostname: hostname,
		Meta: hostAliasesMeta{
			Hostname:      hostname,
			HostAliases:   aliases,
			InstanceID:    names.instanceID,
			EC2Hostname:   names.ec2Hostname,
			AgentHostname: agentHostname,
		},
	})
}

// nextInterval returns the jittered backoff, capped at the steady-state interval.
func (s *hostAliasesSender) nextInterval() time.Duration {
	next := s.backoff.NextBackOff()
	if next <= 0 || next > s.backoff.MaxInterval {
		return s.backoff.MaxInterval
	}
	return next
}

// readyNodeAgentPod returns the name of a core Agent pod, as the Datadog Helm
// chart and Operator label it, among the pods of this node, if its agent
// container is running and ready. A pod stays Running while that container
// crash-loops, and that Agent then sends no host metadata.
func (s *hostAliasesSender) readyNodeAgentPod(pods []*workloadmeta.KubernetesPod) string {
	for _, pod := range pods {
		if pod.Labels[agentComponentLabel] != agentComponentNodeAgent || pod.Phase != "Running" {
			continue
		}
		for _, c := range pod.Containers {
			// A container that hasn't started yet has no ID.
			if !slices.Contains(agentContainerNames, c.Name) || c.ID == "" {
				continue
			}
			// The pod collectors set the container's health from its readiness.
			if container, err := s.getContainer(c.ID); err == nil &&
				container.State.Running && container.State.Health == workloadmeta.ContainerHealthHealthy {
				return pod.Namespace + "/" + pod.Name
			}
		}
	}
	return ""
}
