// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package devicecheck

import (
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	agentconfig "github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	"github.com/DataDog/datadog-agent/pkg/version"

	"github.com/DataDog/datadog-agent/pkg/networkdevice/pinger"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/utils"
	"github.com/DataDog/datadog-agent/pkg/snmp/gosnmplib"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/checkconfig"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/profile"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/report"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/session"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/metadata"
)

func TestProfileWithSysObjectIdDetection(t *testing.T) {
	profile.SetConfdPathAndCleanProfiles()
	sess := session.CreateFakeSession()
	sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
		return sess, nil
	}

	// language=yaml
	rawInstanceConfig := []byte(`
ip_address: 1.2.3.4
community_string: public
collect_topology: false
`)
	// language=yaml
	rawInitConfig := []byte(`
profiles:
 f5-big-ip:
   definition_file: f5-big-ip.yaml
 another-profile:
   definition_file: another_profile.yaml
`)

	config, err := checkconfig.NewCheckConfig(rawInstanceConfig, rawInitConfig, nil)
	assert.Nil(t, err)

	connMgr := NewConnectionManager(config, sessionFactory)
	deviceCk, err := NewDeviceCheck(config, connMgr, agentconfig.NewMock(t))
	assert.Nil(t, err)

	sender := mocksender.NewMockSender(t, "123") // required to initiate aggregator
	sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("MonotonicCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("ServiceCheck", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return()
	sender.On("Commit").Return()

	deviceCk.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))

	sess.
		SetStr("1.3.6.1.2.1.1.1.0", "my_desc").
		SetObj("1.3.6.1.2.1.1.2.0", "1.3.6.1.4.1.3375.2.1.3.4.1").
		SetTime("1.3.6.1.2.1.1.3.0", 20).
		SetStr("1.3.6.1.2.1.1.5.0", "foo_sys_name").
		SetInt("1.3.6.1.2.1.2.2.1.13.1", 131).
		SetInt("1.3.6.1.2.1.2.2.1.14.1", 141).
		SetByte("1.3.6.1.2.1.2.2.1.6.1", []byte{00, 00, 00, 00, 00, 01}).
		SetInt("1.3.6.1.2.1.2.2.1.7.1", 1).
		SetInt("1.3.6.1.2.1.2.2.1.8.1", 1).
		SetInt("1.3.6.1.2.1.2.2.1.13.2", 132).
		SetInt("1.3.6.1.2.1.2.2.1.14.2", 142).
		SetByte("1.3.6.1.2.1.2.2.1.6.2", []byte{00, 00, 00, 00, 00, 01}).
		SetInt("1.3.6.1.2.1.2.2.1.7.2", 1).
		SetInt("1.3.6.1.2.1.2.2.1.8.2", 1).
		SetStr("1.3.6.1.2.1.31.1.1.1.1.1", "nameRow1").
		SetStr("1.3.6.1.2.1.31.1.1.1.18.1", "descRow1").
		SetInt("1.3.6.1.2.1.4.20.1.2.10.0.0.1", 1).
		SetIP("1.3.6.1.2.1.4.20.1.3.10.0.0.1", "255.255.255.0").
		SetStr("1.3.6.1.2.1.31.1.1.1.1.2", "nameRow2").
		SetStr("1.3.6.1.2.1.31.1.1.1.18.2", "descRow2").
		SetInt("1.3.6.1.2.1.4.20.1.2.10.0.0.2", 1).
		SetIP("1.3.6.1.2.1.4.20.1.3.10.0.0.2", "255.255.255.0").
		// f5-specific sysStatMemoryTotal
		SetInt("1.3.6.1.4.1.3375.2.1.1.2.1.44.0", 30).
		// Fake metric specific to another_profile
		SetInt("1.3.6.1.2.1.1.999.0", 100)

	err = deviceCk.Run(time.Now())
	assert.Nil(t, err)

	resourceTag := "dd.internal.resource:ndm_device:default:1.2.3.4"
	telemetryTags := []string{resourceTag, "loader:core", "agent_version:" + version.AgentVersion}
	row1Tags := []string{resourceTag, "interface:nameRow1", "interface_alias:descRow1", "table_static_tag:val"}
	row2Tags := []string{resourceTag, "interface:nameRow2", "interface_alias:descRow2", "table_static_tag:val"}

	sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(20), "", []string{resourceTag})
	sender.AssertMetric(t, "MonotonicCount", "snmp.ifInErrors", float64(70.5), "", row1Tags)
	sender.AssertMetric(t, "MonotonicCount", "snmp.ifInErrors", float64(71), "", row2Tags)
	sender.AssertMetric(t, "MonotonicCount", "snmp.ifInDiscards", float64(131), "", row1Tags)
	sender.AssertMetric(t, "MonotonicCount", "snmp.ifInDiscards", float64(132), "", row2Tags)

	sender.AssertMetric(t, "Gauge", "snmp.devices_monitored", float64(1), "", telemetryTags)
	sender.AssertMetricTaggedWith(t, "MonotonicCount", "datadog.snmp.check_interval", telemetryTags)
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.check_duration", telemetryTags)
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.submitted_metrics", telemetryTags)

	// Assert SNMP request counter metrics
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:get"))
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:getbulk"))
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:getnext"))

	// Should see f5-specific 'sysStatMemoryTotal' but not fake metrics
	sender.AssertMetric(t, "Gauge", "snmp.sysStatMemoryTotal", float64(60), "", []string{resourceTag})
	sender.AssertNotCalled(t, "Gauge", "snmp.anotherMetric", mock.Anything, mock.Anything, mock.Anything)
	sender.AssertMetricNotTaggedWith(t, "Gauge", "snmp.sysStatMemoryTotal", []string{"unknown_symbol:100"})

	// f5 has 4 metrics (uptime is probed separately), 2 tags
	assert.Len(t, deviceCk.profileCache.profile.Metrics, 4)
	assert.Len(t, deviceCk.profileCache.profile.MetricTags, 2)

	sender.ResetCalls()

	// Switch device sysobjid
	sess.SetObj("1.3.6.1.2.1.1.2.0", "1.3.6.1.4.1.32473.1.1")
	err = deviceCk.Run(time.Now())
	assert.Nil(t, err)

	sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(20), "", []string{resourceTag})

	sender.AssertMetric(t, "Gauge", "snmp.devices_monitored", float64(1), "", telemetryTags)
	sender.AssertMetricTaggedWith(t, "MonotonicCount", "datadog.snmp.check_interval", telemetryTags)
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.check_duration", telemetryTags)
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.submitted_metrics", telemetryTags)

	// Assert SNMP request counter metrics
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:get"))
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:getbulk"))
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:getnext"))
	// Should see fake metrics but not f5-specific 'sysStatMemoryTotal'
	sender.AssertMetric(t, "Gauge", "snmp.anotherMetric", float64(100), "", []string{resourceTag})
	sender.AssertNotCalled(t, "Gauge", "snmp.sysStatMemoryTotal", mock.Anything, mock.Anything, mock.Anything)
	sender.AssertMetricNotTaggedWith(t, "Gauge", "snmp.anotherMetric", []string{"some_tag:some_tag_value"})

	// Check that we replaced the metrics, instead of just adding to them
	assert.Len(t, deviceCk.profileCache.profile.Metrics, 1)
	assert.Len(t, deviceCk.profileCache.profile.MetricTags, 2)
}

func TestProfileDetectionPreservesGlobals(t *testing.T) {
	profile.SetConfdPathAndCleanProfiles()
	sess := session.CreateFakeSession()
	sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
		return sess, nil
	}

	// language=yaml
	rawInstanceConfig := []byte(`
ip_address: 1.2.3.4
community_string: public
collect_topology: false
use_global_metrics: true
`)
	// language=yaml
	rawInitConfig := []byte(`
profiles:
 f5-big-ip:
   definition_file: f5-big-ip.yaml
 another_profile:
   definition_file: another_profile.yaml
global_metrics:
  - symbol:
    name: fake.global.metric
    OID: 1.2.3.4.5
`)

	config, err := checkconfig.NewCheckConfig(rawInstanceConfig, rawInitConfig, nil)
	assert.Nil(t, err)

	connMgr := NewConnectionManager(config, sessionFactory)
	deviceCk, err := NewDeviceCheck(config, connMgr, agentconfig.NewMock(t))
	assert.Nil(t, err)

	sender := mocksender.NewMockSender(t, "123") // required to initiate aggregator
	sender.SetupAcceptAll()

	deviceCk.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))

	sess.
		SetObj("1.3.6.1.2.1.1.2.0", "1.3.6.1.4.1.3375.2.1.3.4.1").
		SetInt("1.2.3.4.5", 12345).
		// f5-specific sysStatMemoryTotal
		SetInt("1.3.6.1.4.1.3375.2.1.1.2.1.44.0", 30).
		// Fake metric specific to another_profile
		SetInt("1.3.6.1.2.1.1.999.0", 100)

	err = deviceCk.Run(time.Now())
	assert.Nil(t, err)

	resourceTag := "dd.internal.resource:ndm_device:default:1.2.3.4"
	sender.AssertMetric(t, "Gauge", "snmp.fake.global.metric", float64(12345), "", []string{resourceTag})
	sender.AssertMetric(t, "Gauge", "snmp.sysStatMemoryTotal", float64(60), "", []string{resourceTag})
	sender.AssertNotCalled(t, "Gauge", "snmp.anotherMetric", mock.Anything, mock.Anything, mock.Anything)

	// Switch device sysobjid
	sender.ResetCalls()
	sess.SetObj("1.3.6.1.2.1.1.2.0", "1.3.6.1.4.1.32473.1.1")
	err = deviceCk.Run(time.Now())
	assert.Nil(t, err)

	sender.AssertMetric(t, "Gauge", "snmp.fake.global.metric", float64(12345), "", []string{resourceTag})
	sender.AssertMetric(t, "Gauge", "snmp.anotherMetric", float64(100), "", []string{resourceTag})
	sender.AssertNotCalled(t, "Gauge", "snmp.sysStatMemoryTotal", mock.Anything, mock.Anything, mock.Anything)

}

