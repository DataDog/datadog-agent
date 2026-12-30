// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build test

package storeimpl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	healthplatformpayload "github.com/DataDog/agent-payload/v5/healthplatform"

	"github.com/DataDog/datadog-agent/comp/core/config"
	flarebuilder "github.com/DataDog/datadog-agent/comp/core/flare/builder"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issueregistry/utils/selfident"
	storedef "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
)

// memPersistence stores state in memory, replacing disk I/O in unit tests.
type memPersistence struct {
	mu        sync.Mutex
	state     *PersistedState
	loadErr   error
	loadCalls int
	saveCalls int
}

func (m *memPersistence) load(context.Context) (*PersistedState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadCalls++
	return m.state, m.loadErr
}

func (m *memPersistence) save(state *PersistedState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state = state
	m.saveCalls++
	return nil
}

func (m *memPersistence) saved() (*PersistedState, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state, m.saveCalls
}

// blockingPersistence holds every save until release is closed, standing in
// for a slow or hung disk.
type blockingPersistence struct {
	memPersistence
	entered chan struct{}
	release chan struct{}
}

func (b *blockingPersistence) save(state *PersistedState) error {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-b.release
	return b.memPersistence.save(state)
}

// mockHostname implements hostnameinterface.Component in tests.
type mockHostname struct{ name string }

func (m *mockHostname) Get(_ context.Context) (string, error) { return m.name, nil }
func (m *mockHostname) GetSafe(_ context.Context) string      { return m.name }
func (m *mockHostname) GetWithProvider(_ context.Context) (hostnameinterface.Data, error) {
	return hostnameinterface.Data{Hostname: m.name, Provider: "mock"}, nil
}

var _ hostnameinterface.Component = (*mockHostname)(nil)

// mockFlareBuilder captures AddFile calls; stubs the rest of the interface.
type mockFlareBuilder struct {
	mu    sync.Mutex
	files map[string][]byte
}

func newMockFlareBuilder() *mockFlareBuilder {
	return &mockFlareBuilder{files: make(map[string][]byte)}
}
func (f *mockFlareBuilder) get(name string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.files[name]
	return d, ok
}
func (f *mockFlareBuilder) AddFile(name string, content []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[name] = content
	return nil
}
func (f *mockFlareBuilder) AddFileWithoutScrubbing(name string, content []byte) error {
	return f.AddFile(name, content)
}
func (f *mockFlareBuilder) AddFileFromFunc(name string, cb func() ([]byte, error)) error {
	b, err := cb()
	if err != nil {
		return err
	}
	return f.AddFile(name, b)
}
func (f *mockFlareBuilder) IsLocal() bool                                    { return false }
func (f *mockFlareBuilder) Logf(_ string, _ ...interface{}) error            { return nil }
func (f *mockFlareBuilder) CopyFile(_ string) error                          { return nil }
func (f *mockFlareBuilder) CopyFileTo(_, _ string) error                     { return nil }
func (f *mockFlareBuilder) CopyDirTo(_, _ string, _ func(string) bool) error { return nil }
func (f *mockFlareBuilder) CopyDirToWithoutScrubbing(_, _ string, _ func(string) bool) error {
	return nil
}
func (f *mockFlareBuilder) PrepareFilePath(_ string) (string, error) { return "", nil }
func (f *mockFlareBuilder) RegisterFilePerm(_ string)                {}
func (f *mockFlareBuilder) RegisterDirPerm(_ string)                 {}
func (f *mockFlareBuilder) GetFlareArgs() flarebuilder.FlareArgs     { return flarebuilder.FlareArgs{} }
func (f *mockFlareBuilder) Save() (string, error)                    { return "", nil }

var _ flarebuilder.FlareBuilder = (*mockFlareBuilder)(nil)

// newUnstartedTestStore returns a store whose worker isn't running yet:
// mutations queue up until it starts.
func newUnstartedTestStore(t *testing.T) *healthPlatformImpl {
	t.Helper()
	return newHealthPlatform(logmock.New(t), telemetrymock.New(t), &mockHostname{name: "test-host"},
		"agent", selfident.New(nil), &memPersistence{})
}

// startTestStore runs h's start hook and stops h when the test ends.
func startTestStore(t *testing.T, h *healthPlatformImpl) {
	t.Helper()
	require.NoError(t, h.start(t.Context()))
	t.Cleanup(func() { assert.NoError(t, h.stop(context.Background())) }) //nolint:usetesting
}

// newTestStore returns a started store.
func newTestStore(t *testing.T) *healthPlatformImpl {
	t.Helper()
	h := newUnstartedTestStore(t)
	startTestStore(t, h)
	return h
}

// resolveEveryActiveIssue resolves each issue the store holds as active, restored ones included.
func resolveEveryActiveIssue(t *testing.T, h *healthPlatformImpl) {
	t.Helper()
	h.issuesMux.RLock()
	var ids []string
	for id, persisted := range h.persistedIssues {
		if persisted != nil && persisted.State != IssueStateResolved {
			ids = append(ids, id)
		}
	}
	h.issuesMux.RUnlock()
	for _, id := range ids {
		require.NoError(t, h.ResolveIssue(id))
	}
}

// flush waits until the worker has applied every change made before it.
func flush(t *testing.T, h *healthPlatformImpl) {
	t.Helper()
	done := make(chan struct{})
	h.afterPendingApplied(func() { close(done) })
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not apply queued mutations")
	}
}

func TestNewComponentPersistence(t *testing.T) {
	tests := []struct {
		name                      string
		kubernetes, local, remote bool
		wantDisk, wantRemote      bool
	}{
		{name: "non-Kubernetes uses disk", wantDisk: true},
		{name: "non-Kubernetes ignores flags", local: true, remote: true, wantDisk: true},
		{name: "Kubernetes persistence disabled", kubernetes: true},
		{name: "Kubernetes local persistence", kubernetes: true, local: true, wantDisk: true},
		{name: "Kubernetes remote persistence", kubernetes: true, remote: true, wantRemote: true},
		{name: "remote takes precedence", kubernetes: true, local: true, remote: true, wantRemote: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("KUBERNETES_SERVICE_PORT", "")
			t.Setenv("KUBERNETES", "")
			if test.kubernetes {
				t.Setenv("KUBERNETES", "true")
			}
			cfg := config.NewMockWithOverrides(t, map[string]interface{}{
				"health_platform.enabled":                        true,
				"health_platform.persist_on_kubernetes":          test.local,
				"health_platform.persist_remotely_on_kubernetes": test.remote,
				"api_key":  "api-key",
				"run_path": t.TempDir(),
			})
			provided, err := NewComponent(Requires{
				Lifecycle:    compdef.NewTestLifecycle(t),
				Config:       cfg,
				Log:          logmock.New(t),
				Telemetry:    telemetrymock.New(t),
				RemoteIssues: &fakeRemoteIssueLoader{},
			})
			require.NoError(t, err)
			h := provided.Comp.(*healthPlatformImpl)
			if test.wantRemote {
				assert.IsType(t, &remotePersistence{}, h.persistence)
			} else if test.wantDisk {
				assert.IsType(t, &diskPersistence{}, h.persistence)
			} else {
				assert.IsType(t, &noopPersistence{}, h.persistence)
			}
		})
	}
}

func TestStartFailsOpenWhenPersistenceLoadFails(t *testing.T) {
	h := newUnstartedTestStore(t)
	persistence := &memPersistence{loadErr: assert.AnError}
	h.persistence = persistence

	startTestStore(t, h)
	assert.Equal(t, 1, persistence.loadCalls)
}

func TestReportIssueNil(t *testing.T) {
	h := newTestStore(t)
	err := h.ReportIssue(nil)
	assert.ErrorContains(t, err, "nil")
}

func TestReportIssueEmptyID(t *testing.T) {
	h := newTestStore(t)
	err := h.ReportIssue(&healthplatformpayload.Issue{Id: "", IssueName: "some-type"})
	assert.ErrorContains(t, err, "issue id")
}

func TestReportIssueEmptyName(t *testing.T) {
	h := newTestStore(t)
	err := h.ReportIssue(&healthplatformpayload.Issue{Id: "id-1", IssueName: ""})
	assert.ErrorContains(t, err, "issue name")
}

func TestReportIssueStoresProto(t *testing.T) {
	h := newTestStore(t)

	err := h.ReportIssue(&healthplatformpayload.Issue{
		Id:        "check-failure:mysql:abc",
		IssueName: "check-failure",
		IssueType: "check_failure",
		Title:     "Check 'mysql' Failed",
		Source:    "mysql",
		Severity:  healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_MEDIUM,
		Tags:      []string{"env:prod"},
	})
	require.NoError(t, err)
	flush(t, h)

	issue := h.GetIssue("check-failure:mysql:abc")
	require.NotNil(t, issue)
	assert.Equal(t, "check-failure:mysql:abc", issue.Id)
	assert.Equal(t, "mysql", issue.Source)
	assert.Equal(t, healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_MEDIUM, issue.Severity)
	assert.Contains(t, issue.Tags, "env:prod")
	assert.NotEmpty(t, issue.DetectedAt)
	assert.NotNil(t, issue.PersistedIssue)
	assert.Equal(t, "check_failure", issue.IssueType)
}

func TestReportIssueMinimalProto(t *testing.T) {
	h := newTestStore(t)

	err := h.ReportIssue(&healthplatformpayload.Issue{
		Id:        "custom:id-1",
		IssueName: "custom-type",
		Source:    "my-component",
	})
	require.NoError(t, err)
	flush(t, h)

	issue := h.GetIssue("custom:id-1")
	require.NotNil(t, issue)
	assert.Equal(t, "custom:id-1", issue.Id)
	assert.Equal(t, "my-component", issue.Source)
	assert.Equal(t, "custom-type", issue.IssueName)
}

// TestReportIssuePreservesIssueType guards that the store never overwrites or
// derives IssueType — the caller (module BuildIssue or a direct reporter) owns
// that value entirely, same as every other proto field.
func TestReportIssuePreservesIssueType(t *testing.T) {
	h := newTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{
		Id:        "id-1",
		IssueName: "Some Issue Name",
		IssueType: "custom_caller_chosen_type",
	}))
	flush(t, h)

	issue := h.GetIssue("id-1")
	require.NotNil(t, issue)
	assert.Equal(t, "custom_caller_chosen_type", issue.IssueType)
}

// TestReportIssueAllowsEmptyIssueType guards that an unset IssueType is not
// backfilled by the store — the backend, not the agent, owns any default
// derivation from IssueName.
func TestReportIssueAllowsEmptyIssueType(t *testing.T) {
	h := newTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{
		Id:        "id-2",
		IssueName: "Some Issue Name",
	}))
	flush(t, h)

	issue := h.GetIssue("id-2")
	require.NotNil(t, issue)
	assert.Empty(t, issue.IssueType)
}

func TestReportIssueStateTransition(t *testing.T) {
	h := newTestStore(t)
	issue := &healthplatformpayload.Issue{Id: "t:id", IssueName: "t"}

	require.NoError(t, h.ReportIssue(issue))
	flush(t, h)
	persisted := h.persistedIssues["t:id"]
	require.NotNil(t, persisted)
	assert.Equal(t, IssueStateActive, persisted.State)
	firstSeen := persisted.FirstSeen

	require.NoError(t, h.ReportIssue(issue))
	flush(t, h)
	persisted = h.persistedIssues["t:id"]
	assert.Equal(t, IssueStateActive, persisted.State)
	assert.Equal(t, firstSeen, persisted.FirstSeen, "FirstSeen must not change on re-report")
	assert.GreaterOrEqual(t, persisted.LastSeen, firstSeen)
}

func TestResolveIssueRemovesFromActive(t *testing.T) {
	h := newTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:id", IssueName: "t"}))
	flush(t, h) // applied, so that the resolution below doesn't fold into the report

	ch := make(chan *healthplatformpayload.Issue, 1)
	h.RegisterIssuesObserver(storedef.IssuesObserver{ResolvedCh: ch})

	h.ResolveIssue("t:id")
	flush(t, h)

	// Issue must be removed from the active set; resolved snapshot written to ResolvedCh.
	assert.Nil(t, h.GetIssue("t:id"), "issue must be removed from active set after ResolveIssue")
	got := receiveResolved(t, ch)
	require.NotNil(t, got.PersistedIssue)
	assert.Equal(t, IssueStateResolved, got.PersistedIssue.State)

	require.NotNil(t, h.persistedIssues["t:id"])
	assert.Equal(t, IssueStateResolved, h.persistedIssues["t:id"].State)
	assert.NotEmpty(t, h.persistedIssues["t:id"].ResolvedAt)
}

func TestResolveIssuePreservesIssueTypeAndCategory(t *testing.T) {
	h := newTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{
		Id: "t:id", IssueName: "t", IssueType: "custom_type", Category: "configuration",
	}))
	flush(t, h) // applied, so that the resolution below doesn't fold into the report

	ch := make(chan *healthplatformpayload.Issue, 1)
	h.RegisterIssuesObserver(storedef.IssuesObserver{ResolvedCh: ch})

	h.ResolveIssue("t:id")
	flush(t, h)

	got := receiveResolved(t, ch)
	assert.Equal(t, "custom_type", got.IssueType)
	assert.Equal(t, "configuration", got.Category)
}

func TestResolveIssueUnknownIDIsNoop(t *testing.T) {
	h := newTestStore(t)
	h.ResolveIssue("nonexistent") // must not panic or error
	flush(t, h)
}

func TestGetIssueNilForUnknown(t *testing.T) {
	h := newTestStore(t)
	assert.Nil(t, h.GetIssue("does-not-exist"))
}

func TestGetAllIssuesDeepCopy(t *testing.T) {
	h := newTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:id", IssueName: "t", Source: "orig"}))
	flush(t, h)

	_, issues := h.GetAllIssues()
	got := issues["t:id"]
	require.NotNil(t, got)

	// Mutating the returned value must not affect the in-store issue.
	originalSource := h.issues["t:id"].issue.Source
	got.Source = "hacked"
	assert.Equal(t, originalSource, h.issues["t:id"].issue.Source)
}

func TestMultiInstanceSameType(t *testing.T) {
	h := newTestStore(t)

	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "db-error:prod-1", IssueName: "db-error"}))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "db-error:prod-2", IssueName: "db-error"}))
	flush(t, h)

	count, issues := h.GetAllIssues()
	assert.Equal(t, 2, count)
	assert.Contains(t, issues, "db-error:prod-1")
	assert.Contains(t, issues, "db-error:prod-2")
}

