// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package devicecheck

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentconfig "github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/metadata"
	"github.com/DataDog/datadog-agent/pkg/persistentcache"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/checkconfig"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/profile"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/report"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/session"
)

// cacheTestDevice is a device check whose device can be taken down and brought back up.
type cacheTestDevice struct {
	check  *DeviceCheck
	sender *mocksender.MockSender
	sess   *session.FakeSession
	down   *bool
}

const cacheTestInitConfig = `
profiles:
 f5-big-ip:
   definition_file: f5-big-ip.yaml
`

// newCacheTestDevice builds a device check on a fake f5 device. Device checks built from the
// same t share the persistent cache, like an Agent restarting on the same host.
func newCacheTestDevice(t *testing.T, instanceConfig string, sess *session.FakeSession, down *bool) *cacheTestDevice {
	t.Helper()
	sessionFactory := func(*checkconfig.CheckConfig) (session.Session, error) {
		if *down {
			return nil, errors.New("request timeout")
		}
		return sess, nil
	}
	config, err := checkconfig.NewCheckConfig([]byte(instanceConfig), []byte(cacheTestInitConfig), nil)
	require.NoError(t, err)

	check, err := NewDeviceCheck(config, NewConnectionManager(config, sessionFactory), agentconfig.NewMock(t))
	require.NoError(t, err)

	sender := mocksender.NewMockSender(t, "123")
	sender.SetupAcceptAll()
	check.SetSender(report.NewMetricSender(sender, "", nil, report.MakeInterfaceBandwidthState()))
	return &cacheTestDevice{check: check, sender: sender, sess: sess, down: down}
}

// run runs the check and returns the metadata payload it sent.
func (d *cacheTestDevice) run(t *testing.T, now time.Time) metadata.NetworkDevicesMetadata {
	t.Helper()
	d.sender.ResetCalls()
	_ = d.check.Run(now)

	var payload metadata.NetworkDevicesMetadata
	found := false
	for _, call := range d.sender.Mock.Calls {
		if call.Method != "EventPlatformEvent" {
			continue
		}
		var batch metadata.NetworkDevicesMetadata
		require.NoError(t, json.Unmarshal(call.Arguments.Get(0).([]byte), &batch))
		if len(batch.Devices) > 0 {
			payload = batch
			found = true
		}
	}
	require.True(t, found, "no device metadata payload sent")
	require.Len(t, payload.Devices, 1)
	return payload
}

func newF5FakeSession(sysName string) *session.FakeSession {
	sess := session.CreateFakeSession()
	sess.
		SetStr("1.3.6.1.2.1.1.1.0", "my_desc").
		SetObj("1.3.6.1.2.1.1.2.0", "1.3.6.1.4.1.3375.2.1.3.4.1").
		SetTime("1.3.6.1.2.1.1.3.0", 20).
		SetStr("1.3.6.1.2.1.1.5.0", sysName).
		SetStr("1.3.6.1.4.1.3375.2.1.3.3.3.0", "SN-123").
		SetInt("1.3.6.1.2.1.2.2.1.7.1", 1).
		SetInt("1.3.6.1.2.1.2.2.1.8.1", 1).
		SetStr("1.3.6.1.2.1.31.1.1.1.1.1", "nameRow1")
	return sess
}

func setRunPath(t *testing.T) {
	agentconfig.NewMockWithOverrides(t, map[string]interface{}{"run_path": t.TempDir(), "hostname": "my-hostname"})
}

const cacheTestInstance = `
ip_address: 1.2.3.4
community_string: public
collect_topology: false
`

