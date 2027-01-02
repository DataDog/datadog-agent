// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package networkconfigmanagementimpl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	agentconfig "github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	ncmconfig "github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/config"
	"github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/profile"
	ncmremote "github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/remote"
	"github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/report"
	ncmstore "github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/store"
	"github.com/DataDog/datadog-agent/pkg/networkconfigmanagement/types"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/integrations"
	devicemetadata "github.com/DataDog/datadog-agent/pkg/networkdevice/metadata"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/util/cache"
)

// Test fixtures and mocks
const (
	runningOutput = `Building configuration...
! Last configuration change at 10:20:00 UTC Fri Aug 1 2025
interface GigabitEthernet0/1
 ip address 192.168.1.1 255.255.255.0`
	startupOutput = `interface GigabitEthernet0/1
ip address 192.168.1.1 255.255.255.0`
	versionOutput = `Cisco Device Version 1.0`
)

type result = types.CommandResult

func ok(msg string) *result {
	return &result{Output: msg}
}

func fail(errMsg string) *result {
	return &result{Error: errMsg}
}

func newMockConnection() *MockConnection {
	// Set up mock remote client
	return &MockConnection{
		OutputMap: map[string]*result{
			"show running-config": ok(runningOutput),
			"show startup-config": ok(startupOutput),
			"show version":        ok(versionOutput),
			"show system":         ok("Test System"),
		},
	}
}

// MockConnection simulates a Connection
type MockConnection struct {
	OutputMap map[string]*result // cmd -> output
	Opened    bool
	Closed    bool
	Calls     []string
	Profile   *profile.NCMProfile
	PushCtx   context.Context // the ctx passed to the last PushConfig
}

var _ ncmremote.Connection = (*MockConnection)(nil)

func (m *MockConnection) execute(cmd *profile.PlainCommand) (*types.CommandResult, error) {
	r := fail("unsupported command")
	if cmd != nil {
		var ok bool
		r, ok = m.OutputMap[cmd.Command]
		if !ok {
			r = fail(fmt.Sprintf("unknown command %q", cmd.Command))
		}
		r.CommandStr = cmd.Command
		cmd.Validator.ValidateResult(r)
	}
	return r, r.FormattedError()
}

func (m *MockConnection) RetrieveRunningConfig(_ context.Context) (*result, error) {
	return m.execute(m.Profile.Commands.GetRunning)
}

func (m *MockConnection) RetrieveStartupConfig(_ context.Context) (*result, error) {
	if m.Profile.Commands.GetStartup == nil {
		return nil, fmt.Errorf("%w: no get_startup command for profile %q", types.ErrCommandNotSupported, m.Profile.Name)
	}
	return m.execute(m.Profile.Commands.GetStartup)
}

func (m *MockConnection) Verify(_ context.Context) error {
	_, err := m.execute(m.Profile.Commands.Verify)
	return err
}

func (m *MockConnection) PushConfig(ctx context.Context, _ string) (*types.PushResult, types.TypedError) {
	m.PushCtx = ctx
	return nil, types.InternalError(errors.New("not implemented"))
}

func (m *MockConnection) StartShell(_ context.Context) (ncmremote.Shell, types.TypedError) {
	return nil, types.InternalError(errors.New("not implemented"))
}

func (m *MockConnection) SetProfile(np *profile.NCMProfile) {
	m.Profile = np
}

func (m *MockConnection) Close() error {
	m.Closed = true
	return nil
}

type MockConnFactory struct {
	connectionError error
	conn            *MockConnection
}

func (m *MockConnFactory) Connect(_ context.Context, _ *ncmconfig.DeviceInstance) (ncmremote.Connection, error) {
	if m.connectionError != nil {
		return nil, m.connectionError
	}
	m.conn.Opened = true
	return m.conn, nil
}

