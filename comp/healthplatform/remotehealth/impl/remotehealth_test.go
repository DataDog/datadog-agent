// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package remotehealthimpl

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	healthplatform "github.com/DataDog/agent-payload/v5/healthplatform"
	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnamemock "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	registrymock "github.com/DataDog/datadog-agent/comp/healthplatform/issueregistry/mock"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/gpuenvironment"
	remotehealth "github.com/DataDog/datadog-agent/comp/healthplatform/remotehealth/def"
	healthstore "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	storemock "github.com/DataDog/datadog-agent/comp/healthplatform/store/mock"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/healthprovider"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
)

type healthTestProvider struct {
	snapshots []*remotehealth.Snapshot
	mu        sync.Mutex
	calls     int
	call      func(context.Context) []remotehealth.Snapshot
}

func (r *healthTestProvider) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func (r *healthTestProvider) setCall(call func(context.Context) []remotehealth.Snapshot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.call = call
}

func (r *healthTestProvider) collect(ctx context.Context) []remotehealth.Snapshot {
	r.mu.Lock()
	r.calls++
	call := r.call
	r.mu.Unlock()
	if call != nil {
		return call(ctx)
	}
	var results []remotehealth.Snapshot
	for _, data := range r.snapshots {
		results = append(results, *data)
	}
	return results
}

func TestHealthPollRetriesFailedStaleResolution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		id := issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, flavor.SystemProbe, "test-host")
		component, store, provider := newHealthTestComponent(t)
		addHealthTestSnapshot(provider, flavor.SystemProbe, healthTestReport())
		component.pollHealth(context.Background())
		require.NotNil(t, store.GetIssue(id))
		provider.snapshots = nil
		store.SetResolveIssueError(healthstore.ErrQueueFull)
		<-time.After(11 * component.interval)
		component.pollHealth(context.Background())
		require.NotNil(t, store.GetIssue(id))
		require.Contains(t, component.lastSeen, flavor.SystemProbe, "a failed stale resolution must be retried")
		store.SetResolveIssueError(nil)
		component.pollHealth(context.Background())
		require.Nil(t, store.GetIssue(id))
		require.NotContains(t, component.lastSeen, flavor.SystemProbe)
	})
}

func healthTestRequires(t *testing.T, opts ...storemock.Option) (Requires, *storemock.Mock, *healthTestProvider, *compdef.TestLifecycle) {
	t.Helper()
	cfg := config.NewMock(t)
	cfg.SetInTest("remote_agent.registry.enabled", true)
	cfg.SetInTest("health_platform.enabled", true)
	lc := compdef.NewTestLifecycle(t)
	store := storemock.New(t, opts...)
	hostname, _ := hostnamemock.NewMock("test-host")
	provider := &healthTestProvider{}
	return Requires{
		Config: cfg, Log: logmock.New(t), Lifecycle: lc, Providers: []remotehealth.Provider{{Collect: provider.collect}},
		HealthStore: store, Hostname: hostname,
		IssueRegistry: registrymock.New(t, registrymock.WithTemplate(gpuenvironment.SystemProbeDataIssueName, gpuenvironment.NewSystemProbeDataIssue())),
	}, store, provider, lc
}

func newHealthTestComponent(t *testing.T, opts ...storemock.Option) (*remoteHealth, *storemock.Mock, *healthTestProvider) {
	t.Helper()
	reqs, store, provider, _ := healthTestRequires(t, opts...)
	return NewComponent(reqs).Comp.(*remoteHealth), store, provider
}

func addHealthTestSnapshot(provider *healthTestProvider, owner string, reports ...*healthprovider.HealthIssueReport) *remotehealth.Snapshot {
	snapshot := &remotehealth.Snapshot{Owner: owner, Reports: reports}
	provider.snapshots = append(provider.snapshots, snapshot)
	return snapshot
}

func healthTestReport() *healthprovider.HealthIssueReport {
	return &healthprovider.HealthIssueReport{
		IssueName: gpuenvironment.SystemProbeDataIssueName,
		Context: gpuenvironment.EncodeSourceFailures([]gpuenvironment.SystemProbeSourceFailure{{
			Source: gpuenvironment.SystemProbeSourceEBPF, ErrorClass: gpuenvironment.SystemProbeErrorSourceUnavailable, Error: "probe failed",
		}}),
		Tags: []string{"remote-tag", "remote-tag", "gpu"},
	}
}