func TestMultiTypeSameSource(t *testing.T) {
	h := newTestStore(t)

	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "a:id", IssueName: "type-a", Source: "mysrc"}))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "b:id", IssueName: "type-b", Source: "mysrc"}))
	flush(t, h)

	count, _ := h.GetAllIssues()
	assert.Equal(t, 2, count)
}

func TestPersistenceRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "issues.json")
	logger := logmock.New(t)

	h1 := newUnstartedTestStore(t)
	h1.persistence = newDiskPersistence(path, logger)
	require.NoError(t, h1.start(t.Context()))
	require.NoError(t, h1.ReportIssue(&healthplatformpayload.Issue{
		Id: "t:id", IssueName: "t", IssueType: "custom_type", Category: "configuration", Title: "Test Issue", Source: "test-src",
		Severity: healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_HIGH,
	}))
	// stop applies the queued report and saves it.
	require.NoError(t, h1.stop(t.Context()))
	firstSeen := h1.persistedIssues["t:id"].FirstSeen

	h2 := newUnstartedTestStore(t)
	h2.persistence = newDiskPersistence(path, logger)
	startTestStore(t, h2)

	// Detailed proto payload is not persisted — it is repopulated when the check re-runs.
	// What must survive is the lifecycle state so that storeIssue can correctly
	// resume firstSeen and state on the next ReportIssue call.
	persisted := h2.persistedIssues["t:id"]
	require.NotNil(t, persisted, "lifecycle state must survive persistence round-trip")
	assert.Equal(t, "t:id", persisted.IssueID)
	assert.Equal(t, "t", persisted.IssueType)
	assert.Equal(t, "custom_type", persisted.ProtoIssueType, "proto IssueType must survive persistence round-trip")
	assert.Equal(t, "configuration", persisted.Category)
	assert.Equal(t, firstSeen, persisted.FirstSeen)
	assert.Equal(t, IssueStateActive, persisted.State)
	// Severity survives too, so the restored issue counts under it before its check reports it again.
	high := healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_HIGH.String()
	assert.Equal(t, high, persisted.Severity, "severity must survive persistence round-trip")
	assert.Equal(t, 1.0, h2.metrics.activeIssues.WithValues("custom_type", high).Get())

	// Re-reporting the same issue picks up the persisted firstSeen.
	require.NoError(t, h2.ReportIssue(&healthplatformpayload.Issue{
		Id: "t:id", IssueName: "t", Category: "permissions", Title: "Test Issue", Source: "test-src",
	}))
	flush(t, h2)
	assert.Equal(t, firstSeen, h2.persistedIssues["t:id"].FirstSeen, "firstSeen must be preserved across restart")
	assert.Equal(t, IssueStateActive, h2.persistedIssues["t:id"].State)
	assert.Equal(t, "permissions", h2.persistedIssues["t:id"].Category, "category must reflect the latest report")
}

func TestLoadPersistedStatePreservesIssueTypeAndCategoryOnResolvedTombstone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "issues.json")
	logger := logmock.New(t)

	h1 := newUnstartedTestStore(t)
	h1.persistence = newDiskPersistence(path, logger)
	require.NoError(t, h1.start(t.Context()))
	require.NoError(t, h1.ReportIssue(&healthplatformpayload.Issue{
		Id: "t:id", IssueName: "t", IssueType: "custom_type", Category: "configuration",
	}))
	flush(t, h1) // applied, so that the resolution below doesn't fold into the report
	h1.ResolveIssue("t:id")
	require.NoError(t, h1.stop(t.Context()))

	h2 := newUnstartedTestStore(t)
	h2.persistence = newDiskPersistence(path, logger)
	ch := make(chan *healthplatformpayload.Issue, 1)
	h2.RegisterIssuesObserver(storedef.IssuesObserver{ResolvedCh: ch})
	require.NoError(t, h2.loadPersistedState(t.Context()))

	got := receiveResolved(t, ch)
	assert.Equal(t, "custom_type", got.IssueType)
	assert.Equal(t, "configuration", got.Category)
}

func TestPersistenceVersionMismatch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "issues.json")

	stale := map[string]interface{}{
		"version":    1,
		"updated_at": time.Now().Format(time.RFC3339),
		"issues": map[string]interface{}{
			"t:id": map[string]interface{}{
				"issue_type": "t",
				"state":      "active",
				"first_seen": time.Now().Format(time.RFC3339),
				"last_seen":  time.Now().Format(time.RFC3339),
			},
		},
	}
	data, err := json.Marshal(stale)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0644))

	h := newUnstartedTestStore(t)
	h.persistence = newDiskPersistence(path, logmock.New(t))
	require.NoError(t, h.loadPersistedState(t.Context()))

	// Stale version: store must start fresh.
	assert.Nil(t, h.GetIssue("t:id"))
	count, _ := h.GetAllIssues()
	assert.Equal(t, 0, count)
}

func TestResolvedTTLPruning(t *testing.T) {
	h := newTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:id", IssueName: "t"}))
	flush(t, h)

	// Back-date the resolved-at timestamp so it's older than the TTL.
	h.issuesMux.Lock()
	h.persistedIssues["t:id"].State = IssueStateResolved
	h.persistedIssues["t:id"].ResolvedAt = time.Now().Add(-25 * time.Hour).Format(time.RFC3339)
	h.issuesMux.Unlock()

	mem := h.persistence.(*memPersistence)
	require.NoError(t, h.saveToDisk())

	require.NotNil(t, mem.state)
	assert.NotContains(t, mem.state.Issues, "t:id",
		"resolved issue older than TTL must be pruned on save")
}

func TestIssueMetadataIsDerivedOnRead(t *testing.T) {
	h := newTestStore(t)
	var issue healthplatformpayload.Issue
	require.NoError(t, json.Unmarshal([]byte(`{"id":"t:1","issue_name":"t","extra":{
		"impact":"missing logs","deployment_id":"ds","cluster_id":"cluster","sources":[{"bytes":42}]}}`), &issue))
	require.NoError(t, h.ReportIssue(&issue))
	flush(t, h)

	_, all := h.GetAllIssues()
	for _, got := range []*healthplatformpayload.Issue{all[issue.Id], h.GetIssue(issue.Id)} {
		assert.Equal(t, "missing logs", got.GetImpact())
		require.Equal(t, issue.Extra.AsMap(), got.GetExtra().AsMap())
		require.Equal(t, map[string]any{"sources": []any{map[string]any{"bytes": float64(42)}}}, got.GetAttributes().AsMap())
		delete(got.GetAttributes().Fields["sources"].GetListValue().Values[0].GetStructValue().Fields, "bytes")
		assert.Equal(t, issue.Extra.AsMap(), got.Extra.AsMap())
		delete(got.Extra.Fields, "impact")
	}
	assert.Equal(t, issue.Extra.AsMap(), h.GetIssue(issue.Id).Extra.AsMap())
	h.issuesMux.RLock()
	defer h.issuesMux.RUnlock()
	stored := h.issues[issue.Id].issue
	assert.Nil(t, stored.Extra)
	assert.Empty(t, stored.Impact)
	assert.Nil(t, stored.Metadata)
}

func TestGetIssuesHTTPEndpoint(t *testing.T) {
	h := newTestStore(t)
	var issue healthplatformpayload.Issue
	require.NoError(t, json.Unmarshal([]byte(`{"id":"t:1","issue_name":"t","impact":"explicit",
		"extra":{"impact":"legacy","socket_path":"/sock"},"socket_access":{"paths":["/sock"]}}`), &issue))
	require.NoError(t, h.ReportIssue(&issue))
	var impactOnly healthplatformpayload.Issue
	require.NoError(t, json.Unmarshal([]byte(`{"id":"t:2","issue_name":"t","extra":{"impact":"only"}}`), &impactOnly))
	require.NoError(t, h.ReportIssue(&impactOnly))
	flush(t, h)
	got := h.GetIssue(issue.Id)
	require.Equal(t, []string{"/sock"}, got.GetSocketAccess().GetPaths())
	got.GetSocketAccess().Paths[0] = "mutated"

	req := httptest.NewRequest(http.MethodGet, "/health-platform/issues", nil)
	rec := httptest.NewRecorder()
	h.getIssuesHandler(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.Contains(t, rec.Body.String(), `"socket_access"`)
	assert.NotContains(t, rec.Body.String(), `"Metadata"`)

	var body struct {
		Count  int                                     `json:"count"`
		Issues map[string]*healthplatformpayload.Issue `json:"issues"`
	}
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&body))
	assert.Equal(t, 2, body.Count)
	assert.Equal(t, "explicit", body.Issues["t:1"].GetImpact())
	assert.Equal(t, issue.Extra.AsMap(), body.Issues["t:1"].GetExtra().AsMap())
	assert.Equal(t, []string{"/sock"}, body.Issues["t:1"].GetSocketAccess().GetPaths())
	assert.Equal(t, "only", body.Issues["t:2"].GetImpact())
	assert.Nil(t, body.Issues["t:2"].GetMetadata())
}

func TestFillFlareSkipsWhenEmpty(t *testing.T) {
	h := newTestStore(t)
	fb := newMockFlareBuilder()
	require.NoError(t, h.fillFlare(t.Context(), fb))
	_, written := fb.get("health-platform-issues.json")
	assert.False(t, written, "fillFlare must not write a file when the store is empty")
}

func TestFillFlareWritesWhenNonEmpty(t *testing.T) {
	h := newTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{
		Id: "t:id", IssueName: "t",
		Metadata: &healthplatformpayload.Issue_AutodiscoveryError{AutodiscoveryError: &healthplatformpayload.AutodiscoveryError{EntityName: "pod"}},
	}))
	flush(t, h)

	fb := newMockFlareBuilder()
	require.NoError(t, h.fillFlare(t.Context(), fb))

	data, written := fb.get("health-platform-issues.json")
	require.True(t, written, "fillFlare must write a file when the store has issues")
	var report healthplatformpayload.HealthReport
	require.NoError(t, json.Unmarshal(data, &report))
	assert.Equal(t, h.HostInfo("test-host"), report.Host)
	assert.Equal(t, "pod", report.Issues["t:id"].GetAutodiscoveryError().GetEntityName())
}

func TestGetActiveIssueIDsByIssueName(t *testing.T) {
	h := newTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t"}))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:2", IssueName: "t"}))
	flush(t, h)

	ids := h.GetActiveIssueIDsByIssueName("t")
	assert.ElementsMatch(t, []string{"t:1", "t:2"}, ids)

	h.ResolveIssue("t:1")
	flush(t, h)
	ids = h.GetActiveIssueIDsByIssueName("t")
	assert.ElementsMatch(t, []string{"t:2"}, ids)
}

// receiveResolved waits for the next tombstone an observer receives.
func receiveResolved(t *testing.T, ch <-chan *healthplatformpayload.Issue) *healthplatformpayload.Issue {
	t.Helper()
	select {
	case got := <-ch:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("observer did not receive a resolved issue")
		return nil
	}
}

func TestIssueLifecycleTelemetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTestStore(t)
		unspecified := healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_UNSPECIFIED.String()
		first := &healthplatformpayload.Issue{Id: "test:1", IssueName: "Test Issue", IssueType: "test_issue"}
		second := &healthplatformpayload.Issue{Id: "test:2", IssueName: "Test Issue", IssueType: "test_issue"}
		other := &healthplatformpayload.Issue{Id: "other:1", IssueName: "Other Issue", IssueType: "other_issue"}
		gauge := h.metrics.activeIssues.WithValues("test_issue", unspecified)
		resolved := h.metrics.issuesResolved.WithValues("test_issue")

		require.NoError(t, h.ReportIssue(first))
		flush(t, h)
		assert.Equal(t, 1.0, gauge.Get())
		require.NoError(t, h.ReportIssue(first))
		flush(t, h)
		assert.Equal(t, 1.0, gauge.Get())
		require.NoError(t, h.ReportIssue(second))
		require.NoError(t, h.ReportIssue(other))
		flush(t, h)
		assert.Equal(t, 2.0, gauge.Get())
		assert.Equal(t, 1.0, h.metrics.activeIssues.WithValues("other_issue", unspecified).Get())

		time.Sleep(time.Hour)
		h.ResolveIssue(first.Id)
		flush(t, h)
		assert.Equal(t, 1.0, gauge.Get())
		assert.Equal(t, 1.0, resolved.Get())

		h.ResolveIssue(first.Id)
		h.ResolveIssue("unknown")
		flush(t, h)
		assert.Equal(t, 1.0, resolved.Get())

		resolveEveryActiveIssue(t, h)
		flush(t, h)
		assert.Zero(t, gauge.Get())
		assert.Zero(t, h.metrics.activeIssues.WithValues("other_issue", unspecified).Get())
		assert.Equal(t, 2.0, resolved.Get())
		assert.Equal(t, 1.0, h.metrics.issuesResolved.WithValues("other_issue").Get())

		require.NoError(t, h.ReportIssue(first))
		flush(t, h)
		assert.Equal(t, 1.0, gauge.Get())
		h.ResolveIssue(first.Id)
		flush(t, h)
		assert.Equal(t, 3.0, resolved.Get())
	})
}

func TestRestoreActiveIssuesTelemetry(t *testing.T) {
	h := newTestStore(t)
	high := healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_HIGH
	require.NoError(t, h.restorePersistedState(&PersistedState{
		Version: persistedStateVersion,
		Issues: map[string]*PersistedIssue{
			"test:1":     {IssueType: "Test Issue", ProtoIssueType: "test_issue", Severity: high.String(), State: IssueStateActive},
			"test:2":     {IssueType: "Test Issue", ProtoIssueType: "test_issue", Severity: high.String(), State: IssueStateActive},
			"other:1":    {IssueType: "Other Issue", ProtoIssueType: "other_issue", Severity: high.String(), State: IssueStateActive},
			"resolved:1": {IssueType: "Resolved Issue", ProtoIssueType: "resolved_issue", Severity: high.String(), State: IssueStateResolved},
		},
	}))
	gauge := func(issueType string) float64 {
		return h.metrics.activeIssues.WithValues(issueType, high.String()).Get()
	}
	assert.Equal(t, 2.0, gauge("test_issue"))
	assert.Equal(t, 1.0, gauge("other_issue"))
	assert.Zero(t, gauge("resolved_issue"))
	assert.Zero(t, h.metrics.issuesResolved.WithValues("resolved_issue").Get())

	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "test:1", IssueName: "Test Issue", IssueType: "test_issue", Severity: high}))
	flush(t, h)
	assert.Equal(t, 2.0, gauge("test_issue"))
	h.ResolveIssue("test:2")
	flush(t, h)
	assert.Equal(t, 1.0, gauge("test_issue"))
	resolveEveryActiveIssue(t, h)
	flush(t, h)
	assert.Zero(t, gauge("test_issue"))
	assert.Zero(t, gauge("other_issue"))
}