func TestLastKnownMetadataResentWhileUnreachable(t *testing.T) {
	setRunPath(t)
	profile.SetConfdPathAndCleanProfiles()
	down := false
	device := newCacheTestDevice(t, cacheTestInstance, newF5FakeSession("foo_sys_name"), &down)

	upTime := time.Unix(1_700_000_000, 0)
	payload := device.run(t, upTime)
	up := payload.Devices[0]
	assert.Equal(t, metadata.DeviceStatusReachable, up.Status)
	assert.Equal(t, "foo_sys_name", up.Name)
	assert.Equal(t, "my_desc", up.Description)
	assert.Equal(t, "SN-123", up.SerialNumber)
	assert.Equal(t, "f5-big-ip", up.Profile)
	assert.Equal(t, "load_balancer", up.DeviceType)
	assert.Zero(t, up.MetadataCollectedAt, "fresh metadata carries no collection time")
	assert.NotEmpty(t, payload.Interfaces)

	// The device goes down: its identity is resent with the time it was collected.
	down = true
	payload = device.run(t, upTime.Add(time.Minute))
	stale := payload.Devices[0]
	assert.Equal(t, metadata.DeviceStatusUnreachable, stale.Status)
	assert.Equal(t, "foo_sys_name", stale.Name)
	assert.Equal(t, "my_desc", stale.Description)
	assert.Equal(t, "SN-123", stale.SerialNumber)
	assert.Equal(t, up.SysObjectID, stale.SysObjectID)
	assert.Equal(t, up.Vendor, stale.Vendor)
	assert.Equal(t, up.Profile, stale.Profile)
	assert.Equal(t, "load_balancer", stale.DeviceType, "not the `other` default of a device without values")
	assert.Equal(t, up.Tags, stale.Tags, "tags come from the dynamic tags cache")
	assert.Equal(t, upTime.Unix(), stale.MetadataCollectedAt)
	assert.Empty(t, payload.Interfaces, "interfaces of a down device are not resent")

	// The collection time stays the same while the device is down.
	payload = device.run(t, upTime.Add(2*time.Minute))
	assert.Equal(t, upTime.Unix(), payload.Devices[0].MetadataCollectedAt)

	// The Agent restarts while the device is still down: the identity is read from disk,
	// even the profile that isn't known before the device answers.
	restarted := newCacheTestDevice(t, cacheTestInstance, device.sess, &down)
	payload = restarted.run(t, upTime.Add(3*time.Minute))
	afterRestart := payload.Devices[0]
	assert.Equal(t, metadata.DeviceStatusUnreachable, afterRestart.Status)
	assert.Equal(t, "foo_sys_name", afterRestart.Name)
	assert.Equal(t, "f5-big-ip", afterRestart.Profile)
	assert.Equal(t, up.Tags, afterRestart.Tags)
	assert.Equal(t, upTime.Unix(), afterRestart.MetadataCollectedAt)

	// The device comes back renamed: the new identity replaces the old one.
	down = false
	restarted.sess.SetStr("1.3.6.1.2.1.1.5.0", "renamed").SetStr("1.3.6.1.4.1.3375.2.1.3.3.3.0", "")
	backUpTime := upTime.Add(4 * time.Minute)
	payload = restarted.run(t, backUpTime)
	backUp := payload.Devices[0]
	assert.Equal(t, metadata.DeviceStatusReachable, backUp.Status)
	assert.Equal(t, "renamed", backUp.Name)
	assert.Empty(t, backUp.SerialNumber)
	assert.Zero(t, backUp.MetadataCollectedAt)

	down = true
	payload = restarted.run(t, backUpTime.Add(time.Minute))
	assert.Equal(t, "renamed", payload.Devices[0].Name)
	assert.Empty(t, payload.Devices[0].SerialNumber, "a field cleared on the device stays cleared")
	assert.Equal(t, backUpTime.Unix(), payload.Devices[0].MetadataCollectedAt)
}

func TestLastKnownMetadataDisabled(t *testing.T) {
	setRunPath(t)
	profile.SetConfdPathAndCleanProfiles()
	down := false
	instance := cacheTestInstance + "keep_device_metadata_when_unreachable: false\n"
	device := newCacheTestDevice(t, instance, newF5FakeSession("foo_sys_name"), &down)

	payload := device.run(t, time.Unix(1_700_000_000, 0))
	assert.Equal(t, "foo_sys_name", payload.Devices[0].Name)

	down = true
	payload = device.run(t, time.Unix(1_700_000_060, 0))
	stale := payload.Devices[0]
	assert.Equal(t, metadata.DeviceStatusUnreachable, stale.Status)
	assert.Empty(t, stale.Name)
	assert.Empty(t, stale.Description)
	assert.Equal(t, "other", stale.DeviceType)
	assert.Zero(t, stale.MetadataCollectedAt)

	cached, err := persistentcache.Read(device.check.metadataCacheKey)
	require.NoError(t, err)
	assert.Empty(t, cached, "nothing is written to disk when the option is off")
}