func TestHealthPollReportsAndResolvesOnlyPreviouslyReported(t *testing.T) {
	component, store, provider := newHealthTestComponent(t)
	report := healthTestReport()
	client := addHealthTestSnapshot(provider, flavor.SystemProbe, report)
	id := issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, flavor.SystemProbe, "test-host")
	for _, otherID := range []string{gpuenvironment.SystemProbeDataIssueID, "another-host"} {
		require.NoError(t, store.ReportIssue(&healthplatform.Issue{Id: otherID, IssueName: report.IssueName}))
	}

	component.pollHealth(context.Background())
	want, err := gpuenvironment.NewSystemProbeDataIssue().BuildIssue(report.Context)
	require.NoError(t, err)
	want.Id = id
	want.Tags = append(want.Tags, "remote-tag")
	require.True(t, proto.Equal(want, store.GetIssue(id)), "report must preserve template content and deduplicate tags")
	require.Empty(t, store.ResolvedIDs())

	client.Failed = true
	component.pollHealth(context.Background())
	require.True(t, proto.Equal(want, store.GetIssue(id)))
	require.Empty(t, store.ResolvedIDs())

	client.Failed = false
	client.Reports = nil
	component.pollHealth(context.Background())
	require.Nil(t, store.GetIssue(id))
	require.Equal(t, []string{id}, store.ResolvedIDs())
	for _, otherID := range []string{gpuenvironment.SystemProbeDataIssueID, "another-host"} {
		require.NotNil(t, store.GetIssue(otherID))
	}
	component.pollHealth(context.Background())
	require.Equal(t, []string{id}, store.ResolvedIDs())
}

func TestHealthPollSkipsInvalidReports(t *testing.T) {
	for _, scenario := range []string{"unknown name", "invalid context", "missing template"} {
		t.Run(scenario, func(t *testing.T) {
			component, store, provider := newHealthTestComponent(t)
			report := healthTestReport()
			owner := flavor.SystemProbe
			switch scenario {
			case "unknown name":
				report.IssueName = gpuenvironment.DRACDIIssueName
			case "invalid context":
				report.Context = nil
			case "missing template":
				component.issueRegistry = registrymock.New(t)
			}
			addHealthTestSnapshot(provider, owner, report)
			component.pollHealth(context.Background())
			id := issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, owner, "test-host")
			require.Nil(t, store.GetIssue(id))
			require.Empty(t, store.ResolvedIDs())
		})
	}
}

func TestHealthPollKeepsOwnershipAcrossSnapshotGaps(t *testing.T) {
	component, store, provider := newHealthTestComponent(t)
	addHealthTestSnapshot(provider, flavor.SystemProbe, healthTestReport())
	id := issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, flavor.SystemProbe, "test-host")
	component.pollHealth(context.Background())
	provider.snapshots = nil
	component.pollHealth(context.Background())
	require.Empty(t, store.ResolvedIDs())
	require.NotNil(t, store.GetIssue(id))

	addHealthTestSnapshot(provider, flavor.SystemProbe)
	component.pollHealth(context.Background())
	require.Equal(t, []string{id}, store.ResolvedIDs(), "a healthy reconnected session resolves the issue reported before the gap")
}

func TestHealthPollDoesNotOwnRejectedReport(t *testing.T) {
	id := issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, flavor.SystemProbe, "test-host")
	component, store, provider := newHealthTestComponent(t,
		storemock.WithReportIssueError(id, errors.New("report rejected")),
	)
	client := addHealthTestSnapshot(provider, flavor.SystemProbe, healthTestReport())
	component.pollHealth(context.Background())
	client.Reports = nil
	component.pollHealth(context.Background())
	require.Nil(t, store.GetIssue(id))
	require.Empty(t, store.ResolvedIDs())
}