func TestActiveGaugeTracksProtoTypeChanges(t *testing.T) {
	h := newTestStore(t)
	// State written before proto types and severities were persisted.
	require.NoError(t, h.restorePersistedState(&PersistedState{
		Version: persistedStateVersion,
		Issues: map[string]*PersistedIssue{
			"test:1":         {IssueType: "Test Issue", State: IssueStateActive},
			"other:1":        {IssueType: "Other Issue", State: IssueStateActive},
			"missing-name:1": {State: IssueStateActive},
		},
	}))
	unspecified := healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_UNSPECIFIED.String()
	// Restored records without a severity share a series with issues reported without one.
	unknown := h.metrics.activeIssues.WithValues("unknown", unspecified)
	assert.Equal(t, 2.0, unknown.Get())

	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "test:1", IssueName: "Test Issue", IssueType: "test_issue"}))
	flush(t, h)
	assert.Equal(t, 1.0, unknown.Get())
	assert.Equal(t, 1.0, h.metrics.activeIssues.WithValues("test_issue", unspecified).Get())
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "test:1", IssueName: "Changed Issue", IssueType: "changed_issue"}))
	flush(t, h)
	assert.Zero(t, h.metrics.activeIssues.WithValues("test_issue", unspecified).Get())
	assert.Equal(t, 1.0, h.metrics.activeIssues.WithValues("changed_issue", unspecified).Get())

	// The restored other:1 and the reported unknown:1 are counted together.
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "unknown:1", IssueName: "Unknown Issue"}))
	flush(t, h)
	assert.Equal(t, 2.0, unknown.Get())
	h.ResolveIssue("other:1")
	flush(t, h)
	assert.Equal(t, 1.0, unknown.Get())
	resolveEveryActiveIssue(t, h)
	flush(t, h)
	assert.Zero(t, unknown.Get())
	assert.Zero(t, h.metrics.activeIssues.WithValues("changed_issue", unspecified).Get())
}

// TestActiveCountsMatchPersistedIssues verifies that the active_issues counts, kept up to date on each change, match a
// count of the persisted active issues after reports, type, severity and name changes, resolutions and reopenings.
func TestActiveCountsMatchPersistedIssues(t *testing.T) {
	h := newTestStore(t)
	scanned := func() map[activeGaugeKey]int {
		counts := make(map[activeGaugeKey]int)
		for _, persisted := range h.persistedIssues {
			if key, active := activeKeyOf(persisted); active {
				counts[key]++
			}
		}
		return counts
	}
	check := func(step string) {
		t.Helper()
		flush(t, h)
		h.issuesMux.RLock()
		defer h.issuesMux.RUnlock()
		assert.Equal(t, scanned(), h.activeCounts, step)
		for key, count := range h.activeCounts {
			assert.Equal(t, float64(count), h.metrics.activeIssues.WithValues(key.issueType, key.severity).Get(), step)
		}
	}
	high := healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_HIGH
	for i := range 20 {
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: fmt.Sprintf("t:%d", i), IssueName: "t", IssueType: fmt.Sprintf("type-%d", i%3)}))
	}
	check("reported")
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:0", IssueName: "t", IssueType: "type-1", Severity: high}))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "renamed", IssueType: "type-1"}))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:2", IssueName: "t"}))
	check("changed")
	require.NoError(t, h.ResolveIssue("t:3"))
	require.NoError(t, h.ResolveIssue("t:3"))
	require.NoError(t, h.ResolveIssue("unknown"))
	check("resolved")
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:3", IssueName: "t", IssueType: "type-2"}))
	check("reopened")
	// Issues without an IssueType are tagged unknown, so they share a series with issues of IssueType unknown.
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "untyped:1", IssueName: "t"}))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "unknown:1", IssueName: "t", IssueType: "unknown"}))
	flush(t, h)
	require.NoError(t, h.ResolveIssue("unknown:1"))
	check("shared series")
	unspecified := healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_UNSPECIFIED.String()
	assert.Equal(t, 2.0, h.metrics.activeIssues.WithValues("unknown", unspecified).Get(), "t:2 and untyped:1 are still active")

	resolveEveryActiveIssue(t, h)
	check("all resolved")
	assert.Empty(t, h.activeCounts)
}

func TestActiveGaugeTracksSeverity(t *testing.T) {
	h := newTestStore(t)
	high := healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_HIGH
	low := healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_LOW
	gauge := func(h *healthPlatformImpl, severity healthplatformpayload.IssueSeverity) float64 {
		return h.metrics.activeIssues.WithValues("test_issue", severity.String()).Get()
	}
	report := func(id string, severity healthplatformpayload.IssueSeverity) {
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: id, IssueName: "Test Issue", IssueType: "test_issue", Severity: severity}))
		flush(t, h)
	}

	report("test:1", high)
	report("test:2", high)
	assert.Equal(t, 2.0, gauge(h, high))

	// A re-report with a new severity moves the instance between series.
	report("test:1", low)
	assert.Equal(t, 1.0, gauge(h, high))
	assert.Equal(t, 1.0, gauge(h, low))

	// Severity is persisted, so a restarted Agent restores the same series.
	data, err := json.Marshal(&PersistedState{Version: persistedStateVersion, Issues: h.persistedIssues})
	require.NoError(t, err)
	var state PersistedState
	require.NoError(t, json.Unmarshal(data, &state))
	restarted := newTestStore(t)
	require.NoError(t, restarted.restorePersistedState(&state))
	assert.Equal(t, 1.0, gauge(restarted, high))
	assert.Equal(t, 1.0, gauge(restarted, low))

	h.ResolveIssue("test:1")
	flush(t, h)
	assert.Equal(t, 1.0, gauge(h, high))
	assert.Zero(t, gauge(h, low))
}

func newTestObserver(resolvedSz int) storedef.IssuesObserver {
	return storedef.IssuesObserver{
		ResolvedCh: make(chan *healthplatformpayload.Issue, resolvedSz),
	}
}

// TestIssuesObserverResolvedNotification verifies that ResolvedCh receives a tombstone on ResolveIssue.
func TestIssuesObserverResolvedNotification(t *testing.T) {
	h := newTestStore(t)
	obs := newTestObserver(4)
	h.RegisterIssuesObserver(obs)

	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "i:1", IssueName: "t"}))
	flush(t, h) // applied, so that the resolution below doesn't fold into the report
	h.ResolveIssue("i:1")
	flush(t, h)

	got := receiveResolved(t, obs.ResolvedCh)
	assert.Equal(t, IssueStateResolved, got.PersistedIssue.GetState())
}

// TestHostInfoOutsideKubernetes verifies the default, non-Kubernetes fallback:
// resource_type/resource_id describe the plain host agent process by hostname.
func TestHostInfoOutsideKubernetes(t *testing.T) {
	h := newTestStore(t)

	host := h.HostInfo("test-host")
	assert.Equal(t, "test-host", host.Hostname)
	assert.NotNil(t, host.AgentVersion)
	assert.Equal(t, "host", host.ResourceType)
	assert.Equal(t, "test-host", host.ResourceId)
	assert.Empty(t, host.DeploymentId)
	assert.Empty(t, host.ClusterId)
}

// TestMutationsDoNotWaitForSlowPersistence verifies that a hung save blocks
// neither callers nor the worker: reports and resolutions keep applying while
// the persister is stuck.
func TestMutationsDoNotWaitForSlowPersistence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		persistence := &blockingPersistence{entered: make(chan struct{}, 1), release: make(chan struct{})}
		h := newUnstartedTestStore(t)
		h.persistence = persistence
		startTestStore(t, h)
		// Registered after startTestStore, so it runs first and lets stop's final save finish.
		t.Cleanup(func() { close(persistence.release) })

		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:0", IssueName: "t"}))
		time.Sleep(persistInterval) // advance virtual time to trigger the first save
		synctest.Wait()             // the worker applies t:0 and the persister blocks in save()

		// Verify callers don't block while the persister is stuck.
		for i := 1; i <= 100; i++ {
			assert.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: fmt.Sprintf("t:%d", i), IssueName: "t"}))
		}
		for i := 0; i <= 100; i++ {
			h.ResolveIssue(fmt.Sprintf("t:%d", i))
		}
		synctest.Wait() // the worker applies mutations while the persister is still blocked

		count, _ := h.GetAllIssues()
		assert.Zero(t, count, "the worker kept applying mutations while the save was stuck")
	})
}

// TestBurstOfReportsIsPersistedOnce verifies that persistence is driven by the
// timer rather than by each mutation: a burst costs no writes until the
// interval elapses, and stop saves everything still pending exactly once.
func TestBurstOfReportsIsPersistedOnce(t *testing.T) {
	h := newUnstartedTestStore(t)
	h.persistInterval = time.Hour
	mem := h.persistence.(*memPersistence)
	require.NoError(t, h.start(t.Context()))

	for i := range 100 {
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: fmt.Sprintf("t:%d", i%10), IssueName: "t"}))
	}
	flush(t, h) // applied, so that the resolution below doesn't fold into t:0's report
	h.ResolveIssue("t:0")
	flush(t, h)
	_, saves := mem.saved()
	assert.Zero(t, saves, "nothing is written before the persist interval elapses")

	require.NoError(t, h.stop(t.Context()))
	state, saves := mem.saved()
	assert.Equal(t, 1, saves, "stop saves pending changes once")
	require.NotNil(t, state)
	assert.Len(t, state.Issues, 10)
	assert.Equal(t, IssueStateResolved, state.Issues["t:0"].State)
}

// TestStopTimeoutKeepsFinalSaveAfterDrain verifies that when stop's context
// expires before the worker finishes draining, the final save still waits for
// the drain, so it includes every mutation accepted before stop.
func TestStopTimeoutKeepsFinalSaveAfterDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newUnstartedTestStore(t)
		h.persistInterval = time.Hour
		mem := h.persistence.(*memPersistence)
		// Start only the persister: the worker stands in for one still draining.
		go h.runPersister()
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:0", IssueName: "t"}))

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, h.stop(ctx), context.Canceled)
		synctest.Wait()
		select {
		case <-h.persisterDone:
			t.Fatal("the final save must wait for the worker to drain")
		default:
		}

		go h.runWorker()
		select {
		case <-h.persisterDone:
		case <-time.After(5 * time.Second):
			t.Fatal("the persister did not stop after the drain")
		}
		state, saves := mem.saved()
		assert.Equal(t, 1, saves)
		require.NotNil(t, state)
		require.Contains(t, state.Issues, "t:0", "the final save must include the drained report")
		assert.Equal(t, IssueStateActive, state.Issues["t:0"].State)
	})
}

// TestPersistsOnTimerOnlyWhenChanged verifies that the persister saves on its
// interval once state changed, and skips ticks where nothing changed.
func TestPersistsOnTimerOnlyWhenChanged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTestStore(t)
		mem := h.persistence.(*memPersistence)

		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:id", IssueName: "t"}))
		synctest.Wait()
		_, saves := mem.saved()
		assert.Zero(t, saves)

		time.Sleep(persistInterval)
		synctest.Wait()
		state, saves := mem.saved()
		assert.Equal(t, 1, saves)
		require.NotNil(t, state)
		assert.Equal(t, IssueStateActive, state.Issues["t:id"].State)

		time.Sleep(10 * persistInterval)
		synctest.Wait()
		_, saves = mem.saved()
		assert.Equal(t, 1, saves, "no save while nothing changed")

		h.ResolveIssue("t:id")
		time.Sleep(persistInterval)
		synctest.Wait()
		state, saves = mem.saved()
		assert.Equal(t, 2, saves)
		assert.Equal(t, IssueStateResolved, state.Issues["t:id"].State)
	})
}

// TestFailedSaveIsRetried verifies that a failed save is retried on the next
// tick even when nothing else changes.
func TestFailedSaveIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newUnstartedTestStore(t)
		persistence := &failingPersistence{failures: 1}
		h.persistence = persistence
		startTestStore(t, h)

		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:id", IssueName: "t"}))
		time.Sleep(persistInterval)
		synctest.Wait()
		_, saves := persistence.saved()
		assert.Zero(t, saves, "first save failed")

		time.Sleep(persistInterval)
		synctest.Wait()
		state, saves := persistence.saved()
		assert.Equal(t, 1, saves, "retried on the next tick")
		require.NotNil(t, state)
		assert.Contains(t, state.Issues, "t:id")
	})
}

// failingPersistence fails its first failures saves, then stores in memory.
type failingPersistence struct {
	memPersistence
	failures int
}

func (f *failingPersistence) save(state *PersistedState) error {
	f.mu.Lock()
	if f.failures > 0 {
		f.failures--
		f.mu.Unlock()
		return assert.AnError
	}
	f.mu.Unlock()
	return f.memPersistence.save(state)
}

// fillNewIssues reports maxPendingNewIssuesPerType new issues of type name, named name, to a store whose worker doesn't
// apply them, so that the type is at its bound.
func fillNewIssues(t *testing.T, h *healthPlatformImpl, name string) {
	t.Helper()
	for i := range maxPendingNewIssuesPerType {
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: fmt.Sprintf("%s:%d", name, i), IssueName: name, IssueType: name}))
	}
}

// TestNewIssuesAreBoundedPerType verifies that once an IssueType has too many new issues pending, its next new issue
// is dropped without waiting, while other IssueTypes' new issues are still admitted.
func TestNewIssuesAreBoundedPerType(t *testing.T) {
	h := newUnstartedTestStore(t) // no worker, so nothing applies the changes
	fillNewIssues(t, h, "noisy")

	done := make(chan struct{})
	go func() {
		defer close(done)
		assert.ErrorIs(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "noisy:overflow", IssueName: "noisy", IssueType: "noisy"}),
			storedef.ErrQueueFull, "a dropped report must return an error")
		assert.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "quiet:1", IssueName: "quiet", IssueType: "quiet"}),
			"another IssueType must not be crowded out")
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("callers blocked on a full IssueType")
	}
	assert.Equal(t, 1.0, h.metrics.droppedOperations.WithValues("report_issue").Get())

	startTestStore(t, h)
	flush(t, h)
	assert.NotNil(t, h.GetIssue("noisy:0"))
	assert.Nil(t, h.GetIssue("noisy:overflow"))
	assert.NotNil(t, h.GetIssue("quiet:1"))
}

// TestNewIssuesAreBoundedInTotal verifies that new issues are bounded across IssueNames too, as remote reporters
// choose their IssueName.
func TestNewIssuesAreBoundedInTotal(t *testing.T) {
	h := newUnstartedTestStore(t)
	for i := range maxPendingNewIssues {
		name := fmt.Sprintf("name-%d", i/maxPendingNewIssuesPerType)
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: fmt.Sprintf("%s:%d", name, i), IssueName: name, IssueType: name}))
	}
	assert.ErrorIs(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "fresh:1", IssueName: "fresh"}), storedef.ErrQueueFull)
}

