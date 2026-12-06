// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package stats

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	haagentmock "github.com/DataDog/datadog-agent/comp/haagent/mock"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

// withoutCheckIDEnv makes the test binary register the execution time gauges without
// check_id. TestExecutionTimeWithoutCheckID sets it on a child process, because the label set
// can only be chosen once per process.
const withoutCheckIDEnv = "STATS_TEST_WITHOUT_CHECK_ID"

func TestMain(m *testing.M) {
	// The execution time gauges' label set is fixed on first use, so pin it before any test
	// creates Stats. Unless running as the child of TestExecutionTimeWithoutCheckID, the tests
	// assert on the check_id-tagged series.
	initExecutionTimeTelemetryWith(os.Getenv(withoutCheckIDEnv) == "")
	os.Exit(m.Run())
}

// Mock Check implementation used for testing
type mockCheck struct {
	cfgSource   string
	loaderName  string
	id          checkid.ID
	stringVal   string
	version     string
	interval    time.Duration
	haSupported bool
}

// Mock Check interface implementation
func (mc *mockCheck) ConfigSource() string    { return mc.cfgSource }
func (mc *mockCheck) ConfigProvider() string  { return "" }
func (mc *mockCheck) Loader() string          { return mc.loaderName }
func (mc *mockCheck) ID() checkid.ID          { return mc.id }
func (mc *mockCheck) String() string          { return mc.stringVal }
func (mc *mockCheck) Version() string         { return mc.version }
func (mc *mockCheck) Interval() time.Duration { return mc.interval }
func (mc *mockCheck) IsHASupported() bool     { return mc.haSupported }

func newMockCheck() StatsCheck {
	return &mockCheck{
		cfgSource:   "checkConfigSrc",
		id:          "checkID",
		stringVal:   "checkString",
		loaderName:  "mockLoader",
		version:     "checkVersion",
		interval:    15 * time.Second,
		haSupported: false,
	}
}

func newMockCheckWithInterval(interval time.Duration) StatsCheck {
	return &mockCheck{
		cfgSource:   "checkConfigSrc",
		id:          "checkID",
		stringVal:   "checkString",
		loaderName:  "mockloader",
		version:     "checkVersion",
		interval:    interval,
		haSupported: false,
	}
}

func getTelemetryData() (string, error) {
	req, err := http.NewRequest("GET", "/", nil)
	if err != nil {
		return "", err
	}

	rec := httptest.NewRecorder()
	telemetryimpl.GetCompatComponent().Handler().ServeHTTP(rec, req)

	return rec.Body.String(), nil
}

func TestNewStats(t *testing.T) {
	stats := NewStats(newMockCheck())

	assert.Equal(t, stats.CheckID, checkid.ID("checkID"))
	assert.Equal(t, stats.CheckName, "checkString")
	assert.Equal(t, stats.CheckLoader, "mockLoader")
	assert.Equal(t, stats.CheckVersion, "checkVersion")
	assert.Equal(t, stats.CheckVersion, "checkVersion")
	assert.Equal(t, stats.CheckConfigSource, "checkConfigSrc")
	assert.Equal(t, stats.Interval, 15*time.Second)
	assert.Equal(t, stats.HASupported, false)
}

func TestNewStatsStateTelemetryInitialized(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("telemetry.checks", []string{"*"})

	NewStats(newMockCheck())

	tlmData, err := getTelemetryData()
	require.NoError(t, err)

	assert.Contains(
		t,
		tlmData,
		"checks__runs{check_name=\"checkString\",state=\"fail\"} 0",
	)
	assert.Contains(
		t,
		tlmData,
		"checks__runs{check_name=\"checkString\",state=\"ok\"} 0",
	)
}

