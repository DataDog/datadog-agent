// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubelet

// Package cni implements the cni check: a long-running check that reads the
// CNI plugins of this node through their providers (pkg/util/cni/provider)
// and reports what they report under the same metrics whatever the CNI,
// tagged with its name. See README.md in this directory.
package cni

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	"github.com/DataDog/datadog-agent/pkg/util/cni/provider"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"

	// The CNI providers, which register themselves.
	_ "github.com/DataDog/datadog-agent/pkg/util/cni/cilium"
)

const (
	// CheckName is the name of the check.
	CheckName = "cni"

	// Metrics and service check of the check, every one tagged with the CNI
	// they come from (cniTagKey).
	metricDrops              = "kubernetes.cni.packet_drops"
	metricDropsOverflow      = "kubernetes.cni.drops_overflow"
	metricDropEventsOverflow = "kubernetes.cni.drop_events_overflow"
	metricDropNotifications  = "kubernetes.cni.drop_notifications"
	metricLostEvents         = "kubernetes.cni.lost_events"
	serviceCheckUp           = "kubernetes.cni.up"

	// cniTagKey is the tag naming the CNI of a series or event.
	cniTagKey = "cni"
)

// cniState is a CNI the check reads, or waits for. It is the sink its
// provider feeds, tracking what the provider reads between flushes.
type cniState struct {
	factory provider.Factory
	// provider is set once the CNI is detected on this node.
	provider      provider.Provider
	drops         *dropTable
	notifications *notificationTable
	lost          *lostEventTable
}

func newCNIState(f provider.Factory, maxKeys int, clock func() time.Time) *cniState {
	return &cniState{
		factory:       f,
		drops:         newDropTable(maxKeys, clock),
		notifications: newNotificationTable(),
		lost:          newLostEventTable(),
	}
}

// Drop implements provider.Sink.
func (s *cniState) Drop(d provider.Drop) {
	s.drops.Drop(d)
}

// DropNotification implements provider.Sink.
func (s *cniState) DropNotification(n provider.DropNotification) {
	s.notifications.add(n)
}

// LostEvents implements provider.Sink.
func (s *cniState) LostEvents(source string, count uint64) {
	s.lost.add(source, count)
}

// cniTag returns the cni tag of the CNI.
func (s *cniState) cniTag() string {
	return cniTagKey + ":" + s.factory.Name
}

// Check reads the CNI plugins of this node and reports what they report.
type Check struct {
	core.CheckBase
	workloadmetaStore workloadmeta.Component
	tagger            tagger.Component
	cfg               *instanceConfig
	stopCh            chan struct{}
	stopOnce          sync.Once
	// config is the Agent configuration the providers are created from.
	config model.Reader
	// factories are the providers of the CNIs the check looks for.
	factories []provider.Factory
	// clock is injectable for tests; defaults to time.Now.
	clock func() time.Time
	// flushInterval is the resolved instance-config duration; kept as a
	// separate field so tests can use sub-second values.
	flushInterval time.Duration
	// hostname is the host of the series, events and service check: this
	// node's. Every node reports the drops of its own pods, so a series
	// without a host would be written by every node at once, and the backend
	// keeps one of the points a flush interval gets for a series rather than
	// adding them up: the drops of a workload spread over several nodes
	// would be undercounted.
	hostname string
	// maxKeys caps the series and the groups of drops of each CNI.
	maxKeys int
	// maxEventsPerFlush caps the events of a flush, per CNI.
	maxEventsPerFlush int
}

// Factory returns a new check factory.
func Factory(store workloadmeta.Component, taggerComp tagger.Component) option.Option[func() check.Check] {
	return option.New(func() check.Check {
		return core.NewLongRunningCheckWrapper(&Check{
			CheckBase:         core.NewCheckBase(CheckName),
			workloadmetaStore: store,
			tagger:            taggerComp,
			cfg:               &instanceConfig{},
			stopCh:            make(chan struct{}),
			config:            pkgconfigsetup.Datadog(),
			factories:         provider.Factories(),
			clock:             time.Now,
		})
	})
}