func TestDeviceCheck_Hostname(t *testing.T) {
	profile.SetConfdPathAndCleanProfiles()
	// language=yaml
	rawInstanceConfig := []byte(`
ip_address: 1.2.3.4
community_string: public
`)
	// language=yaml
	rawInitConfig := []byte(`
`)

	config, err := checkconfig.NewCheckConfig(rawInstanceConfig, rawInitConfig, nil)
	assert.Nil(t, err)

	connMgr := NewConnectionManager(config, session.NewMockSession)
	deviceCk, err := NewDeviceCheck(config, connMgr, agentconfig.NewMock(t))
	assert.Nil(t, err)

	sender := mocksender.NewMockSender(t, "123") // required to initiate aggregator
	sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()

	// without hostname
	deviceCk.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))
	deviceCk.sender.Gauge("snmp.devices_monitored", float64(1), []string{"snmp_device:1.2.3.4", "device_ip:1.2.3.4", "device_id:default:1.2.3.4"})
	sender.AssertMetric(t, "Gauge", "snmp.devices_monitored", float64(1), "", []string{"snmp_device:1.2.3.4"})

	// with hostname
	deviceCk.SetSender(report.NewMetricSender(sender, "device:123", nil, report.MakeInterfaceBandwidthState()))
	deviceCk.sender.Gauge("snmp.devices_monitored", float64(1), []string{"snmp_device:1.2.3.4", "device_ip:1.2.3.4", "device_id:default:1.2.3.4"})
	sender.AssertMetric(t, "Gauge", "snmp.devices_monitored", float64(1), "device:123", []string{"snmp_device:1.2.3.4", "device_ip:1.2.3.4", "device_id:default:1.2.3.4"})
}

func TestDeviceCheck_GetHostname(t *testing.T) {
	profile.SetConfdPathAndCleanProfiles()
	// language=yaml
	rawInstanceConfig := []byte(`
ip_address: 1.2.3.4
community_string: public
`)
	// language=yaml
	rawInitConfig := []byte(`
`)

	config, err := checkconfig.NewCheckConfig(rawInstanceConfig, rawInitConfig, nil)
	assert.Nil(t, err)

	connMgr := NewConnectionManager(config, session.NewMockSession)
	deviceCk, err := NewDeviceCheck(config, connMgr, agentconfig.NewMock(t))
	assert.Nil(t, err)

	hostname, err := deviceCk.GetDeviceHostname()
	assert.Nil(t, err)
	assert.Equal(t, "", hostname)

	deviceCk.config.UseDeviceIDAsHostname = true
	hostname, err = deviceCk.GetDeviceHostname()
	assert.Nil(t, err)
	assert.Equal(t, "device:default:1.2.3.4", hostname)

	deviceCk.config.UseDeviceIDAsHostname = false
	hostname, err = deviceCk.GetDeviceHostname()
	assert.Nil(t, err)
	assert.Equal(t, "", hostname)

	deviceCk.config.UseDeviceIDAsHostname = true
	deviceCk.config.Namespace = "a>b"
	deviceCk.config.UpdateDeviceIDAndTags()
	hostname, err = deviceCk.GetDeviceHostname()
	assert.Nil(t, err)
	assert.Equal(t, "device:a-b:1.2.3.4", hostname)

	deviceCk.config.Namespace = "a<b"
	deviceCk.config.UpdateDeviceIDAndTags()
	hostname, err = deviceCk.GetDeviceHostname()
	assert.Nil(t, err)
	assert.Equal(t, "device:a-b:1.2.3.4", hostname)

	deviceCk.config.Namespace = "a\n\r\tb"
	deviceCk.config.UpdateDeviceIDAndTags()
	hostname, err = deviceCk.GetDeviceHostname()
	assert.Nil(t, err)
	assert.Equal(t, "device:ab:1.2.3.4", hostname)

	deviceCk.config.Namespace = strings.Repeat("a", 256)
	deviceCk.config.UpdateDeviceIDAndTags()
	hostname, err = deviceCk.GetDeviceHostname()
	assert.NotNil(t, err)
	assert.Equal(t, "", hostname)
}

func TestDynamicTagsAreSaved(t *testing.T) {
	profile.SetConfdPathAndCleanProfiles()
	sess := session.CreateMockSession()
	sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
		return sess, nil
	}

	// language=yaml
	rawInstanceConfig := []byte(`
ip_address: 1.2.3.4
community_string: public
collect_topology: false
`)
	// language=yaml
	rawInitConfig := []byte(`
profiles:
 f5-big-ip:
   definition_file: f5-big-ip.yaml
`)

	config, err := checkconfig.NewCheckConfig(rawInstanceConfig, rawInitConfig, nil)
	assert.Nil(t, err)

	connMgr := NewConnectionManager(config, sessionFactory)
	deviceCk, err := NewDeviceCheck(config, connMgr, agentconfig.NewMock(t))
	assert.Nil(t, err)

	snmpTags := []string{"snmp_device:1.2.3.4", "device_ip:1.2.3.4", "device_id:default:1.2.3.4", "snmp_profile:f5-big-ip", "device_vendor:f5", "snmp_host:foo_sys_name",
		"static_tag:from_profile_root", "static_tag:from_base_profile", "some_tag:some_tag_value", "prefix:f", "suffix:oo_sys_name"}

	sender := mocksender.NewMockSender(t, "123") // required to initiate aggregator
	sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("MonotonicCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("ServiceCheck", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return().Run(func(args mock.Arguments) {
		arg := args.Get(0).([]uint8)
		var data metadata.NetworkDevicesMetadata
		json.Unmarshal(arg, &data)

		tags := data.Devices[0].Tags
		assert.Subset(t, tags, snmpTags)
	})
	sender.On("Commit").Return()

	deviceCk.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))

	sysObjectIDPacket := gosnmp.SnmpPacket{
		Variables: []gosnmp.SnmpPDU{
			{
				Name:  "1.3.6.1.2.1.1.2.0",
				Type:  gosnmp.ObjectIdentifier,
				Value: "1.3.6.1.4.1.3375.2.1.3.4.1",
			},
		},
	}

	packets := []gosnmp.SnmpPacket{
		{
			Variables: []gosnmp.SnmpPDU{
				{
					Name:  "1.2.3.4.5",
					Type:  gosnmp.NoSuchObject,
					Value: nil,
				},
				{
					Name:  "1.3.6.1.2.1.1.1.0",
					Type:  gosnmp.OctetString,
					Value: []byte("my_desc"),
				},
				{
					Name:  "1.3.6.1.2.1.1.2.0",
					Type:  gosnmp.ObjectIdentifier,
					Value: "1.3.6.1.4.1.3375.2.1.3.4.1",
				},
				{
					Name:  "1.3.6.1.2.1.1.3.0",
					Type:  gosnmp.TimeTicks,
					Value: 20,
				},
				{
					Name:  "1.3.6.1.2.1.1.5.0",
					Type:  gosnmp.OctetString,
					Value: []byte("foo_sys_name"),
				},
			},
		},
		{
			Variables: []gosnmp.SnmpPDU{
				{
					Name:  "1.2.3.4.5",
					Type:  gosnmp.NoSuchObject,
					Value: nil,
				},
			},
		},
		{
			Variables: []gosnmp.SnmpPDU{
				{
					Name:  "1.3.6.1.4.1.3375.2.1.1.2.1.44.0",
					Type:  gosnmp.Integer,
					Value: 30,
				},
				{
					Name:  "1.3.6.1.4.1.3375.2.1.1.2.1.44.999.0",
					Type:  gosnmp.NoSuchObject,
					Value: nil,
				},
			},
		},
	}

	bulkPackets := []gosnmp.SnmpPacket{
		{
			Variables: []gosnmp.SnmpPDU{
				{
					Name:  "1.3.6.1.2.1.2.2.1.13.1",
					Type:  gosnmp.Integer,
					Value: 131,
				},
				{
					Name:  "1.3.6.1.2.1.2.2.1.14.1",
					Type:  gosnmp.Integer,
					Value: 141,
				},
				{
					Name:  "1.3.6.1.2.1.2.2.1.6.1",
					Type:  gosnmp.OctetString,
					Value: []byte{00, 00, 00, 00, 00, 01},
				},
				{
					Name:  "1.3.6.1.2.1.2.2.1.7.1",
					Type:  gosnmp.Integer,
					Value: 1,
				},
				{
					Name:  "1.3.6.1.2.1.2.2.1.8.1",
					Type:  gosnmp.Integer,
					Value: 1,
				},
				{
					Name:  "1.3.6.1.2.1.2.2.1.13.2",
					Type:  gosnmp.Integer,
					Value: 132,
				},
				{
					Name:  "1.3.6.1.2.1.2.2.1.14.2",
					Type:  gosnmp.Integer,
					Value: 142,
				},
				{
					Name:  "1.3.6.1.2.1.2.2.1.6.2",
					Type:  gosnmp.OctetString,
					Value: []byte{00, 00, 00, 00, 00, 01},
				},
				{
					Name:  "1.3.6.1.2.1.2.2.1.7.2",
					Type:  gosnmp.Integer,
					Value: 1,
				},
				{
					Name:  "1.3.6.1.2.1.2.2.1.8.2",
					Type:  gosnmp.Integer,
					Value: 1,
				},
				{
					Name:  "9", // exit table
					Type:  gosnmp.Integer,
					Value: 999,
				},
				{
					Name:  "9", // exit table
					Type:  gosnmp.Integer,
					Value: 999,
				},
				{
					Name:  "9", // exit table
					Type:  gosnmp.Integer,
					Value: 999,
				},
				{
					Name:  "9", // exit table
					Type:  gosnmp.Integer,
					Value: 999,
				},
				{
					Name:  "9", // exit table
					Type:  gosnmp.Integer,
					Value: 999,
				}},
		},
		{
			Variables: []gosnmp.SnmpPDU{

				{
					Name:  "1.3.6.1.2.1.31.1.1.1.1.1",
					Type:  gosnmp.OctetString,
					Value: []byte("nameRow1"),
				},
				{
					Name:  "1.3.6.1.2.1.31.1.1.1.18.1",
					Type:  gosnmp.OctetString,
					Value: []byte("descRow1"),
				},
				{
					Name:  "1.3.6.1.2.1.4.20.1.2.10.0.0.1",
					Type:  gosnmp.Integer,
					Value: 1,
				},
				{
					Name:  "1.3.6.1.2.1.4.20.1.3.10.0.0.1",
					Type:  gosnmp.IPAddress,
					Value: "255.255.255.0",
				},

				{
					Name:  "1.3.6.1.2.1.31.1.1.1.1.2",
					Type:  gosnmp.OctetString,
					Value: []byte("nameRow2"),
				},
				{
					Name:  "1.3.6.1.2.1.31.1.1.1.18.2",
					Type:  gosnmp.OctetString,
					Value: []byte("descRow2"),
				},
				{
					Name:  "1.3.6.1.2.1.4.20.1.2.10.0.0.2",
					Type:  gosnmp.Integer,
					Value: 1,
				},
				{
					Name:  "1.3.6.1.2.1.4.20.1.3.10.0.0.2",
					Type:  gosnmp.IPAddress,
					Value: "255.255.255.0",
				},

				{
					Name:  "9", // exit table
					Type:  gosnmp.Integer,
					Value: 999,
				},
				{
					Name:  "9", // exit table
					Type:  gosnmp.Integer,
					Value: 999,
				},
				{
					Name:  "9", // exit table
					Type:  gosnmp.Integer,
					Value: 999,
				},
				{
					Name:  "9", // exit table
					Type:  gosnmp.Integer,
					Value: 999,
				},
				{
					Name:  "9", // exit table
					Type:  gosnmp.Integer,
					Value: 999,
				},
			},
		},
	}

	sess.On("GetNext", []string{"1.0"}).Return(&gosnmplib.MockValidReachableGetNextPacket, nil)
	sess.On("Get", []string{"1.3.6.1.2.1.1.2.0"}).Return(&sysObjectIDPacket, nil)
	sess.On("Get", []string{
		"1.2.3.4.5",
		"1.3.6.1.2.1.1.1.0",
		"1.3.6.1.2.1.1.2.0",
		"1.3.6.1.2.1.1.3.0",
		"1.3.6.1.2.1.1.5.0",
	}).Return(&packets[0], nil)
	sess.On("Get", []string{
		"1.2.3.4.5.0",
	}).Return(&packets[1], nil)
	sess.On("Get", []string{
		"1.3.6.1.4.1.3375.2.1.1.2.1.44.0",
		"1.3.6.1.4.1.3375.2.1.1.2.1.44.999",
		"1.3.6.1.4.1.3375.2.1.3.3.3.0",
		"1.3.6.1.6.3.10.2.1.3.0",
	}).Return(&packets[2], nil)
	sess.On("GetBulk", []string{"1.3.6.1.2.1.2.2.1.13", "1.3.6.1.2.1.2.2.1.14", "1.3.6.1.2.1.2.2.1.6", "1.3.6.1.2.1.2.2.1.7", "1.3.6.1.2.1.2.2.1.8"}, checkconfig.DefaultBulkMaxRepetitions).Return(&bulkPackets[0], nil)
	sess.On("GetBulk", []string{"1.3.6.1.2.1.31.1.1.1.1", "1.3.6.1.2.1.31.1.1.1.18", "1.3.6.1.2.1.4.20.1.2", "1.3.6.1.2.1.4.20.1.3"}, checkconfig.DefaultBulkMaxRepetitions).Return(&bulkPackets[1], nil)

	err = deviceCk.Run(time.Now())
	assert.Nil(t, err)

	resourceTag := "dd.internal.resource:ndm_device:default:1.2.3.4"
	sender.AssertServiceCheck(t, "snmp.can_check", servicecheck.ServiceCheckOK, "", snmpTags, "")
	sender.AssertMetric(t, "Gauge", deviceReachableMetric, 1., "", []string{resourceTag})
	sender.AssertMetric(t, "Gauge", deviceUnreachableMetric, 0., "", []string{resourceTag})

	sender.ResetCalls()
	sess.ConnectErr = errors.New("some error")
	err = deviceCk.Run(time.Now())

	assert.Error(t, err, "some error")
	sender.Mock.AssertCalled(t, "ServiceCheck", "snmp.can_check", servicecheck.ServiceCheckCritical, "", mocksender.MatchTagsContains(snmpTags), "snmp connection error: some error")
	sender.AssertMetric(t, "Gauge", deviceUnreachableMetric, 1., "", []string{resourceTag})
	sender.AssertMetric(t, "Gauge", deviceReachableMetric, 0., "", []string{resourceTag})

	// Verify that basic telemetry metrics are still sent even when session is nil
	telemetryTagsForError := []string{resourceTag, "loader:core", "agent_version:" + version.AgentVersion}
	sender.AssertMetric(t, "Gauge", "snmp.devices_monitored", float64(1), "", telemetryTagsForError)
	sender.AssertMetricTaggedWith(t, "MonotonicCount", "datadog.snmp.check_interval", telemetryTagsForError)
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.check_duration", telemetryTagsForError)
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.submitted_metrics", telemetryTagsForError)

	// Verify that session-dependent SNMP request counter metrics are NOT sent when session is nil
	sender.AssertNotCalled(t, "Gauge", "datadog.snmp.requests", mock.Anything, mock.Anything, mock.Anything)
}