// TestChangesToHeldIssuesAreKeptUnderLoad verifies that resolutions and updates of issues the store holds are admitted
// and applied however many new issues are pending, so that a busy reporter can't leave an issue active.
func TestChangesToHeldIssuesAreKeptUnderLoad(t *testing.T) {
	gate := GateWorker(t)
	h := newTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "held:resolved", IssueName: "noisy"}))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "held:updated", IssueName: "noisy", Title: "before"}))
	flush(t, h)

	gate.Hold()
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "noisy:parked", IssueName: "noisy"}))
	gate.WaitParked(t)
	refused := false
	for i := 0; i < 2*maxPendingNewIssuesPerType && !refused; i++ {
		err := h.ReportIssue(&healthplatformpayload.Issue{Id: fmt.Sprintf("noisy:%d", i), IssueName: "noisy"})
		if err != nil {
			require.ErrorIs(t, err, storedef.ErrQueueFull)
			refused = true
		}
	}
	require.True(t, refused, "new noisy issues were never refused")

	require.NoError(t, h.ResolveIssue("held:resolved"), "a resolution must not be dropped under load")
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "held:updated", IssueName: "noisy", Title: "after"}),
		"an update of a held issue must not be dropped under load")
	assert.Zero(t, h.metrics.droppedOperations.WithValues("resolve_issue").Get())

	gate.Release()
	flush(t, h)
	assert.Nil(t, h.GetIssue("held:resolved"))
	assert.Equal(t, "after", h.GetIssue("held:updated").GetTitle())
}

// TestResolutionOfIssueBeingAppliedIsKept verifies that a resolution made while the worker applies the issue's report
// is kept: the report is then in neither the pending changes nor the store, and taking the resolution for a no-op
// would leave the issue active.
func TestResolutionOfIssueBeingAppliedIsKept(t *testing.T) {
	gate := GateWorker(t)
	h := newTestStore(t)
	gate.Hold()
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t"}))
	gate.WaitParked(t) // the worker took the report and waits before applying it

	require.NoError(t, h.ResolveIssue("t:1"))
	gate.Release()
	flush(t, h)
	assert.Nil(t, h.GetIssue("t:1"), "the resolution must apply after the report")
}

// TestResolutionBeforeStartResolvesRestoredIssue verifies that a resolution made before the store restored its saved
// issues is kept and applied after the restore, rather than taken for a no-op on an issue the store doesn't hold yet.
func TestResolutionBeforeStartResolvesRestoredIssue(t *testing.T) {
	h := newUnstartedTestStore(t)
	h.persistence = &memPersistence{state: &PersistedState{
		Version: persistedStateVersion,
		Issues:  map[string]*PersistedIssue{"t:saved": {IssueType: "t", State: IssueStateActive}},
	}}
	require.NoError(t, h.ResolveIssue("t:saved"))
	startTestStore(t, h)
	flush(t, h)
	assert.Empty(t, h.GetActiveIssueIDsByIssueName("t"), "the saved issue must be resolved")
}

// stallingLogger blocks the warnings containing match until unblock is called.
type stallingLogger struct {
	log.Component
	match       string
	entered     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
}

func (l *stallingLogger) Warnf(format string, params ...interface{}) error {
	if strings.Contains(format, l.match) {
		select {
		case l.entered <- struct{}{}:
		default:
		}
		<-l.release
	}
	return l.Component.Warnf(format, params...)
}

func (l *stallingLogger) unblock() { l.releaseOnce.Do(func() { close(l.release) }) }

// TestAdmissionDoesNotWaitForWorker verifies that reporting and resolving never wait for the worker, even while it is
// stuck writing to the store, for example on a stalled log write: callers may be on a critical path.
func TestAdmissionDoesNotWaitForWorker(t *testing.T) {
	logger := &stallingLogger{Component: logmock.New(t), match: "changed type", entered: make(chan struct{}, 1), release: make(chan struct{})}
	h := newHealthPlatform(logger, telemetrymock.New(t), &mockHostname{name: "test-host"}, "agent", selfident.New(nil), &memPersistence{})
	startTestStore(t, h)
	// Registered after the store's stop, so it runs first: stop waits for a worker stalled in the logger.
	t.Cleanup(logger.unblock)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "first"}))
	flush(t, h)

	// The worker logs the type change while it writes the issue, and stalls there.
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "second"}))
	select {
	case <-logger.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker never logged the type change")
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		assert.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:2", IssueName: "first"}))
		assert.NoError(t, h.ResolveIssue("t:1"))
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ReportIssue or ResolveIssue waited for the worker")
	}
	logger.unblock()
	flush(t, h)
	assert.Nil(t, h.GetIssue("t:1"))
	assert.NotNil(t, h.GetIssue("t:2"))
}

// TestReportsAfterEarlyResolutionsStayWithinBounds verifies that reports of issues resolved before the store restored
// its saved issues still count against their IssueType's bound.
func TestReportsAfterEarlyResolutionsStayWithinBounds(t *testing.T) {
	h := newUnstartedTestStore(t)
	for i := range maxPendingNewIssuesPerType + 1 {
		require.NoError(t, h.ResolveIssue(fmt.Sprintf("early:%d", i)))
	}
	for i := range maxPendingNewIssuesPerType {
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: fmt.Sprintf("early:%d", i), IssueName: "early", IssueType: "early"}))
	}
	assert.ErrorIs(t, h.ReportIssue(&healthplatformpayload.Issue{Id: fmt.Sprintf("early:%d", maxPendingNewIssuesPerType), IssueName: "early", IssueType: "early"}),
		storedef.ErrQueueFull)
	assert.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "other:1", IssueName: "other", IssueType: "other"}), "another IssueType must not be crowded out")
}

// pendingStates returns the changes h has pending, by first pending change.
func pendingStates(h *healthPlatformImpl) []pendingKind {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	var kinds []pendingKind
	for el := h.pendingState.queue.Front(); el != nil; el = el.Next() {
		kinds = append(kinds, el.Value.(*issueEntry).pending)
	}
	return kinds
}

// pendingKindOf returns the change issueID has pending, and whether it has an entry.
func pendingKindOf(h *healthPlatformImpl, issueID string) (pendingKind, bool) {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	e := h.pendingState.entries[issueID]
	if e == nil {
		return pendingNone, false
	}
	return e.pending, true
}

// entryCount returns how many issues h has an admission entry for.
func entryCount(h *healthPlatformImpl) int {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	return len(h.pendingState.entries)
}

// TestNewIssueLimitRaisesBoundForItsType verifies that a declared new issue limit raises the bound on pending new
// issues for its IssueType only: other types keep the default.
func TestNewIssueLimitRaisesBoundForItsType(t *testing.T) {
	h := newUnstartedTestStore(t) // no worker, so the reports stay pending
	h.setNewIssueLimits([]storedef.NewIssueLimits{{"bursty": 250}})
	report := func(name string, i int) error {
		return h.ReportIssue(&healthplatformpayload.Issue{Id: fmt.Sprintf("%s:%d", name, i), IssueName: name, IssueType: name})
	}
	for i := range 250 {
		require.NoError(t, report("bursty", i))
	}
	assert.ErrorIs(t, report("bursty", 250), storedef.ErrQueueFull)
	for i := range maxPendingNewIssuesPerType {
		require.NoError(t, report("quiet", i))
	}
	assert.ErrorIs(t, report("quiet", maxPendingNewIssuesPerType), storedef.ErrQueueFull, "other types keep the default")
}

// TestNewIssueLimitsAreValidated verifies that a limit that isn't positive, or has no IssueType, is ignored, that one
// above the total bound is lowered to it, and that the highest of the limits several providers set for a type wins.
func TestNewIssueLimitsAreValidated(t *testing.T) {
	h := newUnstartedTestStore(t)
	h.setNewIssueLimits([]storedef.NewIssueLimits{
		{"": 5, "zero": 0, "negative": -1, "huge": maxPendingNewIssues * 10, "twice": 200},
		{"twice": 150},
	})
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	s := &h.pendingState
	assert.Equal(t, maxPendingNewIssuesPerType, s.newIssueLimit("zero"))
	assert.Equal(t, maxPendingNewIssuesPerType, s.newIssueLimit("negative"))
	assert.Equal(t, maxPendingNewIssues, s.newIssueLimit("huge"))
	assert.Equal(t, 200, s.newIssueLimit("twice"))
	assert.NotContains(t, s.newLimits, "")
}

// TestUnknownSeveritiesCountAsUnspecified verifies that a severity outside IssueSeverity, which proto3 accepts, is
// stored as unspecified, so that the active_issues gauge keeps a bounded set of severity series.
func TestUnknownSeveritiesCountAsUnspecified(t *testing.T) {
	h := newTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{
		Id: "t:1", IssueName: "t", IssueType: "t", Severity: healthplatformpayload.IssueSeverity(999),
	}))
	flush(t, h)
	assert.Equal(t, healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_UNSPECIFIED, h.GetIssue("t:1").GetSeverity())
	assert.Equal(t, 1.0, h.metrics.activeIssues.WithValues("t", "ISSUE_SEVERITY_UNSPECIFIED").Get())
}

// TestRepeatedReportsMerge verifies that a report with the same IssueName as the issue's pending one replaces it, as
// applying both would only leave the later one. Before the store restored its saved issues, a repeated resolution merges too, as it would apply right after the first.
func TestRepeatedReportsMerge(t *testing.T) {
	h := newUnstartedTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t", Title: "first"}))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t", Title: "latest"}))
	require.NoError(t, h.ResolveIssue("t:2"))
	require.NoError(t, h.ResolveIssue("t:2"))
	assert.Equal(t, []pendingKind{pendingReport, pendingResolve}, pendingStates(h))
}

// parkWorker holds the worker on a change, so that what admission records next stays pending.
func parkWorker(t *testing.T, h *healthPlatformImpl, gate *WorkerGate) {
	t.Helper()
	gate.Hold()
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "parked:1", IssueName: "parked"}))
	gate.WaitParked(t)
}

// pendingRetry reports whether issueID has a pending retry of its resolution.
func pendingRetry(h *healthPlatformImpl, issueID string) bool {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	e := h.pendingState.entries[issueID]
	return e != nil && e.pending == pendingResolve && e.base == baseResolved
}

// assertDropped asserts that resolving issueID is accepted and leaves nothing: once restored, the store doesn't hold
// the issue, so there is nothing to resolve.
func assertDropped(t *testing.T, h *healthPlatformImpl, issueID string, msgAndArgs ...any) {
	t.Helper()
	assert.NoError(t, h.ResolveIssue(issueID), msgAndArgs...)
	_, ok := pendingKindOf(h, issueID)
	assert.False(t, ok, msgAndArgs...)
}

// TestRetriedResolutionRecoversLostNotification verifies that a caller retrying a resolution whose notification was
// lost to a full observer channel notifies observers again, even when a report of the issue was refused meanwhile:
// the issue was resolved recently, so the resolution is a retry.
func TestRetriedResolutionRecoversLostNotification(t *testing.T) {
	gate := GateWorker(t)
	h := newTestStore(t)
	obs := newTestObserver(1)
	h.RegisterIssuesObserver(obs)
	obs.ResolvedCh <- &healthplatformpayload.Issue{Id: "filler"} // full: the first resolution's notification is lost
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "victim:1", IssueName: "t", IssueType: "t"}))
	flush(t, h)
	require.NoError(t, h.ResolveIssue("victim:1"))
	flush(t, h)
	require.Equal(t, "filler", receiveResolved(t, obs.ResolvedCh).GetId(), "the first notification was lost")

	parkWorker(t, h, gate)
	fillNewIssues(t, h, "t")
	require.ErrorIs(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "victim:1", IssueName: "t", IssueType: "t"}), storedef.ErrQueueFull,
		"a refused report must not end the retry window")
	require.NoError(t, h.ResolveIssue("victim:1"))
	assert.True(t, pendingRetry(h, "victim:1"))
	gate.Release()
	flush(t, h)
	assert.Equal(t, "victim:1", receiveResolved(t, obs.ResolvedCh).GetId(), "the retry must notify")
}

// TestResolutionBeforeRestoreOpensRetryWindow verifies that a resolution made before the store restored the issue it
// resolves opens a retry window once the worker applied it: the window starts when the issue is resolved, not when
// the resolution was admitted.
func TestResolutionBeforeRestoreOpensRetryWindow(t *testing.T) {
	gate := GateWorker(t)
	h := newUnstartedTestStore(t)
	h.persistence = &memPersistence{state: &PersistedState{
		Version: persistedStateVersion,
		Issues:  map[string]*PersistedIssue{"saved:1": {IssueType: "t", State: IssueStateActive}},
	}}
	require.NoError(t, h.ResolveIssue("saved:1"))
	startTestStore(t, h)
	flush(t, h)
	require.Nil(t, h.GetIssue("saved:1"))

	parkWorker(t, h, gate)
	require.NoError(t, h.ResolveIssue("saved:1"))
	assert.True(t, pendingRetry(h, "saved:1"), "a resolution of the resolved issue must be a retry")
	gate.Release()
}

// TestRetryDoesNotExtendRetryWindow verifies that the retry window runs from the issue's first resolution: a retry
// doesn't restart it, so the record of resolved issues can't be kept alive by retries.
func TestRetryDoesNotExtendRetryWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := GateWorker(t)
		h := newTestStore(t)
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t"}))
		flush(t, h)
		require.NoError(t, h.ResolveIssue("t:1"))
		flush(t, h)

		time.Sleep(resolvedIssueTTL - time.Hour)
		require.NoError(t, h.ResolveIssue("t:1"))
		flush(t, h)
		time.Sleep(2 * time.Hour)
		parkWorker(t, h, gate)
		assertDropped(t, h, "t:1", "the window ran out a day after the first resolution")
		gate.Release()
	})
}

// TestExpiredRetryDoesNotReopenRetryWindow verifies that a resolution retried once the window ran out is dropped, as
// the issue is unknown, and doesn't open a new window: the window comes from the issue's ResolvedAt, which nothing
// renews.
func TestExpiredRetryDoesNotReopenRetryWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := GateWorker(t)
		h := newTestStore(t)
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t"}))
		flush(t, h)
		require.NoError(t, h.ResolveIssue("t:1"))
		flush(t, h)

		time.Sleep(resolvedIssueTTL + time.Minute)
		assertDropped(t, h, "t:1", "a late retry is dropped")
		flush(t, h)
		parkWorker(t, h, gate)
		assertDropped(t, h, "t:1", "the late retry must not reopen the window")
		gate.Release()
	})
}