func TestHealthPollAggregatesProvidersOfAnOwner(t *testing.T) {
	component, store, provider := newHealthTestComponent(t)
	report := healthTestReport()
	reporting := addHealthTestSnapshot(provider, flavor.SystemProbe, report)
	other := &healthTestProvider{}
	addHealthTestSnapshot(other, flavor.SystemProbe)
	component.providers = append(component.providers, remotehealth.Provider{}, remotehealth.Provider{Collect: other.collect})
	id := issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, flavor.SystemProbe, "test-host")

	for range 3 {
		component.pollHealth(context.Background())
		require.NotNil(t, store.GetIssue(id), "an empty provider must not resolve an issue another provider of the owner reports")
		require.Empty(t, store.ResolvedIDs())
	}

	reporting.Failed = true
	reporting.Reports = nil
	component.pollHealth(context.Background())
	require.NotNil(t, store.GetIssue(id), "a failed provider keeps the owner's issues")
	require.Empty(t, store.ResolvedIDs())

	reporting.Failed = false
	reporting.Reports = nil
	component.pollHealth(context.Background())
	require.Equal(t, []string{id}, store.ResolvedIDs())
}

func TestHealthPollKeepsOwnedIssueWhenReportCannotBeBuilt(t *testing.T) {
	component, store, provider := newHealthTestComponent(t)
	client := addHealthTestSnapshot(provider, flavor.SystemProbe, healthTestReport())
	id := issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, flavor.SystemProbe, "test-host")
	component.pollHealth(context.Background())
	require.NotNil(t, store.GetIssue(id))

	client.Reports[0].Context = nil
	component.pollHealth(context.Background())
	require.NotNil(t, store.GetIssue(id), "an unbuildable report is not a recovery")
	require.Empty(t, store.ResolvedIDs())
}

func TestHealthPollDisabledGates(t *testing.T) {
	for _, gate := range []string{"no providers", "nil collect", "store", "templates", "hostname", "remote_agent.registry.enabled", "health_platform.enabled"} {
		t.Run(gate, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reqs, store, provider, lc := healthTestRequires(t)
				switch gate {
				case "no providers":
					reqs.Providers = nil
				case "nil collect":
					reqs.Providers = []remotehealth.Provider{{}}
				case "store":
					reqs.HealthStore = nil
				case "templates":
					reqs.IssueRegistry = nil
				case "hostname":
					reqs.Hostname = nil
				default:
					reqs.Config.SetInTest(gate, false)
				}
				component := NewComponent(reqs).Comp.(*remoteHealth)
				lc.AssertHooksNumber(0)
				require.NoError(t, lc.Start(context.Background()))
				<-time.After(time.Minute)
				synctest.Wait()
				component.pollHealth(context.Background())
				require.NoError(t, lc.Stop(context.Background()))
				require.Zero(t, provider.callCount())
				id := issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, flavor.SystemProbe, "test-host")
				require.Nil(t, store.GetIssue(id))
				require.Empty(t, store.ResolvedIDs())
			})
		})
	}
}

func TestHealthPollIntervalAndShutdown(t *testing.T) {
	for _, interval := range []time.Duration{30 * time.Second, 5 * time.Second, 0, -time.Second} {
		t.Run(interval.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reqs, store, provider, lc := healthTestRequires(t)
				require.Equal(t, 30*time.Second, reqs.Config.GetDuration("health_platform.remote_poll_interval"))
				reqs.Config.SetInTest("health_platform.remote_poll_interval", interval)
				NewComponent(reqs)
				lc.AssertHooksNumber(1)
				addHealthTestSnapshot(provider, flavor.SystemProbe, healthTestReport())
				<-time.After(time.Minute)
				synctest.Wait()
				require.Zero(t, provider.callCount(), "polling starts in OnStart")
				require.NoError(t, lc.Start(context.Background()))
				period := interval
				if period <= 0 {
					period = 30 * time.Second
				}
				<-time.After(period - time.Nanosecond)
				synctest.Wait()
				require.Zero(t, provider.callCount())
				<-time.After(time.Nanosecond)
				synctest.Wait()
				require.Equal(t, 1, provider.callCount())
				id := issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, flavor.SystemProbe, "test-host")
				require.NotNil(t, store.GetIssue(id))

				release := make(chan struct{})
				provider.setCall(func(ctx context.Context) []remotehealth.Snapshot {
					<-ctx.Done()
					<-release
					return nil
				})
				<-time.After(period)
				synctest.Wait()
				require.Equal(t, 2, provider.callCount())
				<-time.After(2 * period)
				synctest.Wait()
				require.Equal(t, 2, provider.callCount(), "polls must not overlap")
				stopped := make(chan error, 1)
				go func() { stopped <- lc.Stop(context.Background()) }()
				synctest.Wait()
				require.Empty(t, stopped, "OnStop waits for the in-flight poll")
				close(release)
				require.NoError(t, <-stopped)
				<-time.After(2 * period)
				synctest.Wait()
				require.Equal(t, 2, provider.callCount(), "OnStop stops polling")
				require.Empty(t, store.ResolvedIDs())
			})
		})
	}
}

