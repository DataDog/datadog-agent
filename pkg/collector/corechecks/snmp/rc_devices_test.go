// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package snmp

import (
	"errors"
	"testing"
	"testing/synctest"

	"github.com/gosnmp/gosnmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	agentconfig "github.com/DataDog/datadog-agent/comp/core/config"
	ndmrcconfig "github.com/DataDog/datadog-agent/comp/ndm/rcconfig/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/checkconfig"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/profile"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/session"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/snmp/gosnmplib"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

// fakeRCDevices maps each managed device, as "namespace:ip", to the digest of the Remote Config config polling it.
type fakeRCDevices map[string]uint64

// rcConfigDigest is the digest of a Remote Config config that differs from every test instance's config.
const rcConfigDigest uint64 = 1

func (f fakeRCDevices) IsManaged(namespace, ip string, ownDigest uint64) bool {
	digest, found := f[namespace+":"+ip]
	return found && digest != ownDigest
}

// newUnreachableDeviceCheck returns a check that fails to collect, so a nil Run error means it skipped the device.
func newUnreachableDeviceCheck(t *testing.T, devices ndmrcconfig.Component, provider string) (*Check, *mocksender.MockSender) {
	return newUnreachableDeviceCheckInNamespace(t, devices, provider, "")
}

// newUnreachableDeviceCheckInNamespace is newUnreachableDeviceCheck for an instance setting namespace, if not empty.
func newUnreachableDeviceCheckInNamespace(t *testing.T, devices ndmrcconfig.Component, provider, namespace string) (*Check, *mocksender.MockSender) {
	t.Helper()
	configmock.New(t).SetInTest("run_path", t.TempDir())
	profile.SetConfdPathAndCleanProfiles()

	sess := session.CreateMockSession()
	sess.ConnectErr = errors.New("can't connect")
	chk := &Check{
		sessionFactory: func(*checkconfig.CheckConfig) (session.Session, error) { return sess, nil },
		rcDevices:      devices,
	}

	// language=yaml
	rawInstanceConfig := []byte(`
collect_device_metadata: false
ip_address: 1.2.3.4
community_string: public
`)
	if namespace != "" {
		rawInstanceConfig = append(rawInstanceConfig, []byte("namespace: "+namespace+"\n")...)
	}
	senderManager := mocksender.CreateDefaultDemultiplexer(t)
	require.NoError(t, chk.Configure(senderManager, integration.FakeConfigHash, rawInstanceConfig, []byte(``), "test", provider))

	sender := mocksender.NewMockSenderWithSenderManager(chk.ID(), senderManager)
	sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("MonotonicCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("ServiceCheck", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("Commit").Return()
	return chk, sender
}

func TestRunLeavesADeviceManagedByRemoteConfigToIt(t *testing.T) {
	chk, sender := newUnreachableDeviceCheck(t, fakeRCDevices{"default:1.2.3.4": rcConfigDigest}, "file")

	require.NoError(t, chk.Run())

	sender.AssertNotCalled(t, "ServiceCheck", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	assert.Len(t, chk.GetWarnings(), 1)
}

func TestRunWarnsOnlyWhenADeviceIsFirstPaused(t *testing.T) {
	chk, _ := newUnreachableDeviceCheck(t, fakeRCDevices{"default:1.2.3.4": rcConfigDigest}, "file")

	require.NoError(t, chk.Run())
	require.Len(t, chk.GetWarnings(), 1)

	require.NoError(t, chk.Run())
	assert.Empty(t, chk.GetWarnings())
}

func TestRunCollectsADeviceRemoteConfigDoesNotManage(t *testing.T) {
	chk, _ := newUnreachableDeviceCheck(t, fakeRCDevices{"default:1.2.3.5": rcConfigDigest}, "file")

	assert.ErrorContains(t, chk.Run(), "can't connect")
}

func TestRunCollectsADeviceRemoteConfigManagesInAnotherNamespace(t *testing.T) {
	chk, _ := newUnreachableDeviceCheck(t, fakeRCDevices{"lab:1.2.3.4": rcConfigDigest}, "file")

	assert.ErrorContains(t, chk.Run(), "can't connect")
}

func TestRunLeavesADeviceToRemoteConfigInTheInstanceNamespace(t *testing.T) {
	chk, sender := newUnreachableDeviceCheckInNamespace(t, fakeRCDevices{"lab:1.2.3.4": rcConfigDigest}, "file", "lab")

	require.NoError(t, chk.Run())

	sender.AssertNotCalled(t, "ServiceCheck", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestRunCollectsADeviceWhoseOnlyRemoteConfigConfigIsItsOwn(t *testing.T) {
	devices := fakeRCDevices{}
	chk, _ := newUnreachableDeviceCheck(t, devices, "file")
	// Autodiscovery scheduled this check once for a YAML config and an identical Remote Config config.
	devices["default:1.2.3.4"] = chk.configDigest

	assert.ErrorContains(t, chk.Run(), "can't connect")
}

func TestInstanceConfigDigestIsTheAutodiscoveryDigestOfTheConfig(t *testing.T) {
	initConfig := integration.Data("loader: core\n")
	config := integration.Config{
		Name:       CheckName,
		Instances:  []integration.Data{integration.Data("community_string: public\nip_address: 1.2.3.4\n")},
		InitConfig: initConfig,
	}

	assert.Equal(t, config.IntDigest(), instanceConfigDigest(integration.Data("ip_address: 1.2.3.4\ncommunity_string: public\n"), initConfig))
	assert.NotEqual(t, config.IntDigest(), instanceConfigDigest(integration.Data("ip_address: 1.2.3.5\ncommunity_string: public\n"), initConfig))
}

func TestRunNeverPausesARemoteConfigInstance(t *testing.T) {
	chk, _ := newUnreachableDeviceCheck(t, fakeRCDevices{"default:1.2.3.4": rcConfigDigest}, names.NDMRemoteConfig)

	assert.ErrorContains(t, chk.Run(), "can't connect")
}

func TestRunCollectsEveryDeviceWithoutRemoteConfig(t *testing.T) {
	chk, _ := newUnreachableDeviceCheck(t, nil, "file")

	assert.ErrorContains(t, chk.Run(), "can't connect")
}

func TestRunResumesWhenRemoteConfigReleasesTheDevice(t *testing.T) {
	devices := fakeRCDevices{"default:1.2.3.4": rcConfigDigest}
	chk, _ := newUnreachableDeviceCheck(t, devices, "file")
	require.NoError(t, chk.Run())

	delete(devices, "default:1.2.3.4")

	assert.ErrorContains(t, chk.Run(), "can't connect")
}

func TestFactoryHandsTheRemoteConfigDevicesToEveryCheck(t *testing.T) {
	devices := fakeRCDevices{"default:1.2.3.4": rcConfigDigest}

	factoryOption := Factory(agentconfig.NewMock(t), nil, nil, option.New[ndmrcconfig.Component](devices))
	factory, ok := factoryOption.Get()
	require.True(t, ok)

	assert.Equal(t, devices, factory().(*Check).rcDevices)
}

func TestFactoryWithoutRemoteConfigPausesNothing(t *testing.T) {
	factoryOption := Factory(agentconfig.NewMock(t), nil, nil, option.None[ndmrcconfig.Component]())
	factory, ok := factoryOption.Get()
	require.True(t, ok)

	assert.Nil(t, factory().(*Check).rcDevices)
}

func TestDiscoverySkipsOnlyTheDevicesRemoteConfigManages(t *testing.T) {
	configmock.New(t).SetInTest("run_path", t.TempDir())
	deps := createDeps(t)
	profile.SetConfdPathAndCleanProfiles()

	synctest.Test(t, func(t *testing.T) {

		sess := session.CreateMockSession()
		chk := Check{
			sessionFactory:             func(*checkconfig.CheckConfig) (session.Session, error) { return sess, nil },
			workerRunDeviceCheckErrors: atomic.NewUint64(0),
			rcDevices:                  fakeRCDevices{"default:10.10.0.1": rcConfigDigest},
		}
		senderManager := deps.Demultiplexer

		// language=yaml
		rawInstanceConfig := []byte(`
collect_device_metadata: false
network_address: 10.10.0.0/30
community_string: public
`)

		discoveryPacket := gosnmp.SnmpPacket{
			Variables: []gosnmp.SnmpPDU{{Name: "1.3.6.1.2.1.1.2.0", Type: gosnmp.ObjectIdentifier, Value: "1.2.3"}},
		}
		sess.On("GetNext", []string{"1.0"}).Return(&gosnmplib.MockValidReachableGetNextPacket, nil)
		sess.On("Get", []string{"1.3.6.1.2.1.1.2.0"}).Return(&discoveryPacket, nil)

		require.NoError(t, chk.Configure(senderManager, integration.FakeConfigHash, rawInstanceConfig, []byte(``), "test", "file"))
		defer chk.Cancel()
		// Discovery runs in this bubble: once every goroutine waits, its first pass is done.
		synctest.Wait()
		require.Len(t, chk.discovery.GetDiscoveredDeviceConfigs(), 4)

		sender := mocksender.NewMockSenderWithSenderManager(chk.ID(), senderManager)
		sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
		sender.On("MonotonicCount", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
		sender.On("ServiceCheck", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
		sender.On("Commit").Return()
		sess.On("Get", mock.Anything).Return(&gosnmp.SnmpPacket{}, errors.New("get error"))

		require.NoError(t, chk.Run())

		for _, ip := range []string{"10.10.0.0", "10.10.0.2", "10.10.0.3"} {
			sender.AssertMetric(t, "Gauge", "snmp.devices_monitored", 1, "", []string{"snmp_device:" + ip, "device_ip:" + ip, "device_id:default:" + ip})
		}
		sender.AssertMetricNotTaggedWith(t, "Gauge", "snmp.devices_monitored", []string{"device_ip:10.10.0.1"})
		sender.AssertMetric(t, "Gauge", "snmp.discovered_devices_count", 4, "", []string{"network:10.10.0.0/30"})
		warnings := chk.GetWarnings()
		require.Len(t, warnings, 1)
		assert.Contains(t, warnings[0].Error(), "1 device(s)")
	})
}