// TestRestoredUntypedTombstoneResolutionIsARetry verifies that resolving an issue restored as resolved without an
// IssueType is a retry too, rather than dropped as unknown.
func TestRestoredUntypedTombstoneResolutionIsARetry(t *testing.T) {
	gate := GateWorker(t)
	h := newUnstartedTestStore(t)
	h.persistence = &memPersistence{state: &PersistedState{
		Version: persistedStateVersion,
		Issues: map[string]*PersistedIssue{"saved:1": {
			State: IssueStateResolved, ResolvedAt: time.Now().Add(-time.Hour).Format(time.RFC3339),
		}},
	}}
	startTestStore(t, h)
	parkWorker(t, h, gate)
	require.NoError(t, h.ResolveIssue("saved:1"))
	assert.True(t, pendingRetry(h, "saved:1"))
	gate.Release()
}

// TestRestoredTombstoneWithoutResolvedAtIsNoRetry verifies that a tombstone restored without a valid ResolvedAt gets
// no retry window: a fallback to the current time would renew it on every retry.
func TestRestoredTombstoneWithoutResolvedAtIsNoRetry(t *testing.T) {
	gate := GateWorker(t)
	h := newUnstartedTestStore(t)
	h.persistence = &memPersistence{state: &PersistedState{
		Version: persistedStateVersion,
		Issues:  map[string]*PersistedIssue{"saved:1": {IssueType: "t", State: IssueStateResolved, ResolvedAt: "not a time"}},
	}}
	startTestStore(t, h)
	parkWorker(t, h, gate)
	assertDropped(t, h, "saved:1")
	gate.Release()
}

// changeLogger records the state-change messages the store logs.
type changeLogger struct {
	log.Component
	mu      sync.Mutex
	changes []string
}

func (l *changeLogger) Info(v ...interface{}) {
	if msg := fmt.Sprint(v...); strings.Contains(msg, "issue CHANGED") {
		l.mu.Lock()
		l.changes = append(l.changes, msg)
		l.mu.Unlock()
	}
	l.Component.Info(v...)
}

// TestMergedReportsLogOneTransition verifies the documented logging of merged reports: a report replacing a pending
// one is applied in its place, so the store logs one transition, from the stored issue to the latest report, and
// none for the report it replaced.
func TestMergedReportsLogOneTransition(t *testing.T) {
	gate := GateWorker(t)
	logger := &changeLogger{Component: logmock.New(t)}
	h := newHealthPlatform(logger, telemetrymock.New(t), &mockHostname{name: "test-host"}, "agent", selfident.New(nil), &memPersistence{})
	startTestStore(t, h)
	low := healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_LOW
	high := healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_HIGH
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t", Severity: low}))
	flush(t, h)

	gate.Hold()
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "parked:1", IssueName: "parked"}))
	gate.WaitParked(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t", Severity: high}))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t", Severity: low}))
	gate.Release()
	flush(t, h)

	logger.mu.Lock()
	defer logger.mu.Unlock()
	assert.Empty(t, logger.changes, "the replaced high-severity report must not be logged")
	assert.Equal(t, low, h.GetIssue("t:1").GetSeverity())
}

// TestRestoredTombstoneResolutionIsARetry verifies that resolving an issue restored as resolved is a retry of a
// resolution made before the restart, rather than dropped as unknown.
func TestRestoredTombstoneResolutionIsARetry(t *testing.T) {
	gate := GateWorker(t)
	h := newUnstartedTestStore(t)
	h.persistence = &memPersistence{state: &PersistedState{
		Version: persistedStateVersion,
		Issues: map[string]*PersistedIssue{"saved:1": {
			IssueType: "t", State: IssueStateResolved, ResolvedAt: time.Now().Add(-time.Hour).Format(time.RFC3339),
		}},
	}}
	startTestStore(t, h)
	parkWorker(t, h, gate)
	require.NoError(t, h.ResolveIssue("saved:1"))
	assert.True(t, pendingRetry(h, "saved:1"))
	gate.Release()
}

// TestOldResolutionRetryIsDropped verifies that a resolution retried after resolvedIssueTTL, when the store pruned the
// tombstone, is dropped as the resolution of an unknown issue, so the record of resolved issues stays bounded.
func TestOldResolutionRetryIsDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := GateWorker(t)
		h := newTestStore(t)
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t"}))
		flush(t, h)
		require.NoError(t, h.ResolveIssue("t:1"))
		flush(t, h)

		time.Sleep(resolvedIssueTTL + time.Minute)
		parkWorker(t, h, gate)
		assertDropped(t, h, "t:1")
		gate.Release()
	})
}

// TestBoundsCountChangesUntilApplied verifies that a change counts against its bound until the worker applied it,
// not only until the worker took it, so a stalled worker can't let a second full batch in.
func TestBoundsCountChangesUntilApplied(t *testing.T) {
	gate := GateWorker(t)
	h := newTestStore(t)
	gate.Hold()
	fillNewIssues(t, h, "full")
	gate.WaitParked(t) // the worker took some of them and waits before applying the first
	assert.ErrorIs(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "full:overflow", IssueName: "full", IssueType: "full"}), storedef.ErrQueueFull)
}

// TestFullBoundsReopenOnceApplied verifies that every bound admits changes again once the worker applied what filled
// it: a change that isn't released when applied would leave the store refusing that kind of change for good.
func TestFullBoundsReopenOnceApplied(t *testing.T) {
	for name, fill := range map[string]struct {
		fill  func(t *testing.T, h *healthPlatformImpl)
		fresh func(h *healthPlatformImpl) error
	}{
		"new issues of one type": {
			fill: func(t *testing.T, h *healthPlatformImpl) { fillNewIssues(t, h, "full") },
			fresh: func(h *healthPlatformImpl) error {
				return h.ReportIssue(&healthplatformpayload.Issue{Id: "full:fresh", IssueName: "full", IssueType: "full"})
			},
		},
		"new issues in total": {
			fill: func(t *testing.T, h *healthPlatformImpl) {
				// The parked report counts until applied, so one fewer fills the total.
				for i := range maxPendingNewIssues - 1 {
					name := fmt.Sprintf("name-%d", i/maxPendingNewIssuesPerType)
					require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: fmt.Sprintf("%s:%d", name, i), IssueName: name, IssueType: name}))
				}
			},
			fresh: func(h *healthPlatformImpl) error {
				return h.ReportIssue(&healthplatformpayload.Issue{Id: "fresh:1", IssueName: "fresh", IssueType: "fresh"})
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			gate := GateWorker(t)
			h := newTestStore(t)
			gate.Hold()
			require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "parked:1", IssueName: "parked", IssueType: "parked"}))
			gate.WaitParked(t)
			fill.fill(t, h)
			require.ErrorIs(t, fill.fresh(h), storedef.ErrQueueFull, "the bound must be full")

			gate.Release()
			flush(t, h)
			assert.NoError(t, fill.fresh(h), "the bound must admit changes again once the worker applied them")
		})
	}
}

// TestReportAfterResolutionReplacesIt verifies that an issue resolved, then reported again, while both are pending,
// has one pending change, the report, which applies the latest payload.
func TestReportAfterResolutionReplacesIt(t *testing.T) {
	h := newUnstartedTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t"}))
	require.NoError(t, h.ResolveIssue("t:1"))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t", Title: "reopened"}))
	assert.Equal(t, []pendingKind{pendingReport}, pendingStates(h))

	startTestStore(t, h)
	flush(t, h)
	assert.Equal(t, "reopened", h.GetIssue("t:1").GetTitle())
}

// TestResolveThenReportOfActiveIssueIsAnUpdate verifies that an active issue resolved, then reported again, before
// the worker applies either, is updated: the resolution folds away, so the issue keeps its lifecycle and FirstSeen,
// and no resolution is notified.
func TestResolveThenReportOfActiveIssueIsAnUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := GateWorker(t)
		h := newTestStore(t)
		obs := newTestObserver(4)
		h.RegisterIssuesObserver(obs)
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t"}))
		flush(t, h)
		firstSeen := h.GetIssue("t:1").GetPersistedIssue().GetFirstSeen()
		time.Sleep(time.Hour)

		gate.Hold()
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "parked", IssueName: "t"}))
		gate.WaitParked(t)
		require.NoError(t, h.ResolveIssue("t:1"))
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t"}))
		gate.Release()
		flush(t, h)
		synctest.Wait()

		assert.Equal(t, firstSeen, h.GetIssue("t:1").GetPersistedIssue().GetFirstSeen(), "the lifecycle must be kept")
		assert.Empty(t, obs.ResolvedCh, "the folded resolution isn't notified")
	})
}

// TestRenamedActiveIssueLeavesItsOldName verifies that an active issue reported under another IssueName, directly or
// after a resolution folded into the report, is only listed under its new name.
func TestRenamedActiveIssueLeavesItsOldName(t *testing.T) {
	for name, resolveFirst := range map[string]bool{"direct": false, "after a folded resolution": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := GateWorker(t)
				h := newTestStore(t)
				require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "a"}))
				flush(t, h)

				gate.Hold()
				require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "parked", IssueName: "p"}))
				gate.WaitParked(t)
				if resolveFirst {
					require.NoError(t, h.ResolveIssue("t:1"))
				}
				require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "b"}))
				gate.Release()
				flush(t, h)
				synctest.Wait()

				assert.Empty(t, h.GetActiveIssueIDsByIssueName("a"))
				assert.Equal(t, []string{"t:1"}, h.GetActiveIssueIDsByIssueName("b"))
			})
		})
	}
}

// TestReportsCountUnderTheirOwnType verifies that a pending report counts under the IssueType of its latest report,
// including when it reopens an issue resolved under another type.
func TestReportsCountUnderTheirOwnType(t *testing.T) {
	h := newUnstartedTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "a", IssueType: "a"}))
	require.NoError(t, h.ResolveIssue("t:1"))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "b", IssueType: "b"}))
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	assert.Equal(t, map[string]int{"b": 1}, h.pendingState.newPerType)
}

// TestRepeatChangingTypeMovesItsCharge verifies that a report replacing a pending report of a new issue with another
// IssueType moves its charge to that type, as it is applied under it, and is refused when that type is full, so that
// changing types on a pending report can't bypass a type's bound.
func TestRepeatChangingTypeMovesItsCharge(t *testing.T) {
	h := newUnstartedTestStore(t)
	fillNewIssues(t, h, "full")
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "n", IssueType: "a"}))
	assert.ErrorIs(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "n", IssueType: "full"}), storedef.ErrQueueFull,
		"moving into a full type must be refused")

	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "n", IssueType: "b"}))
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	assert.NotContains(t, h.pendingState.newPerType, "a", "the charge left its old type")
	assert.Equal(t, 1, h.pendingState.newPerType["b"], "the charge moved to the type the report is applied under")
	assert.Equal(t, maxPendingNewIssuesPerType, h.pendingState.newPerType["full"])
}

// TestIssuesOfOneTypeShareItsBound verifies that the issues of one IssueType count against one bound whatever their
// IDs, as an integration reports one issue per instance, and that issues reported without an IssueType share one.
func TestIssuesOfOneTypeShareItsBound(t *testing.T) {
	h := newUnstartedTestStore(t)
	for i := range maxPendingNewIssuesPerType {
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{
			Id: fmt.Sprintf("postgres_connectivity:instance-%d", i), IssueName: "Postgres Connectivity", IssueType: "postgres_connectivity",
		}))
	}
	assert.ErrorIs(t, h.ReportIssue(&healthplatformpayload.Issue{
		Id: "postgres_connectivity:instance-new", IssueName: "Postgres Connectivity", IssueType: "postgres_connectivity",
	}), storedef.ErrQueueFull, "another instance of a full type must be refused")
	assert.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "other:1", IssueName: "Other", IssueType: "other"}))

	for i := range maxPendingNewIssuesPerType {
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: fmt.Sprintf("untyped:%d", i), IssueName: fmt.Sprintf("name-%d", i)}))
	}
	assert.ErrorIs(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "untyped:new", IssueName: "fresh"}), storedef.ErrQueueFull,
		"issues without an IssueType share one bound")
}

// TestRenamingAnIssueCountsAsNew verifies that a report under another IssueName than the issue's counts as a new
// issue, as it starts a new lifecycle, and that alternating names on a pending report fold into it: they keep one
// charge, so they can't grow the pending reports.
func TestRenamingAnIssueCountsAsNew(t *testing.T) {
	h := newUnstartedTestStore(t)
	fillNewIssues(t, h, "full")
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "a", IssueType: "a"}))
	assert.ErrorIs(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "full", IssueType: "full"}), storedef.ErrQueueFull,
		"a rename into a full IssueType must be refused")

	for i := range 3 * maxPendingNewIssuesPerType {
		name := []string{"a", "b"}[i%2]
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:2", IssueName: name, IssueType: name}))
	}
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	assert.Equal(t, maxPendingNewIssuesPerType+2, h.pendingState.newTotal, "t:1 and t:2 keep one charge each")
}

// TestUnknownResolutionsAreDroppedOnceRestored verifies that, once the store restored its saved issues, resolutions
// of issues it neither holds nor has a pending change of are dropped: they leave nothing pending and count against
// no bound, while a resolution of a pending issue is still recorded.
func TestUnknownResolutionsAreDroppedOnceRestored(t *testing.T) {
	gate := GateWorker(t)
	h := newTestStore(t)
	parkWorker(t, h, gate)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "pending:1", IssueName: "t"}))
	for i := range 2 * maxPendingUnknownResolutions {
		require.NoError(t, h.ResolveIssue(fmt.Sprintf("unknown:%d", i)))
	}
	assert.Equal(t, []pendingKind{pendingReport}, pendingStates(h))
	assert.Equal(t, 1+1, entryCount(h), "only the parked and pending issues have an entry")
	require.NoError(t, h.ResolveIssue("pending:1"))
	assert.Empty(t, pendingStates(h), "the new issue is resolved before it was stored")
	h.pendingMu.Lock()
	assert.Zero(t, h.pendingState.unknownResolutions)
	h.pendingMu.Unlock()
	gate.Release()
}

// TestReplacedReportLatestApplies verifies that the worker applies the latest payload of a report that replaced a
// pending one.
func TestReplacedReportLatestApplies(t *testing.T) {
	h := newUnstartedTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t", Title: "first"}))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t", Title: "latest"}))
	assert.Equal(t, []pendingKind{pendingReport}, pendingStates(h))

	startTestStore(t, h)
	flush(t, h)
	assert.Equal(t, "latest", h.GetIssue("t:1").GetTitle())
}

