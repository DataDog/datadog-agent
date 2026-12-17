// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build gnmi

// Package gnmi implements the gNMI core check for network device monitoring.
package gnmi

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	gnmidef "github.com/DataDog/datadog-agent/comp/networkdevices/gnmi/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/client"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/report"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

const (
	// CheckName is the name of the check.
	CheckName = "gnmi"

	// idleReleaseRuns is the number of check intervals without a Run after
	// which the check releases its device. The collector skips Run without
	// calling Cancel when an HA Agent becomes standby; releasing the device
	// closes its stream so that only the active Agent keeps a session.
	idleReleaseRuns = 3
)

// Check collects gNMI telemetry and reports snmp.* metrics.
type Check struct {
	core.CheckBase

	mu                      sync.Mutex
	config                  *config.CheckConfig
	interval                time.Duration
	deviceConfig            *gnmidef.DeviceConfig
	device                  gnmidef.Device
	idleTimer               *time.Timer
	lastMetadataReport      time.Time
	interfaceBandwidthState report.BandwidthState
	devices                 gnmidef.Component
}

// Factory creates a new check factory. The component owns the device clients
// and the device status rendered in the agent status output.
func Factory(devices gnmidef.Component) option.Option[func() check.Check] {
	return option.New(func() check.Check { return newCheck(devices) })
}

func newCheck(devices gnmidef.Component) check.Check {
	return &Check{
		CheckBase:               core.NewCheckBase(CheckName),
		interval:                time.Duration(config.DefaultMinCollectionInterval) * time.Second,
		interfaceBandwidthState: report.NewBandwidthState(),
		devices:                 devices,
	}
}

