// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package snmp contains the SNMP corecheck integration
package snmp

import (
	"fmt"
	"sync"
	"time"

	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	"github.com/DataDog/datadog-agent/comp/core/config"
	diagnose "github.com/DataDog/datadog-agent/comp/core/diagnose/def"
	ndmrcconfig "github.com/DataDog/datadog-agent/comp/ndm/rcconfig/def"
	rcclient "github.com/DataDog/datadog-agent/comp/remote-config/rcclient/def"
	snmpscanmanager "github.com/DataDog/datadog-agent/comp/snmpscanmanager/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/checkconfig"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/common"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/devicecheck"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/report"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/session"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

const (
	// CheckName is the name of the check
	CheckName = common.SnmpIntegrationName
)

var timeNow = time.Now

// Check aggregates metrics from one Check instance
type Check struct {
	core.CheckBase
	rcClient                   rcclient.Component
	config                     *checkconfig.CheckConfig
	singleDeviceCk             *devicecheck.DeviceCheck
	discoveryMu                sync.Mutex
	discovery                  *discovery.Discovery
	sessionFactory             session.Factory
	workerRunDeviceCheckErrors *atomic.Uint64
	agentConfig                config.Component
	scanManager                snmpscanmanager.Component
	rcDevices                  ndmrcconfig.Component
	provider                   string
	configDigest               uint64 // autodiscovery digest of this instance's config
	pausedDevices              int
}

// Run executes the check
func (c *Check) Run() error {
	var checkErr error
	sender, err := c.GetSender()
	if err != nil {
		return err
	}

	if c.config.IsDiscovery() {
		disc := c.getDiscovery()
		if disc == nil {
			return nil
		}
		discoveredDevices := disc.GetDiscoveredDeviceConfigs()

		jobs := make(chan *devicecheck.DeviceCheck, len(discoveredDevices))

		var wg sync.WaitGroup

		for w := 1; w <= c.config.Workers; w++ {
			wg.Add(1)
			go c.runCheckDeviceWorker(w, &wg, jobs)
		}

		paused := 0
		for i := range discoveredDevices {
			deviceCk := discoveredDevices[i]
			if c.managedByRC(deviceCk.GetIPAddress()) {
				paused++
				continue
			}
			hostname, err := deviceCk.GetDeviceHostname()
			if err != nil {
				log.Warnf("error getting hostname for device %s: %s", deviceCk.GetIPAddress(), err)
				continue
			}
			// `interface_configs` option not supported by SNMP corecheck autodiscovery
			deviceCk.SetSender(report.NewMetricSender(sender, hostname, nil, deviceCk.GetInterfaceBandwidthState()))
			jobs <- deviceCk
		}
		close(jobs)
		wg.Wait() // wait for all workers to finish
		c.reportPausedDevices(paused)

		tags := append(c.config.GetStaticTags(), "network:"+c.config.Network)
		tags = append(tags, c.config.GetNetworkTags()...)
		sender.Gauge("snmp.discovered_devices_count", float64(len(discoveredDevices)), "", tags)
	} else if c.managedByRC(c.singleDeviceCk.GetIPAddress()) {
		c.reportPausedDevices(1)
	} else {
		c.reportPausedDevices(0)
		hostname, err := c.singleDeviceCk.GetDeviceHostname()
		if err != nil {
			return err
		}
		c.singleDeviceCk.SetSender(report.NewMetricSender(sender, hostname, c.config.InterfaceConfigs, c.singleDeviceCk.GetInterfaceBandwidthState()))
		checkErr = c.runCheckDevice(c.singleDeviceCk)
	}

	// Commit
	sender.Commit()

	return checkErr
}

// instanceConfigDigest returns the autodiscovery digest of a config holding only
// this instance. Autodiscovery schedules one check for an NDM Remote
// Configuration config and a YAML config with the same digest, so the check
// must not yield the device to a config it was deduplicated with.
func instanceConfigDigest(rawInstance, rawInitConfig integration.Data) uint64 {
	config := integration.Config{Name: CheckName, Instances: []integration.Data{rawInstance}, InitConfig: rawInitConfig}
	return config.IntDigest()
}

// managedByRC reports whether a check from another source must leave ip, in
// this instance's namespace, to NDM Remote Configuration.
func (c *Check) managedByRC(ip string) bool {
	return c.rcDevices != nil && c.provider != names.NDMRemoteConfig && c.rcDevices.IsManaged(c.config.Namespace, ip, c.configDigest)
}

func (c *Check) reportPausedDevices(paused int) {
	if paused == c.pausedDevices {
		return
	}
	c.pausedDevices = paused
	if paused == 0 {
		log.Infof("SNMP check %s: devices are no longer managed by Device Enrollment, collection resumed", c.ID())
		return
	}
	_ = c.Warnf("%d device(s) of this instance are managed by Device Enrollment and are not collected by it", paused)
}

func (c *Check) runCheckDeviceWorker(workerID int, wg *sync.WaitGroup, jobs <-chan *devicecheck.DeviceCheck) {
	defer wg.Done()
	for job := range jobs {
		err := c.runCheckDevice(job)
		if err != nil {
			c.workerRunDeviceCheckErrors.Inc()
			log.Errorf("worker %d : error collecting for device %s (total errors: %d): %s", workerID, job.GetIPAddress(), c.workerRunDeviceCheckErrors.Load(), err)
		}
	}
}

func (c *Check) runCheckDevice(deviceCk *devicecheck.DeviceCheck) error {
	collectionTime := timeNow()

	err := deviceCk.Run(collectionTime)
	if err != nil {
		return err
	}

	return nil
}

// Configure configures the snmp checks
func (c *Check) Configure(senderManager sender.SenderManager, integrationConfigDigest uint64, rawInstance integration.Data, rawInitConfig integration.Data, source string, provider string) error {
	var err error
	c.provider = provider
	// Computed before the instance gets its name, as autodiscovery computed it.
	c.configDigest = instanceConfigDigest(rawInstance, rawInitConfig)
	c.config, err = checkconfig.NewCheckConfig(rawInstance, rawInitConfig, c.rcClient)
	if err != nil {
		return fmt.Errorf("build config failed: %s", err)
	}
	log.Debugf("SNMP configuration: %s", c.config.ToString())

	if c.config.Name == "" {
		var CheckName string
		// Set 'name' field of the instance if not already defined in rawInstance config.
		// The name/device_id will be used by Check.BuildID for building the check id.
		// Example of check id: `snmp:<DEVICE_ID>:a3ec59dfb03e4457`
		if c.config.IsDiscovery() {
			CheckName = fmt.Sprintf("%s:%s", c.config.Namespace, c.config.Network)
		} else {
			CheckName = c.config.DeviceID
		}
		setNameErr := rawInstance.SetNameForInstance(CheckName)
		if setNameErr != nil {
			log.Warnf("error setting check name (CheckName=%s): %s", CheckName, setNameErr)
		}
	}

	// Must be called before c.CommonConfigure
	c.BuildID(integrationConfigDigest, rawInstance, rawInitConfig)

	err = c.CommonConfigure(senderManager, rawInitConfig, rawInstance, source, provider)
	if err != nil {
		return fmt.Errorf("common configure failed: %s", err)
	}

	if c.config.IsDiscovery() {
		disc := discovery.NewDiscovery(c.config, c.sessionFactory, c.agentConfig, c.scanManager)
		disc.Start()
		c.discoveryMu.Lock()
		c.discovery = disc
		c.discoveryMu.Unlock()
	} else {
		connMgr := devicecheck.NewConnectionManager(c.config, c.sessionFactory)
		c.singleDeviceCk, err = devicecheck.NewDeviceCheck(c.config, connMgr, c.agentConfig)
		if err != nil {
			return fmt.Errorf("failed to create device check: %s", err)
		}

		if c.scanManager == nil {
			log.Errorf("SNMP scan manager not initialized, could not request device scan for '%s'", c.singleDeviceCk.GetIPAddress())
		} else {
			c.scanManager.RequestScan(snmpscanmanager.ScanRequest{
				DeviceIP: c.singleDeviceCk.GetIPAddress(),
			}, false)
		}
	}
	return nil
}

// Cancel is called when check is unscheduled
func (c *Check) Cancel() {
	c.discoveryMu.Lock()
	disc := c.discovery
	c.discovery = nil
	c.discoveryMu.Unlock()
	if disc != nil {
		disc.Stop()
	}
}

func (c *Check) getDiscovery() *discovery.Discovery {
	c.discoveryMu.Lock()
	defer c.discoveryMu.Unlock()
	return c.discovery
}

// Interval returns the scheduling time for the check
func (c *Check) Interval() time.Duration {
	return c.config.MinCollectionInterval
}

// GetDiagnoses collects diagnoses for diagnose CLI
func (c *Check) GetDiagnoses() ([]diagnose.Diagnosis, error) {
	if c.config.IsDiscovery() {
		disc := c.getDiscovery()
		if disc == nil {
			return nil, nil
		}
		devices := disc.GetDiscoveredDeviceConfigs()
		var diagnosis []diagnose.Diagnosis

		for _, deviceCheck := range devices {
			diagnosis = append(diagnosis, deviceCheck.GetDiagnoses()...)
		}

		return diagnosis, nil
	}

	return c.singleDeviceCk.GetDiagnoses(), nil
}

// IsHASupported returns true if the check supports HA
func (c *Check) IsHASupported() bool {
	return true
}

// Factory creates a new check factory
func Factory(agentConfig config.Component, rcClient rcclient.Component, scanManager snmpscanmanager.Component, rcDevices option.Option[ndmrcconfig.Component]) option.Option[func() check.Check] {
	devices, _ := rcDevices.Get()
	return option.New(func() check.Check {
		ck := newCheck(agentConfig, rcClient, scanManager).(*Check)
		ck.rcDevices = devices
		return ck
	})
}

func newCheck(agentConfig config.Component, rcClient rcclient.Component, scanManager snmpscanmanager.Component) check.Check {
	return &Check{
		rcClient:                   rcClient,
		CheckBase:                  core.NewCheckBase(common.SnmpIntegrationName),
		sessionFactory:             session.NewGosnmpSession,
		workerRunDeviceCheckErrors: atomic.NewUint64(0),
		agentConfig:                agentConfig,
		scanManager:                scanManager,
	}
}
