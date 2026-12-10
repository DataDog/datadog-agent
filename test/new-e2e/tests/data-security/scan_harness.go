// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datasecurity

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/sds"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/testcommon/check"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client/agentclient"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
)

// scanEngine is what one engine's suites bring to the shared harness.
// Provisioning, with the integration the provider resolves connections from,
// stays in each suite.
type scanEngine struct {
	name string
	// checkYAML is the base datasecurity.d config; scenario sub tasks are appended to it.
	checkYAML string
	// scenarios are loaded from the engine's fixtures at package init.
	scenarios []scanScenario
	// rcScenarioDir holds the engine's Remote Config scenarios.
	rcScenarioDir string
}

// newScanEngine loads the engine's fixtures from fixtures/<name>/: the base
// datasecurity.yaml, the static scan scenarios and the Remote Config scenarios.
func newScanEngine(name string) scanEngine {
	dir := "fixtures/" + name
	checkYAML, err := fs.ReadFile(fixturesFS, dir+"/datasecurity.yaml")
	if err != nil {
		panic(dir + ": " + err.Error())
	}
	return scanEngine{
		name:          name,
		checkYAML:     string(checkYAML),
		scenarios:     loadScanScenarios(fixturesFS, dir+"/scenarios"),
		rcScenarioDir: dir + "/rc/scenarios",
	}
}

// checkConfig is the datasecurity.d config the suite deploys with the Agent.
func (e scanEngine) checkConfig() string {
	return datasecurityCheckYAML(e.checkYAML, e.scenarios)
}

// scanSuite is a provisioned static scan suite.
type scanSuite interface {
	T() *testing.T
	scanTargets() (*components.RemoteHostAgent, *components.FakeIntake)
}

// staticScanSuite is a scan suite that can read the scanned database directly.
type staticScanSuite interface {
	scanSuite
	// dbState reads the database on the host, not through SDS, so a mutation
	// that ran and then failed later still changes it.
	dbState() any
}

// validate checks the engine's fixtures: the static scenarios parse into a check config and each
// expected payload names its sub task, and the RC scenarios parse and are consistent. Suites call
// it in SetupSuite, so a broken fixture fails before anything is provisioned.
func (e scanEngine) validate() error {
	if e.checkConfig() == "" {
		return fmt.Errorf("%s: empty check config", e.name)
	}
	if len(e.scenarios) == 0 {
		return fmt.Errorf("%s: no scan scenarios", e.name)
	}
	for _, sc := range e.scenarios {
		if len(sc.expected) == 0 {
			return fmt.Errorf("%s: no expected results", sc.name)
		}
		for _, want := range sc.expected {
			if sdsSubTaskID(want) == "" {
				return fmt.Errorf("%s: an expected result names no sub task", sc.name)
			}
		}
	}
	scenarios, err := parseRCScenarios(e)
	if err != nil {
		return err
	}
	if len(scenarios) == 0 {
		return fmt.Errorf("%s: no RC scenarios in %s", e.name, e.rcScenarioDir)
	}
	for _, sc := range scenarios {
		if err := sc.validate(); err != nil {
			return err
		}
	}
	return nil
}

// validate checks the fields an RC scenario sets agree with its delivery.
func (sc rcScenario) validate() error {
	if sc.Name == "" {
		return errors.New("an RC scenario has no name")
	}
	if len(sc.RC) == 0 {
		return fmt.Errorf("%s: no rc payload", sc.Name)
	}
	switch sc.Delivery {
	case "", rcReceived:
		if _, ok := rcApplyStates[sc.ApplyState]; !ok {
			return fmt.Errorf("%s: unknown apply_state %q", sc.Name, sc.ApplyState)
		}
		if sc.ApplyError != "" {
			if sc.ApplyState != "error" {
				return fmt.Errorf("%s: apply_error needs apply_state: error", sc.Name)
			}
			if _, err := regexp.Compile(sc.ApplyError); err != nil {
				return fmt.Errorf("%s: %w", sc.Name, err)
			}
		}
		for _, raw := range sc.Expected {
			if sdsSubTaskID(mustSDSResult(sc.Name, raw)) == "" {
				return fmt.Errorf("%s: an expected result names no sub task", sc.Name)
			}
		}
	case rcNotReceived:
		switch {
		case sc.ApplyState != "":
			return fmt.Errorf("%s: a task that is not received has no apply_state", sc.Name)
		case sc.ApplyError != "":
			return fmt.Errorf("%s: a task that is not received has no apply_error", sc.Name)
		case len(sc.Expected) != 0:
			return fmt.Errorf("%s: a task that is not received is never scanned", sc.Name)
		case sc.Flare != nil:
			return fmt.Errorf("%s: a task that is not received has no flare", sc.Name)
		}
	default:
		return fmt.Errorf("%s: unknown delivery %q", sc.Name, sc.Delivery)
	}
	return nil
}

