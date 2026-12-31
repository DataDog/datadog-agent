// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build python && test

package python

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	healthplatformpayload "github.com/DataDog/agent-payload/v5/healthplatform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	yaml "go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issueregistry/utils/selfident"
	healthplatformstore "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	storefx "github.com/DataDog/datadog-agent/comp/healthplatform/store/fx"
	storeimpl "github.com/DataDog/datadog-agent/comp/healthplatform/store/impl"
	healthplatformmock "github.com/DataDog/datadog-agent/comp/healthplatform/store/mock"
	remotenoopfx "github.com/DataDog/datadog-agent/comp/healthplatform/store/remote/fx-noop"
	"github.com/DataDog/datadog-agent/pkg/collector/externalhost"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	pkgconfigmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/obfuscate"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clustername"
	"github.com/DataDog/datadog-agent/pkg/version"
)

import "C"

func testGetVersion(t *testing.T) {
	var v *C.char
	GetVersion(&v)
	require.NotNil(t, v)

	av, _ := version.Agent()
	assert.Equal(t, av.GetNumber(), C.GoString(v))
}

func testGetHostname(t *testing.T) {
	var h *C.char
	GetHostname(&h)
	require.NotNil(t, h)

	hname, _ := hostname.Get(t.Context())
	assert.Equal(t, hname, C.GoString(h))
}

func testGetClusterName(t *testing.T) {
	var ch *C.char
	GetClusterName(&ch)
	require.NotNil(t, ch)

	assert.Equal(t, clustername.GetClusterName(t.Context(), ""), C.GoString(ch))
}

func testHeaders(t *testing.T) {
	var headers *C.char
	Headers(&headers)
	require.NotNil(t, headers)

	h := httpHeaders()
	jsonPayload, _ := json.Marshal(h)
	assert.Equal(t, string(jsonPayload), C.GoString(headers))
}

func testGetConfig(t *testing.T) {
	var config *C.char

	GetConfig(C.CString("does not exist"), &config)
	require.Nil(t, config)

	GetConfig(C.CString("cmd_port"), &config)
	require.NotNil(t, config)
	assert.Equal(t, "5001", C.GoString(config))
}

func testSetExternalTags(t *testing.T) {
	ctags := []*C.char{C.CString("tag1"), C.CString("tag2"), nil}

	SetExternalTags(C.CString("test_hostname"), C.CString("test_source_type"), &ctags[0])

	payload := externalhost.GetPayload()
	require.NotNil(t, payload)

	yamlPayload, _ := yaml.Marshal(payload)
	assert.Equal(t,
		"- - test_hostname\n  - test_source_type:\n        - tag1\n        - tag2\n",
		string(yamlPayload))
}

func testEmitAgentTelemetry(t *testing.T) {
	EmitAgentTelemetry(C.CString("test_check"), C.CString("test_metric"), 1.0, C.CString("gauge"))

	// Test second time for laziness check
	EmitAgentTelemetry(C.CString("test_check"), C.CString("test_metric"), 1.0, C.CString("gauge"))

	// Test for lock problems
	wg := sync.WaitGroup{}
	for range 100 {
		wg.Go(func() {
			time.Sleep(time.Millisecond * time.Duration(rand.IntN(10)))
			EmitAgentTelemetry(C.CString("test_check"), C.CString("test_metric"), 1.0, C.CString("gauge"))
		})
	}
	wg.Wait()

	// Test that changing the metric type doesn't crash the agent for all the permutations
	EmitAgentTelemetry(C.CString("test_check"), C.CString("test_metric"), 1.0, C.CString("counter"))
	EmitAgentTelemetry(C.CString("test_check"), C.CString("test_counter"), 1.0, C.CString("histogram"))

	EmitAgentTelemetry(C.CString("test_check"), C.CString("test_counter"), 1.0, C.CString("counter"))
	EmitAgentTelemetry(C.CString("test_check"), C.CString("test_counter"), 1.0, C.CString("counter"))
	EmitAgentTelemetry(C.CString("test_check"), C.CString("test_counter"), 1.0, C.CString("histogram"))
	EmitAgentTelemetry(C.CString("test_check"), C.CString("test_counter"), 1.0, C.CString("gauge"))

	EmitAgentTelemetry(C.CString("test_check"), C.CString("test_histogram"), 1.0, C.CString("histogram"))
	EmitAgentTelemetry(C.CString("test_check"), C.CString("test_histogram"), 1.0, C.CString("histogram"))
	EmitAgentTelemetry(C.CString("test_check"), C.CString("test_histogram"), 1.0, C.CString("counter"))
	EmitAgentTelemetry(C.CString("test_check"), C.CString("test_histogram"), 1.0, C.CString("gauge"))

	assert.True(t, true)
}