// TestDeviceTagsSource verifies every path for device tag handling on metrics:
//   - `resource` (default): metrics are tagged with only the ndm_device resource tag; the
//     backend enriches them with device tags using the metadata payload.
//   - `agent`: the Agent stamps the device tags on metrics and the resource tag is omitted,
//     so the backend does not enrich them at all.
//   - `both`: the Agent stamps the device tags and the resource tag is still sent.
//   - When collect_device_metadata is false, no metadata payload is produced, so the backend
//     cannot enrich. The source is forced to `both` whatever it is configured to.
//
// Service checks keep full device tags in every mode.
func TestDeviceTagsSource(t *testing.T) {
	const resourceTag = "dd.internal.resource:ndm_device:default:1.2.3.4"
	deviceTag := "snmp_device:1.2.3.4"

	// language=yaml
	rawInitConfig := []byte(`
profiles:
 f5-big-ip:
   definition_file: f5-big-ip.yaml
`)

	runCheck := func(t *testing.T, collectDeviceMetadata bool, deviceTagsSource string) *mocksender.MockSender {
		profile.SetConfdPathAndCleanProfiles()
		sess := session.CreateFakeSession()
		sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
			return sess, nil
		}

		sess.
			SetStr("1.3.6.1.2.1.1.1.0", "my_desc").
			SetObj("1.3.6.1.2.1.1.2.0", "1.3.6.1.4.1.3375.2.1.3.4.1").
			SetTime("1.3.6.1.2.1.1.3.0", 20).
			SetStr("1.3.6.1.2.1.1.5.0", "foo_sys_name").
			SetInt("1.3.6.1.4.1.3375.2.1.1.2.1.44.0", 30)

		// language=yaml
		rawInstanceConfig := []byte(fmt.Sprintf(`
ip_address: 1.2.3.4
community_string: public
collect_topology: false
collect_device_metadata: %t
device_tags_source: %s
metrics:
- symbol:
    OID: 1.3.6.1.4.1.3375.2.1.1.2.1.44.0
    name: myMetric
`, collectDeviceMetadata, deviceTagsSource))

		config, err := checkconfig.NewCheckConfig(rawInstanceConfig, rawInitConfig, nil)
		assert.Nil(t, err)

		connMgr := NewConnectionManager(config, sessionFactory)
		deviceCk, err := NewDeviceCheck(config, connMgr, agentconfig.NewMock(t))
		assert.Nil(t, err)

		sender := mocksender.NewMockSender(t, "123")
		sender.SetupAcceptAll()
		deviceCk.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))

		err = deviceCk.Run(time.Now())
		assert.Nil(t, err)
		return sender
	}

	t.Run("resource: metrics carry only the resource tag", func(t *testing.T) {
		sender := runCheck(t, true, "resource")

		sender.AssertMetricTaggedWith(t, "Gauge", deviceReachableMetric, []string{resourceTag})
		sender.AssertMetricNotTaggedWith(t, "Gauge", deviceReachableMetric, []string{deviceTag})
		sender.AssertMetricNotTaggedWith(t, "Gauge", deviceReachableMetric, []string{"device_namespace:default"})

		// Service checks still carry device tags (they are not resource-enriched).
		sender.AssertServiceCheck(t, "snmp.can_check", servicecheck.ServiceCheckOK, "", []string{deviceTag}, "")
	})

	t.Run("agent: metrics carry the device tags and no resource tag", func(t *testing.T) {
		sender := runCheck(t, true, "agent")

		// No resource tag means the backend does not enrich, so no combined tag groups.
		sender.AssertMetricNotTaggedWith(t, "Gauge", deviceReachableMetric, []string{resourceTag})
		sender.AssertMetricTaggedWith(t, "Gauge", deviceReachableMetric, []string{deviceTag})
		sender.AssertMetricTaggedWith(t, "Gauge", deviceReachableMetric, []string{"device_namespace:default"})

		sender.AssertServiceCheck(t, "snmp.can_check", servicecheck.ServiceCheckOK, "", []string{deviceTag}, "")
	})

	t.Run("both: metrics carry the device tags and the resource tag", func(t *testing.T) {
		sender := runCheck(t, true, "both")

		sender.AssertMetricTaggedWith(t, "Gauge", deviceReachableMetric, []string{resourceTag})
		sender.AssertMetricTaggedWith(t, "Gauge", deviceReachableMetric, []string{deviceTag})
		sender.AssertMetricTaggedWith(t, "Gauge", deviceReachableMetric, []string{"device_namespace:default"})

		sender.AssertServiceCheck(t, "snmp.can_check", servicecheck.ServiceCheckOK, "", []string{deviceTag}, "")
	})

	t.Run("without device metadata: legacy device tags stay on metrics", func(t *testing.T) {
		sender := runCheck(t, false, "resource")

		// Backend cannot enrich without the metadata payload, so keep the legacy tags.
		sender.AssertMetricTaggedWith(t, "Gauge", deviceReachableMetric, []string{resourceTag})
		sender.AssertMetricTaggedWith(t, "Gauge", deviceReachableMetric, []string{deviceTag})

		sender.AssertServiceCheck(t, "snmp.can_check", servicecheck.ServiceCheckOK, "", []string{deviceTag}, "")
	})
}