// runScanScenarios runs the deployed datasecurity check once and waits for
// fakeintake to hold exactly the SDS results the engine's scenarios expect.
// A sub task failure is reported in its payload, not as a check error. The
// database must be in the same state before and after the run.
func runScanScenarios(s staticScanSuite, engine scanEngine) {
	t := s.T()
	agent, fakeintake := s.scanTargets()
	before := s.dbState()
	require.NotEmpty(t, before, "%s: the database should be seeded before the scan", engine.name)

	// The packaged check loads and runs without error. Parse the check output
	// with the shared testcommon helper — no manual struct parsing.
	out, err := agent.Client.CheckWithError(agentclient.WithArgs([]string{"datasecurity", "--json", "--delay", "1000"}))
	require.NoError(t, err, "%s: datasecurity check failed: %s", engine.name, out)
	assert.NotContains(t, out, "'group' or 'others' have rights on it")
	assert.NotContains(t, out, "no valid check found")

	data := check.ParseJSONOutput(t, []byte(out))
	require.NotEmpty(t, data, "empty check JSON: %s", out)
	assert.Equal(t, 0, data[0].Runner.TotalErrors, "datasecurity check reported errors")

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		payloads, err := fakeintake.Client().GetSDSResults()
		require.NoError(c, err)
		assertSDSResults(c, engine.scenarios, aggregatorSDSResults(payloads))
	}, 2*time.Minute, 10*time.Second)

	require.Equal(t, before, s.dbState(), "%s: the database changed; a scan query mutated it", engine.name)
}

// assertSDSResults matches the received payloads to each scenario's sub tasks
// and compares them.
func assertSDSResults(t require.TestingT, scenarios []scanScenario, payloads []*sds.SdsResultPayload) {
	got := sdsResultsBySubTask(payloads)
	for _, sc := range scenarios {
		for id, want := range sdsResultsBySubTask(sc.expected) {
			assertSDSResultsEqual(t, sc.name, id, want, got[id])
		}
	}
}

func aggregatorSDSResults(payloads []*aggregator.SDSResultPayload) []*sds.SdsResultPayload {
	out := make([]*sds.SdsResultPayload, 0, len(payloads))
	for _, p := range payloads {
		out = append(out, &p.SdsResultPayload)
	}
	return out
}

func sdsResultsBySubTask(payloads []*sds.SdsResultPayload) map[string][]*sds.SdsResultPayload {
	got := make(map[string][]*sds.SdsResultPayload)
	for _, p := range payloads {
		id := sdsSubTaskID(p)
		if id == "" {
			continue
		}
		got[id] = append(got[id], p)
	}
	return got
}

func sdsSubTaskID(p *sds.SdsResultPayload) string {
	results := p.GetScanResults()
	if len(results) == 0 {
		return ""
	}
	return results[0].GetScanMetadata().GetScanTaskMetadata().GetSubTaskId()
}