func testObfuscaterConfig(t *testing.T) {
	pkgconfigmodel.CleanOverride(t)
	_ = pkgconfigmock.New(t)
	// A fresh obfuscator, built from this test's config: the package's shared one may already exist, built by another
	// test from its config, or by an earlier run of this test and stopped. Stopping a stopped obfuscator blocks forever.
	resetObfuscator := func() {
		if obfuscator != nil {
			obfuscator.Stop()
		}
		obfuscator = nil
		// the next init decodes into it, and its Mongo slices can be the package defaults it would then overwrite
		obfuscaterConfig = obfuscate.Config{}
		obfuscatorLoader = sync.Once{}
	}
	resetObfuscator()
	t.Cleanup(resetObfuscator)
	lazyInitObfuscator()
	expected := obfuscate.Config{
		ES: obfuscate.JSONConfig{
			Enabled:            true,
			KeepValues:         []string{},
			ObfuscateSQLValues: []string{},
		},
		OpenSearch: obfuscate.JSONConfig{
			Enabled:            true,
			KeepValues:         []string{},
			ObfuscateSQLValues: []string{},
		},
		Mongo:                defaultMongoObfuscateSettings,
		SQLExecPlan:          defaultSQLPlanObfuscateSettings,
		SQLExecPlanNormalize: defaultSQLPlanNormalizeSettings,
		HTTP: obfuscate.HTTPConfig{
			RemoveQueryString: false,
			RemovePathDigits:  false,
		},
		Redis: obfuscate.RedisConfig{
			Enabled:       true,
			RemoveAllArgs: false,
		},
		Valkey: obfuscate.ValkeyConfig{
			Enabled:       true,
			RemoveAllArgs: false,
		},
		Memcached: obfuscate.MemcachedConfig{
			Enabled:     true,
			KeepCommand: false,
		},
		CreditCard: obfuscate.CreditCardsConfig{
			Enabled:    true,
			Luhn:       false,
			KeepValues: []string{},
		},
		Cache: obfuscate.CacheConfig{
			Enabled: true,
			MaxSize: 5000000,
		},
	}
	assert.Equal(t, expected, obfuscaterConfig)
}

func testPostgresPlanKeepValues(t *testing.T) {
	o := obfuscate.NewObfuscator(obfuscate.Config{
		SQLExecPlan:          defaultSQLPlanObfuscateSettings,
		SQLExecPlanNormalize: defaultSQLPlanNormalizeSettings,
	})
	defer o.Stop()

	rawPlan := `{"Plan":{"Node Type":"ModifyTable","Operation":"Update","Disabled":false,"Plans":[{"Node Type":"Nested Loop","Join Type":"Inner","Inner Unique":true,"Disabled":true,"Startup Cost":0.42,"Total Cost":12.34,"Plan Rows":5,"Plan Width":16,"Filter":"(id = 42)"}]}}`

	obfuscated, err := o.ObfuscateSQLExecPlan(rawPlan, false)
	require.NoError(t, err)
	assert.JSONEq(t,
		`{"Plan":{"Node Type":"ModifyTable","Operation":"Update","Disabled":false,"Plans":[{"Node Type":"Nested Loop","Join Type":"Inner","Inner Unique":true,"Disabled":true,"Startup Cost":0.42,"Total Cost":12.34,"Plan Rows":5,"Plan Width":16,"Filter":"( id = ? )"}]}}`,
		obfuscated,
		"plan definition should preserve Disabled, Inner Unique, and Operation while obfuscating SQL literals",
	)

	normalized, err := o.ObfuscateSQLExecPlan(rawPlan, true)
	require.NoError(t, err)
	assert.JSONEq(t,
		`{"Plan":{"Node Type":"ModifyTable","Operation":"?","Disabled":false,"Plans":[{"Node Type":"Nested Loop","Join Type":"Inner","Inner Unique":"?","Disabled":true,"Startup Cost":"?","Total Cost":"?","Plan Rows":"?","Plan Width":"?","Filter":"( id = ? )"}]}}`,
		normalized,
		"plan normalization should preserve Disabled for PG 18+ signatures while keeping Inner Unique and Operation obfuscated to avoid pre-PG18 signature churn",
	)

	// Confirm toggling Disabled changes the normalized output (and therefore db.plan.signature).
	planDisabledFalse := `{"Plan":{"Node Type":"Seq Scan","Disabled":false}}`
	planDisabledTrue := `{"Plan":{"Node Type":"Seq Scan","Disabled":true}}`
	normFalse, err := o.ObfuscateSQLExecPlan(planDisabledFalse, true)
	require.NoError(t, err)
	normTrue, err := o.ObfuscateSQLExecPlan(planDisabledTrue, true)
	require.NoError(t, err)
	assert.NotEqual(t, normFalse, normTrue)
}