func TestRun_sessionCloseError(t *testing.T) {
	profile.SetConfdPathAndCleanProfiles()
	sess := session.CreateMockSession()
	sess.CloseErr = errors.New("close error")
	sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
		return sess, nil
	}

	// language=yaml
	rawInstanceConfig := []byte(`
collect_device_metadata: false
ip_address: 1.2.3.4
community_string: public
metrics:
- symbol:
    OID: 1.2.3
    name: myMetric
`)
	// language=yaml
	rawInitConfig := []byte(`
profiles:
 f5-big-ip:
   definition_file: f5-big-ip.yaml
`)

	config, err := checkconfig.NewCheckConfig(rawInstanceConfig, rawInitConfig, nil)
	assert.Nil(t, err)

	connMgr := NewConnectionManager(config, sessionFactory)
	deviceCk, err := NewDeviceCheck(config, connMgr, agentconfig.NewMock(t))
	assert.Nil(t, err)

	sender := mocksender.NewMockSender(t, "123") // required to initiate aggregator
	sender.SetupAcceptAll()

	deviceCk.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))

	packet := gosnmp.SnmpPacket{
		Variables: []gosnmp.SnmpPDU{},
	}
	sess.On("GetNext", []string{"1.0"}).Return(&gosnmplib.MockValidReachableGetNextPacket, nil)
	sess.On("Get", []string{"1.2.3", "1.3.6.1.2.1.1.3.0", "1.3.6.1.6.3.10.2.1.3.0"}).Return(&packet, nil)

	err = deviceCk.Run(time.Now())
	assert.Nil(t, err)

	assert.Equal(t, uint64(1), deviceCk.sessionCloseErrorCount.Load())
}

func TestRun_bandwidthStateSurvivesFailedCheck(t *testing.T) {
	profile.SetConfdPathAndCleanProfiles()

	// language=yaml
	rawInstanceConfig := []byte(`
collect_device_metadata: false
ip_address: 1.2.3.4
community_string: public
min_collection_interval: 15
metrics:
- symbol:
    OID: 1.2.3
    name: myMetric
`)
	// language=yaml
	rawInitConfig := []byte(`
profiles:
 f5-big-ip:
   definition_file: f5-big-ip.yaml
`)

	config, err := checkconfig.NewCheckConfig(rawInstanceConfig, rawInitConfig, nil)
	assert.Nil(t, err)

	// Use a session factory that fails to connect
	sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
		return nil, errors.New("connection refused")
	}
	connMgr := NewConnectionManager(config, sessionFactory)
	deviceCk, err := NewDeviceCheck(config, connMgr, agentconfig.NewMock(t))
	assert.Nil(t, err)

	sender := mocksender.NewMockSender(t, "123")
	sender.SetupAcceptAll()

	// Use entries from 1 interval ago (within TTL of bandwidthStateTTLChecks intervals).
	recentTs := time.Now().Add(-config.MinCollectionInterval).UnixNano()
	bandwidthState := report.MockInterfaceRateMap("9", 80_000_000, 80_000_000, 30.0, 5.0, recentTs)
	deviceCk.SetSender(report.NewMetricSender(sender, "", nil, bandwidthState))
	deviceCk.SetInterfaceBandwidthState(bandwidthState)

	// Run a check that fails due to connection error
	err = deviceCk.Run(time.Now())
	assert.NotNil(t, err)

	// Bandwidth state should be preserved despite the failed check
	assert.Equal(t, 2, len(deviceCk.GetInterfaceBandwidthState()))
}

func TestRun_bandwidthStateCleanedUpAfterTTL(t *testing.T) {
	profile.SetConfdPathAndCleanProfiles()

	// language=yaml
	rawInstanceConfig := []byte(`
collect_device_metadata: false
ip_address: 1.2.3.4
community_string: public
min_collection_interval: 15
metrics:
- symbol:
    OID: 1.2.3
    name: myMetric
`)
	// language=yaml
	rawInitConfig := []byte(`
profiles:
 f5-big-ip:
   definition_file: f5-big-ip.yaml
`)

	config, err := checkconfig.NewCheckConfig(rawInstanceConfig, rawInitConfig, nil)
	assert.Nil(t, err)

	// Use a session factory that fails to connect
	sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
		return nil, errors.New("connection refused")
	}
	connMgr := NewConnectionManager(config, sessionFactory)
	deviceCk, err := NewDeviceCheck(config, connMgr, agentconfig.NewMock(t))
	assert.Nil(t, err)

	sender := mocksender.NewMockSender(t, "123")
	sender.SetupAcceptAll()

	// Use entries from well beyond the TTL (2x the TTL to be safe).
	beyondTTL := 2 * bandwidthStateTTLChecks * config.MinCollectionInterval
	oldTs := time.Now().Add(-beyondTTL).UnixNano()
	bandwidthState := report.MockInterfaceRateMap("9", 80_000_000, 80_000_000, 30.0, 5.0, oldTs)
	deviceCk.SetSender(report.NewMetricSender(sender, "", nil, bandwidthState))
	deviceCk.SetInterfaceBandwidthState(bandwidthState)

	// Run a check that fails due to connection error
	err = deviceCk.Run(time.Now())
	assert.NotNil(t, err)

	// Bandwidth state should be cleaned up since entries are older than TTL
	assert.Equal(t, 0, len(deviceCk.GetInterfaceBandwidthState()))
}

// skipIfPingUnsupported skips ping-enabled devicecheck tests on AIX, where
// pinger.New (pinger_aix.go) is unsupported — AIX has no unprivileged ICMP
// datagram sockets — so NewDeviceCheck fails to build the check when ping is
// enabled, before the test can inject the mock pinger.
func skipIfPingUnsupported(t *testing.T) {
	if runtime.GOOS == "aix" {
		t.Skip("pinger is not supported on AIX")
	}
}

func TestDeviceCheck_WithPing(t *testing.T) {
	skipIfPingUnsupported(t)
	profile.SetConfdPathAndCleanProfiles()
	sess := session.CreateFakeSession()
	sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
		return sess, nil
	}

	// language=yaml
	rawInstanceConfig := []byte(`
ip_address: 1.2.3.4
community_string: public
collect_topology: false
ping:
  enabled: true
`)
	// language=yaml
	rawInitConfig := []byte(`
profiles:
 f5-big-ip:
   definition_file: f5-big-ip.yaml
 another-profile:
   definition_file: another_profile.yaml
`)

	config, err := checkconfig.NewCheckConfig(rawInstanceConfig, rawInitConfig, nil)
	assert.Nil(t, err)

	connMgr := NewConnectionManager(config, sessionFactory)
	deviceCk, err := NewDeviceCheck(config, connMgr, agentconfig.NewMock(t))
	assert.Nil(t, err)

	// override pinger with mock pinger
	mp := pinger.NewMockPinger(&pinger.Result{
		CanConnect: true,
		PacketLoss: 0.57,
		AvgRtt:     4 * time.Millisecond,
	}, nil)
	deviceCk.devicePinger = mp

	sender := mocksender.NewMockSender(t, "123") // required to initiate aggregator
	sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("MonotonicCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("ServiceCheck", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return()
	sender.On("Commit").Return()

	deviceCk.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))

	(sess.
		SetStr("1.3.6.1.2.1.1.1.0", "my_desc").
		SetObj("1.3.6.1.2.1.1.2.0", "1.3.6.1.4.1.3375.2.1.3.4.1").
		SetTime("1.3.6.1.2.1.1.3.0", 20).
		SetStr("1.3.6.1.2.1.1.5.0", "foo_sys_name").
		SetInt("1.3.6.1.2.1.2.2.1.13.1", 131).
		SetInt("1.3.6.1.2.1.2.2.1.14.1", 141).
		SetByte("1.3.6.1.2.1.2.2.1.6.1", []byte{00, 00, 00, 00, 00, 01}).
		SetInt("1.3.6.1.2.1.2.2.1.7.1", 1).
		SetInt("1.3.6.1.2.1.2.2.1.8.1", 1).
		SetInt("1.3.6.1.2.1.2.2.1.13.2", 132).
		SetInt("1.3.6.1.2.1.2.2.1.14.2", 142).
		SetByte("1.3.6.1.2.1.2.2.1.6.2", []byte{00, 00, 00, 00, 00, 01}).
		SetInt("1.3.6.1.2.1.2.2.1.7.2", 1).
		SetInt("1.3.6.1.2.1.2.2.1.8.2", 1).
		SetStr("1.3.6.1.2.1.31.1.1.1.1.1", "nameRow1").
		SetStr("1.3.6.1.2.1.31.1.1.1.18.1", "descRow1").
		SetInt("1.3.6.1.2.1.4.20.1.2.10.0.0.1", 1).
		SetIP("1.3.6.1.2.1.4.20.1.3.10.0.0.1", "255.255.255.0").
		SetStr("1.3.6.1.2.1.31.1.1.1.1.2", "nameRow2").
		SetStr("1.3.6.1.2.1.31.1.1.1.18.2", "descRow2").
		SetInt("1.3.6.1.2.1.4.20.1.2.10.0.0.2", 1).
		SetIP("1.3.6.1.2.1.4.20.1.3.10.0.0.2", "255.255.255.0").
		// f5-specific sysStatMemoryTotal
		SetInt("1.3.6.1.4.1.3375.2.1.1.2.1.44.0", 30).
		// Fake metric specific to another_profile
		SetInt("1.3.6.1.2.1.1.999.0", 100))

	err = deviceCk.Run(time.Now())
	assert.Nil(t, err)

	resourceTag := "dd.internal.resource:ndm_device:default:1.2.3.4"
	telemetryTags := []string{resourceTag, "loader:core", "agent_version:" + version.AgentVersion}
	row1Tags := []string{resourceTag, "interface:nameRow1", "interface_alias:descRow1", "table_static_tag:val"}
	row2Tags := []string{resourceTag, "interface:nameRow2", "interface_alias:descRow2", "table_static_tag:val"}

	sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(20), "", []string{resourceTag})
	sender.AssertMetric(t, "MonotonicCount", "snmp.ifInErrors", float64(70.5), "", row1Tags)
	sender.AssertMetric(t, "MonotonicCount", "snmp.ifInErrors", float64(71), "", row2Tags)
	sender.AssertMetric(t, "MonotonicCount", "snmp.ifInDiscards", float64(131), "", row1Tags)
	sender.AssertMetric(t, "MonotonicCount", "snmp.ifInDiscards", float64(132), "", row2Tags)

	sender.AssertMetric(t, "Gauge", "snmp.devices_monitored", float64(1), "", telemetryTags)
	sender.AssertMetricTaggedWith(t, "MonotonicCount", "datadog.snmp.check_interval", telemetryTags)
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.check_duration", telemetryTags)
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.submitted_metrics", telemetryTags)

	// Assert SNMP request counter metrics
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:get"))
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:getbulk"))
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:getnext"))

	// Should see f5-specific 'sysStatMemoryTotal' but not fake metrics
	sender.AssertMetric(t, "Gauge", "snmp.sysStatMemoryTotal", float64(60), "", []string{resourceTag})
	sender.AssertNotCalled(t, "Gauge", "snmp.anotherMetric", mock.Anything, mock.Anything, mock.Anything)
	sender.AssertMetricNotTaggedWith(t, "Gauge", "snmp.sysStatMemoryTotal", []string{"unknown_symbol:100"})

	// f5 has 4 metrics (uptime is probed separately), 2 tags
	assert.Len(t, deviceCk.profileCache.profile.Metrics, 4)
	assert.Len(t, deviceCk.profileCache.profile.MetricTags, 2)

	sender.ResetCalls()

	// Switch device sysobjid
	sess.SetObj("1.3.6.1.2.1.1.2.0", "1.3.6.1.4.1.32473.1.1")
	err = deviceCk.Run(time.Now())
	assert.Nil(t, err)

	sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(20), "", []string{resourceTag})

	sender.AssertMetric(t, "Gauge", "snmp.devices_monitored", float64(1), "", telemetryTags)
	sender.AssertMetricTaggedWith(t, "MonotonicCount", "datadog.snmp.check_interval", telemetryTags)
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.check_duration", telemetryTags)
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.submitted_metrics", telemetryTags)

	// Assert SNMP request counter metrics
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:get"))
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:getbulk"))
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:getnext"))
	// Should see fake metrics but not f5-specific 'sysStatMemoryTotal'
	sender.AssertMetric(t, "Gauge", "snmp.anotherMetric", float64(100), "", []string{resourceTag})
	sender.AssertNotCalled(t, "Gauge", "snmp.sysStatMemoryTotal", mock.Anything, mock.Anything, mock.Anything)
	sender.AssertMetricNotTaggedWith(t, "Gauge", "snmp.anotherMetric", []string{"some_tag:some_tag_value"})

	// Check that we replaced the metrics, instead of just adding to them
	assert.Len(t, deviceCk.profileCache.profile.Metrics, 1)
	assert.Len(t, deviceCk.profileCache.profile.MetricTags, 2)

	// Assert Ping Metrics
	sender.AssertMetric(t, "Gauge", pingReachableMetric, float64(1), "", []string{resourceTag})
	sender.AssertMetric(t, "Gauge", pingUnreachableMetric, float64(0), "", []string{resourceTag})
	sender.AssertMetric(t, "Gauge", pingAvgRttMetric, 4, "", []string{resourceTag})
	sender.AssertMetric(t, "Gauge", pingPacketLoss, 0.57, "", []string{resourceTag})
}

