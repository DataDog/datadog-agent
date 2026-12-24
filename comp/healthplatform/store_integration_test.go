// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package healthplatform

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	healthplatformpayload "github.com/DataDog/agent-payload/v5/healthplatform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	schemanoopfx "github.com/DataDog/datadog-agent/comp/core/schema/fx-noop"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	forwarderimpl "github.com/DataDog/datadog-agent/comp/healthplatform/forwarder/impl"
	admisconfig "github.com/DataDog/datadog-agent/comp/healthplatform/issues/ad-misconfiguration"
	storedef "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	storeimpl "github.com/DataDog/datadog-agent/comp/healthplatform/store/impl"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
	fakeintakeserver "github.com/DataDog/datadog-agent/test/fakeintake/server"
)

// team: fleet-remediation

// These tests cover the asynchronous store through the whole pipeline, as a direct reporter such as Autodiscovery
// uses it: ReportIssue and ResolveIssue only queue the change, the store's worker applies it, the egress sends it, and
// the persister saves it. They run in a testing/synctest bubble against an in-memory fakeintake, like
// TestInvalidConfigPayload, so the test knows when the queued changes were applied and sent rather than polling.

// storeTestIssueName and storeTestIssueType identify the issues these tests report directly to the store, apart
// from those the bundle's own checks report
const (
	storeTestIssueName = "Store integration test issue"
	storeTestIssueType = "store_integration_test"
)

// storeTestEnv starts an in-memory fakeintake the Agent forwarder reaches, and returns its client and the options of
// a health platform bundle sending to it, persisting under runPath. overrides change the configuration further.
func storeTestEnv(t *testing.T, runPath string, overrides ...func(config.Component)) (*fakeintakeclient.Client, fx.Option) {
	t.Helper()
	listener := newPipeListener()
	ready := make(chan bool, 1)
	fi := fakeintakeserver.NewServer(
		fakeintakeserver.WithListener(listener, "http://"+pipeListenerAddress),
		fakeintakeserver.WithReadyChannel(ready),
	)
	fi.Start()
	require.True(t, <-ready, "fakeintake server did not become ready")
	t.Cleanup(func() { _ = fi.Stop() })
	clientTransport := listener.transport()
	t.Cleanup(clientTransport.CloseIdleConnections)
	fiClient := fakeintakeclient.NewClient(fi.URL(), fakeintakeclient.WithHTTPTransport(clientTransport))
	agentTransport := listener.transport()
	t.Cleanup(agentTransport.CloseIdleConnections)
	forwarderimpl.SetTransport(t, agentTransport)

	// clear the inherited DD_* and proxy variables, which the configuration would read, and point DOCKER_HOST away from
	// the host sockets: see setScenarioEnv
	setScenarioEnv(t, "")

	return fiClient, fx.Options(
		Bundle(),
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component {
			cfg := config.NewMock(t)
			cfg.SetInTest("api_key", "0000001")
			cfg.SetInTest("run_path", runPath)
			cfg.SetInTest("health_platform.enabled", true)
			// the issues are persisted under run_path, even when the test runs on Kubernetes
			cfg.SetInTest("health_platform.persist_on_kubernetes", true)
			cfg.SetInTest("health_platform.forwarder.dd_url", fi.URL())
			cfg.SetInTest("health_platform.forwarder.interval", "100ms")
			for _, override := range overrides {
				override(cfg)
			}
			return cfg
		}),
		telemetrymock.Module(),
		schemanoopfx.Module(),
		hostnameinterface.MockModule(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	)
}

func storeTestIssue(id string) *healthplatformpayload.Issue {
	return &healthplatformpayload.Issue{
		Id:        id,
		IssueName: storeTestIssueName,
		IssueType: storeTestIssueType,
		Title:     "Store integration test issue " + id,
		Source:    "store-integration-test",
	}
}