func TestHealthPollKeepsOwnedIssueWhenReportCannotBeStored(t *testing.T) {
	component, store, provider := newHealthTestComponent(t)
	addHealthTestSnapshot(provider, flavor.SystemProbe, healthTestReport())
	id := issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, flavor.SystemProbe, "test-host")
	component.pollHealth(context.Background())
	require.NotNil(t, store.GetIssue(id))
	storemock.WithReportIssueError(id, errors.New("report rejected"))(store)
	component.pollHealth(context.Background())
	require.NotNil(t, store.GetIssue(id))
	require.Empty(t, store.ResolvedIDs())
}

func TestHealthPollResolvesStaleOwner(t *testing.T) {
	for _, interval := range []time.Duration{30 * time.Second, 5 * time.Second} {
		t.Run(fmt.Sprintf("interval=%s", interval), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				id := issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, flavor.SystemProbe, "test-host")
				reqs, store, provider, _ := healthTestRequires(t)
				reqs.Config.SetInTest("health_platform.remote_poll_interval", interval)
				addHealthTestSnapshot(provider, flavor.SystemProbe, healthTestReport())
				component := NewComponent(reqs).Comp.(*remoteHealth)
				<-time.After(time.Hour)
				component.pollHealth(context.Background())
				require.NotNil(t, store.GetIssue(id))
				provider.snapshots = nil
				<-time.After(9 * interval)
				component.pollHealth(context.Background())
				require.NotNil(t, store.GetIssue(id), "short registration gaps preserve issues")
				require.Empty(t, store.ResolvedIDs())
				<-time.After(interval)
				component.pollHealth(context.Background())
				require.NotNil(t, store.GetIssue(id), "issues expire only after the threshold")
				<-time.After(time.Nanosecond)
				component.pollHealth(context.Background())
				require.Equal(t, []string{id}, store.ResolvedIDs())
				require.Nil(t, store.GetIssue(id))
				require.NotContains(t, component.lastSeen, flavor.SystemProbe)
				component.pollHealth(context.Background())
				require.Equal(t, []string{id}, store.ResolvedIDs())
			})
		})
	}
}

func TestHealthPollRefreshesLastSeenDuringPullFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		component, store, provider := newHealthTestComponent(t)
		client := addHealthTestSnapshot(provider, flavor.SystemProbe, healthTestReport())
		id := issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, flavor.SystemProbe, "test-host")
		component.pollHealth(context.Background())
		client.Failed = true
		<-time.After(11 * component.interval)
		component.pollHealth(context.Background())
		provider.snapshots = nil
		<-time.After(component.interval)
		component.pollHealth(context.Background())
		require.NotNil(t, store.GetIssue(id))
		require.Empty(t, store.ResolvedIDs())
	})
}

func TestHealthPollNeverOwnsLocalIssue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		id := issues.HostScopedIssueID(gpuenvironment.SystemProbeDataIssueID, "test-host")
		component, store, provider := newHealthTestComponent(t,
			storemock.WithIssue(&healthplatform.Issue{Id: id, IssueName: gpuenvironment.SystemProbeDataIssueName}),
		)
		client := addHealthTestSnapshot(provider, flavor.SystemProbe, healthTestReport())
		component.pollHealth(context.Background())
		client.Reports = nil
		component.pollHealth(context.Background())
		provider.snapshots = nil
		<-time.After(11 * component.interval)
		component.pollHealth(context.Background())
		require.NotNil(t, store.GetIssue(id))
		require.NotContains(t, store.ResolvedIDs(), id)
	})
}