func TestDeviceCheck_WithFailingPing(t *testing.T) {
	skipIfPingUnsupported(t)
	profile.SetConfdPathAndCleanProfiles()
	sess := session.CreateFakeSession()
	sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
		return sess, nil
	}

	// language=yaml
	rawInstanceConfig := []byte(`
ip_address: 1.2.3.4
community_string: public
collect_topology: false
ping:
  enabled: true
`)
	// language=yaml
	rawInitConfig := []byte(`
profiles:
 f5-big-ip:
   definition_file: f5-big-ip.yaml
 another-profile:
   definition_file: another_profile.yaml
`)

	config, err := checkconfig.NewCheckConfig(rawInstanceConfig, rawInitConfig, nil)
	assert.Nil(t, err)

	connMgr := NewConnectionManager(config, sessionFactory)
	deviceCk, err := NewDeviceCheck(config, connMgr, agentconfig.NewMock(t))
	assert.Nil(t, err)

	// override pinger with mock pinger
	mp := pinger.NewMockPinger(nil, errors.New("test error"))
	deviceCk.devicePinger = mp

	sender := mocksender.NewMockSender(t, "123") // required to initiate aggregator
	sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("MonotonicCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("ServiceCheck", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return()
	sender.On("Commit").Return()

	deviceCk.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))

	(sess.
		SetStr("1.3.6.1.2.1.1.1.0", "my_desc").
		SetObj("1.3.6.1.2.1.1.2.0", "1.3.6.1.4.1.3375.2.1.3.4.1").
		SetTime("1.3.6.1.2.1.1.3.0", 20).
		SetStr("1.3.6.1.2.1.1.5.0", "foo_sys_name").
		SetInt("1.3.6.1.2.1.2.2.1.13.1", 131).
		SetInt("1.3.6.1.2.1.2.2.1.14.1", 141).
		SetByte("1.3.6.1.2.1.2.2.1.6.1", []byte{00, 00, 00, 00, 00, 01}).
		SetInt("1.3.6.1.2.1.2.2.1.7.1", 1).
		SetInt("1.3.6.1.2.1.2.2.1.8.1", 1).
		SetInt("1.3.6.1.2.1.2.2.1.13.2", 132).
		SetInt("1.3.6.1.2.1.2.2.1.14.2", 142).
		SetByte("1.3.6.1.2.1.2.2.1.6.2", []byte{00, 00, 00, 00, 00, 01}).
		SetInt("1.3.6.1.2.1.2.2.1.7.2", 1).
		SetInt("1.3.6.1.2.1.2.2.1.8.2", 1).
		SetStr("1.3.6.1.2.1.31.1.1.1.1.1", "nameRow1").
		SetStr("1.3.6.1.2.1.31.1.1.1.18.1", "descRow1").
		SetInt("1.3.6.1.2.1.4.20.1.2.10.0.0.1", 1).
		SetIP("1.3.6.1.2.1.4.20.1.3.10.0.0.1", "255.255.255.0").
		SetStr("1.3.6.1.2.1.31.1.1.1.1.2", "nameRow2").
		SetStr("1.3.6.1.2.1.31.1.1.1.18.2", "descRow2").
		SetInt("1.3.6.1.2.1.4.20.1.2.10.0.0.2", 1).
		SetIP("1.3.6.1.2.1.4.20.1.3.10.0.0.2", "255.255.255.0").
		// f5-specific sysStatMemoryTotal
		SetInt("1.3.6.1.4.1.3375.2.1.1.2.1.44.0", 30).
		// Fake metric specific to another_profile
		SetInt("1.3.6.1.2.1.1.999.0", 100))

	err = deviceCk.Run(time.Now())
	assert.Nil(t, err)

	resourceTag := "dd.internal.resource:ndm_device:default:1.2.3.4"
	telemetryTags := []string{resourceTag, "loader:core", "agent_version:" + version.AgentVersion}
	row1Tags := []string{resourceTag, "interface:nameRow1", "interface_alias:descRow1", "table_static_tag:val"}
	row2Tags := []string{resourceTag, "interface:nameRow2", "interface_alias:descRow2", "table_static_tag:val"}

	sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(20), "", []string{resourceTag})
	sender.AssertMetric(t, "MonotonicCount", "snmp.ifInErrors", float64(70.5), "", row1Tags)
	sender.AssertMetric(t, "MonotonicCount", "snmp.ifInErrors", float64(71), "", row2Tags)
	sender.AssertMetric(t, "MonotonicCount", "snmp.ifInDiscards", float64(131), "", row1Tags)
	sender.AssertMetric(t, "MonotonicCount", "snmp.ifInDiscards", float64(132), "", row2Tags)

	sender.AssertMetric(t, "Gauge", "snmp.devices_monitored", float64(1), "", telemetryTags)
	sender.AssertMetricTaggedWith(t, "MonotonicCount", "datadog.snmp.check_interval", telemetryTags)
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.check_duration", telemetryTags)
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.submitted_metrics", telemetryTags)

	// Assert SNMP request counter metrics
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:get"))
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:getbulk"))
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:getnext"))

	// Should see f5-specific 'sysStatMemoryTotal' but not fake metrics
	sender.AssertMetric(t, "Gauge", "snmp.sysStatMemoryTotal", float64(60), "", []string{resourceTag})
	sender.AssertNotCalled(t, "Gauge", "snmp.anotherMetric", mock.Anything, mock.Anything, mock.Anything)
	sender.AssertMetricNotTaggedWith(t, "Gauge", "snmp.sysStatMemoryTotal", []string{"unknown_symbol:100"})

	// f5 has 4 metrics (uptime is probed separately), 2 tags
	assert.Len(t, deviceCk.profileCache.profile.Metrics, 4)
	assert.Len(t, deviceCk.profileCache.profile.MetricTags, 2)

	sender.ResetCalls()

	// Switch device sysobjid
	sess.SetObj("1.3.6.1.2.1.1.2.0", "1.3.6.1.4.1.32473.1.1")
	err = deviceCk.Run(time.Now())
	assert.Nil(t, err)

	sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(20), "", []string{resourceTag})

	sender.AssertMetric(t, "Gauge", "snmp.devices_monitored", float64(1), "", telemetryTags)
	sender.AssertMetricTaggedWith(t, "MonotonicCount", "datadog.snmp.check_interval", telemetryTags)
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.check_duration", telemetryTags)
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.submitted_metrics", telemetryTags)

	// Assert SNMP request counter metrics
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:get"))
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:getbulk"))
	sender.AssertMetricTaggedWith(t, "Gauge", "datadog.snmp.requests", append(utils.CopyStrings(telemetryTags), "request_type:getnext"))
	// Should see fake metrics but not f5-specific 'sysStatMemoryTotal'
	sender.AssertMetric(t, "Gauge", "snmp.anotherMetric", float64(100), "", []string{resourceTag})
	sender.AssertNotCalled(t, "Gauge", "snmp.sysStatMemoryTotal", mock.Anything, mock.Anything, mock.Anything)
	sender.AssertMetricNotTaggedWith(t, "Gauge", "snmp.anotherMetric", []string{"some_tag:some_tag_value"})

	// Check that we replaced the metrics, instead of just adding to them
	assert.Len(t, deviceCk.profileCache.profile.Metrics, 1)
	assert.Len(t, deviceCk.profileCache.profile.MetricTags, 2)

	// Assert Ping reachability metrics are sent
	sender.AssertMetric(t, "Gauge", pingReachableMetric, float64(0), "", []string{resourceTag})
	sender.AssertMetric(t, "Gauge", pingUnreachableMetric, float64(1), "", []string{resourceTag})

	// Assert Ping Loss and RTT metrics are not send
	sender.AssertNotCalled(t, "Gauge", pingAvgRttMetric, mock.Anything, mock.Anything, mock.Anything)
	sender.AssertNotCalled(t, "Gauge", pingPacketLoss, mock.Anything, mock.Anything, mock.Anything)
}