// receivedIssues returns, in arrival order, every version of the issue with the given ID the intake received
func receivedIssues(t *testing.T, fiClient *fakeintakeclient.Client, id string) []*healthplatformpayload.Issue {
	t.Helper()
	received, err := fiClient.GetAgentHealth()
	require.NoError(t, err)
	var versions []*healthplatformpayload.Issue
	for _, payload := range received {
		if issue, found := payload.Issues[id]; found {
			versions = append(versions, issue)
		}
	}
	return versions
}

func issueState(issue *healthplatformpayload.Issue) healthplatformpayload.IssueState {
	return issue.GetPersistedIssue().GetState()
}

// TestStoreReportAndResolveReachIntake checks that an issue reported directly to the store, without waiting for it
// to apply, reaches the intake, and that its resolution follows as a resolved issue.
func TestStoreReportAndResolveReachIntake(t *testing.T) {
	initProcessGlobals()
	synctest.Test(t, func(t *testing.T) {
		fiClient, opts := storeTestEnv(t, t.TempDir())
		store := fxutil.Test[storedef.Component](t, opts)

		require.NoError(t, store.ReportIssue(storeTestIssue("store-test:active")))
		waitForReports()
		versions := receivedIssues(t, fiClient, "store-test:active")
		require.NotEmpty(t, versions, "the reported issue never reached the intake")
		latest := versions[len(versions)-1]
		assert.Equal(t, storeTestIssueType, latest.GetIssueType())
		assert.Equal(t, healthplatformpayload.IssueState_ISSUE_STATE_ACTIVE, issueState(latest))

		store.ResolveIssue("store-test:active")
		waitForReports()
		versions = receivedIssues(t, fiClient, "store-test:active")
		latest = versions[len(versions)-1]
		assert.Equal(t, healthplatformpayload.IssueState_ISSUE_STATE_RESOLVED, issueState(latest), "the resolution never reached the intake")
		assert.NotEmpty(t, latest.GetPersistedIssue().GetResolvedAt())
	})
}

// TestUnknownSeverityReachesIntakeAsUnspecified checks that an issue reported with a severity outside IssueSeverity,
// which proto3 accepts, reaches the intake with ISSUE_SEVERITY_UNSPECIFIED: the store normalizes it, and egress sends
// the normalized issue rather than the reported value, or nothing.
func TestUnknownSeverityReachesIntakeAsUnspecified(t *testing.T) {
	initProcessGlobals()
	synctest.Test(t, func(t *testing.T) {
		fiClient, opts := storeTestEnv(t, t.TempDir())
		store := fxutil.Test[storedef.Component](t, opts)

		issue := storeTestIssue("store-test:unknown-severity")
		issue.Severity = healthplatformpayload.IssueSeverity(999)
		require.NoError(t, store.ReportIssue(issue))
		waitForReports()

		versions := receivedIssues(t, fiClient, "store-test:unknown-severity")
		require.NotEmpty(t, versions, "the issue never reached the intake")
		assert.Equal(t, healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_UNSPECIFIED, versions[len(versions)-1].GetSeverity())
	})
}

// TestBundleRaisesAutodiscoveryNewIssueLimit checks the bundle's wiring of NewIssueLimits: with the worker held,
// Autodiscovery's issue types accept autodiscoveryNewIssueLimit pending new issues, where other types stop at the
// store's default.
func TestBundleRaisesAutodiscoveryNewIssueLimit(t *testing.T) {
	initProcessGlobals()
	synctest.Test(t, func(t *testing.T) {
		gate := storeimpl.GateWorker(t)
		_, opts := storeTestEnv(t, t.TempDir())
		store := fxutil.Test[storedef.Component](t, opts)

		gate.Hold()
		require.NoError(t, store.ReportIssue(storeTestIssue("store-test:parked")))
		gate.WaitParked(t)
		accepted := func(name, issueType string) int {
			for i := 0; ; i++ {
				err := store.ReportIssue(&healthplatformpayload.Issue{Id: fmt.Sprintf("%s:%d", name, i), IssueName: name, IssueType: issueType})
				if err != nil {
					require.ErrorIs(t, err, storedef.ErrQueueFull)
					return i
				}
			}
		}
		assert.Equal(t, autodiscoveryNewIssueLimit, accepted(admisconfig.AnnotationIssueName, admisconfig.AnnotationIssueType))
		assert.Equal(t, autodiscoveryNewIssueLimit, accepted(admisconfig.TemplateIssueName, admisconfig.TemplateIssueType))
		other := accepted("Some Other Issue", "some_other_issue")
		assert.Less(t, other, autodiscoveryNewIssueLimit, "other types keep the store's smaller default")
		assert.Positive(t, other)
		gate.Release()
	})
}

