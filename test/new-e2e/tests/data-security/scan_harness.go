// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datasecurity

import (
	"embed"
	"encoding/json"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/sds"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/testcommon/check"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client/agentclient"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
)

// scanEngine is what one engine's static scan suite brings to the shared
// harness. Provisioning stays in each suite.
type scanEngine struct {
	name string
	// checkYAML is the base datasecurity.d config; scenario sub tasks are appended to it.
	checkYAML string
	// scenarios are loaded from the engine's fixtures at package init.
	scenarios []scanScenario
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

// assertScanFixtures checks the engine's fixtures parse into a check config and
// that every expected payload names its sub task.
func assertScanFixtures(t *testing.T, engine scanEngine) {
	require.NotEmpty(t, engine.checkConfig())
	require.NotEmpty(t, engine.scenarios)
	for _, sc := range engine.scenarios {
		require.NotEmpty(t, sc.expected, sc.name)
		for _, want := range sc.expected {
			require.NotEmpty(t, sdsSubTaskID(want), sc.name)
		}
	}
}

// runScanScenarios runs the deployed datasecurity check once and waits for
// fakeintake to hold exactly the SDS results the engine's scenarios expect.
// A sub task failure is reported in its payload, not as a check error.
func runScanScenarios(s scanSuite, engine scanEngine) {
	t := s.T()
	agent, fakeintake := s.scanTargets()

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

//go:embed fixtures/rc
var rcScenarioFS embed.FS

var rcIDPlaceholder = regexp.MustCompile(`\$\{(?:TASK|SUB_TASK)_ID(?:_[A-Z0-9_]+)?\}`)

// rcEngine is what one engine's Remote Config suite brings to the shared
// harness: the scan task scenarios pushed to the provider. Provisioning, with
// the integration the provider resolves connections from, stays in each suite.
type rcEngine struct {
	name string
	// scenarioDir holds the engine's scenarios, under fixtures/rc.
	scenarioDir string
}

// rcSuite is a provisioned Remote Config suite.
type rcSuite interface {
	scanSuite
	Run(name string, subtest func()) bool
}

// rcScenario is self-contained: the RC payload, the apply state the agent must report, and the
// SDS results that must follow.
type rcScenario struct {
	Name       string            `yaml:"name"`
	RC         map[string]any    `yaml:"rc"`
	ApplyState string            `yaml:"apply_state"` // acknowledged, error or unsubscribed
	ApplyError string            `yaml:"apply_error"` // regexp, only for apply_state: error
	Flare      *flareExpectation `yaml:"flare"`
	Expected   []map[string]any  `yaml:"expected"`
}

type flareExpectation struct {
	Absent  []string `yaml:"absent"`
	Present []string `yaml:"present"`
}

var rcApplyStates = map[string]state.ApplyState{
	"acknowledged": state.ApplyStateAcknowledged,
	"error":        state.ApplyStateError,
}

// rcUnsubscribed is the apply_state of a scenario whose task the agent never receives, because
// the provider does not subscribe to the product. A suite's scenarios are all unsubscribed or none.
const rcUnsubscribed = "unsubscribed"

// rcUnsubscribedPolls is how many agent polls must pass with the task stored in fakeintake
// before an unsubscribed scenario checks the agent never received it.
const rcUnsubscribedPolls = 3

// clearRCConfigs drops RC configs left by a previous run (reused stack).
func clearRCConfigs(t *testing.T, fakeintake *components.FakeIntake) {
	fi := fakeintake.Client()
	configs, err := fi.RCListConfigs()
	require.NoError(t, err)
	for _, c := range configs {
		require.NoError(t, fi.RCDeleteConfig(fmt.Sprintf("%s/%s/%s/%s", c.OrgID, c.Product, c.ConfigID, c.ConfigName)))
	}
}

// assertRCFixtures checks the engine's RC scenarios parse and are consistent.
func assertRCFixtures(t *testing.T, engine rcEngine) {
	scenarios := loadRCScenarios(t, engine)
	require.NotEmpty(t, scenarios)
	unsubscribed := scenarios[0].ApplyState == rcUnsubscribed
	for _, sc := range scenarios {
		require.NotEmpty(t, sc.Name)
		require.NotEmpty(t, sc.RC, sc.Name)
		require.Equal(t, unsubscribed, sc.ApplyState == rcUnsubscribed, "%s: mixes unsubscribed and subscribed scenarios", sc.Name)
		if unsubscribed {
			require.Empty(t, sc.Expected, "%s: an unsubscribed task is never scanned", sc.Name)
			require.Nil(t, sc.Flare, sc.Name)
		} else {
			_, ok := rcApplyStates[sc.ApplyState]
			require.True(t, ok, "%s: unknown apply_state %q", sc.Name, sc.ApplyState)
		}
		if sc.ApplyError != "" {
			require.Equal(t, "error", sc.ApplyState, "%s: apply_error needs apply_state: error", sc.Name)
			_, err := regexp.Compile(sc.ApplyError)
			require.NoError(t, err, sc.Name)
		}
		for _, want := range sc.expectedResults(t) {
			require.NotEmpty(t, sdsSubTaskID(want), sc.Name)
		}
	}
}

// runRCScenarios pushes each scenario through Remote Config and checks the apply state the
// agent reports and the SDS results that reach fakeintake.
func runRCScenarios(s rcSuite, engine rcEngine) {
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
	product := fmt.Sprintf("products:%q", state.ProductDataSecurityDBScanTasks)
	unsubscribed := scenarios[0].ApplyState == rcUnsubscribed
	if !unsubscribed {
		// The provider subscribes to the product only once a supported integration is configured.
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			assert.Contains(c, agent.Client.RemoteConfig(), product)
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
			if unsubscribed {
				require.NoError(t, fi.RCAddConfig("", state.ProductDataSecurityDBScanTasks, id, "scan-task", payload))
				waitRCPolls(t, fakeintake, rcUnsubscribedPolls)
				rcState := agent.Client.RemoteConfig()
				assert.NotContains(t, rcState, product, "the agent subscribed to the data security RC product")
				assert.NotContains(t, rcState, id, "the agent received the scan task")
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
				got := sdsResultsBySubTask(aggregatorSDSResults(payloads))
				for subTaskID, want := range sdsResultsBySubTask(sc.expectedResults(t)) {
					assertSDSResultsEqual(c, sc.Name, subTaskID, want, got[subTaskID])
				}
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

func (sc rcScenario) expectedResults(t *testing.T) []*sds.SdsResultPayload {
	t.Helper()
	out := make([]*sds.SdsResultPayload, 0, len(sc.Expected))
	for _, raw := range sc.Expected {
		out = append(out, mustSDSResult(sc.Name, raw))
	}
	return out
}

// loadRCScenarios reads the engine's scenarios, giving each ID placeholder a fresh UUID so a
// reused stack never sees the same task twice.
func loadRCScenarios(t *testing.T, engine rcEngine) []rcScenario {
	t.Helper()
	dir := "fixtures/rc/" + engine.scenarioDir
	entries, err := rcScenarioFS.ReadDir(dir)
	require.NoError(t, err)
	scenarios := make([]rcScenario, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		raw, err := rcScenarioFS.ReadFile(dir + "/" + entry.Name())
		require.NoError(t, err)
		ids := make(map[string]string)
		raw = rcIDPlaceholder.ReplaceAllFunc(raw, func(placeholder []byte) []byte {
			key := string(placeholder)
			if _, found := ids[key]; !found {
				ids[key] = uuid.NewString()
			}
			return []byte(ids[key])
		})
		require.NotContains(t, string(raw), "${", "%s: unresolved ID placeholder", entry.Name())
		var sc rcScenario
		require.NoError(t, yaml.Unmarshal(raw, &sc), entry.Name())
		scenarios = append(scenarios, sc)
	}
	return scenarios
}