// sequenceUUIDGenerator returns a function that emits the given UUIDs in order
// on successive calls. Useful for making memstore output deterministic in tests.
func sequenceUUIDGenerator(ids ...string) func() string {
	i := 0
	return func() string {
		if i >= len(ids) {
			return fmt.Sprintf("test-uuid-%d", i)
		}
		id := ids[i]
		i++
		return id
	}
}

type services struct {
	config      agentconfig.Component
	sender      *mocksender.MockSender
	store       ncmstore.ConfigStore
	logger      log.Component
	clock       *clock.Mock
	connFactory *MockConnFactory
}

// Test helper functions
func createTestComponent(t *testing.T) (*networkDeviceConfigImpl, *services) {
	t.Helper()

	// we need this because the NCMSender gets tags from
	// pkg/networkdevice/utils, which queries for the hostname directly instead
	// of using the hostname service component.
	cfg := configmock.New(t)
	cfg.SetInTest("hostname", "test-agent-host")
	cache.Cache.Delete(cache.BuildAgentKey("hostname"))
	t.Cleanup(func() { cache.Cache.Delete(cache.BuildAgentKey("hostname")) })

	conf := agentconfig.NewMock(t)
	senderManager := mocksender.CreateDefaultDemultiplexer(t)
	sender := mocksender.NewMockSenderWithSenderManager(CheckName, senderManager)
	clock := clock.NewMock()
	clock.Set(time.Date(2025, 8, 1, 10, 20, 0, 0, time.UTC))
	logger := logmock.New(t)

	store := ncmstore.NewMemStore(
		ncmstore.WithClock(clock),
		ncmstore.WithUUIDGenerator(sequenceUUIDGenerator(
			"87b2343a-56d9-43bc-a35a-4d842dec9586", // running
			"d348e53f-db31-47ed-8d50-11462d7a15e5", // startup
		)),
	)

	reqs := &services{
		config: conf,
		sender: sender,
		store:  store,
		logger: logger,
		clock:  clock,
		connFactory: &MockConnFactory{
			conn: newMockConnection(),
		},
	}

	return newNetworkDeviceConfigImpl(
		reqs.logger,
		reqs.store,
		reqs.sender,
		"test-agent-host",
		profile.TestProfiles,
		reqs.connFactory.Connect,
		reqs.clock,
	), reqs
}

func createTestDevice() *ncmconfig.DeviceInstance {
	return &ncmconfig.DeviceInstance{
		IPAddress: "10.0.0.1",
		Namespace: "default",
		Profile:   "p2",
		Auth: ncmconfig.AuthCredentials{
			Username: "admin",
			Password: "password",
			Port:     "22",
			Protocol: "tcp",
		},
	}
}