func TestFirstExecutionTimeMetric(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("telemetry.checks", []string{"*"})

	stats := NewStats(newMockCheck())
	haagent := haagentmock.NewMockHaAgent()

	stats.Add(100*time.Millisecond, nil, []error{}, SenderStats{}, haagent)

	tlmData, err := getTelemetryData()
	require.NoError(t, err)
	// first run goes only to checks.first_execution_time
	assert.Contains(t, tlmData,
		`checks__first_execution_time{check_id="checkID",check_loader="mockLoader",check_name="checkString"} 100`,
	)
	assert.NotContains(t, tlmData, `checks__execution_time{check_id="checkID",check_loader="mockLoader",check_name="checkString"}`)

	stats.Add(50*time.Millisecond, nil, []error{}, SenderStats{}, haagent)

	tlmData, err = getTelemetryData()
	require.NoError(t, err)
	// subsequent runs go only to checks.execution_time, first_execution_time stays frozen
	assert.Contains(t, tlmData,
		`checks__execution_time{check_id="checkID",check_loader="mockLoader",check_name="checkString"} 50`,
	)
	assert.Contains(t, tlmData,
		`checks__first_execution_time{check_id="checkID",check_loader="mockLoader",check_name="checkString"} 100`,
	)
}

func TestRemoveTelemetry(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("telemetry.checks", []string{"*"})

	stats := NewStats(newMockCheck())
	haagent := haagentmock.NewMockHaAgent()

	stats.Add(100*time.Millisecond, nil, []error{}, SenderStats{}, haagent)
	stats.Add(50*time.Millisecond, nil, []error{}, SenderStats{}, haagent)

	stats.RemoveTelemetry()

	tlmData, err := getTelemetryData()
	require.NoError(t, err)
	assert.NotContains(t, tlmData, `checks__execution_time{check_id="checkID",check_loader="mockLoader",check_name="checkString"}`)
	assert.NotContains(t, tlmData, `checks__first_execution_time{check_id="checkID",check_loader="mockLoader",check_name="checkString"}`)
	// series tagged only by check_name are shared across instances and must survive
	assert.Contains(t, tlmData, `checks__runs{check_name="checkString",state="ok"}`)
}

func TestCheckIDTagValue(t *testing.T) {
	for id, want := range map[checkid.ID]string{
		"redisdb:806f0e6954df9d75":                        "806f0e6954df9d75",
		"openmetrics:datadog.agent:483e10f8240862f5":      "483e10f8240862f5",
		"postgres:prod:payments:db:0123456789abcdef":      "0123456789abcdef",
		"kubernetes_state_core:9103e3e11e2837aa":          "9103e3e11e2837aa",
		"kubelet":                                         "kubelet",
		"APM_AGENT":                                       "APM_AGENT",
		"custom_name_with:colon_in_name:fedcba9876543210": "fedcba9876543210",
		// shadow checks (check.ShadowID) keep their suffix so they don't collide
		"redisdb:806f0e6954df9d75:shadow":                   "806f0e6954df9d75:shadow",
		"openmetrics:datadog.agent:483e10f8240862f5:shadow": "483e10f8240862f5:shadow",
		"kubelet:shadow": "kubelet:shadow",
	} {
		assert.Equal(t, want, checkIDTagValue(id), string(id))
	}
}

// The check_id tag must not carry the instance's configured name or namespace, and removal must
// use the same value as publication.
func TestCheckIDTagOmitsInstanceName(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("telemetry.checks", []string{"*"})

	stats := NewStats(&mockCheck{
		id:         "namedcheck:prod-payments-db:483e10f8240862f5",
		stringVal:  "namedcheck",
		loaderName: "mockLoader",
		interval:   15 * time.Second,
	})
	haagent := haagentmock.NewMockHaAgent()
	stats.Add(100*time.Millisecond, nil, []error{}, SenderStats{}, haagent)
	stats.Add(50*time.Millisecond, nil, []error{}, SenderStats{}, haagent)

	tlmData, err := getTelemetryData()
	require.NoError(t, err)
	assert.Contains(t, tlmData,
		`checks__execution_time{check_id="483e10f8240862f5",check_loader="mockLoader",check_name="namedcheck"} 50`)
	assert.NotContains(t, tlmData, "prod-payments-db")

	stats.RemoveTelemetry()

	tlmData, err = getTelemetryData()
	require.NoError(t, err)
	assert.NotContains(t, tlmData, `check_id="483e10f8240862f5"`)
}