func TestUpdateLastKnownMetadataPersistence(t *testing.T) {
	setRunPath(t)
	profile.SetConfdPathAndCleanProfiles()
	down := false
	device := newCacheTestDevice(t, cacheTestInstance, newF5FakeSession("foo_sys_name"), &down)
	check := device.check

	readCached := func() *report.LastKnownDeviceMetadata {
		t.Helper()
		value, err := persistentcache.Read(check.metadataCacheKey)
		require.NoError(t, err)
		require.NotEmpty(t, value)
		var cached report.LastKnownDeviceMetadata
		require.NoError(t, json.Unmarshal([]byte(value), &cached))
		return &cached
	}

	start := time.Unix(1_700_000_000, 0)
	check.updateLastKnownMetadata(&report.LastKnownDeviceMetadata{CollectedAt: start.Unix(), Name: "a"}, start)
	assert.Equal(t, start.Unix(), readCached().CollectedAt)

	// Unchanged within the interval: kept in memory, not rewritten.
	soon := start.Add(lastKnownMetadataPersistInterval - time.Second)
	check.updateLastKnownMetadata(&report.LastKnownDeviceMetadata{CollectedAt: soon.Unix(), Name: "a"}, soon)
	assert.Equal(t, soon.Unix(), check.lastKnownMetadata.CollectedAt)
	assert.Equal(t, start.Unix(), readCached().CollectedAt)

	// Changed: rewritten immediately.
	changed := soon.Add(time.Second)
	check.updateLastKnownMetadata(&report.LastKnownDeviceMetadata{CollectedAt: changed.Unix(), Name: "b"}, changed)
	assert.Equal(t, "b", readCached().Name)
	assert.Equal(t, changed.Unix(), readCached().CollectedAt)

	// Unchanged past the interval: rewritten to refresh the collection time.
	later := changed.Add(lastKnownMetadataPersistInterval)
	check.updateLastKnownMetadata(&report.LastKnownDeviceMetadata{CollectedAt: later.Unix(), Name: "b"}, later)
	assert.Equal(t, later.Unix(), readCached().CollectedAt)
}

func TestUpdateLastKnownMetadataRetriesFailedWrite(t *testing.T) {
	runPath := t.TempDir()
	cfg := configmock.New(t)
	cfg.SetInTest("run_path", runPath)
	cfg.SetInTest("hostname", "my-hostname")
	profile.SetConfdPathAndCleanProfiles()
	down := false
	device := newCacheTestDevice(t, cacheTestInstance, newF5FakeSession("foo_sys_name"), &down)
	check := device.check

	readCachedName := func() string {
		t.Helper()
		value, err := persistentcache.Read(check.metadataCacheKey)
		require.NoError(t, err)
		var cached report.LastKnownDeviceMetadata
		require.NoError(t, json.Unmarshal([]byte(value), &cached))
		return cached.Name
	}

	start := time.Unix(1_700_000_000, 0)
	check.updateLastKnownMetadata(&report.LastKnownDeviceMetadata{CollectedAt: start.Unix(), Name: "a"}, start)
	require.Equal(t, "a", readCachedName())

	// The device is renamed while the cache can't be written: a run_path that is a regular
	// file makes every write fail.
	notADir := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notADir, nil, 0600))
	cfg.SetInTest("run_path", notADir)
	renamed := start.Add(time.Minute)
	check.updateLastKnownMetadata(&report.LastKnownDeviceMetadata{CollectedAt: renamed.Unix(), Name: "b"}, renamed)
	assert.Equal(t, "b", check.lastKnownMetadata.Name, "kept in memory")
	assert.True(t, check.metadataWriteFailing)

	// The next run, well within the rewrite interval, retries the write.
	cfg.SetInTest("run_path", runPath)
	assert.Equal(t, "a", readCachedName())
	next := renamed.Add(time.Minute)
	check.updateLastKnownMetadata(&report.LastKnownDeviceMetadata{CollectedAt: next.Unix(), Name: "b"}, next)
	assert.Equal(t, "b", readCachedName())
	assert.False(t, check.metadataWriteFailing)
}