func assertSDSResultsEqual(t require.TestingT, scenario, id string, want, got []*sds.SdsResultPayload) {
	for _, g := range got {
		assertScanTimes(t, g)
	}
	want = comparableSDSResults(want)
	got = comparableSDSResults(got)
	require.NotEmpty(t, got, "missing sds-result for scenario %q sub_task %s", scenario, id)
	for _, g := range got {
		if !containsSDSResult(want, g) {
			assert.Fail(t, "unexpected sds-result",
				"scenario %s sub_task %s\ngot:\n%s", scenario, id, protojson.Format(g))
		}
	}
	for _, w := range want {
		if !containsSDSResult(got, w) {
			assert.Fail(t, "missing sds-result",
				"scenario %s sub_task %s\nwant:\n%s", scenario, id, protojson.Format(w))
		}
	}
}

func containsSDSResult(haystack []*sds.SdsResultPayload, needle *sds.SdsResultPayload) bool {
	for _, p := range haystack {
		if proto.Equal(p, needle) {
			return true
		}
	}
	return false
}

func comparableSDSResults(in []*sds.SdsResultPayload) []*sds.SdsResultPayload {
	out := make([]*sds.SdsResultPayload, len(in))
	for i, p := range in {
		out[i] = comparableSDSResult(p)
	}
	return out
}

// assertScanTimes checks the run-dependent scan timing is reported and consistent.
func assertScanTimes(t require.TestingT, p *sds.SdsResultPayload) {
	for _, result := range p.GetScanResults() {
		meta := result.GetScanMetadata().GetScanTaskMetadata()
		require.NotNil(t, meta.GetStartedAt(), "missing started_at")
		require.NotNil(t, meta.GetEndedAt(), "missing ended_at")
		elapsed := meta.GetEndedAt().AsTime().Sub(meta.GetStartedAt().AsTime())
		assert.Equal(t, elapsed.Milliseconds(), result.GetDuration(), "duration (ms) should match ended_at - started_at")
	}
}

// comparableSDSResult is the single place that strips fields we do not assert
// (timestamp, scan timing) before proto.Equal.
func comparableSDSResult(p *sds.SdsResultPayload) *sds.SdsResultPayload {
	out := proto.Clone(p).(*sds.SdsResultPayload)
	out.Timestamp = 0
	for _, result := range out.GetScanResults() {
		result.Duration = 0
		if meta := result.GetScanMetadata().GetScanTaskMetadata(); meta != nil {
			meta.StartedAt = nil
			meta.EndedAt = nil
		}
	}
	return out
}

// rcSuite is a provisioned Remote Config suite.
type rcSuite interface {
	scanSuite
	Run(name string, subtest func()) bool
}

// clearRCConfigs drops RC configs left by a previous run (reused stack).
func clearRCConfigs(t *testing.T, fakeintake *components.FakeIntake) {
	fi := fakeintake.Client()
	configs, err := fi.RCListConfigs()
	require.NoError(t, err)
	for _, c := range configs {
		require.NoError(t, fi.RCDeleteConfig(fmt.Sprintf("%s/%s/%s/%s", c.OrgID, c.Product, c.ConfigID, c.ConfigName)))
	}
}