// TestInvalidUTF8NamesAreRejected verifies that an issue whose IssueName or IssueType isn't valid UTF-8 is rejected
// when reported, as both become telemetry labels, which panic on it, while one with another such field is stored:
// egress sends JSON, which replaces the invalid bytes.
func TestInvalidUTF8NamesAreRejected(t *testing.T) {
	h := newTestStore(t)
	for name, issue := range map[string]*healthplatformpayload.Issue{
		"IssueName": {Id: "bad:name", IssueName: "\xff"},
		"IssueType": {Id: "bad:type", IssueName: "t", IssueType: "\xff"},
	} {
		err := h.ReportIssue(issue)
		require.Error(t, err, name)
		assert.NotErrorIs(t, err, storedef.ErrQueueFull, name)
	}
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:title", IssueName: "t", Title: "\xff"}))
	flush(t, h)
	count, _ := h.GetAllIssues()
	assert.Equal(t, 1, count, "only the issue with valid names is stored")
	assert.NotNil(t, h.GetIssue("t:title"), "an invalid title must not drop the issue")
}

// TestPanicWhileStoringReleasesIssuesLock verifies that a panic while storing an issue, which the worker recovers,
// doesn't leave issuesMux locked: every later change and read would block on it for the Agent's lifetime. Prometheus
// panics on a label that isn't valid UTF-8, as the active_issues gauge's issue_type is when the issue's IssueType
// isn't; ReportIssue rejects such issues, so this stores one directly.
func TestPanicWhileStoringReleasesIssuesLock(t *testing.T) {
	h := newUnstartedTestStore(t)
	h.apply(func() {
		h.storeIssue("t", &healthplatformpayload.Issue{Id: "bad:1", IssueName: "t", IssueType: "\xff"}, "")
	})

	read := make(chan struct{})
	go func() {
		defer close(read)
		h.GetAllIssues()
	}()
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		t.Fatal("issuesMux is still locked after the panic")
	}
	// The gauge is set before the issue is added, so an absent issue shows the panic did happen.
	assert.Nil(t, h.GetIssue("bad:1"), "storing must have panicked on the gauge label")
}

// TestRepeatedResolutionResendsIt verifies that resolving an issue already resolved notifies observers again, as it
// did before, so a reporter retrying a resolution can recover one whose notification was lost.
func TestRepeatedResolutionResendsIt(t *testing.T) {
	h := newTestStore(t)
	obs := newTestObserver(4)
	h.RegisterIssuesObserver(obs)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t"}))
	flush(t, h)
	require.NoError(t, h.ResolveIssue("t:1"))
	flush(t, h)
	assert.Equal(t, "t:1", receiveResolved(t, obs.ResolvedCh).GetId())

	require.NoError(t, h.ResolveIssue("t:1"))
	flush(t, h)
	assert.Equal(t, "t:1", receiveResolved(t, obs.ResolvedCh).GetId(), "a repeated resolution must notify again")
}

// TestNameChangesBetweenPendingReportsFold verifies that reports of a held issue under other IssueNames fold into
// one pending report: when the last one is back to the held IssueName, it applies as an update, so the lifecycle and
// its FirstSeen are kept.
func TestNameChangesBetweenPendingReportsFold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := GateWorker(t)
		h := newTestStore(t)
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "a"}))
		flush(t, h)
		firstSeen := h.GetIssue("t:1").GetPersistedIssue().GetFirstSeen()
		time.Sleep(time.Hour)

		gate.Hold()
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "parked", IssueName: "a"}))
		gate.WaitParked(t)
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "b"}))
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "a"}))
		gate.Release()
		flush(t, h)

		issue := h.GetIssue("t:1")
		assert.Equal(t, "a", issue.GetIssueName())
		assert.Equal(t, firstSeen, issue.GetPersistedIssue().GetFirstSeen(), "the name changes fold into an update")
	})
}

// TestResolutionsBeforeRestoreAreBounded verifies that resolutions made before the store restored its saved issues
// can't grow without bound: repeats of a pending resolution add nothing, and distinct ones count against the bound
// on resolutions that may change nothing, which new issues filling their own bounds don't take from. A resolution of
// an issue with a pending report keeps the report's charge instead, so it is still admitted.
// TestResolutionBeforeStartResolvesRestoredIssue covers a saved issue's resolution applying once restored.
func TestResolutionsBeforeRestoreAreBounded(t *testing.T) {
	h := newUnstartedTestStore(t)
	for i := range maxPendingNewIssues {
		name := fmt.Sprintf("name-%d", i/maxPendingNewIssuesPerType)
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: fmt.Sprintf("%s:%d", name, i), IssueName: name, IssueType: name}))
	}
	require.ErrorIs(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "fresh:1", IssueName: "fresh"}), storedef.ErrQueueFull)
	before := len(pendingStates(h))

	for i := range maxPendingUnknownResolutions {
		require.NoError(t, h.ResolveIssue(fmt.Sprintf("unknown:%d", i)), "new issues must not crowd out resolutions")
	}
	require.NoError(t, h.ResolveIssue("unknown:0"), "a repeat of a pending resolution is accepted")
	assert.Len(t, pendingStates(h), before+maxPendingUnknownResolutions, "a repeat adds nothing")
	assert.ErrorIs(t, h.ResolveIssue("unknown:overflow"), storedef.ErrQueueFull, "distinct resolutions are bounded")
	_, ok := pendingKindOf(h, "unknown:overflow")
	assert.False(t, ok, "a refused resolution leaves no entry")

	require.NoError(t, h.ResolveIssue("name-0:0"), "the resolution of an issue with a pending report replaces it")
	state, _ := pendingKindOf(h, "name-0:0")
	assert.Equal(t, pendingResolve, state)
	require.ErrorIs(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "fresh:1", IssueName: "fresh"}), storedef.ErrQueueFull,
		"the resolution keeps the report's charge")
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "name-0:0", IssueName: "name-0", IssueType: "name-0"}),
		"reporting it again reuses the charge")
}

// TestResolvingReportOfResolvedIssueRetries verifies that a resolved issue reported, then resolved again, before
// either applies, resends its resolution, as a retry would: the first notification may have been lost.
func TestResolvingReportOfResolvedIssueRetries(t *testing.T) {
	gate := GateWorker(t)
	h := newTestStore(t)
	obs := newTestObserver(4)
	h.RegisterIssuesObserver(obs)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t"}))
	flush(t, h)
	require.NoError(t, h.ResolveIssue("t:1"))
	flush(t, h)
	require.Equal(t, "t:1", receiveResolved(t, obs.ResolvedCh).GetId())

	gate.Hold()
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "parked", IssueName: "t"}))
	gate.WaitParked(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t"}))
	require.NoError(t, h.ResolveIssue("t:1"))
	gate.Release()
	flush(t, h)
	assert.Equal(t, "t:1", receiveResolved(t, obs.ResolvedCh).GetId(), "the resolution must be resent")
	assert.Nil(t, h.GetIssue("t:1"))
}

// TestRestoreReclassifiesEarlyResolutions verifies that resolutions made before restore, taken as resolutions of
// unknown issues, become what restore shows they are: a retry for a saved resolved issue, and a resolution of a saved
// active issue.
func TestRestoreReclassifiesEarlyResolutions(t *testing.T) {
	h := newUnstartedTestStore(t)
	require.NoError(t, h.ResolveIssue("resolved:1"))
	require.NoError(t, h.ResolveIssue("active:1"))
	require.NoError(t, h.restorePersistedState(&PersistedState{
		Version: persistedStateVersion,
		Issues: map[string]*PersistedIssue{
			"resolved:1": {IssueType: "t", State: IssueStateResolved, ResolvedAt: time.Now().Format(time.RFC3339)},
			"active:1":   {IssueType: "t", State: IssueStateActive},
		},
	}))
	assert.Equal(t, []pendingKind{pendingResolve, pendingResolve}, pendingStates(h), "both resolutions stay pending")
	assert.True(t, pendingRetry(h, "resolved:1"), "the resolution of the saved resolved issue is a retry")
	assert.False(t, pendingRetry(h, "active:1"))
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	assert.Zero(t, h.pendingState.unknownResolutions, "restore knows both issues")
}

// TestRestoreDropsResolutionsOfIssuesItDoesntHold verifies that resolutions made while loading wait for restore, which
// drops those of issues the store doesn't hold, including a new issue reported then resolved, and keeps the others:
// none of the dropped ones reaches the worker or counts against a bound.
func TestRestoreDropsResolutionsOfIssuesItDoesntHold(t *testing.T) {
	h := newUnstartedTestStore(t)
	require.NoError(t, h.ResolveIssue("unknown:1"))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "new:1", IssueName: "t", IssueType: "t"}))
	require.NoError(t, h.ResolveIssue("new:1"))
	require.NoError(t, h.ResolveIssue("active:1"))
	assert.Equal(t, []pendingKind{pendingResolve, pendingResolve, pendingResolve}, pendingStates(h),
		"while loading, every resolution waits for restore")

	require.NoError(t, h.restorePersistedState(&PersistedState{
		Version: persistedStateVersion,
		Issues:  map[string]*PersistedIssue{"active:1": {IssueType: "t", State: IssueStateActive}},
	}))
	assert.Equal(t, []pendingKind{pendingResolve}, pendingStates(h), "only the resolution of the saved issue is kept")
	kind, _ := pendingKindOf(h, "active:1")
	assert.Equal(t, pendingResolve, kind)
	assert.Equal(t, 1, entryCount(h), "the dropped resolutions leave no entry")
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	assert.Zero(t, h.pendingState.unknownResolutions)
	assert.Zero(t, h.pendingState.newTotal, "the new issue's report no longer counts")
	assert.Empty(t, h.pendingState.newPerType)
}

// TestRestoreReleasesChargesOfUpdates verifies that reports made before restore, charged as new issues, stop counting
// against the bound once restore shows they update held issues, and so do resolutions that replaced such reports.
func TestRestoreReleasesChargesOfUpdates(t *testing.T) {
	h := newUnstartedTestStore(t)
	fillNewIssues(t, h, "saved")
	require.NoError(t, h.ResolveIssue("saved:0"))
	saved := make(map[string]*PersistedIssue)
	for i := range maxPendingNewIssuesPerType {
		saved[fmt.Sprintf("saved:%d", i)] = &PersistedIssue{IssueType: "saved", State: IssueStateActive}
	}
	require.NoError(t, h.restorePersistedState(&PersistedState{Version: persistedStateVersion, Issues: saved}))
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	assert.Zero(t, h.pendingState.newTotal)
	assert.Empty(t, h.pendingState.newPerType)
}

// TestWorkerWaitsForRestore verifies that the worker applies nothing while the store is loading, so that a
// resolution of a saved issue isn't applied before restore, where it would change nothing and leave the issue active.
func TestWorkerWaitsForRestore(t *testing.T) {
	h := newUnstartedTestStore(t)
	require.NoError(t, h.ResolveIssue("saved:1"))
	assert.False(t, h.applyPending(), "nothing is applied while loading")
	assert.Equal(t, []pendingKind{pendingResolve}, pendingStates(h), "the resolution waits for restore")

	require.NoError(t, h.restorePersistedState(&PersistedState{
		Version: persistedStateVersion,
		Issues:  map[string]*PersistedIssue{"saved:1": {IssueType: "t", State: IssueStateActive}},
	}))
	assert.True(t, h.applyPending())
	h.issuesMux.RLock()
	defer h.issuesMux.RUnlock()
	assert.Equal(t, IssueStateResolved, h.persistedIssues["saved:1"].State, "the saved issue is resolved")
}

// TestTakeIsBatched verifies that the worker takes at most maxTakenChanges at once, and still applies every change.
func TestTakeIsBatched(t *testing.T) {
	h := newUnstartedTestStore(t)
	for i := range 3 * maxTakenChanges {
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: fmt.Sprintf("t:%d", i), IssueName: fmt.Sprintf("t%d", i%20), IssueType: fmt.Sprintf("t%d", i%20)}))
	}
	h.pendingMu.Lock()
	changes, _, ok := h.pendingState.take()
	h.pendingMu.Unlock()
	require.True(t, ok)
	assert.Len(t, changes, maxTakenChanges)
	assert.Len(t, pendingStates(h), 2*maxTakenChanges)
	for _, change := range changes {
		h.applyReport(change.issue, change.owner)
		h.release(change)
	}

	startTestStore(t, h)
	flush(t, h)
	count, _ := h.GetAllIssues()
	assert.Equal(t, 3*maxTakenChanges, count)
}

// TestReportOfExpiredIssueThenResolutionIsBounded verifies that a report of an issue resolved more than
// resolvedIssueTTL ago, then its resolution, doesn't leave an unbounded retry: once restored, the store doesn't hold
// the issue, so nothing stays pending.
func TestReportOfExpiredIssueThenResolutionIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := GateWorker(t)
		h := newTestStore(t)
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "old", IssueName: "t"}))
		flush(t, h)
		require.NoError(t, h.ResolveIssue("old"))
		flush(t, h)

		gate.Hold()
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "parked", IssueName: "p"}))
		gate.WaitParked(t)
		time.Sleep(resolvedIssueTTL + time.Minute) // with the worker parked, nothing prunes the entry
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "old", IssueName: "t"}))
		require.NoError(t, h.ResolveIssue("old"))
		assert.Empty(t, pendingStates(h))
		gate.Release()
		flush(t, h)
	})
}

// TestRetryOfExpiredIssueLeavesNoEntry verifies that a resolution of an issue resolved more than resolvedIssueTTL ago
// is dropped, and doesn't keep the issue's entry, even before pruning.
func TestRetryOfExpiredIssueLeavesNoEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := GateWorker(t)
		h := newTestStore(t)
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "old", IssueName: "t"}))
		flush(t, h)
		require.NoError(t, h.ResolveIssue("old"))
		flush(t, h)

		parkWorker(t, h, gate)
		time.Sleep(resolvedIssueTTL + time.Minute) // with the worker parked, nothing prunes the entry
		assertDropped(t, h, "old", "out of its retry window, the issue is unknown")
		gate.Release()
		flush(t, h)
	})
}

// TestResolvingReportedUnknownIssueIsAdmitted verifies that, while loading, an unknown issue resolved, reported again,
// then resolved again has its last resolution admitted with the bound on unknown resolutions full: the issue doesn't
// end up active.
func TestResolvingReportedUnknownIssueIsAdmitted(t *testing.T) {
	h := newUnstartedTestStore(t)
	require.NoError(t, h.ResolveIssue("t:1"))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t"}))
	for i := 0; h.ResolveIssue(fmt.Sprintf("unknown:%d", i)) == nil; i++ {
		require.Less(t, i, maxPendingUnknownResolutions, "the bound must fill")
	}
	assert.NoError(t, h.ResolveIssue("t:1"))
	startTestStore(t, h)
	flush(t, h)
	assert.Nil(t, h.GetIssue("t:1"))
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	assert.Zero(t, h.pendingState.unknownResolutions, "every count is released once applied")
}