func TestDeviceCheck_buildExternalTags(t *testing.T) {
	// GIVEN
	profile.SetConfdPathAndCleanProfiles()
	sess := session.CreateFakeSession()
	sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
		return sess, nil
	}

	// language=yaml
	rawInstanceConfig := []byte(`
ip_address: 1.2.3.4
community_string: public
collect_topology: false
`)
	// language=yaml
	rawInitConfig := []byte(``)

	config, err := checkconfig.NewCheckConfig(rawInstanceConfig, rawInitConfig, nil)
	assert.Nil(t, err)

	cfg := agentconfig.NewMock(t)
	cfg.SetInTest("tags", []string{"tag1:value1"})

	connMgr := NewConnectionManager(config, sessionFactory)
	deviceCk, err := NewDeviceCheck(config, connMgr, cfg)
	assert.Nil(t, err)

	// WHEN
	externalTags := deviceCk.buildExternalTags()

	// THEN
	assert.Equal(t, []string{"tag1:value1"}, externalTags)
}

type columnTimeoutSession struct {
	*session.FakeSession
	timedOutColumn string
}

func (s *columnTimeoutSession) GetBulk(oids []string, count uint32) (*gosnmp.SnmpPacket, error) {
	if slices.Contains(oids, s.timedOutColumn) {
		return nil, errors.New("request timeout (after 3 retries)")
	}
	return s.FakeSession.GetBulk(oids, count)
}

func (s *columnTimeoutSession) GetNext(oids []string) (*gosnmp.SnmpPacket, error) {
	if slices.Contains(oids, s.timedOutColumn) {
		return nil, errors.New("request timeout (after 3 retries)")
	}
	return s.FakeSession.GetNext(oids)
}

func TestRun_columnTimeoutStillReportsScalarMetrics(t *testing.T) {
	profile.SetConfdPathAndCleanProfiles()
	sess := &columnTimeoutSession{
		FakeSession:    session.CreateFakeSession(),
		timedOutColumn: "1.3.6.1.2.1.33.1.3.3.1.3",
	}
	sess.
		SetInt("1.3.6.1.2.1.33.1.2.4.0", 100).
		SetInt("1.3.6.1.2.1.33.1.3.3.1.3.1", 230)
	sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
		return sess, nil
	}

	// language=yaml
	rawInstanceConfig := []byte(`
collect_device_metadata: false
ip_address: 1.2.3.4
community_string: public
metrics:
- symbol:
    OID: 1.3.6.1.2.1.33.1.2.4.0
    name: upsEstimatedChargeRemaining
- table:
    OID: 1.3.6.1.2.1.33.1.3.3
    name: upsInputTable
  symbols:
  - OID: 1.3.6.1.2.1.33.1.3.3.1.3
    name: upsInputVoltage
  metric_tags:
  - index: 1
    tag: ups_input_line
`)

	config, err := checkconfig.NewCheckConfig(rawInstanceConfig, []byte(``), nil)
	require.NoError(t, err)

	connMgr := NewConnectionManager(config, sessionFactory)
	deviceCk, err := NewDeviceCheck(config, connMgr, agentconfig.NewMock(t))
	require.NoError(t, err)

	sender := mocksender.NewMockSender(t, "123")
	sender.SetupAcceptAll()
	deviceCk.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))

	err = deviceCk.Run(time.Now())

	assert.ErrorContains(t, err, "failed getting oids `[1.3.6.1.2.1.33.1.3.3.1.3]` using GetNext: request timeout (after 3 retries)")
	sender.AssertMetric(t, "Gauge", "snmp.upsEstimatedChargeRemaining", 100, "", nil)
	sender.Mock.AssertNotCalled(t, "Gauge", "snmp.upsInputVoltage", mock.Anything, mock.Anything, mock.Anything)
	sender.Mock.AssertCalled(t, "ServiceCheck", "snmp.can_check", servicecheck.ServiceCheckCritical, "", mock.Anything, mock.Anything)
	assert.Contains(t, deviceCk.profileCache.columnOIDs, "1.3.6.1.2.1.33.1.3.3.1.3")
}

func TestMissingOIDsAreRemoved(t *testing.T) {
	profile.SetConfdPathAndCleanProfiles()
	sess := session.CreateFakeSession()
	sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
		return sess, nil
	}

	// language=yaml
	rawInstanceConfig := []byte(`
ip_address: 1.2.3.4
community_string: public
collect_topology: false
`)
	// language=yaml
	rawInitConfig := []byte(``)

	config, err := checkconfig.NewCheckConfig(rawInstanceConfig, rawInitConfig, nil)
	assert.Nil(t, err)

	connMgr := NewConnectionManager(config, sessionFactory)
	deviceCk, err := NewDeviceCheck(config, connMgr, agentconfig.NewMock(t))
	assert.Nil(t, err)

	sender := mocksender.NewMockSender(t, "123") // required to initiate aggregator
	sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("MonotonicCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("ServiceCheck", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return()
	sender.On("Commit").Return()

	deviceCk.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))

	// All OIDs should be present in profileCache
	assert.Equal(t, []string{
		"1.3.6.1.2.1.1.1.0",
		"1.3.6.1.2.1.1.2.0",
		"1.3.6.1.2.1.1.3.0",
		"1.3.6.1.2.1.1.5.0",
		"1.3.6.1.6.3.10.2.1.3.0",
	}, deviceCk.profileCache.scalarOIDs)
	assert.Equal(t, []string{
		"1.3.6.1.2.1.2.2.1.2",
		"1.3.6.1.2.1.2.2.1.3",
		"1.3.6.1.2.1.2.2.1.6",
		"1.3.6.1.2.1.2.2.1.7",
		"1.3.6.1.2.1.2.2.1.8",
		"1.3.6.1.2.1.31.1.1.1.1",
		"1.3.6.1.2.1.31.1.1.1.18",
		"1.3.6.1.2.1.4.20.1.2",
		"1.3.6.1.2.1.4.20.1.3",
	}, deviceCk.profileCache.columnOIDs)

	sess.
		SetStr("1.3.6.1.2.1.1.1.0", "my_desc").
		SetObj("1.3.6.1.2.1.1.2.0", "1.3.6.1.4.1.3375.2.1.3.4.1").
		SetStr("1.3.6.1.2.1.1.5.0", "foo_sys_name").
		SetByte("1.3.6.1.2.1.2.2.1.6.1", []byte{00, 00, 00, 00, 00, 01}).
		SetByte("1.3.6.1.2.1.2.2.1.6.2", []byte{00, 00, 00, 00, 00, 01}).
		SetInt("1.3.6.1.2.1.2.2.1.8.1", 1).
		SetInt("1.3.6.1.2.1.2.2.1.8.2", 1).
		SetStr("1.3.6.1.2.1.31.1.1.1.18.1", "descRow1").
		SetInt("1.3.6.1.2.1.4.20.1.2.10.0.0.1", 1)

	err = deviceCk.Run(time.Now())
	assert.Nil(t, err)

	// Missing OIDs should be removed from profileCache
	assert.Equal(t, []string{
		"1.3.6.1.2.1.1.1.0",
		"1.3.6.1.2.1.1.2.0",
		"1.3.6.1.2.1.1.5.0",
	}, deviceCk.profileCache.scalarOIDs)
	assert.Equal(t, []string{
		"1.3.6.1.2.1.2.2.1.6",
		"1.3.6.1.2.1.2.2.1.8",
		"1.3.6.1.2.1.31.1.1.1.18",
		"1.3.6.1.2.1.4.20.1.2",
	}, deviceCk.profileCache.columnOIDs)

	// Add new OIDs to the device
	sess.
		SetStr("1.3.6.1.2.1.31.1.1.1.1.1", "nameRow1").
		SetStr("1.3.6.1.2.1.31.1.1.1.1.2", "nameRow2")

	err = deviceCk.Run(time.Now())
	assert.Nil(t, err)

	// OIDs in profileCache should be the same as last iteration because profileRefreshDelay has not been exceeded
	assert.Equal(t, []string{
		"1.3.6.1.2.1.1.1.0",
		"1.3.6.1.2.1.1.2.0",
		"1.3.6.1.2.1.1.5.0",
	}, deviceCk.profileCache.scalarOIDs)
	assert.Equal(t, []string{
		"1.3.6.1.2.1.2.2.1.6",
		"1.3.6.1.2.1.2.2.1.8",
		"1.3.6.1.2.1.31.1.1.1.18",
		"1.3.6.1.2.1.4.20.1.2",
	}, deviceCk.profileCache.columnOIDs)

	// Call profileCache.Update with a time to exceed profileRefreshDelay
	_, err = deviceCk.profileCache.Update("", time.Now().Add((profileRefreshDelay+1)*time.Second), deviceCk.config)
	assert.Nil(t, err)

	// OIDs should be same as before the first check run
	assert.Equal(t, []string{
		"1.3.6.1.2.1.1.1.0",
		"1.3.6.1.2.1.1.2.0",
		"1.3.6.1.2.1.1.3.0",
		"1.3.6.1.2.1.1.5.0",
		"1.3.6.1.6.3.10.2.1.3.0",
	}, deviceCk.profileCache.scalarOIDs)
	assert.Equal(t, []string{
		"1.3.6.1.2.1.2.2.1.2",
		"1.3.6.1.2.1.2.2.1.3",
		"1.3.6.1.2.1.2.2.1.6",
		"1.3.6.1.2.1.2.2.1.7",
		"1.3.6.1.2.1.2.2.1.8",
		"1.3.6.1.2.1.31.1.1.1.1",
		"1.3.6.1.2.1.31.1.1.1.18",
		"1.3.6.1.2.1.4.20.1.2",
		"1.3.6.1.2.1.4.20.1.3",
	}, deviceCk.profileCache.columnOIDs)

	err = deviceCk.Run(time.Now())
	assert.Nil(t, err)

	// New added OID before should be present and missing ones should be removed
	assert.Equal(t, []string{
		"1.3.6.1.2.1.1.1.0",
		"1.3.6.1.2.1.1.2.0",
		"1.3.6.1.2.1.1.5.0",
	}, deviceCk.profileCache.scalarOIDs)
	assert.Equal(t, []string{
		"1.3.6.1.2.1.2.2.1.6",
		"1.3.6.1.2.1.2.2.1.8",
		"1.3.6.1.2.1.31.1.1.1.1",
		"1.3.6.1.2.1.31.1.1.1.18",
		"1.3.6.1.2.1.4.20.1.2",
	}, deviceCk.profileCache.columnOIDs)
}