func TestHealthPollFlavorFailureReportsBuiltIssuesWithoutResolvingOthers(t *testing.T) {
	for _, failure := range []string{"snapshot", "provider", "build"} {
		t.Run(failure, func(t *testing.T) {
			component, store, provider := newHealthTestComponent(t)
			owner := "remotehealth:" + flavor.SystemProbe
			require.NoError(t, store.ReconcileIssues(owner, []*healthplatform.Issue{{Id: "omitted", IssueName: "other"}}, true))
			reporting := addHealthTestSnapshot(provider, flavor.SystemProbe, healthTestReport())
			failed := reporting
			if failure == "snapshot" {
				failed.Failed = true
			} else if failure == "provider" {
				other := &healthTestProvider{}
				failed = addHealthTestSnapshot(other, flavor.SystemProbe)
				failed.Failed = true
				component.providers = append(component.providers, remotehealth.Provider{Collect: other.collect})
			} else {
				report := healthTestReport()
				report.Context = nil
				failed.Reports = append(failed.Reports, report)
			}
			component.pollHealth(context.Background())
			id := issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, flavor.SystemProbe, "test-host")
			require.NotNil(t, store.GetIssue(id), "successful reports still apply")
			require.NotNil(t, store.GetIssue("omitted"), "any failure prevents reconciliation of the flavor")
			require.Empty(t, store.ResolvedIDs())

			reporting.Reports = nil
			failed.Failed = false
			failed.Reports = nil
			component.pollHealth(context.Background())
			require.Nil(t, store.GetIssue(id), "issues first seen during a partial poll are resolved on recovery")
			require.Nil(t, store.GetIssue("omitted"))
			require.ElementsMatch(t, []string{id, "omitted"}, store.ResolvedIDs())
		})
	}
}

func TestHealthPollDoesNotRepeatManualResolution(t *testing.T) {
	component, store, provider := newHealthTestComponent(t)
	client := addHealthTestSnapshot(provider, flavor.SystemProbe, healthTestReport())
	id := issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, flavor.SystemProbe, "test-host")
	component.pollHealth(context.Background())
	require.NoError(t, store.ResolveIssue(id))
	client.Reports = nil
	component.pollHealth(context.Background())
	require.Equal(t, []string{id}, store.ResolvedIDs())
	require.NoError(t, store.ReportIssue(&healthplatform.Issue{Id: id, IssueName: gpuenvironment.SystemProbeDataIssueName}))
	component.pollHealth(context.Background())
	require.Nil(t, store.GetIssue(id), "plain reports preserve ownership after resolution")
	require.Equal(t, []string{id, id}, store.ResolvedIDs())
}

type healthTestTemplateWithoutPrefix struct {
	issues.Template
}

func TestHealthPollSkippedTemplatesDoNotBlockReconciliation(t *testing.T) {
	for _, missing := range []string{"template", "prefix"} {
		t.Run(missing, func(t *testing.T) {
			component, store, provider := newHealthTestComponent(t)
			addHealthTestSnapshot(provider, flavor.SystemProbe, healthTestReport())
			id := issues.RemoteIssueID(gpuenvironment.SystemProbeDataIssueID, flavor.SystemProbe, "test-host")
			component.pollHealth(context.Background())
			require.NotNil(t, store.GetIssue(id))
			component.issueRegistry = registrymock.New(t)
			if missing == "prefix" {
				component.issueRegistry = registrymock.New(t, registrymock.WithTemplate(gpuenvironment.SystemProbeDataIssueName,
					healthTestTemplateWithoutPrefix{Template: gpuenvironment.NewSystemProbeDataIssue()}))
			}
			component.pollHealth(context.Background())
			require.Nil(t, store.GetIssue(id))
			require.Equal(t, []string{id}, store.ResolvedIDs())
		})
	}
}