// runRCScenarios pushes each scenario through Remote Config and checks the apply state the
// agent reports and the SDS results that reach fakeintake.
func runRCScenarios(s rcSuite, engine scanEngine) {
	t := s.T()
	agent, fakeintake := s.scanTargets()
	fi := fakeintake.Client()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.NoError(c, fi.GetServerHealth())
	}, 5*time.Minute, 20*time.Second, "timed out waiting for fakeintake to be healthy")

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.True(c, agent.Client.IsReady())
	}, 2*time.Minute, 5*time.Second, "timed out waiting for the agent to be ready")

	scenarios := loadRCScenarios(t, engine)
	require.NotEmpty(t, scenarios)
	if slices.ContainsFunc(scenarios, rcScenario.received) {
		// The provider subscribes to the product only once a supported integration is configured.
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.Contains(c, agent.Client.RemoteConfig(), fmt.Sprintf("products:%q", state.ProductDataSecurityDBScanTasks))
		}, 2*time.Minute, 5*time.Second, "timed out waiting for the agent to subscribe to the data security RC product")
	}

	// Polls is cumulative on a reused stack: wait for it to grow instead of for it to be non-zero.
	waitRCPolls(t, fakeintake, 1)

	for _, sc := range scenarios {
		s.Run(sc.Name, func() {
			t := s.T()
			payload, err := json.Marshal(sc.RC)
			require.NoError(t, err)
			id := fmt.Sprintf("e2e-datasec-%s-%s", sc.Name, uuid.NewString())
			if !sc.received() {
				require.NoError(t, fi.RCAddConfig("", state.ProductDataSecurityDBScanTasks, id, "scan-task", payload))
				assertNotReceived(t, agent, fakeintake, id)
				return
			}
			applyState, ok := rcApplyStates[sc.ApplyState]
			require.True(t, ok, "unknown apply_state %q", sc.ApplyState)
			require.NoError(t, fi.RCAddConfig("", state.ProductDataSecurityDBScanTasks, id, "scan-task", payload))

			pattern := fmt.Sprintf(`config_states:\{id:%q[^}]*apply_state:%d`, id, applyState)
			if sc.ApplyError != "" {
				pattern += `[^}]*apply_error:".*` + sc.ApplyError
			}
			assert.EventuallyWithT(t, func(c *assert.CollectT) {
				assert.Regexp(c, pattern, agent.Client.RemoteConfig())
			}, 3*time.Minute, 5*time.Second)

			if len(sc.Expected) == 0 {
				return // rejected task: nothing is scanned
			}
			assert.EventuallyWithT(t, func(c *assert.CollectT) {
				payloads, err := fi.GetSDSResults()
				require.NoError(c, err)
				assertSDSResults(c, []scanScenario{sc.scanScenario(t)}, aggregatorSDSResults(payloads))
			}, 3*time.Minute, 10*time.Second)
			if sc.Flare != nil {
				assertFlareScrubbed(t, agent, fakeintake, *sc.Flare)
			}
		})
	}
}

// waitRCPolls waits until the agent has polled fakeintake Remote Config n more times.
func waitRCPolls(t *testing.T, fakeintake *components.FakeIntake, n uint64) {
	fi := fakeintake.Client()
	before, err := fi.RCStats()
	require.NoError(t, err)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		stats, err := fi.RCStats()
		require.NoError(c, err)
		assert.GreaterOrEqual(c, stats.Polls, before.Polls+n, "agent did not poll fakeintake Remote Config")
	}, 2*time.Minute, 5*time.Second, "timed out waiting for the agent to poll Remote Config")
}

// assertNotReceived checks that a task stored in fakeintake for rcNotReceivedPolls agent polls
// never reached an RC client: no client reports a config state for its id.
func assertNotReceived(t *testing.T, agent *components.RemoteHostAgent, fakeintake *components.FakeIntake, id string) {
	waitRCPolls(t, fakeintake, rcNotReceivedPolls)
	// fakeintake serves the whole repository, so the agent's RC service DB always holds the task;
	// only a client's config_states entry shows that a client received it, and the provider
	// reports a state for every task it schedules.
	rcState := agent.Client.RemoteConfig()
	assert.Contains(t, rcState, id, "the agent's RC service never fetched the scan task")
	assert.NotRegexp(t, fmt.Sprintf(`config_states:\{id:%q`, id), rcState, "an agent RC client received the scan task")
}

func assertFlareScrubbed(t *testing.T, agent *components.RemoteHostAgent, fakeintake *components.FakeIntake, expected flareExpectation) {
	_, err := agent.Client.FlareWithError(
		agentclient.WithArgs([]string{"--email", "e2e@test.com", "--send"}),
	)
	require.NoError(t, err)

	flare, err := fakeintake.Client().GetLatestFlare()
	require.NoError(t, err)
	configCheck, err := flare.GetFileContent("config-check.log")
	require.NoError(t, err)
	for _, value := range expected.Absent {
		assert.NotContains(t, configCheck, value)
	}
	for _, value := range expected.Present {
		assert.Contains(t, configCheck, value)
	}
}