// Configure parses the check configuration and initializes the check.
func (c *Check) Configure(senderManager sender.SenderManager, _ uint64, config, initConfig integration.Data, source string, configProvider string) error {
	cfg := pkgconfigsetup.Datadog()
	if !cfg.GetBool("cni.enabled") {
		return errors.New("the cni check is disabled")
	}

	if err := c.CommonConfigure(senderManager, initConfig, config, source, configProvider); err != nil {
		return err
	}

	if err := c.cfg.Parse(config); err != nil {
		return err
	}

	// The sender's default hostname stands in for a hostname that cannot be
	// resolved here, as an empty one.
	var err error
	if c.hostname, err = hostname.Get(context.TODO()); err != nil {
		log.Warnf("cannot get the hostname for the %s check, its series and events use the sender's default: %v", CheckName, err)
	}

	c.flushInterval = time.Duration(c.cfg.FlushIntervalSeconds) * time.Second
	c.maxKeys = cfg.GetInt("cni.max_keys")
	c.maxEventsPerFlush = cfg.GetInt("cni.max_events_per_flush")
	return nil
}

// Interval returns 0. It makes cni a long-running check.
func (c *Check) Interval() time.Duration {
	return 0
}

// Run looks for the CNIs of this node, runs the provider of each one
// detected, and reports what they read at every flush, until the check is
// stopped. A CNI not detected yet is looked for again at every flush, as it
// can start after the Agent.
func (c *Check) Run() error {
	log.Infof("Starting long-running check %q", c.ID())
	defer log.Infof("Shutting down long-running check %q", c.ID())

	ctx, cancel := context.WithCancel(context.Background())
	var providers sync.WaitGroup
	defer func() {
		cancel()
		providers.Wait()
	}()

	waiting := make([]*cniState, 0, len(c.factories))
	for _, f := range c.factories {
		waiting = append(waiting, newCNIState(f, c.maxKeys, c.now))
	}
	var detected []*cniState
	detect := func() {
		waiting = slices.DeleteFunc(waiting, func(s *cniState) bool {
			p, err := s.factory.Constructor(c.config)
			if errors.Is(err, provider.ErrPermaFail) {
				log.Debugf("CNI %s will never run on this node: %v", s.factory.DisplayName, err)
				return true
			}
			if err != nil {
				log.Debugf("CNI %s not detected: %v", s.factory.DisplayName, err)
				return false
			}
			log.Infof("CNI %s detected, the %s check reads it", s.factory.DisplayName, CheckName)
			s.provider = p
			detected = append(detected, s)
			providers.Add(1)
			go func() {
				defer providers.Done()
				p.Run(ctx, s)
			}()
			return true
		})
	}

	detect()
	flushTicker := time.NewTicker(c.flushInterval)
	defer flushTicker.Stop()

	for {
		select {
		case <-flushTicker.C:
			if len(waiting) > 0 {
				detect()
			}
			c.flush(detected)
		case <-c.stopCh:
			return nil
		}
	}
}

// Stop stops the check. It is safe to call more than once.
func (c *Check) Stop() {
	c.stopOnce.Do(func() { close(c.stopCh) })
}

// Cancel stops the check when it is unscheduled. The collector unschedules a
// long-running check through Cancel, not Stop: the runner only calls Stop on a
// check whose Run is in flight, and the long-running wrapper's Run returns
// immediately.
func (c *Check) Cancel() {
	c.Stop()
}

// flush reports through the check's sender.
func (c *Check) flush(cnis []*cniState) {
	s, err := c.GetSender()
	if err != nil {
		log.Errorf("cannot get sender for check %q: %v", c.ID(), err)
		return
	}
	c.report(s, cnis)
}

// report reports what each detected CNI read since the last flush and the
// health of its provider, and commits.
func (c *Check) report(s sender.Sender, cnis []*cniState) {
	for _, cni := range cnis {
		c.flushDrops(s, cni)
		c.flushNotifications(s, cni)
		c.flushLostEvents(s, cni)

		tags := []string{cni.cniTag()}
		if cni.provider.Healthy() {
			s.ServiceCheck(serviceCheckUp, servicecheck.ServiceCheckOK, c.hostname, tags, "")
		} else {
			s.ServiceCheck(serviceCheckUp, servicecheck.ServiceCheckCritical, c.hostname, tags, "cannot read the drops of "+cni.factory.DisplayName)
		}
	}
	s.Commit()
}

// now returns the current time from the check's clock, which tests replace
// with a fake one.
func (c *Check) now() time.Time {
	return c.clock()
}