func testReportIssue(t *testing.T) {
	hp := healthplatformmock.New(t)
	SetHealthPlatform(hp)
	t.Cleanup(func() { SetHealthPlatform(nil) })

	t.Run("partial_json_id_only", func(t *testing.T) {
		var errOut *C.char
		ReportIssue(C.CString("integration:mysql"), C.CString(`{"id":"partial-minimal"}`), &errOut)
		require.Nil(t, errOut, reportIssueErrMsg(errOut))
		got := hp.GetIssue("partial-minimal")
		require.NotNil(t, got)
		assert.Equal(t, "partial-minimal", got.Id)
		assert.Empty(t, got.IssueName, "optional proto fields omitted in JSON should unmarshal as empty")
		assert.Equal(t, "integration:mysql", got.Source, "ReportIssue sets Source from check name")
	})

	t.Run("partial_json_subset_of_fields", func(t *testing.T) {
		var errOut *C.char
		payload := `{"id":"partial-rich","issueName":"conn-timeout","title":"DB timeout","severity":"ISSUE_SEVERITY_MEDIUM"}`
		ReportIssue(C.CString("py:check"), C.CString(payload), &errOut)
		require.Nil(t, errOut, reportIssueErrMsg(errOut))
		got := hp.GetIssue("partial-rich")
		require.NotNil(t, got)
		assert.Equal(t, "partial-rich", got.Id)
		assert.Equal(t, "conn-timeout", got.IssueName)
		assert.Equal(t, "DB timeout", got.Title)
		assert.Equal(t, healthplatformpayload.IssueSeverity_ISSUE_SEVERITY_MEDIUM, got.Severity)
		assert.Equal(t, "py:check", got.Source)
		assert.Empty(t, got.Description)
	})

	t.Run("missing_id_rejected", func(t *testing.T) {
		var errOut *C.char
		ReportIssue(C.CString("c"), C.CString(`{"issueName":"orphan-name"}`), &errOut)
		require.NotNil(t, errOut)
		assert.Contains(t, C.GoString(errOut), "empty or null id")
	})

	t.Run("queue_full_not_fatal", func(t *testing.T) {
		SetHealthPlatform(healthplatformmock.New(t, healthplatformmock.WithReportIssueError("dropped", healthplatformstore.ErrQueueFull)))
		t.Cleanup(func() { SetHealthPlatform(hp) })
		var errOut *C.char
		ReportIssue(C.CString("c"), C.CString(`{"id":"dropped","issueName":"n"}`), &errOut)
		assert.Nil(t, errOut, "a report dropped on a full queue must not raise in the check: %s", reportIssueErrMsg(errOut))
	})

	t.Run("other_store_errors_raise", func(t *testing.T) {
		SetHealthPlatform(healthplatformmock.New(t, healthplatformmock.WithReportIssueError("rejected", errors.New("store failure"))))
		t.Cleanup(func() { SetHealthPlatform(hp) })
		var errOut *C.char
		ReportIssue(C.CString("c"), C.CString(`{"id":"rejected","issueName":"n"}`), &errOut)
		require.NotNil(t, errOut)
		assert.Contains(t, C.GoString(errOut), "store failure")
	})

	t.Run("invalid_json_rejected", func(t *testing.T) {
		var errOut *C.char
		ReportIssue(C.CString("c"), C.CString(`{`), &errOut)
		require.NotNil(t, errOut)
		assert.NotEmpty(t, C.GoString(errOut))
	})
}