// TestReportAndResolvePairsLeaveNothingPending verifies that, once the store restored its saved issues, a new issue
// resolved before the worker stored it leaves nothing behind, so that report and resolution pairs on distinct IDs
// can't grow what is pending.
func TestReportAndResolvePairsLeaveNothingPending(t *testing.T) {
	gate := GateWorker(t)
	h := newTestStore(t)
	gate.Hold()
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "parked", IssueName: "t"}))
	gate.WaitParked(t)
	for i := range 2 * maxPendingNewIssues {
		id := fmt.Sprintf("t:%d", i)
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: id, IssueName: "t", IssueType: "t"}))
		require.NoError(t, h.ResolveIssue(id))
	}
	assert.Empty(t, pendingStates(h))
	assert.Equal(t, 1, entryCount(h), "only the parked issue has an entry")
	gate.Release()
	flush(t, h)
	assert.Nil(t, h.GetIssue("t:0"))
}

// TestRenameBackToHeldNameNeedsNoRoom verifies that a report of a held issue under another IssueName, then back to its
// own, is admitted when the held IssueType has no room: it applies as an update, which isn't bounded.
func TestRenameBackToHeldNameNeedsNoRoom(t *testing.T) {
	gate := GateWorker(t)
	h := newTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "held", IssueName: "full", IssueType: "full"}))
	flush(t, h)

	gate.Hold()
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "parked", IssueName: "p", IssueType: "p"}))
	gate.WaitParked(t)
	fillNewIssues(t, h, "full")
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "held", IssueName: "b", IssueType: "b"}))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "held", IssueName: "full", IssueType: "full", Title: "updated"}),
		"back to the held IssueName, the report is an update")
	gate.Release()
	flush(t, h)
	assert.Equal(t, "updated", h.GetIssue("held").GetTitle())
}

// TestRetryDuringRetryIsNotCounted verifies that resolving a resolved issue again while the worker applies a retry
// of it is still a retry, rather than dropped as unknown.
func TestRetryDuringRetryIsNotCounted(t *testing.T) {
	gate := GateWorker(t)
	h := newTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t"}))
	flush(t, h)
	require.NoError(t, h.ResolveIssue("t:1"))
	flush(t, h)

	gate.Hold()
	require.NoError(t, h.ResolveIssue("t:1"))
	gate.WaitParked(t) // the worker took the retry
	require.NoError(t, h.ResolveIssue("t:1"))
	assert.True(t, pendingRetry(h, "t:1"), "a retry must be recorded")
	gate.Release()
}

// TestMutationsApplyInCallOrder verifies that the worker applies reports and
// resolutions for the same issue in the order they were made.
func TestMutationsApplyInCallOrder(t *testing.T) {
	h := newTestStore(t)

	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "a", IssueName: "t"}))
	h.ResolveIssue("a")
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "a", IssueName: "t"}))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "b", IssueName: "t"}))
	h.ResolveIssue("b")
	flush(t, h)

	assert.NotNil(t, h.GetIssue("a"), "re-reported after its resolution")
	assert.Nil(t, h.GetIssue("b"), "resolved after its report")
}

// TestReportIssueCopiesCallerIssue verifies that the queued issue is detached
// from the caller's, so a reporter reusing its *Issue can't change what's stored.
func TestReportIssueCopiesCallerIssue(t *testing.T) {
	h := newTestStore(t)
	issue := &healthplatformpayload.Issue{Id: "t:id", IssueName: "t", Title: "original"}

	require.NoError(t, h.ReportIssue(issue))
	issue.Title = "reused"
	flush(t, h)

	assert.Equal(t, "original", h.GetIssue("t:id").GetTitle())
	assert.Empty(t, issue.DetectedAt, "the store must not write to the caller's issue")
}

// TestReportsQueuedBeforeStartApplyAfterRestore verifies that the worker only
// starts once persisted state is restored, so an early report updates the
// restored record instead of being overwritten by it.
func TestReportsQueuedBeforeStartApplyAfterRestore(t *testing.T) {
	old := time.Now().Add(-time.Hour).Format(time.RFC3339)
	h := newUnstartedTestStore(t)
	h.persistence = &memPersistence{state: &PersistedState{
		Version: persistedStateVersion,
		Issues: map[string]*PersistedIssue{
			"t:id": {IssueType: "t", State: IssueStateActive, FirstSeen: old, LastSeen: old},
		},
	}}

	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:id", IssueName: "t"}))
	startTestStore(t, h)
	flush(t, h)

	persisted := h.persistedIssues["t:id"]
	require.NotNil(t, persisted)
	assert.Equal(t, old, persisted.FirstSeen, "FirstSeen comes from the restored record")
	assert.NotEqual(t, old, persisted.LastSeen, "the report applied on top of the restored record")
	assert.NotNil(t, h.GetIssue("t:id"))
}

// TestReportsRacingStopAreAllAppliedAndSaved verifies that every report
// ReportIssue accepts while stop runs concurrently is applied and included in
// the final save: closing admission and sending must be one step relative to
// stop, or a report could land after the worker drained and be lost. Reporters
// keep reporting until after stop returns, and stop starts only once reports
// are flowing, so reports overlap the closing transition; the scenario repeats
// to widen that window.
func TestReportsRacingStopAreAllAppliedAndSaved(t *testing.T) {
	for range 20 {
		h := newUnstartedTestStore(t)
		h.persistInterval = time.Hour // only the final save on stop
		mem := h.persistence.(*memPersistence)
		require.NoError(t, h.start(t.Context()))

		var (
			mu         sync.Mutex
			accepted   []string
			unexpected []error
			flowing    atomic.Int32
			wg         sync.WaitGroup
		)
		stopped := make(chan struct{})
		for r := range 8 {
			wg.Go(func() {
				for i := 0; ; i++ {
					select {
					case <-stopped:
						return
					default:
					}
					id := fmt.Sprintf("t:%d:%d", r, i)
					err := h.ReportIssue(&healthplatformpayload.Issue{Id: id, IssueName: "t"})
					mu.Lock()
					switch {
					case err == nil:
						accepted = append(accepted, id)
						flowing.Add(1)
					case !errors.Is(err, storedef.ErrQueueFull):
						unexpected = append(unexpected, err)
					}
					mu.Unlock()
				}
			})
		}
		require.Eventually(t, func() bool { return flowing.Load() >= 50 }, 5*time.Second, time.Millisecond)
		require.NoError(t, h.stop(t.Context()))
		close(stopped)
		wg.Wait()

		mu.Lock()
		require.Empty(t, unexpected)
		state, _ := mem.saved()
		require.NotNil(t, state, "reports were accepted, so stop must save")
		for _, id := range accepted {
			require.NotNil(t, h.GetIssue(id), "accepted report %s must be applied", id)
			require.Contains(t, state.Issues, id, "accepted report %s must be in the final save", id)
		}
		mu.Unlock()
	}
}

// TestMutationsAfterStopAreDroppedAndCounted verifies that once stop began,
// mutations are rejected without blocking and counted as dropped.
func TestMutationsAfterStopAreDroppedAndCounted(t *testing.T) {
	h := newUnstartedTestStore(t)
	require.NoError(t, h.start(t.Context()))
	require.NoError(t, h.stop(t.Context()))

	require.ErrorIs(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:1", IssueName: "t"}), storedef.ErrQueueFull)
	require.ErrorIs(t, h.ResolveIssue("t:1"), storedef.ErrQueueFull)

	dropped := h.metrics.droppedOperations
	assert.Equal(t, 1.0, dropped.WithValues("report_issue").Get())
	assert.Equal(t, 1.0, dropped.WithValues("resolve_issue").Get())
	assert.Nil(t, h.GetIssue("t:1"))
}

// TestReadsRaceWithWorkerAndPersister exercises every read path while the
// worker applies mutations and the persister saves, so the race detector
// (dda inv test --race) catches any read that skips the store's locks.
func TestReadsRaceWithWorkerAndPersister(t *testing.T) {
	h := newUnstartedTestStore(t)
	h.persistInterval = time.Millisecond
	startTestStore(t, h)

	const rounds = 200
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			for i := range rounds {
				id := fmt.Sprintf("t:%d:%d", w, i%10)
				_ = h.ReportIssue(&healthplatformpayload.Issue{Id: id, IssueName: "t", IssueType: "t_type"})
				if i%3 == 0 {
					h.ResolveIssue(id)
				}
			}
		})
	}
	for range 4 {
		wg.Go(func() {
			for i := range rounds {
				h.GetAllIssues()
				h.GetIssue(fmt.Sprintf("t:0:%d", i%10))
				h.GetActiveIssueIDsByIssueName("t")
				h.getIssuesHandler(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/health-platform/issues", nil))
				assert.NoError(t, h.fillFlare(t.Context(), newMockFlareBuilder()))
			}
		})
	}
	// No flush: the writers can leave the queue full, and stop in the
	// cleanup drains it.
	wg.Wait()
}

// TestChangeAppliedDuringSaveIsSavedNextTick verifies that a change applied
// while a save is in progress is not lost: the next tick saves it.
func TestChangeAppliedDuringSaveIsSavedNextTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		persistence := &blockingPersistence{entered: make(chan struct{}, 1), release: make(chan struct{})}
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(persistence.release) }) }
		h := newUnstartedTestStore(t)
		h.persistence = persistence
		require.NoError(t, h.start(t.Context()))
		// On any failure, unblock the persister and stop the store so the
		// bubble exits with the real assertion message.
		defer func() {
			release()
			_ = h.stop(t.Context())
		}()

		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:before", IssueName: "t"}))
		time.Sleep(persistInterval)
		synctest.Wait()
		select {
		case <-persistence.entered: // the persister snapshotted t:before and blocks in save
		default:
			t.Fatal("the save never started")
		}

		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:during", IssueName: "t"}))
		flush(t, h)
		release()
		synctest.Wait()
		state, _ := persistence.saved()
		require.NotNil(t, state)
		require.Contains(t, state.Issues, "t:before")
		require.NotContains(t, state.Issues, "t:during", "the in-progress save snapshotted before the change")

		time.Sleep(persistInterval)
		synctest.Wait()
		state, _ = persistence.saved()
		assert.Contains(t, state.Issues, "t:during", "the next tick must save the change applied during the save")
	})
}

// TestWorkerSurvivesPanickingChange verifies that a panic while applying one
// change is recovered and the worker keeps applying the next ones.
func TestWorkerSurvivesPanickingChange(t *testing.T) {
	previous := beforeApply
	var panicked atomic.Bool
	beforeApply = func() {
		if panicked.CompareAndSwap(false, true) {
			panic("boom")
		}
	}
	t.Cleanup(func() { beforeApply = previous })
	h := newTestStore(t)

	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:panics", IssueName: "t"}))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "t:after", IssueName: "t"}))
	flush(t, h)
	require.True(t, panicked.Load())
	assert.Nil(t, h.GetIssue("t:panics"), "the change that panicked is not applied")
	assert.NotNil(t, h.GetIssue("t:after"), "the worker must keep running after a panic")
}

// dropWarningPrefix starts the warning the store logs for a dropped change
const dropWarningPrefix = "health platform: dropping "

// blockingDropLogger blocks the warnings for dropped changes until unblock is called, standing in for a stalled log
// sink. Every other message goes straight through, so only the drop warning can stall.
type blockingDropLogger struct {
	log.Component
	entered     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
}

func (l *blockingDropLogger) Warnf(format string, params ...interface{}) error {
	if strings.HasPrefix(format, dropWarningPrefix) {
		select {
		case l.entered <- struct{}{}:
		default:
		}
		<-l.release
		return nil
	}
	return l.Component.Warnf(format, params...)
}

func (l *blockingDropLogger) unblock() { l.releaseOnce.Do(func() { close(l.release) }) }

// TestStalledDropLogDoesNotHoldUpStop verifies that the warning logged for a dropped change is written after closeMu
// is released: a stalled log write must not keep stop, which needs the write lock, from completing. It uses real time:
// a regression would block stop on a mutex, which never lets a testing/synctest bubble advance.
func TestStalledDropLogDoesNotHoldUpStop(t *testing.T) {
	logger := &blockingDropLogger{Component: logmock.New(t), entered: make(chan struct{}, 1), release: make(chan struct{})}
	h := newHealthPlatform(logger, telemetrymock.New(t), &mockHostname{name: "test-host"}, "agent", selfident.New(nil), &memPersistence{})
	for i := range maxPendingNewIssuesPerType { // no worker yet, so nothing applies them
		require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: fmt.Sprintf("t:%d", i), IssueName: "t"}))
	}

	// The next report is dropped, and its warning blocks. The test waits for this goroutine before returning, on every
	// path, so nothing logs after it ends.
	reported := make(chan struct{})
	go func() {
		defer close(reported)
		_ = h.ReportIssue(&healthplatformpayload.Issue{Id: "t:overflow", IssueName: "t"})
	}()
	select {
	case <-logger.entered:
	case <-time.After(5 * time.Second):
		logger.unblock()
		<-reported
		t.Fatal("the dropped report was not logged")
	}

	require.NoError(t, h.start(t.Context()))
	stopped := make(chan error, 1)
	go func() { stopped <- h.stop(t.Context()) }()
	var stopErr error
	select {
	case stopErr = <-stopped:
	case <-time.After(5 * time.Second):
		logger.unblock()
		<-stopped
		<-reported
		t.Fatal("stop waited for a stalled log write")
	}
	logger.unblock()
	<-reported
	require.NoError(t, stopErr)
}