func TestRemoveTelemetryNoopWithoutCheckID(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("telemetry.checks", []string{"*"})

	stats := NewStats(newMockCheck())
	stats.Add(100*time.Millisecond, nil, []error{}, SenderStats{}, haagentmock.NewMockHaAgent())

	// without check_id the series is shared by every instance of the check, so stopping one
	// instance must not delete it
	tlmTagCheckID = false
	t.Cleanup(func() { tlmTagCheckID = true })
	stats.RemoveTelemetry()

	tlmData, err := getTelemetryData()
	require.NoError(t, err)
	assert.Contains(t, tlmData, `checks__first_execution_time{check_id="checkID",check_loader="mockLoader",check_name="checkString"} 100`)
}

func TestExecutionTimeWithoutCheckID(t *testing.T) {
	if os.Getenv(withoutCheckIDEnv) == "" {
		// Re-run only this test in a child process whose gauges are registered without check_id.
		cmd := exec.Command(os.Args[0], "-test.run=^TestExecutionTimeWithoutCheckID$", "-test.v")
		cmd.Env = append(os.Environ(), withoutCheckIDEnv+"=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		// guard against the child matching no test and exiting 0
		require.Contains(t, string(out), "--- PASS: TestExecutionTimeWithoutCheckID", string(out))
		return
	}

	mockConfig := configmock.New(t)
	mockConfig.SetInTest("telemetry.checks", []string{"*"})

	stats := NewStats(newMockCheck())
	haagent := haagentmock.NewMockHaAgent()
	stats.Add(100*time.Millisecond, nil, []error{}, SenderStats{}, haagent)
	stats.Add(50*time.Millisecond, nil, []error{}, SenderStats{}, haagent)

	tlmData, err := getTelemetryData()
	require.NoError(t, err)
	assert.Contains(t, tlmData, `checks__first_execution_time{check_loader="mockLoader",check_name="checkString"} 100`)
	assert.Contains(t, tlmData, `checks__execution_time{check_loader="mockLoader",check_name="checkString"} 50`)
	assert.NotContains(t, tlmData, `check_id=`)
}

func TestExecutionTimeTagsWithoutCheckID(t *testing.T) {
	stats := NewStats(newMockCheck())

	assert.Equal(t, []string{"check_name", "check_loader"}, executionTimeTagNames(false))
	assert.Equal(t, []string{"checkString", "mockLoader"}, stats.executionTimeTagValues(false))
	assert.Equal(t, []string{"check_name", "check_loader", "check_id"}, executionTimeTagNames(true))
	assert.Equal(t, []string{"checkString", "mockLoader", "checkID"}, stats.executionTimeTagValues(true))
}

func TestTranslateEventPlatformEventTypes(t *testing.T) {
	original := map[string]interface{}{
		"EventPlatformEvents": map[string]interface{}{
			"dbm-samples":  12,
			"genresources": 56,
			"unknown-type": 34,
		},
		"EventPlatformEventsErrors": map[string]interface{}{
			"dbm-samples":  12,
			"genresources": 56,
			"unknown-type": 34,
		},
		"SomeOtherKey": map[string]interface{}{
			"dbm-samples":  12,
			"genresources": 56,
			"unknown-type": 34,
		},
	}
	expected := map[string]interface{}{
		"EventPlatformEvents": map[string]interface{}{
			"Database Monitoring Query Samples": 12,
			"Generic Resources":                 56,
			"unknown-type":                      34,
		},
		"EventPlatformEventsErrors": map[string]interface{}{
			"Database Monitoring Query Samples": 12,
			"Generic Resources":                 56,
			"unknown-type":                      34,
		},
		"SomeOtherKey": map[string]interface{}{
			"dbm-samples":  12,
			"genresources": 56,
			"unknown-type": 34,
		},
	}
	result, err := TranslateEventPlatformEventTypes(original)
	assert.NoError(t, err)
	assert.True(t, assert.ObjectsAreEqual(expected, result))
	assert.EqualValues(t, expected, result)
}

// TestStatsCloneConcurrent reproduces the scenario that raced in production: something
// reading a *Stats (e.g. via GetCheckStats()) while Add()/SetStateCancelling() run
// concurrently on the same instance. Run with -race.
func TestStatsCloneConcurrent(_ *testing.T) {
	stats := NewStats(newMockCheck())
	haagent := haagentmock.NewMockHaAgent()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1000 {
			stats.Add(time.Millisecond, nil, []error{}, SenderStats{}, haagent)
			stats.SetStateCancelling()
		}
	}()
	for range 1000 {
		stats.Clone()
	}
	<-done
}