// TestInvalidUTF8TitleReachesIntake checks that an issue whose title isn't valid UTF-8 still reaches the intake: the
// store only rejects invalid names, and egress sends JSON, which replaces the invalid bytes.
func TestInvalidUTF8TitleReachesIntake(t *testing.T) {
	initProcessGlobals()
	synctest.Test(t, func(t *testing.T) {
		fiClient, opts := storeTestEnv(t, t.TempDir())
		store := fxutil.Test[storedef.Component](t, opts)

		issue := storeTestIssue("store-test:bad-title")
		issue.Title = "disk \xff full"
		require.NoError(t, store.ReportIssue(issue))
		waitForReports()

		versions := receivedIssues(t, fiClient, "store-test:bad-title")
		require.NotEmpty(t, versions, "the issue never reached the intake")
		assert.Equal(t, "disk \ufffd full", versions[len(versions)-1].GetTitle())
	})
}

// TestReportAndResolveBeforeApplyNeverReachIntake checks that a new issue reported and resolved before the worker
// applies either never reaches the intake: the resolution replaces the pending report, and resolves an issue the
// store never held.
func TestReportAndResolveBeforeApplyNeverReachIntake(t *testing.T) {
	initProcessGlobals()
	synctest.Test(t, func(t *testing.T) {
		gate := storeimpl.GateWorker(t)
		fiClient, opts := storeTestEnv(t, t.TempDir())
		store := fxutil.Test[storedef.Component](t, opts)

		gate.Hold()
		require.NoError(t, store.ReportIssue(storeTestIssue("store-test:parked")))
		gate.WaitParked(t)
		require.NoError(t, store.ReportIssue(storeTestIssue("store-test:short-lived")))
		require.NoError(t, store.ResolveIssue("store-test:short-lived"))
		gate.Release()
		waitForReports()

		assert.NotEmpty(t, receivedIssues(t, fiClient, "store-test:parked"), "the intake received the other issue")
		assert.Empty(t, receivedIssues(t, fiClient, "store-test:short-lived"), "the short-lived issue must not reach the intake")
	})
}

// TestReplacedReportReachesIntakeAsLatest checks that when a report replaces a pending one, the intake receives the
// latest payload and never the replaced one.
func TestReplacedReportReachesIntakeAsLatest(t *testing.T) {
	initProcessGlobals()
	synctest.Test(t, func(t *testing.T) {
		gate := storeimpl.GateWorker(t)
		fiClient, opts := storeTestEnv(t, t.TempDir())
		store := fxutil.Test[storedef.Component](t, opts)

		gate.Hold()
		require.NoError(t, store.ReportIssue(storeTestIssue("store-test:parked")))
		gate.WaitParked(t)
		first := storeTestIssue("store-test:replaced")
		first.Title = "first"
		require.NoError(t, store.ReportIssue(first))
		latest := storeTestIssue("store-test:replaced")
		latest.Title = "latest"
		require.NoError(t, store.ReportIssue(latest))
		gate.Release()
		waitForReports()

		versions := receivedIssues(t, fiClient, "store-test:replaced")
		require.NotEmpty(t, versions, "the issue never reached the intake")
		for _, version := range versions {
			assert.Equal(t, "latest", version.GetTitle(), "the replaced report must not reach the intake")
		}
	})
}