func TestTagsCacheLegacyKeyFallback(t *testing.T) {
	profile.SetConfdPathAndCleanProfiles()
	down := true

	writeTags := func(t *testing.T, key string, tags []string) {
		t.Helper()
		value, err := json.Marshal(tags)
		require.NoError(t, err)
		require.NoError(t, persistentcache.Write(key, string(value)))
	}
	legacyKey := func(t *testing.T) string {
		t.Helper()
		config, err := checkconfig.NewCheckConfig([]byte(cacheTestInstance), []byte(cacheTestInitConfig), nil)
		require.NoError(t, err)
		return tagsCacheKeyPrefix + ":" + string(config.DeviceDigest(config.IPAddress))
	}

	t.Run("old key only: tags are read and copied to the new key", func(t *testing.T) {
		setRunPath(t)
		writeTags(t, legacyKey(t), []string{"snmp_host:legacy"})

		device := newCacheTestDevice(t, cacheTestInstance, newF5FakeSession("foo_sys_name"), &down)
		assert.Equal(t, []string{"snmp_host:legacy"}, device.check.savedDynamicTags)

		migrated, err := persistentcache.Read(device.check.tagsCacheKey)
		require.NoError(t, err)
		assert.JSONEq(t, `["snmp_host:legacy"]`, migrated)
		legacy, err := persistentcache.Read(legacyKey(t))
		require.NoError(t, err)
		assert.NotEmpty(t, legacy, "the old entry is left for other namespaces")

		// A device unreachable right after the upgrade keeps its tags.
		payload := device.run(t, time.Unix(1_700_000_000, 0))
		assert.Contains(t, payload.Devices[0].Tags, "snmp_host:legacy")
	})

	t.Run("both keys: the new key wins", func(t *testing.T) {
		setRunPath(t)
		writeTags(t, legacyKey(t), []string{"snmp_host:legacy"})
		probe := newCacheTestDevice(t, cacheTestInstance, newF5FakeSession("foo_sys_name"), &down)
		writeTags(t, probe.check.tagsCacheKey, []string{"snmp_host:new"})

		device := newCacheTestDevice(t, cacheTestInstance, newF5FakeSession("foo_sys_name"), &down)
		assert.Equal(t, []string{"snmp_host:new"}, device.check.savedDynamicTags)
	})

	t.Run("no cache: no tags", func(t *testing.T) {
		setRunPath(t)
		device := newCacheTestDevice(t, cacheTestInstance, newF5FakeSession("foo_sys_name"), &down)
		assert.Equal(t, []string{}, device.check.savedDynamicTags)
	})
}

func TestCacheKeysAreNamespaced(t *testing.T) {
	setRunPath(t)
	profile.SetConfdPathAndCleanProfiles()
	down := false
	sess := newF5FakeSession("foo_sys_name")
	inA := newCacheTestDevice(t, cacheTestInstance+"namespace: a\n", sess, &down)
	inB := newCacheTestDevice(t, cacheTestInstance+"namespace: b\n", sess, &down)

	assert.NotEqual(t, inA.check.tagsCacheKey, inB.check.tagsCacheKey)
	assert.NotEqual(t, inA.check.metadataCacheKey, inB.check.metadataCacheKey)
	assert.Equal(t, inA.check.legacyTagsCacheKey, inB.check.legacyTagsCacheKey)

	// Each namespace keeps its own last known identity.
	inA.run(t, time.Unix(1_700_000_000, 0))
	sess.SetStr("1.3.6.1.2.1.1.5.0", "seen_from_b")
	inB.run(t, time.Unix(1_700_000_000, 0))

	down = true
	assert.Equal(t, "foo_sys_name", inA.run(t, time.Unix(1_700_000_060, 0)).Devices[0].Name)
	assert.Equal(t, "seen_from_b", inB.run(t, time.Unix(1_700_000_060, 0)).Devices[0].Name)
}