// TestDeviceCheck_ConnectionManager_Initialized tests that ConnectionManager is initialized
func TestDeviceCheck_ConnectionManager_Initialized(t *testing.T) {
	profile.SetConfdPathAndCleanProfiles()
	sess := session.CreateFakeSession()
	sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
		return sess, nil
	}

	// language=yaml
	rawInstanceConfig := []byte(`
ip_address: 1.2.3.4
community_string: public
collect_topology: false
`)
	// language=yaml
	rawInitConfig := []byte(`
profiles:
  f5-big-ip:
    definition_file: f5-big-ip.yaml
`)

	config, err := checkconfig.NewCheckConfig(rawInstanceConfig, rawInitConfig, nil)
	assert.Nil(t, err)

	connMgr := NewConnectionManager(config, sessionFactory)
	deviceCk, err := NewDeviceCheck(config, connMgr, agentconfig.NewMock(t))
	assert.Nil(t, err)

	// Verify ConnectionManager is initialized
	assert.NotNil(t, deviceCk.connMgr, "ConnectionManager should be initialized in NewDeviceCheck")

	// Verify it's the correct type (implementation detail, but good to check)
	_, ok := deviceCk.connMgr.(*snmpConnectionManager)
	assert.True(t, ok, "connMgr should be a *snmpConnectionManager")
}

func TestAutoUptimeSelection_OnlySysUpTimePruned(t *testing.T) {
	profile.SetConfdPathAndCleanProfiles()
	sess := session.CreateMockSession()
	sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
		return sess, nil
	}

	// language=yaml
	rawInstanceConfig := []byte(`
ip_address: 1.2.3.4
community_string: public
collect_device_metadata: false
metrics:
  - symbol:
      OID: 1.2.3.0
      name: customMetric
`)

	cfg, err := checkconfig.NewCheckConfig(rawInstanceConfig, []byte(""), nil)
	require.NoError(t, err)

	connMgr := NewConnectionManager(cfg, sessionFactory)
	deviceCk, err := NewDeviceCheck(cfg, connMgr, agentconfig.NewMock(t))
	require.NoError(t, err)

	sender := mocksender.NewMockSender(t, "123")
	sender.SetupAcceptAll()
	deviceCk.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))

	// Initial scalarOIDs include both uptime candidates alongside the custom metric.
	assert.Equal(t, []string{
		"1.2.3.0",
		checkconfig.SysUpTimeOID,
		checkconfig.SnmpEngineTimeOID,
	}, deviceCk.profileCache.scalarOIDs)

	firstPollPacket := gosnmp.SnmpPacket{
		Variables: []gosnmp.SnmpPDU{
			{Name: "1.2.3.0", Type: gosnmp.Integer, Value: 7},
			{Name: checkconfig.SysUpTimeOID, Type: gosnmp.TimeTicks, Value: uint32(12345)},
			{Name: checkconfig.SnmpEngineTimeOID, Type: gosnmp.NoSuchObject, Value: nil},
		},
	}
	secondPollPacket := gosnmp.SnmpPacket{
		Variables: []gosnmp.SnmpPDU{
			{Name: "1.2.3.0", Type: gosnmp.Integer, Value: 8},
			{Name: checkconfig.SysUpTimeOID, Type: gosnmp.TimeTicks, Value: uint32(13845)},
		},
	}

	sess.On("GetNext", []string{"1.0"}).Return(&gosnmplib.MockValidReachableGetNextPacket, nil)
	sess.On("Get", []string{"1.2.3.0", checkconfig.SysUpTimeOID, checkconfig.SnmpEngineTimeOID}).Return(&firstPollPacket, nil).Once()
	sess.On("Get", []string{"1.2.3.0", checkconfig.SysUpTimeOID}).Return(&secondPollPacket, nil).Once()

	expectedTags := []string{"device_namespace:default", "snmp_device:1.2.3.4", "device_ip:1.2.3.4", "device_id:default:1.2.3.4"}

	// Poll 1: probes both candidates, emits sysUpTime, and prunes unsupported snmpEngineTime.
	require.NoError(t, deviceCk.Run(time.Now()))
	assert.Equal(t, []string{"1.2.3.0", checkconfig.SysUpTimeOID}, deviceCk.profileCache.scalarOIDs)
	sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(12345), "", expectedTags)

	// Poll 2: does not re-poll snmpEngineTime and continues emitting sysUpTime.
	sender.ResetCalls()
	require.NoError(t, deviceCk.Run(time.Now()))
	sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(13845), "", expectedTags)
	sess.AssertExpectations(t)
}

func TestAutoUptimeSelection_WrappedSysUpTimeAndEngineRestart(t *testing.T) {
	profile.SetConfdPathAndCleanProfiles()
	sess := session.CreateFakeSession()
	sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
		return sess, nil
	}

	// language=yaml
	rawInstanceConfig := []byte(`
ip_address: 1.2.3.4
community_string: public
collect_device_metadata: false
metrics:
  - symbol:
      OID: 1.2.3.0
      name: customMetric
`)

	cfg, err := checkconfig.NewCheckConfig(rawInstanceConfig, []byte(""), nil)
	require.NoError(t, err)

	connMgr := NewConnectionManager(cfg, sessionFactory)
	deviceCk, err := NewDeviceCheck(cfg, connMgr, agentconfig.NewMock(t))
	require.NoError(t, err)

	sender := mocksender.NewMockSender(t, "123")
	sender.SetupAcceptAll()
	deviceCk.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))

	origTimeNow := report.TimeNow
	t.Cleanup(func() { report.TimeNow = origTimeNow })
	currentTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	report.TimeNow = func() time.Time { return currentTime }

	// Wrapped sysUpTime (3 wraps of 2^32 cs + 1924058112 = 14808960000 cs, ~1,714 days).
	sess.
		SetInt("1.2.3.0", 1).
		SetTime(checkconfig.SysUpTimeOID, 1924058112).
		SetInt(checkconfig.SnmpEngineTimeOID, 148089600)

	require.NoError(t, deviceCk.Run(currentTime))
	assert.Equal(t, []string{
		"1.2.3.0",
		checkconfig.SysUpTimeOID,
		checkconfig.SnmpEngineTimeOID,
	}, deviceCk.profileCache.scalarOIDs)
	expectedTags := []string{"device_namespace:default", "snmp_device:1.2.3.4", "device_ip:1.2.3.4", "device_id:default:1.2.3.4"}
	sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(14808960000), "", expectedTags)
	assert.Equal(t, 1, countMetricCalls(sender, "Gauge", "snmp.sysUpTimeInstance"))

	// Simulate an SNMP engine restart 15s later (snmpEngineTime resets while sysUpTime advances +15s),
	// using a fresh MetricSender per run just like Check.Run does.
	currentTime = currentTime.Add(15 * time.Second)
	sender.ResetCalls()
	deviceCk.SetSender(report.NewMetricSender(sender, "", nil, deviceCk.GetInterfaceBandwidthState()))
	sess.
		SetTime(checkconfig.SysUpTimeOID, 1924059612).
		SetInt(checkconfig.SnmpEngineTimeOID, 50)
	require.NoError(t, deviceCk.Run(currentTime))
	sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(14808961500), "", expectedTags)
	assert.Equal(t, 1, countMetricCalls(sender, "Gauge", "snmp.sysUpTimeInstance"))

	// Simulate a real hardware reboot 15s later: both sysUpTime and snmpEngineTime reset, dropping cleanly.
	currentTime = currentTime.Add(15 * time.Second)
	sender.ResetCalls()
	deviceCk.SetSender(report.NewMetricSender(sender, "", nil, deviceCk.GetInterfaceBandwidthState()))
	sess.
		SetTime(checkconfig.SysUpTimeOID, 3000).
		SetInt(checkconfig.SnmpEngineTimeOID, 30)
	require.NoError(t, deviceCk.Run(currentTime))
	sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(3000), "", expectedTags)
	assert.Equal(t, 1, countMetricCalls(sender, "Gauge", "snmp.sysUpTimeInstance"))
}