// TestResolveReportResolveEndsActiveLifecycle checks that an active issue resolved, reported again and resolved again
// before the worker applies any of it reaches the intake resolved once, with the FirstSeen of its active lifecycle:
// each call replaces the pending one.
func TestResolveReportResolveEndsActiveLifecycle(t *testing.T) {
	initProcessGlobals()
	synctest.Test(t, func(t *testing.T) {
		gate := storeimpl.GateWorker(t)
		fiClient, opts := storeTestEnv(t, t.TempDir())
		store := fxutil.Test[storedef.Component](t, opts)

		require.NoError(t, store.ReportIssue(storeTestIssue("store-test:reopened")))
		waitForReports()
		versions := receivedIssues(t, fiClient, "store-test:reopened")
		require.NotEmpty(t, versions)
		firstSeen := versions[len(versions)-1].GetPersistedIssue().GetFirstSeen()
		time.Sleep(2 * time.Second) // a new lifecycle would start later; FirstSeen has a one-second resolution

		gate.Hold()
		require.NoError(t, store.ReportIssue(storeTestIssue("store-test:parked")))
		gate.WaitParked(t)
		require.NoError(t, store.ResolveIssue("store-test:reopened"))
		require.NoError(t, store.ReportIssue(storeTestIssue("store-test:reopened")))
		require.NoError(t, store.ResolveIssue("store-test:reopened"))
		gate.Release()
		waitForReports()

		versions = receivedIssues(t, fiClient, "store-test:reopened")
		latest := versions[len(versions)-1]
		assert.Equal(t, healthplatformpayload.IssueState_ISSUE_STATE_RESOLVED, issueState(latest))
		assert.Equal(t, firstSeen, latest.GetPersistedIssue().GetFirstSeen(),
			"the resolution must end the held lifecycle, with its FirstSeen")
	})
}

// TestStorePersistsAcrossRestart checks that stopping the bundle saves the changes queued right before, and that a
// new bundle with the same run_path restores them (draining the queue on stop is covered by the store unit tests): the still-active issue is active again, and resolving it sends the
// FirstSeen of the first run.
func TestStorePersistsAcrossRestart(t *testing.T) {
	initProcessGlobals()
	synctest.Test(t, func(t *testing.T) {
		runPath := t.TempDir()

		// First run: queue the changes right before stopping, so the final save on stop is what persists them.
		_, firstOpts := storeTestEnv(t, runPath)
		app, store, err := fxutil.TestApp[storedef.Component](firstOpts)
		require.NoError(t, err)
		// TestApp does not stop the app: stop it on a failure before the explicit stop below, so the bubble exits with
		// the failure rather than a deadlock
		stopped := false
		t.Cleanup(func() {
			if !stopped {
				_ = app.Stop(context.Background()) //nolint:usetesting
			}
		})
		waitForReports() // the bundle's startup checks finished
		require.NoError(t, store.ReportIssue(storeTestIssue("store-test:ongoing")))
		require.NoError(t, store.ReportIssue(storeTestIssue("store-test:fixed")))
		waitForReports() // applied, so that the resolution below doesn't fold into the report
		store.ResolveIssue("store-test:fixed")
		stopped = true
		require.NoError(t, app.Stop(t.Context()))

		data, err := os.ReadFile(filepath.Join(runPath, "health-platform", "issues.json"))
		require.NoError(t, err, "stop must save the issues")
		var saved struct {
			Issues map[string]struct {
				State     string `json:"state"`
				FirstSeen string `json:"first_seen"`
			} `json:"issues"`
		}
		require.NoError(t, json.Unmarshal(data, &saved))
		require.Contains(t, saved.Issues, "store-test:ongoing", "a change queued right before stop must be in the final save")
		require.Contains(t, saved.Issues, "store-test:fixed")
		firstSeen := saved.Issues["store-test:ongoing"].FirstSeen
		require.NotEmpty(t, firstSeen)
		assert.Equal(t, "active", saved.Issues["store-test:ongoing"].State)
		assert.Equal(t, "resolved", saved.Issues["store-test:fixed"].State, "a resolution queued right before stop must be in the final save")

		// Second run: the store restores the issues saved by the first one.
		fiClient, secondOpts := storeTestEnv(t, runPath)
		store = fxutil.Test[storedef.Component](t, secondOpts)
		active := store.GetActiveIssueIDsByIssueName(storeTestIssueName)
		assert.Contains(t, active, "store-test:ongoing", "the active issue must be restored")
		assert.NotContains(t, active, "store-test:fixed", "the resolved issue must stay resolved")

		store.ResolveIssue("store-test:ongoing")
		waitForReports()
		versions := receivedIssues(t, fiClient, "store-test:ongoing")
		require.NotEmpty(t, versions, "the resolution of the restored issue never reached the intake")
		latest := versions[len(versions)-1]
		assert.Equal(t, healthplatformpayload.IssueState_ISSUE_STATE_RESOLVED, issueState(latest))
		assert.Equal(t, firstSeen, latest.GetPersistedIssue().GetFirstSeen(), "the restored issue keeps the FirstSeen of the first run")
	})
}