func TestReconcileIssuesPersistenceRoundTrip(t *testing.T) {
	for _, owner := range []string{"owner", ""} {
		t.Run(fmt.Sprintf("owner=%q", owner), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "issues.json")
			h := newUnstartedTestStore(t)
			h.persistence = newDiskPersistence(path, logmock.New(t))
			t.Run("persist", func(t *testing.T) {
				startTestStore(t, h)
				issue := &healthplatformpayload.Issue{Id: "saved", IssueName: "t"}
				if owner == "" {
					require.NoError(t, h.ReportIssue(issue))
				} else {
					require.NoError(t, h.ReconcileIssues(owner, []*healthplatformpayload.Issue{issue}, true))
				}
				flush(t, h)
			})

			restarted := newUnstartedTestStore(t)
			restarted.persistence = newDiskPersistence(path, logmock.New(t))
			startTestStore(t, restarted)
			obs := newTestObserver(1)
			restarted.RegisterIssuesObserver(obs)
			require.Equal(t, []string{"saved"}, restarted.GetActiveIssueIDsByIssueName("t"))
			require.Equal(t, owner, restarted.persistedIssues["saved"].Owner)

			require.NoError(t, restarted.ReconcileIssues("other", nil, true))
			flush(t, restarted)
			require.Equal(t, []string{"saved"}, restarted.GetActiveIssueIDsByIssueName("t"))
			require.Empty(t, obs.ResolvedCh)

			require.NoError(t, restarted.ReconcileIssues("owner", nil, true))
			flush(t, restarted)
			if owner == "" {
				require.Equal(t, []string{"saved"}, restarted.GetActiveIssueIDsByIssueName("t"))
				require.Equal(t, IssueStateActive, restarted.persistedIssues["saved"].State)
				require.Empty(t, obs.ResolvedCh)
			} else {
				require.Empty(t, restarted.GetActiveIssueIDsByIssueName("t"))
				require.Equal(t, IssueStateResolved, restarted.persistedIssues["saved"].State)
				require.Equal(t, owner, restarted.persistedIssues["saved"].Owner)
				require.Equal(t, "saved", receiveResolved(t, obs.ResolvedCh).Id)
			}
		})
	}
}

func TestRestorePreservesOwnerOfReportAdmittedWhileLoading(t *testing.T) {
	for _, owner := range []string{"current", ""} {
		t.Run(fmt.Sprintf("owner=%q", owner), func(t *testing.T) {
			h := newUnstartedTestStore(t)
			h.persistence = &memPersistence{state: &PersistedState{
				Version: persistedStateVersion,
				Issues:  map[string]*PersistedIssue{"saved": {IssueType: "t", Owner: "restored", State: IssueStateActive}},
			}}
			issue := &healthplatformpayload.Issue{Id: "saved", IssueName: "t"}
			wantOwner := owner
			if owner == "" {
				require.NoError(t, h.ReportIssue(issue))
				wantOwner = "restored"
			} else {
				require.NoError(t, h.ReconcileIssues(owner, []*healthplatformpayload.Issue{issue}, true))
			}
			startTestStore(t, h)
			flush(t, h)
			require.Equal(t, wantOwner, h.persistedIssues["saved"].Owner)
			if owner != "" {
				require.NoError(t, h.ReconcileIssues("restored", nil, true))
				flush(t, h)
				require.NotNil(t, h.GetIssue("saved"))
			}
			require.NoError(t, h.ReconcileIssues(wantOwner, nil, true))
			flush(t, h)
			require.Empty(t, h.GetActiveIssueIDsByIssueName("t"))
			require.Equal(t, IssueStateResolved, h.persistedIssues["saved"].State)
		})
	}
}

func TestPersistedStateWithoutOwner(t *testing.T) {
	var state PersistedState
	require.NoError(t, json.Unmarshal([]byte(`{"version":2,"issues":{"saved":{"issue_type":"t","state":"active"}}}`), &state))
	require.Equal(t, persistedStateVersion, state.Version)
	require.Contains(t, state.Issues, "saved")
	require.Empty(t, state.Issues["saved"].Owner)
	require.Equal(t, IssueStateActive, state.Issues["saved"].State)
	data, err := json.Marshal(&state)
	require.NoError(t, err)
	require.NotContains(t, string(data), `"owner"`)

	h := newUnstartedTestStore(t)
	h.persistence = &memPersistence{state: &state}
	startTestStore(t, h)
	require.NoError(t, h.ReconcileIssues("owner", nil, true))
	flush(t, h)
	require.Equal(t, []string{"saved"}, h.GetActiveIssueIDsByIssueName("t"))
}

func TestReconcileIssuesResolvesOnlyOmittedOwnedIssues(t *testing.T) {
	h := newTestStore(t)
	obs := newTestObserver(4)
	h.RegisterIssuesObserver(obs)
	kept := &healthplatformpayload.Issue{Id: "kept", IssueName: "same"}
	omitted := &healthplatformpayload.Issue{Id: "omitted", IssueName: "same"}
	require.NoError(t, h.ReconcileIssues("owner", []*healthplatformpayload.Issue{kept, omitted}, true))
	require.NoError(t, h.ReconcileIssues("other", []*healthplatformpayload.Issue{{Id: "other", IssueName: "same"}}, true))
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "ownerless", IssueName: "same"}))
	flush(t, h)
	require.NotNil(t, h.GetIssue(omitted.Id))

	require.NoError(t, h.ReconcileIssues("owner", []*healthplatformpayload.Issue{kept}, true))
	flush(t, h)
	require.Nil(t, h.GetIssue(omitted.Id))
	require.Equal(t, omitted.Id, receiveResolved(t, obs.ResolvedCh).Id)
	for _, id := range []string{kept.Id, "other", "ownerless"} {
		require.NotNil(t, h.GetIssue(id))
	}
	require.NoError(t, h.ReconcileIssues("owner", []*healthplatformpayload.Issue{kept}, true))
	flush(t, h)
	require.Empty(t, obs.ResolvedCh, "already resolved issues are not resolved again")
}

func TestReconcileIssuesCancelsPendingReport(t *testing.T) {
	gate := GateWorker(t)
	h := newTestStore(t)
	obs := newTestObserver(4)
	h.RegisterIssuesObserver(obs)
	parkWorker(t, h, gate)
	require.NoError(t, h.ReconcileIssues("owner", []*healthplatformpayload.Issue{{Id: "pending", IssueName: "t"}}, true))
	require.NoError(t, h.ReconcileIssues("owner", nil, true))
	_, exists := pendingKindOf(h, "pending")
	require.False(t, exists)
	gate.Release()
	flush(t, h)
	require.Nil(t, h.GetIssue("pending"))
	require.NotContains(t, h.persistedIssues, "pending", "the cancelled report must never be stored")
	require.Empty(t, obs.ResolvedCh)
}

func TestReconcileIssuesWhileLoadingOnlyReports(t *testing.T) {
	h := newUnstartedTestStore(t)
	h.persistence = &memPersistence{state: &PersistedState{
		Version: persistedStateVersion,
		Issues:  map[string]*PersistedIssue{"saved": {IssueType: "t", State: IssueStateActive}},
	}}
	require.NoError(t, h.ReconcileIssues("owner", []*healthplatformpayload.Issue{
		{Id: "saved", IssueName: "t"}, {Id: "new", IssueName: "t"},
	}, true))
	require.NoError(t, h.ReconcileIssues("owner", []*healthplatformpayload.Issue{{Id: "latest", IssueName: "t"}}, true))
	require.Equal(t, []pendingKind{pendingReport, pendingReport, pendingReport}, pendingStates(h))
	startTestStore(t, h)
	flush(t, h)
	for _, id := range []string{"saved", "new", "latest"} {
		require.NotNil(t, h.GetIssue(id))
	}
	require.NoError(t, h.ReconcileIssues("owner", nil, true))
	flush(t, h)
	for _, id := range []string{"saved", "new", "latest"} {
		require.Nil(t, h.GetIssue(id))
	}
}

func TestReconcileIssuesStopping(t *testing.T) {
	h := newUnstartedTestStore(t)
	require.NoError(t, h.start(context.Background()))
	require.NoError(t, h.stop(context.Background()))
	err := h.ReconcileIssues("owner", []*healthplatformpayload.Issue{nil, {Id: "valid", IssueName: "t"}}, true)
	require.ErrorIs(t, err, storedef.ErrQueueFull)
	require.ErrorContains(t, err, "issue cannot be nil")
	require.ErrorIs(t, h.ReconcileIssues("owner", nil, true), storedef.ErrQueueFull)
	require.Equal(t, 2.0, h.metrics.droppedOperations.WithValues("report_issue").Get())
	require.Nil(t, h.GetIssue("valid"))
}

func TestReconcileIssuesValidationAndLastDuplicateWins(t *testing.T) {
	h := newUnstartedTestStore(t)
	last := &healthplatformpayload.Issue{Id: "valid", IssueName: "t", Title: "last", Severity: healthplatformpayload.IssueSeverity(999)}
	err := h.ReconcileIssues("owner", []*healthplatformpayload.Issue{
		nil, {IssueName: "t"}, {Id: "missing-name"}, {Id: "bad-name", IssueName: "\xff"},
		{Id: "bad-type", IssueName: "t", IssueType: "\xff"},
		{Id: "valid", IssueName: "t", Title: "first"}, last,
	}, true)
	require.ErrorContains(t, err, "issue cannot be nil")
	require.ErrorContains(t, err, "issue id cannot be empty")
	require.ErrorContains(t, err, "issue name cannot be empty")
	require.ErrorContains(t, err, "bad-name")
	require.ErrorContains(t, err, "bad-type")
	last.Title = "caller reused"
	startTestStore(t, h)
	flush(t, h)
	got := h.GetIssue("valid")
	require.NotNil(t, got)
	require.Equal(t, "last", got.Title)
	require.Equal(t, healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_UNSPECIFIED, got.Severity)
	for _, id := range []string{"missing-name", "bad-name", "bad-type"} {
		require.Nil(t, h.GetIssue(id))
	}
}

func TestReconcileIssuesEmptyOwnerChangesNothing(t *testing.T) {
	h := newTestStore(t)
	require.NoError(t, h.ReportIssue(&healthplatformpayload.Issue{Id: "ownerless", IssueName: "t"}))
	require.Error(t, h.ReconcileIssues("", []*healthplatformpayload.Issue{{Id: "new", IssueName: "t"}}, true))
	flush(t, h)
	require.NotNil(t, h.GetIssue("ownerless"))
	require.Nil(t, h.GetIssue("new"))
}

func TestReconcileIssuesReportIssuePreservesOwner(t *testing.T) {
	for _, resolveFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("resolveFirst=%t", resolveFirst), func(t *testing.T) {
			h := newTestStore(t)
			issue := &healthplatformpayload.Issue{Id: "owned", IssueName: "t"}
			require.NoError(t, h.ReconcileIssues("owner", []*healthplatformpayload.Issue{issue}, true))
			flush(t, h)
			if resolveFirst {
				require.NoError(t, h.ResolveIssue(issue.Id))
				flush(t, h)
			}
			require.NoError(t, h.ReportIssue(issue))
			flush(t, h)
			require.NotNil(t, h.GetIssue(issue.Id))
			require.Equal(t, "owner", h.persistedIssues[issue.Id].Owner)
			require.NoError(t, h.ReconcileIssues("owner", nil, true))
			flush(t, h)
			require.Nil(t, h.GetIssue(issue.Id))
		})
	}
}

func TestReconcileIssuesRefusedReportsPreserveOwnership(t *testing.T) {
	h := newUnstartedTestStore(t)
	require.NoError(t, h.ReconcileIssues("original", []*healthplatformpayload.Issue{{Id: "owned", IssueName: "t", IssueType: "t"}}, true))
	fillNewIssues(t, h, "full")
	err := h.ReconcileIssues("other", []*healthplatformpayload.Issue{
		nil, {Id: "owned", IssueName: "t", IssueType: "full"},
		{Id: "refused", IssueName: "t", IssueType: "full"}, {Id: "accepted", IssueName: "t", IssueType: "quiet"},
	}, true)
	require.ErrorIs(t, err, storedef.ErrQueueFull)
	require.ErrorContains(t, err, "issue cannot be nil")
	require.Equal(t, 2.0, h.metrics.droppedOperations.WithValues("report_issue").Get())
	startTestStore(t, h)
	flush(t, h)
	require.NoError(t, h.ReconcileIssues("other", nil, true))
	flush(t, h)
	require.NotNil(t, h.GetIssue("owned"))
	require.Nil(t, h.GetIssue("refused"))
	require.Nil(t, h.GetIssue("accepted"))
	require.NoError(t, h.ReconcileIssues("original", nil, true))
	flush(t, h)
	require.Nil(t, h.GetIssue("owned"))
}

func TestReconcileIssuesInvalidUpdateDoesNotResolveOwnedIssue(t *testing.T) {
	h := newTestStore(t)
	issue := &healthplatformpayload.Issue{Id: "owned", IssueName: "t"}
	require.NoError(t, h.ReconcileIssues("owner", []*healthplatformpayload.Issue{issue}, true))
	flush(t, h)
	issue.IssueName = "\xff"
	require.Error(t, h.ReconcileIssues("owner", []*healthplatformpayload.Issue{issue}, true))
	flush(t, h)
	require.Equal(t, "t", h.GetIssue(issue.Id).GetIssueName())
}

func TestReconcileIssuesAdmitsReportsInInputOrder(t *testing.T) {
	h := newUnstartedTestStore(t)
	h.setNewIssueLimits([]storedef.NewIssueLimits{{"t": 1}})
	err := h.ReconcileIssues("owner", []*healthplatformpayload.Issue{
		{Id: "first", IssueName: "t", IssueType: "t", Title: "old"},
		{Id: "second", IssueName: "t", IssueType: "t"},
		{Id: "first", IssueName: "t", IssueType: "t", Title: "last"},
	}, true)
	require.ErrorIs(t, err, storedef.ErrQueueFull)
	startTestStore(t, h)
	flush(t, h)
	require.Equal(t, "last", h.GetIssue("first").GetTitle())
	require.Nil(t, h.GetIssue("second"))
}

func TestReconcileIssuesWithoutResolvePreservesOmittedIssues(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%t", pending), func(t *testing.T) {
			gate := GateWorker(t)
			h := newTestStore(t)
			obs := newTestObserver(4)
			h.RegisterIssuesObserver(obs)
			require.NoError(t, h.ReconcileIssues("owner", []*healthplatformpayload.Issue{{Id: "existing", IssueName: "t"}}, true))
			flush(t, h)
			if pending {
				parkWorker(t, h, gate)
				defer gate.Release()
			}
			require.NoError(t, h.ReconcileIssues("owner", []*healthplatformpayload.Issue{{Id: "partial", IssueName: "t"}}, false))
			require.NoError(t, h.ReconcileIssues("owner", nil, false))
			if pending {
				kind, exists := pendingKindOf(h, "partial")
				require.True(t, exists)
				require.Equal(t, pendingReport, kind)
			} else {
				flush(t, h)
				require.NotNil(t, h.GetIssue("partial"))
			}
			require.NotNil(t, h.GetIssue("existing"))
			require.Empty(t, obs.ResolvedCh)

			require.NoError(t, h.ReconcileIssues("owner", []*healthplatformpayload.Issue{{Id: "existing", IssueName: "t"}}, true))
			if pending {
				_, exists := pendingKindOf(h, "partial")
				require.False(t, exists)
			} else {
				flush(t, h)
				require.Nil(t, h.GetIssue("partial"))
				require.Equal(t, "partial", receiveResolved(t, obs.ResolvedCh).Id)
			}
		})
	}
}