func TestAutoUptimeSelection_ExplicitOverrideSkipsAutoProbing(t *testing.T) {
	tests := []struct {
		name              string
		rawInstanceConfig []byte
		rawInitConfig     []byte
		customOID         string
	}{
		{
			name: "instance config override",
			rawInstanceConfig: []byte(`
ip_address: 1.2.3.4
community_string: public
collect_device_metadata: false
metrics:
  - symbol:
      OID: 1.3.6.1.4.1.9999.1.0
      name: sysUpTimeInstance
      scale_factor: 100
`),
			rawInitConfig: []byte(""),
			customOID:     "1.3.6.1.4.1.9999.1.0",
		},
		{
			name: "profile override",
			rawInstanceConfig: []byte(`
ip_address: 1.2.3.4
community_string: public
collect_device_metadata: false
profile: custom-uptime-profile
`),
			rawInitConfig: []byte(`
profiles:
  custom-uptime-profile:
    definition:
      metrics:
        - symbol:
            OID: 1.3.6.1.4.1.9999.2.0
            name: sysUpTimeInstance
            scale_factor: 100
`),
			customOID: "1.3.6.1.4.1.9999.2.0",
		},
		{
			name: "instance override takes precedence over profile override",
			rawInstanceConfig: []byte(`
ip_address: 1.2.3.4
community_string: public
collect_device_metadata: false
profile: custom-uptime-profile
metrics:
  - symbol:
      OID: 1.3.6.1.4.1.9999.1.0
      name: sysUpTimeInstance
      scale_factor: 100
`),
			rawInitConfig: []byte(`
profiles:
  custom-uptime-profile:
    definition:
      metrics:
        - symbol:
            OID: 1.3.6.1.4.1.9999.2.0
            name: sysUpTimeInstance
            scale_factor: 100
`),
			customOID: "1.3.6.1.4.1.9999.1.0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			profile.SetConfdPathAndCleanProfiles()
			sess := session.CreateFakeSession()
			sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
				return sess, nil
			}

			cfg, err := checkconfig.NewCheckConfig(tt.rawInstanceConfig, tt.rawInitConfig, nil)
			require.NoError(t, err)

			connMgr := NewConnectionManager(cfg, sessionFactory)
			deviceCk, err := NewDeviceCheck(cfg, connMgr, agentconfig.NewMock(t))
			require.NoError(t, err)

			assert.Equal(t, []string{tt.customOID}, deviceCk.profileCache.scalarOIDs)

			sender := mocksender.NewMockSender(t, "123")
			sender.SetupAcceptAll()
			deviceCk.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))

			sess.
				SetTime(checkconfig.SysUpTimeOID, 111).
				SetInt(checkconfig.SnmpEngineTimeOID, 999999).
				SetInt(tt.customOID, 42)

			require.NoError(t, deviceCk.Run(time.Now()))
			expectedTags := []string{"device_namespace:default", "snmp_device:1.2.3.4", "device_ip:1.2.3.4", "device_id:default:1.2.3.4"}
			sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(4200), "", expectedTags)
			assert.Equal(t, 1, countMetricCalls(sender, "Gauge", "snmp.sysUpTimeInstance"))
		})
	}
}

func TestAutoUptimeSelection_PrunesMissingCandidateWhenAutoProfileFails(t *testing.T) {
	t.Run("prunes unsupported snmpEngineTime after successful fetch despite profile autodetect failure", func(t *testing.T) {
		profile.SetConfdPathAndCleanProfiles()
		sess := session.CreateMockSession()
		sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
			return sess, nil
		}

		// language=yaml
		rawInstanceConfig := []byte(`
ip_address: 1.2.3.4
community_string: public
collect_device_metadata: false
`)

		cfg, err := checkconfig.NewCheckConfig(rawInstanceConfig, []byte(""), nil)
		require.NoError(t, err)

		connMgr := NewConnectionManager(cfg, sessionFactory)
		deviceCk, err := NewDeviceCheck(cfg, connMgr, agentconfig.NewMock(t))
		require.NoError(t, err)

		sender := mocksender.NewMockSender(t, "123")
		sender.SetupAcceptAll()
		deviceCk.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))

		unknownSysObjPacket := gosnmp.SnmpPacket{
			Variables: []gosnmp.SnmpPDU{
				{Name: "1.3.6.1.2.1.1.2.0", Type: gosnmp.ObjectIdentifier, Value: "1.3.6.1.4.1.99999.1"},
			},
		}
		firstPollPacket := gosnmp.SnmpPacket{
			Variables: []gosnmp.SnmpPDU{
				{Name: checkconfig.SysUpTimeOID, Type: gosnmp.TimeTicks, Value: uint32(12345)},
				{Name: checkconfig.SnmpEngineTimeOID, Type: gosnmp.NoSuchObject, Value: nil},
			},
		}
		secondPollPacket := gosnmp.SnmpPacket{
			Variables: []gosnmp.SnmpPDU{
				{Name: checkconfig.SysUpTimeOID, Type: gosnmp.TimeTicks, Value: uint32(13845)},
			},
		}

		sess.On("GetNext", []string{"1.0"}).Return(&gosnmplib.MockValidReachableGetNextPacket, nil)
		sess.On("Get", []string{"1.3.6.1.2.1.1.2.0"}).Return(&unknownSysObjPacket, nil)
		sess.On("Get", []string{checkconfig.SysUpTimeOID, checkconfig.SnmpEngineTimeOID}).Return(&firstPollPacket, nil).Once()
		sess.On("Get", []string{checkconfig.SysUpTimeOID}).Return(&secondPollPacket, nil).Once()

		expectedTags := []string{"device_namespace:default", "snmp_device:1.2.3.4", "device_ip:1.2.3.4", "device_id:default:1.2.3.4"}

		// Poll 1: profile autodetect fails, scalar fetch succeeds, snmpEngineTime is pruned.
		err = deviceCk.Run(time.Now())
		require.Error(t, err)
		assert.Equal(t, []string{checkconfig.SysUpTimeOID}, deviceCk.profileCache.scalarOIDs)
		sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(12345), "", expectedTags)

		// Poll 2: snmpEngineTime is not re-polled and sysUpTime is still emitted.
		sender.ResetCalls()
		err = deviceCk.Run(time.Now())
		require.Error(t, err)
		sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(13845), "", expectedTags)
		sess.AssertExpectations(t)
	})

	t.Run("does not prune uptime candidates on scalar fetch error", func(t *testing.T) {
		profile.SetConfdPathAndCleanProfiles()
		sess := session.CreateMockSession()
		sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
			return sess, nil
		}

		// language=yaml
		rawInstanceConfig := []byte(`
ip_address: 1.2.3.4
community_string: public
collect_device_metadata: false
`)

		cfg, err := checkconfig.NewCheckConfig(rawInstanceConfig, []byte(""), nil)
		require.NoError(t, err)

		connMgr := NewConnectionManager(cfg, sessionFactory)
		deviceCk, err := NewDeviceCheck(cfg, connMgr, agentconfig.NewMock(t))
		require.NoError(t, err)

		sender := mocksender.NewMockSender(t, "123")
		sender.SetupAcceptAll()
		deviceCk.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))

		unknownSysObjPacket := gosnmp.SnmpPacket{
			Variables: []gosnmp.SnmpPDU{
				{Name: "1.3.6.1.2.1.1.2.0", Type: gosnmp.ObjectIdentifier, Value: "1.3.6.1.4.1.99999.1"},
			},
		}
		var nilPacket *gosnmp.SnmpPacket
		sess.On("GetNext", []string{"1.0"}).Return(&gosnmplib.MockValidReachableGetNextPacket, nil)
		sess.On("Get", []string{"1.3.6.1.2.1.1.2.0"}).Return(&unknownSysObjPacket, nil)
		sess.On("Get", []string{checkconfig.SysUpTimeOID, checkconfig.SnmpEngineTimeOID}).Return(nilPacket, errors.New("timeout"))
		sess.On("Get", []string{checkconfig.SysUpTimeOID}).Return(nilPacket, errors.New("timeout"))

		err = deviceCk.Run(time.Now())
		require.Error(t, err)
		assert.Equal(t, []string{checkconfig.SysUpTimeOID, checkconfig.SnmpEngineTimeOID}, deviceCk.profileCache.scalarOIDs)
	})

	t.Run("does not prune uptime candidates on response-wide SNMP error such as TooBig", func(t *testing.T) {
		profile.SetConfdPathAndCleanProfiles()
		sess := session.CreateMockSession()
		sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
			return sess, nil
		}

		// language=yaml
		rawInstanceConfig := []byte(`
ip_address: 1.2.3.4
community_string: public
collect_device_metadata: false
oid_batch_size: 2
`)

		cfg, err := checkconfig.NewCheckConfig(rawInstanceConfig, []byte(""), nil)
		require.NoError(t, err)

		connMgr := NewConnectionManager(cfg, sessionFactory)
		deviceCk, err := NewDeviceCheck(cfg, connMgr, agentconfig.NewMock(t))
		require.NoError(t, err)

		sender := mocksender.NewMockSender(t, "123")
		sender.SetupAcceptAll()
		deviceCk.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))

		unknownSysObjPacket := gosnmp.SnmpPacket{
			Variables: []gosnmp.SnmpPDU{
				{Name: "1.3.6.1.2.1.1.2.0", Type: gosnmp.ObjectIdentifier, Value: "1.3.6.1.4.1.99999.1"},
			},
		}
		tooBigPacket := gosnmp.SnmpPacket{
			Error:      gosnmp.TooBig,
			ErrorIndex: 0,
		}
		sess.On("GetNext", []string{"1.0"}).Return(&gosnmplib.MockValidReachableGetNextPacket, nil)
		sess.On("Get", []string{"1.3.6.1.2.1.1.2.0"}).Return(&unknownSysObjPacket, nil)
		sess.On("Get", []string{checkconfig.SysUpTimeOID, checkconfig.SnmpEngineTimeOID}).Return(&tooBigPacket, nil)
		sess.On("Get", []string{checkconfig.SysUpTimeOID}).Return(&tooBigPacket, nil)

		err = deviceCk.Run(time.Now())
		require.Error(t, err)
		assert.Equal(t, []string{checkconfig.SysUpTimeOID, checkconfig.SnmpEngineTimeOID}, deviceCk.profileCache.scalarOIDs)
	})
}

func countMetricCalls(sender *mocksender.MockSender, method string, metricName string) int {
	count := 0
	for _, call := range sender.Calls {
		if call.Method == method && len(call.Arguments) > 0 && call.Arguments.String(0) == metricName {
			count++
		}
	}
	return count
}