// slowSaveDelay is how long every save of the store takes in TestSlowIssueProcessingDoesNotBlockReporters: longer
// than the 10 s persist interval, so a save is still in progress when the next one is due
const slowSaveDelay = 30 * time.Second

// TestSlowIssueProcessingDoesNotBlockReporters checks the stall the asynchronous store removes: Autodiscovery called
// ReportIssue while holding its config lock, and ReportIssue saved the issue state before returning, so a slow save
// stalled the caller. Here every save takes slowSaveDelay. A reporter, standing in for Autodiscovery, reports an issue
// every second while saves are stuck, and resolves some after the report applies or immediately behind it. Calls
// must return without waiting, changes must apply, and active issues and known resolutions must reach intake. A
// regression that makes ReportIssue or ResolveIssue wait on a timer or a channel fails the test; one that makes it
// wait on a mutex held during the save hangs it instead, since a goroutine blocked on a mutex keeps the bubble clock,
// and so the save, from advancing.
func TestSlowIssueProcessingDoesNotBlockReporters(t *testing.T) {
	initProcessGlobals()
	synctest.Test(t, func(t *testing.T) {
		saves := storeimpl.SetSaveDelay(t, slowSaveDelay)
		runPath := t.TempDir()
		fiClient, opts := storeTestEnv(t, runPath)
		store := fxutil.Test[storedef.Component](t, opts)
		// Registered after fxutil.Test, so it runs before the stop, also on a failure: let the stuck save finish and make
		// the final one fast, so the stop meets its deadline.
		t.Cleanup(func() {
			saves.SpeedUp()
			time.Sleep(slowSaveDelay)
		})

		// Report for longer than the persist interval plus one save, so reports keep coming while a save is stuck.
		const reports = 35
		for i := range reports {
			id := fmt.Sprintf("store-test:slow:%d", i)
			start := time.Now()
			require.NoError(t, store.ReportIssue(storeTestIssue(id)))
			// In the bubble, time only moves while every goroutine is blocked: a call waiting on the save would
			// advance it.
			require.Zero(t, time.Since(start), "ReportIssue %d waited for the issue to be processed", i)
			if i%2 == 1 {
				if i%4 == 1 {
					// Ensure the report applied; the resolution must end an existing lifecycle.
					synctest.Wait()
					require.NotNil(t, store.GetIssue(id), "the report of %s was not applied", id)
				}
				// Otherwise resolve right behind the report, as a direct reporter can do.
				start = time.Now()
				require.NoError(t, store.ResolveIssue(id))
				require.Zero(t, time.Since(start), "ResolveIssue %d waited for the issue to be processed", i)
			}
			time.Sleep(time.Second)
		}

		// The first save started at the first persist tick and is still in progress: nothing is written yet.
		require.Positive(t, saves.Started(), "no slow save started while the reports came in")
		_, err := os.Stat(filepath.Join(runPath, "health-platform", "issues.json"))
		require.ErrorIs(t, err, os.ErrNotExist, "the slow save should still be in progress")

		// Reports and resolutions still apply and reach intake while persistence is stuck.
		waitForReports()
		for i := range reports {
			id := fmt.Sprintf("store-test:slow:%d", i)
			if i%2 == 1 {
				assert.Nil(t, store.GetIssue(id), "the resolution of %s was not applied", id)
				if i%4 == 1 {
					versions := receivedIssues(t, fiClient, id)
					require.NotEmpty(t, versions, "the resolution of %s never reached intake while saves were slow", id)
					assert.Equal(t, healthplatformpayload.IssueState_ISSUE_STATE_RESOLVED, issueState(versions[len(versions)-1]))
				}
			} else {
				assert.NotNil(t, store.GetIssue(id), "the report of %s was not applied", id)
				assert.NotEmpty(t, receivedIssues(t, fiClient, id), "issue %s never reached intake while saves were slow", id)
			}
		}
	})
}