// testReportIssueRealStore checks the report_issue binding against the real health platform store rather than a mock:
// what a check gets back while the store runs, and once it stops, when it returns ErrQueueFull for every report, as it
// does when its queue is full. rtloader's own tests check that the binding's error becomes a RuntimeError in Python.
func testReportIssueRealStore(t *testing.T) {
	// Not on Kubernetes, wherever the test runs: the store would look up this agent's cluster identity.
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	t.Setenv("KUBERNETES", "")
	env.SetFeatures(t)
	// in memory: file I/O in the bubble would keep its time from advancing, so the stop timeout couldn't fire
	saved := storeimpl.UseMemoryPersistence(t)
	synctest.Test(t, func(t *testing.T) {
		app, store, err := fxutil.TestApp[healthplatformstore.Component](
			storefx.Module(),
			remotenoopfx.Module(),
			fx.Provide(func() *selfident.SelfIdent { return selfident.New(nil) }),
			fx.Provide(func() log.Component { return logmock.New(t) }),
			fx.Provide(func() config.Component {
				cfg := config.NewMock(t)
				cfg.SetInTest("health_platform.enabled", true)
				return cfg
			}),
			// a registry of its own: the store doesn't unregister its metrics when it stops, so a shared one would panic
			// on duplicate registration when the test runs again in the same process
			fx.Provide(func() telemetry.Component { return telemetryimpl.NewMockComponent() }),
			hostnameinterface.MockModule(),
		)
		stop := func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second) //nolint:usetesting // also used in t.Cleanup, where t.Context() is already cancelled
			defer cancel()
			return app.Stop(ctx)
		}
		stopped := false
		// Registered before checking err: TestApp can return a started app with an error.
		t.Cleanup(func() {
			if app != nil && !stopped {
				_ = stop()
			}
		})
		require.NoError(t, err)
		SetHealthPlatform(store)
		t.Cleanup(func() { SetHealthPlatform(nil) })

		var errOut *C.char
		ReportIssue(C.CString("py:check"), C.CString(`{"id":"real-store","issueName":"n"}`), &errOut)
		require.Nil(t, errOut, reportIssueErrMsg(errOut))

		errOut = nil
		ReportIssue(C.CString("py:check"), C.CString(`{"id":"no-name"}`), &errOut)
		require.NotNil(t, errOut, "an invalid report must still raise")
		assert.Contains(t, C.GoString(errOut), "issue name cannot be empty")

		stopped = true
		require.NoError(t, stop())
		// stopping drains the queued reports and saves them
		assert.NotNil(t, store.GetIssue("real-store"), "the valid report never reached the store")
		require.NotNil(t, saved.Last(), "the store didn't save when it stopped")
		assert.Contains(t, saved.Last().Issues, "real-store", "the final save is missing the valid report")
		require.ErrorIs(t, store.ReportIssue(&healthplatformpayload.Issue{Id: "after-stop", IssueName: "n"}), healthplatformstore.ErrQueueFull,
			"the stopped store drops every report, as a full one does")
		errOut = nil
		ReportIssue(C.CString("py:check"), C.CString(`{"id":"after-stop","issueName":"n"}`), &errOut)
		assert.Nil(t, errOut, "a report the store drops must not raise in the check: %s", reportIssueErrMsg(errOut))
		assert.Nil(t, store.GetIssue("after-stop"), "the report must have been dropped")
	})
}

func testResolveIssue(t *testing.T) {
	t.Run("resolves", func(t *testing.T) {
		hp := healthplatformmock.New(t, healthplatformmock.WithIssue(&healthplatformpayload.Issue{Id: "to-resolve", IssueName: "n"}))
		SetHealthPlatform(hp)
		t.Cleanup(func() { SetHealthPlatform(nil) })
		var errOut *C.char
		ResolveIssue(C.CString("to-resolve"), &errOut)
		require.Nil(t, errOut, reportIssueErrMsg(errOut))
		assert.Nil(t, hp.GetIssue("to-resolve"))
	})

	t.Run("queue_full_not_fatal", func(t *testing.T) {
		hp := healthplatformmock.New(t)
		hp.SetResolveIssueError(healthplatformstore.ErrQueueFull)
		SetHealthPlatform(hp)
		t.Cleanup(func() { SetHealthPlatform(nil) })
		var errOut *C.char
		ResolveIssue(C.CString("dropped"), &errOut)
		assert.Nil(t, errOut, "a resolution dropped on a full queue must not raise in the check: %s", reportIssueErrMsg(errOut))
	})

	t.Run("other_store_errors_raise", func(t *testing.T) {
		hp := healthplatformmock.New(t)
		hp.SetResolveIssueError(errors.New("store failure"))
		SetHealthPlatform(hp)
		t.Cleanup(func() { SetHealthPlatform(nil) })
		var errOut *C.char
		ResolveIssue(C.CString("rejected"), &errOut)
		require.NotNil(t, errOut)
		assert.Contains(t, C.GoString(errOut), "store failure")
	})
}

func reportIssueErrMsg(errOut *C.char) string {
	if errOut == nil {
		return ""
	}
	return C.GoString(errOut)
}