// Configure parses instance configuration. The device is registered with the
// gNMI component, which owns its client, on the first Run: Configure also runs
// for checks that never run (HA standby, dropped duplicates) and those must not
// open a session to the device.
func (c *Check) Configure(senderManager sender.SenderManager, integrationConfigDigest uint64, rawInstance integration.Data, rawInitConfig integration.Data, source string, provider string) error {
	instance, err := config.ParseInstanceConfig(rawInstance)
	if err != nil {
		return fmt.Errorf("build config failed: %w", err)
	}
	instance.Namespace, err = config.ResolveNamespace(instance.Namespace, pkgconfigsetup.Datadog().GetString("network_devices.namespace"))
	if err != nil {
		return fmt.Errorf("build config failed: %w", err)
	}
	profile, err := c.devices.Profile(instance.Profile)
	if err != nil {
		return fmt.Errorf("build config failed: %w", err)
	}
	checkConfig := &config.CheckConfig{Instance: *instance, Profile: *profile}
	credentials := gnmidef.InlineCredentials(instance.Username, instance.Password)
	log.Debugf("gNMI configuration: %s", checkConfig.String())

	instanceName := fmt.Sprintf("%s:%d", checkConfig.Instance.Address, checkConfig.Instance.Port)
	if setNameErr := rawInstance.SetNameForInstance(instanceName); setNameErr != nil {
		log.Warnf("error setting check name (instance=%s): %s", instanceName, setNameErr)
	}

	c.BuildID(integrationConfigDigest, rawInstance, rawInitConfig)

	if err := c.CommonConfigure(senderManager, rawInitConfig, rawInstance, source, provider); err != nil {
		return fmt.Errorf("common configure failed: %w", err)
	}

	encoding, err := checkConfig.Instance.ResolvedEncoding()
	if err != nil {
		return fmt.Errorf("resolve encoding failed: %w", err)
	}

	deviceConfig := &gnmidef.DeviceConfig{
		ConnectionConfig: gnmidef.ConnectionConfig{
			Address:            checkConfig.Instance.Address,
			Port:               checkConfig.Instance.Port,
			Credentials:        credentials,
			UseTLS:             checkConfig.Instance.UseTLS,
			InsecureSkipVerify: checkConfig.Instance.InsecureSkipVerify,
		},
		ProfileName:     checkConfig.Instance.Profile,
		Profile:         checkConfig.Profile,
		CollectTopology: checkConfig.Instance.CollectTopology,
		// Sample once per check run.
		SampleInterval: time.Duration(checkConfig.Instance.MinCollectionInterval) * time.Second,
		Encoding:       encoding,
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Configuring again replaces any registration; the next Run registers the
	// new configuration.
	c.stopIdleTimerLocked()
	if c.device != nil {
		c.devices.Unregister(c.device)
		c.device = nil
	}
	c.config = checkConfig
	c.interval = time.Duration(checkConfig.Instance.MinCollectionInterval) * time.Second
	c.deviceConfig = deviceConfig
	c.lastMetadataReport = time.Time{}
	c.interfaceBandwidthState = report.NewBandwidthState()

	return nil
}

// Run snapshots the device cache and submits metrics.
func (c *Check) Run() error {
	c.mu.Lock()
	checkConfig := c.config
	if checkConfig == nil || c.deviceConfig == nil {
		c.mu.Unlock()
		return errors.New("gNMI check is not configured")
	}
	// Register on the first run only, so that a check that is configured but
	// never run does not open a session or hold a reference.
	if c.device == nil {
		device, err := c.devices.Register(context.Background(), *c.deviceConfig)
		if err != nil {
			c.mu.Unlock()
			return fmt.Errorf("register gNMI device failed: %w", err)
		}
		c.device = device
	}
	device := c.device
	c.armIdleTimerLocked(device)
	c.mu.Unlock()

	s, err := c.GetSender()
	if err != nil {
		return err
	}
	reporter := report.Sender(s)

	now := time.Now()
	view := newDeviceView(device)

	c.mu.Lock()
	bandwidthState := c.interfaceBandwidthState
	lastMetadataReport := c.lastMetadataReport
	c.mu.Unlock()
	lastMetadataReport, err = report.CollectSnapshot(reporter, checkConfig, view, view.snapshot,
		bandwidthState, lastMetadataReport, now, report.DefaultPreviewOptions())
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.lastMetadataReport = lastMetadataReport
	c.mu.Unlock()
	s.Commit()
	return nil
}

// armIdleTimerLocked restarts the timer that releases device when Run stops
// being called, for example on an HA standby Agent.
func (c *Check) armIdleTimerLocked(device gnmidef.Device) {
	c.stopIdleTimerLocked()
	c.idleTimer = time.AfterFunc(idleReleaseRuns*c.interval, func() { c.releaseIdle(device) })
}

func (c *Check) stopIdleTimerLocked() {
	if c.idleTimer != nil {
		c.idleTimer.Stop()
		c.idleTimer = nil
	}
}

// releaseIdle unregisters device if it is still the current registration. The
// next Run registers it again.
func (c *Check) releaseIdle(device gnmidef.Device) {
	c.mu.Lock()
	if c.device != device {
		c.mu.Unlock()
		return
	}
	c.device = nil
	c.idleTimer = nil
	c.mu.Unlock()

	log.Infof("gNMI check %s has not run for %d intervals, releasing its device session", c.ID(), idleReleaseRuns)
	c.devices.Unregister(device)
}

// Cancel unregisters the device, which stops its client.
func (c *Check) Cancel() {
	c.mu.Lock()
	c.stopIdleTimerLocked()
	device := c.device
	c.device = nil
	c.config = nil
	c.deviceConfig = nil
	c.lastMetadataReport = time.Time{}
	c.interfaceBandwidthState = nil
	c.mu.Unlock()

	if device != nil {
		c.devices.Unregister(device)
	}
}

// Interval returns the scheduling time for the check.
func (c *Check) Interval() time.Duration {
	return c.interval
}

// IsHASupported returns true if the check supports HA.
func (c *Check) IsHASupported() bool {
	return true
}

// String returns the check name, matching other core checks.
func (c *Check) String() string {
	return CheckName
}

// deviceView adapts a device snapshot and status to report.PreviewClient so a
// single collection sees consistent values.
type deviceView struct {
	snapshot gnmidef.Snapshot
	status   gnmidef.DeviceStatus
}

func newDeviceView(device gnmidef.Device) *deviceView {
	snapshot, status := device.SnapshotAndStatus()
	return &deviceView{snapshot: snapshot, status: status}
}

func (v *deviceView) Snapshot() []client.CachedValue  { return v.snapshot }
func (v *deviceView) StreamState() client.StreamState { return v.status.StreamState }
func (v *deviceView) Synchronized() bool              { return v.status.Synchronized }
func (v *deviceView) ReconnectAttempts() int          { return v.status.ReconnectCount }
func (v *deviceView) ReceivedSamples() int            { return v.status.ReceivedSamples }
func (v *deviceView) ConnectionCounters() (attempts, failures uint64) {
	return v.status.AttemptsTotal, v.status.FailuresTotal
}