// TestResolutionUnderLoadReachesIntake checks, through the whole pipeline, that a reporter flooding the store with new
// issues neither loses a resolution nor crowds out other reporters: while its new issues are refused with
// ErrQueueFull, a resolution and another IssueType's new issue are admitted, and both reach the intake once the store
// catches up. Resolving an unknown issue succeeds without sending a resolution.
func TestResolutionUnderLoadReachesIntake(t *testing.T) {
	initProcessGlobals()
	synctest.Test(t, func(t *testing.T) {
		gate := storeimpl.GateWorker(t)
		// Slow egress avoids repeatedly resending all the queued issues while the test fills and drains the store.
		const egressInterval = 10 * time.Second
		fiClient, opts := storeTestEnv(t, t.TempDir(), func(cfg config.Component) {
			cfg.SetInTest("health_platform.forwarder.interval", egressInterval.String())
		})
		store := fxutil.Test[storedef.Component](t, opts)
		waitForEgress := func() {
			synctest.Wait()
			time.Sleep(egressInterval + reportsWait)
			synctest.Wait()
		}

		require.NoError(t, store.ReportIssue(storeTestIssue("store-test:resolved-under-load")))
		waitForEgress()
		require.NotEmpty(t, receivedIssues(t, fiClient, "store-test:resolved-under-load"), "the reported issue never reached the intake")

		// Hold the worker, wait until it is held on a change, and report new issues until they are refused.
		gate.Hold()
		require.NoError(t, store.ReportIssue(storeTestIssue("store-test:held")))
		gate.WaitParked(t)
		refused := false
		for i := 0; i < 10_000 && !refused; i++ {
			err := store.ReportIssue(storeTestIssue(fmt.Sprintf("store-test:filler:%d", i)))
			if err != nil {
				require.ErrorIs(t, err, storedef.ErrQueueFull)
				refused = true
			}
		}
		require.True(t, refused, "new issues were never refused")

		require.NoError(t, store.ResolveIssue("store-test:resolved-under-load"), "a resolution must be admitted under load")
		require.NoError(t, store.ResolveIssue("store-test:unknown"), "resolving an unknown issue changes nothing")
		other := storeTestIssue("store-test:other-name")
		other.IssueName = "Another store integration test issue"
		other.IssueType = "another_store_integration_test_issue"
		require.NoError(t, store.ReportIssue(other), "another IssueType must not be crowded out")

		gate.Release()
		waitForEgress()
		versions := receivedIssues(t, fiClient, "store-test:resolved-under-load")
		require.NotEmpty(t, versions)
		assert.Equal(t, healthplatformpayload.IssueState_ISSUE_STATE_RESOLVED, issueState(versions[len(versions)-1]),
			"the resolution admitted under load must reach the intake")
		assert.Empty(t, receivedIssues(t, fiClient, "store-test:unknown"), "the intake must not receive a resolution of an unknown issue")
		assert.Nil(t, store.GetIssue("store-test:resolved-under-load"))
		assert.NotEmpty(t, receivedIssues(t, fiClient, "store-test:other-name"), "the other IssueType's issue never reached the intake")
		assert.NotNil(t, store.GetIssue("store-test:filler:0"), "the admitted new issues must still apply once the worker resumes")
	})
}