func TestCheck_Run_Success(t *testing.T) {
	comp, reqs := createTestComponent(t)
	device := createTestDevice()
	err := comp.RegisterDevice(device)
	assert.NoError(t, err)

	mockSender := reqs.sender
	// Set up mock sender expectations
	mockSender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return().Times(2)
	mockSender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("Count", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("Commit").Return()

	err = comp.ReportConfig(t.Context(), device.DeviceID(), reqs.sender)
	assert.NoError(t, err)
	assert.True(t, reqs.connFactory.conn.Closed, "Remote client should be closed after run")
	expectedTags := []string{
		"device_namespace:default",
		"device_ip:10.0.0.1",
		"device_id:default:10.0.0.1",
		"config_source:cli",
		"profile:p2",
	}
	expectedConfigPayload := report.NCMPayload{
		Namespace: "default",
		Configs: []report.NetworkDeviceConfig{
			{
				DeviceID:      "default:10.0.0.1",
				DeviceIP:      "10.0.0.1",
				ConfigType:    "running",
				ConfigSource:  "cli",
				ConfigProfile: "p2",
				Timestamp:     1754043600,
				Tags:          expectedTags,
				Content:       runningOutput,
				ID:            "87b2343a-56d9-43bc-a35a-4d842dec9586",
				ConfigHash:    hashConfigForTest(runningOutput),
			},
			{
				DeviceID:      "default:10.0.0.1",
				DeviceIP:      "10.0.0.1",
				ConfigType:    "startup",
				ConfigSource:  "cli",
				ConfigProfile: "p2",
				Timestamp:     1754043600, // timestamp taken from agent collection (could not be extracted from config)
				Tags:          expectedTags,
				Content:       startupOutput,
				ID:            "d348e53f-db31-47ed-8d50-11462d7a15e5",
				ConfigHash:    hashConfigForTest(startupOutput),
			},
		},
		Inventories: []report.InventoryEntry{
			{
				Namespace: "default",
				ConfigID:  "87b2343a-56d9-43bc-a35a-4d842dec9586",
				DeviceID:  "default:10.0.0.1",
			},
			{
				Namespace: "default",
				ConfigID:  "d348e53f-db31-47ed-8d50-11462d7a15e5",
				DeviceID:  "default:10.0.0.1",
			},
		},
		CollectTimestamp: 1754043600,
		AgentHostname:    "test-agent-host",
	}
	expectedConfigEvent, err := json.Marshal(expectedConfigPayload)
	assert.NoError(t, err)

	// Build expected device metadata payload
	expectedDeviceMetadataPayload := devicemetadata.NetworkDevicesMetadata{
		Namespace:   "default",
		Integration: integrations.NetworkConfigManagement,
		Devices: []devicemetadata.DeviceMetadata{
			{
				ID:        "default:10.0.0.1",
				IPAddress: "10.0.0.1",
				Status:    devicemetadata.DeviceStatusReachable,
			},
		},
		CollectTimestamp: 1754043600,
	}
	expectedDeviceMetadata, err := json.Marshal(expectedDeviceMetadataPayload)
	assert.NoError(t, err)

	mockSender.AssertNumberOfCalls(t, "EventPlatformEvent", 2)
	mockSender.AssertEventPlatformEvent(t, expectedConfigEvent, eventplatform.EventTypeNetworkConfigManagement)

	// ID is randomly generated per store call, so unmarshal the actual NCM
	// payload, capture the IDs, and assert the rest of the payload matches.
	actualNCMPayload := findEventPlatformEventPayload(t, mockSender, eventplatform.EventTypeNetworkConfigManagement)
	require.Len(t, actualNCMPayload.Configs, len(expectedConfigPayload.Configs))
	uuidRe := regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	for i := range actualNCMPayload.Configs {
		assert.Regexp(t, uuidRe, actualNCMPayload.Configs[i].ID, "config[%d] should have a valid UUID", i)
		expectedConfigPayload.Configs[i].ID = actualNCMPayload.Configs[i].ID
	}
	assert.Equal(t, expectedConfigPayload, actualNCMPayload)

	mockSender.AssertEventPlatformEvent(t, expectedDeviceMetadata, eventplatform.EventTypeNetworkDevicesMetadata)
	mockSender.AssertMetricTaggedWith(t, "Gauge", "datadog.ncm.check_duration", expectedTags)
	mockSender.AssertMetric(t, "Count", "datadog.ncm.inventory.entries_sent", 2, "test-agent-host", []string{"agent_host:test-agent-host"})
	mockSender.AssertExpectations(t)
}

// hashConfigForTest mirrors the SHA-256 hashing done by the config store, so tests
// can predict the ConfigHash field of stored configs without depending on the store package.
func hashConfigForTest(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// findEventPlatformEventPayload returns the unmarshalled NCMPayload from the mock sender's
// EventPlatformEvent call matching the given event type. Fails the test if no matching call exists.
func findEventPlatformEventPayload(t *testing.T, m *mocksender.MockSender, eventType string) report.NCMPayload {
	t.Helper()
	for _, call := range m.Mock.Calls {
		if call.Method != "EventPlatformEvent" {
			continue
		}
		if got, _ := call.Arguments[1].(string); got != eventType {
			continue
		}
		raw, _ := call.Arguments[0].([]byte)
		var payload report.NCMPayload
		require.NoError(t, json.Unmarshal(raw, &payload))
		return payload
	}
	t.Fatalf("no EventPlatformEvent call found for event type %s", eventType)
	return report.NCMPayload{}
}

func TestCheck_Run_NoStartupConfig(t *testing.T) {
	tests := []struct {
		profile profile.ProfileName
		output  string
	}{
		{profile.ProfileFortiOS, "config system global\n    set hostname test-device\nend"},
		{profile.ProfileJunos, "version 18.1R2.6;\nsystem { host-name test-device; }"},
		{profile.ProfileAOSW, "Building Configuration...\nhostname test-device"},
		{profile.ProfilePanOS, "<config><hostname>test-device</hostname></config>"},
		{profile.ProfileTMOS, "sys global-settings { hostname test-device }"},
		{profile.ProfileUniFi, "unifi.version=7.6.11\nhostname=test-device"},
		{profile.ProfileUniFiOS, `{"interfaces":[],"services":{},"system":{"hostname":"test-device"},"versionFormat":"2"}`},
	}
	for _, tt := range tests {
		t.Run(string(tt.profile), func(t *testing.T) {
			for _, withStore := range []bool{true, false} {
				t.Run(fmt.Sprintf("store=%t", withStore), func(t *testing.T) {
					comp, reqs := createTestComponent(t)
					prof := profile.DefaultProfile(t, tt.profile)
					require.Nil(t, prof.Commands.GetStartup)
					comp.profiles = profile.Map{tt.profile: prof}
					reqs.connFactory.conn.OutputMap[prof.Commands.GetRunning.Command] = ok(tt.output)
					if !withStore {
						comp.store = nil
					}
					device := createTestDevice()
					device.Profile = string(tt.profile)
					require.NoError(t, comp.RegisterDevice(device))

					reqs.sender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return().Times(2)
					reqs.sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
					reqs.sender.On("Count", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
					reqs.sender.On("Commit").Return()

					require.NoError(t, comp.ReportConfig(t.Context(), device.DeviceID(), reqs.sender))

					payload := findEventPlatformEventPayload(t, reqs.sender, eventplatform.EventTypeNetworkConfigManagement)
					require.Len(t, payload.Configs, 1)
					assert.Equal(t, types.RUNNING, payload.Configs[0].ConfigType)
					assert.Equal(t, string(tt.profile), payload.Configs[0].ConfigProfile)
					assert.Contains(t, payload.Configs[0].Content, "test-device")
					assert.NotEmpty(t, payload.Configs[0].ConfigHash)
					if withStore {
						assert.Len(t, payload.Inventories, 1)
						assert.NotEmpty(t, payload.Configs[0].ID)
					} else {
						assert.Empty(t, payload.Inventories)
					}
					dc, err := comp.devices.Get(device.DeviceID())
					require.NoError(t, err)
					assert.Equal(t, reqs.clock.Now(), dc.lastReportTime)
					reqs.sender.AssertNotCalled(t, "Count", "datadog.ncm.check_failure", mock.Anything, mock.Anything, mock.Anything)
					reqs.sender.AssertExpectations(t)
				})
			}
		})
	}
}

func TestCheck_Run_StartupConfigRetrievalFailure(t *testing.T) {
	comp, reqs := createTestComponent(t)
	reqs.connFactory.conn.OutputMap["show startup-config"] = fail("startup config command failed")
	device := createTestDevice()
	require.NoError(t, comp.RegisterDevice(device))

	reqs.sender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return().Times(2)
	reqs.sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	reqs.sender.On("Count", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	reqs.sender.On("Commit").Return()

	err := comp.ReportConfig(t.Context(), device.DeviceID(), reqs.sender)
	require.ErrorContains(t, err, "failed to retrieve startup config")
	payload := findEventPlatformEventPayload(t, reqs.sender, eventplatform.EventTypeNetworkConfigManagement)
	require.Len(t, payload.Configs, 1)
	assert.Equal(t, types.RUNNING, payload.Configs[0].ConfigType)
	assert.Equal(t, runningOutput, payload.Configs[0].Content)
	reqs.sender.AssertMetricTaggedWith(t, "Count", "datadog.ncm.check_failure", []string{"error:config_retrieval_failed"})
	reqs.sender.AssertExpectations(t)
}

func TestCheck_Run_ConnectionFailure(t *testing.T) {
	comp, reqs := createTestComponent(t)
	reqs.connFactory.connectionError = errors.New("connection refused")

	device := createTestDevice()
	err := comp.RegisterDevice(device)
	assert.NoError(t, err)

	reqs.sender.On("Count", "datadog.ncm.check_failure", 1.0, "test-agent-host", mock.Anything).Return()
	reqs.sender.On("Commit").Return()

	err = comp.ReportConfig(t.Context(), device.DeviceID(), reqs.sender)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "connection refused")
	reqs.sender.AssertCalled(t, "Count", "datadog.ncm.check_failure", 1.0, "test-agent-host", mock.MatchedBy(func(tags []string) bool {
		return assert.Contains(t, tags, "error:device_unreachable")
	}))
	reqs.sender.AssertCalled(t, "Commit")
}

func TestCheck_Run_ConfigRetrievalFailure_NoProfileMatch(t *testing.T) {
	comp, reqs := createTestComponent(t)

	device := createTestDevice()
	device.Profile = ""
	err := comp.RegisterDevice(device)
	assert.NoError(t, err)
	dc, err := comp.devices.Get(device.DeviceID())
	assert.NoError(t, err)
	assert.Nil(t, dc.profile)

	reqs.sender.On("Count", "datadog.ncm.check_failure", 1.0, "test-agent-host", mock.Anything).Return()
	reqs.sender.On("Commit").Return()

	err = comp.ReportConfig(t.Context(), device.DeviceID(), reqs.sender)
	assert.ErrorContains(t, err, "no matching NCM profile for device default:10.0.0.1")
	assert.Nil(t, dc.profile)
	assert.True(t, reqs.connFactory.conn.Closed, "Remote client should be closed even on failure")
	reqs.sender.AssertCalled(t, "Count", "datadog.ncm.check_failure", 1.0, "test-agent-host", mock.MatchedBy(func(tags []string) bool {
		return assert.Contains(t, tags, "error:no_profile")
	}))
	reqs.sender.AssertCalled(t, "Commit")
}

func TestCheck_Run_CachedNoProfileFailure_ReportsFailure(t *testing.T) {
	comp, reqs := createTestComponent(t)

	device := createTestDevice()
	device.Profile = ""
	err := comp.RegisterDevice(device)
	assert.NoError(t, err)
	dc, err := comp.devices.Get(device.DeviceID())
	assert.NoError(t, err)

	dc.noMatchingProfileUntil = reqs.clock.Now().Add(time.Hour)

	reqs.sender.On("Count", "datadog.ncm.check_failure", 1.0, "test-agent-host", mock.Anything).Return()
	reqs.sender.On("Commit").Return()

	err = comp.ReportConfig(t.Context(), device.DeviceID(), reqs.sender)
	assert.ErrorContains(t, err, "no matching NCM profile for device default:10.0.0.1")
	assert.False(t, reqs.connFactory.conn.Opened, "no connection should be attempted once no profile has matched")
	reqs.sender.AssertCalled(t, "Count", "datadog.ncm.check_failure", 1.0, "test-agent-host", mock.MatchedBy(func(tags []string) bool {
		return assert.Contains(t, tags, "error:no_profile")
	}))
	reqs.sender.AssertCalled(t, "Commit")
}

func TestCheck_Run_CachedNoProfileFailure_ExpiresAndRetries(t *testing.T) {
	comp, reqs := createTestComponent(t)

	device := createTestDevice()
	device.Profile = ""
	assert.NoError(t, comp.RegisterDevice(device))
	dc, err := comp.devices.Get(device.DeviceID())
	assert.NoError(t, err)
	dc.noMatchingProfileUntil = reqs.clock.Now().Add(time.Hour)

	reqs.sender.On("Count", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	reqs.sender.On("Commit").Return()

	err = comp.ReportConfig(t.Context(), device.DeviceID(), reqs.sender)
	assert.ErrorContains(t, err, "no matching NCM profile")
	assert.False(t, reqs.connFactory.conn.Opened, "cached miss should not connect")

	reqs.clock.Add(time.Hour + time.Second)
	_ = comp.ReportConfig(t.Context(), device.DeviceID(), reqs.sender)
	assert.True(t, reqs.connFactory.conn.Opened, "expired cache should trigger a new profile search")
}

func TestFindMatchingProfile_RetryableErrorNotDefinitive(t *testing.T) {
	comp, reqs := createTestComponent(t)
	conn := &retryableVerifyConn{MockConnection: reqs.connFactory.conn}
	_, ok, retryErr := comp.findMatchingProfile(t.Context(), conn)
	assert.False(t, ok)
	assert.Error(t, retryErr)
}

// retryableVerifyConn fails every Verify with a connectivity error.
type retryableVerifyConn struct{ *MockConnection }

func (c *retryableVerifyConn) Verify(_ context.Context) error {
	return types.WrapErrorf(types.ErrCannotConnect, "connection lost")
}

func TestCheck_Run_MultipleNonBlockingErrors_CountsOnce(t *testing.T) {
	comp, reqs := createTestComponent(t)
	reqs.connFactory.conn.OutputMap["show running-config"] = fail("running config command failed")
	reqs.connFactory.conn.OutputMap["show startup-config"] = fail("startup config command failed")

	device := createTestDevice()
	err := comp.RegisterDevice(device)
	assert.NoError(t, err)

	mockSender := reqs.sender
	mockSender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return()
	mockSender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("Count", "datadog.ncm.check_failure", 1.0, "test-agent-host", mock.Anything).Return()
	mockSender.On("Commit").Return()

	err = comp.ReportConfig(t.Context(), device.DeviceID(), reqs.sender)
	assert.Error(t, err)

	mockSender.AssertNumberOfCalls(t, "Count", 1)
	mockSender.AssertCalled(t, "Count", "datadog.ncm.check_failure", 1.0, "test-agent-host", mock.MatchedBy(func(tags []string) bool {
		errorTags := 0
		for _, tag := range tags {
			if strings.HasPrefix(tag, "error:") {
				errorTags++
			}
		}
		return assert.Contains(t, tags, "error:config_retrieval_failed") && assert.Equal(t, 1, errorTags)
	}))
}

func TestCheck_Run_NoStartupCommand_NoFailure(t *testing.T) {
	comp, reqs := createTestComponent(t)
	device := createTestDevice()
	require.NoError(t, comp.RegisterDevice(device))
	dc, err := comp.devices.Get(device.DeviceID())
	require.NoError(t, err)
	noStartup := *dc.profile
	noStartup.Commands.GetStartup = nil
	dc.profile = &noStartup

	mockSender := reqs.sender
	mockSender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return()
	mockSender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("Count", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("Commit").Return()

	require.NoError(t, comp.ReportConfig(t.Context(), device.DeviceID(), reqs.sender))
	mockSender.AssertNotCalled(t, "Count", "datadog.ncm.check_failure", mock.Anything, mock.Anything, mock.Anything)

	// Only the running config should have been sent.
	payload := findEventPlatformEventPayload(t, mockSender, eventplatform.EventTypeNetworkConfigManagement)
	require.Len(t, payload.Configs, 1)
	assert.Equal(t, types.RUNNING, payload.Configs[0].ConfigType)
}

func TestRetrieveAndStoreBothConfigs_StartupErrors(t *testing.T) {
	setup := func(t *testing.T) (*DeviceContext, *MockConnection) {
		comp, reqs := createTestComponent(t)
		device := createTestDevice()
		require.NoError(t, comp.RegisterDevice(device))
		dc, err := comp.devices.Get(device.DeviceID())
		require.NoError(t, err)
		reqs.connFactory.conn.SetProfile(dc.profile)
		return dc, reqs.connFactory.conn
	}

	t.Run("unsupported startup is skipped", func(t *testing.T) {
		dc, conn := setup(t)
		noStartup := *dc.profile
		noStartup.Commands.GetStartup = nil
		dc.profile = &noStartup
		conn.SetProfile(dc.profile)

		configs, _, errs := retrieveAndStoreBothConfigs(t.Context(), dc, conn, nil, nil)
		assert.Empty(t, errs)
		assert.Len(t, configs, 1)
	})

	t.Run("real startup error still fails", func(t *testing.T) {
		dc, conn := setup(t)
		conn.OutputMap["show startup-config"] = fail("startup config command failed")

		configs, _, errs := retrieveAndStoreBothConfigs(t.Context(), dc, conn, nil, nil)
		assert.Len(t, configs, 1)
		require.Len(t, errs, 1)
		var re types.RollbackError
		require.ErrorAs(t, errs[0], &re)
		assert.Equal(t, types.ErrConfigRetrievalFailed, re.Type())
	})
}

func TestCheck_Run_ConfigRetrievalFailure_BadProfile(t *testing.T) {
	comp, reqs := createTestComponent(t)
	device := createTestDevice()
	device.Profile = "not-a-profile"
	err := comp.RegisterDevice(device)
	assert.ErrorContains(t, err, "nonexistent NCM profile \"not-a-profile\" specified for device default:10.0.0.1")

	err = comp.ReportConfig(t.Context(), device.DeviceID(), reqs.sender)
	assert.ErrorContains(t, err, "unknown device", "Device should not be registered if profile lookup failed.")
	assert.False(t, reqs.connFactory.conn.Opened, "Remote client should not be opened if config is faulty")
}

func TestCheck_Run_ProfileMatch(t *testing.T) {
	comp, reqs := createTestComponent(t)
	reqs.connFactory.conn.OutputMap["show system"] = ok("OS: System P2.1")
	device := createTestDevice()
	device.Profile = ""
	err := comp.RegisterDevice(device)
	assert.NoError(t, err)
	dc, err := comp.devices.Get(device.DeviceID())
	assert.NoError(t, err)
	assert.Nil(t, dc.profile)

	mockSender := reqs.sender
	// Set up mock sender expectations
	mockSender.On("EventPlatformEvent", mock.Anything, mock.Anything).Return().Times(2)
	mockSender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("Count", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	mockSender.On("Commit").Return()

	err = comp.ReportConfig(t.Context(), device.DeviceID(), reqs.sender)
	assert.NoError(t, err)
	assert.True(t, reqs.connFactory.conn.Closed)

	if assert.NotNil(t, dc.profile) {
		assert.Equal(t, "p2", string(dc.profile.Name), "Device profile should be detected as p2")
	}

	t.Run("reloading config resets detected profile", func(t *testing.T) {
		err := comp.RegisterDevice(device)
		assert.NoError(t, err)
		assert.Nil(t, dc.profile)
	})
}

func TestCheck_FindMatchingProfile(t *testing.T) {
	comp, reqs := createTestComponent(t)
	reqs.connFactory.conn.OutputMap["show system"] = ok("OS: System P2.1")
	device := createTestDevice()
	err := comp.RegisterDevice(device)
	assert.NoError(t, err)

	conn, err := reqs.connFactory.Connect(t.Context(), device)
	require.NoError(t, err)

	// Run the profile matching function
	actual, ok, _ := comp.findMatchingProfile(t.Context(), conn)
	assert.True(t, ok)
	if assert.NotNil(t, actual) {
		assert.Equal(t, "p2", string(actual.Name))
	}
}

func TestCheck_FindMatchingProfile_Failure(t *testing.T) {
	comp, reqs := createTestComponent(t)
	reqs.connFactory.conn.OutputMap["show running-config"] = fail("command execution failed")
	device := createTestDevice()
	err := comp.RegisterDevice(device)
	assert.NoError(t, err)

	// Remove the version command for the test to fail
	conn, err := reqs.connFactory.Connect(t.Context(), device)
	require.NoError(t, err)

	// Run the profile matching function
	_, ok, retryErr := comp.findMatchingProfile(t.Context(), conn)
	assert.False(t, ok)
	assert.NoError(t, retryErr, "a non-matching device is a definitive miss")
}

func TestRetrieveConfig_HashWithoutStore(t *testing.T) {
	retrieve := func(secret string) *report.NetworkDeviceConfig {
		conn := newMockConnection()
		conn.Profile = profile.TestProfiles["p2"]
		conn.OutputMap["show running-config"] = ok("Building configuration...\nusername admin secret 5 " + secret)
		dc := NewDeviceContext(createTestDevice(), conn.Profile)
		conf, stored, err := retrieveAndStoreConfig(t.Context(), dc, conn, nil, types.RUNNING, nil)
		require.NoError(t, err)
		assert.False(t, stored)
		return conf
	}

	a := retrieve("hunter2")
	b := retrieve("BETTERhunter2!")
	assert.Equal(t, a.Content, b.Content, "redacted content should be identical")
	assert.NotEmpty(t, a.ConfigHash)
	assert.NotEqual(t, a.ConfigHash, b.ConfigHash, "hash must reflect redacted values")
}

// countingConn is a Connection that counts how often it is closed.
type countingConn struct {
	ncmremote.Connection
	closes atomic.Int32
}

func (c *countingConn) Close() error {
	c.closes.Add(1)
	return nil
}

func TestCloseOnDone_ClosesWhenContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &countingConn{}
		ctx, cancel := context.WithCancel(t.Context())
		conn := newCloseOnDone(ctx, inner)
		synctest.Wait()
		assert.Zero(t, inner.closes.Load(), "connection closed before ctx ended")

		cancel()
		synctest.Wait()
		assert.EqualValues(t, 1, inner.closes.Load())

		// A later Close doesn't close the connection again.
		assert.NoError(t, conn.Close())
		assert.EqualValues(t, 1, inner.closes.Load())
	})
}

func TestCloseOnDone_CloseBeforeContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &countingConn{}
		ctx, cancel := context.WithCancel(t.Context())
		conn := newCloseOnDone(ctx, inner)
		assert.NoError(t, conn.Close())
		assert.NoError(t, conn.Close())
		cancel()
		synctest.Wait()
		assert.EqualValues(t, 1, inner.closes.Load())
	})
}

func TestRollbackConfig_HasDeadline(t *testing.T) {
	comp, reqs := createTestComponent(t)
	device := createTestDevice()
	require.NoError(t, comp.RegisterDevice(device))
	raw := "interface GigabitEthernet0/1"
	version, _, err := reqs.store.StoreConfig(device.DeviceID(), types.RUNNING, raw, ncmstore.HashConfig(raw))
	require.NoError(t, err)

	start := time.Now()
	_, rberr := comp.RollbackConfig(t.Context(), device.DeviceID(), version, ncmstore.HashConfig(raw))
	// The mock connection can't push, so the rollback fails after connecting.
	require.Error(t, rberr)
	require.NotNil(t, reqs.connFactory.conn.PushCtx, "rollback should have tried to push")
	deadline, ok := reqs.connFactory.conn.PushCtx.Deadline()
	require.True(t, ok, "rollback should run with a deadline")
	assert.WithinDuration(t, start.Add(rollbackTimeout), deadline, time.Minute)
	assert.True(t, reqs.connFactory.conn.Closed)
}
