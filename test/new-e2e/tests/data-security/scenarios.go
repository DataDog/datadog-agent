// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datasecurity

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/sds"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
)

// fixturesFS holds the shared Agent config and each engine's fixtures, under fixtures/<engine>/.
//
//go:embed fixtures
var fixturesFS embed.FS

type scanScenario struct {
	name     string
	scanData []map[string]any
	expected []*sds.SdsResultPayload
}

type scenarioFile struct {
	Name     string           `yaml:"name"`
	ScanData []map[string]any `yaml:"scan_data"`
	Expected []map[string]any `yaml:"expected"`
}

func datasecurityCheckYAML(checkYAML string, scenarios []scanScenario) string {
	scanData := make([]map[string]any, 0)
	for _, scenario := range scenarios {
		scanData = append(scanData, scenario.scanData...)
	}

	var doc struct {
		InitConfig map[string]any   `yaml:"init_config"`
		Instances  []map[string]any `yaml:"instances"`
	}
	if err := yaml.Unmarshal([]byte(checkYAML), &doc); err != nil {
		panic("datasecurity.yaml: " + err.Error())
	}
	if len(doc.Instances) != 1 {
		panic("datasecurity.yaml: expected one instance")
	}
	doc.Instances[0]["scan_data"] = scanData
	body, err := yaml.Marshal(&doc)
	if err != nil {
		panic("datasecurity.yaml: " + err.Error())
	}
	return string(body)
}

func loadScanScenarios(fsys fs.FS, dir string) []scanScenario {
	files := mustReadScenarioFiles(fsys, dir)
	scenarios := make([]scanScenario, 0, len(files))
	for _, file := range files {
		expected := make([]*sds.SdsResultPayload, 0, len(file.Expected))
		for _, raw := range file.Expected {
			expected = append(expected, mustSDSResult(file.Name, raw))
		}
		scenarios = append(scenarios, scanScenario{
			name:     file.Name,
			scanData: file.ScanData,
			expected: expected,
		})
	}
	return scenarios
}

func mustReadScenarioFiles(fsys fs.FS, dir string) []scenarioFile {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		panic(dir + ": " + err.Error())
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)

	files := make([]scenarioFile, 0, len(names))
	for _, name := range names {
		path := dir + "/" + name
		raw, err := fs.ReadFile(fsys, path)
		if err != nil {
			panic(path + ": " + err.Error())
		}
		var file scenarioFile
		if err := yaml.Unmarshal(raw, &file); err != nil {
			panic(path + ": " + err.Error())
		}
		if file.Name == "" {
			file.Name = strings.TrimSuffix(name, ".yaml")
		}
		files = append(files, file)
	}
	return files
}

func mustSDSResult(scenario string, raw map[string]any) *sds.SdsResultPayload {
	encoded, err := json.Marshal(raw)
	if err != nil {
		panic(scenario + ": " + err.Error())
	}
	var payload sds.SdsResultPayload
	if err := protojson.Unmarshal(encoded, &payload); err != nil {
		panic(scenario + ": " + err.Error())
	}
	return &payload
}

var rcIDPlaceholder = regexp.MustCompile(`\$\{(?:TASK|SUB_TASK)_ID(?:_[A-Z0-9_]+)?\}`)

// rcScenario is self-contained: the RC payload, the apply state the agent must report, and the
// SDS results that must follow.
type rcScenario struct {
	Name       string            `yaml:"name"`
	RC         map[string]any    `yaml:"rc"`
	Delivery   string            `yaml:"delivery"`    // received (default) or not_received
	ApplyState string            `yaml:"apply_state"` // only for delivery: received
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

// Values of rcScenario.Delivery: whether the agent must receive and run the scenario's task.
const (
	rcReceived    = "received"
	rcNotReceived = "not_received"
)

// rcNotReceivedPolls is how many agent polls must pass with the task stored in fakeintake
// before a not_received scenario checks the agent never received or ran it.
const rcNotReceivedPolls = 3

// received reports whether the agent must receive the task; an omitted delivery means it must.
func (sc rcScenario) received() bool {
	return sc.Delivery == "" || sc.Delivery == rcReceived
}

// scanScenario is the scenario's name and expected results, for the comparison
// the static scan scenarios use.
func (sc rcScenario) scanScenario(t *testing.T) scanScenario {
	return scanScenario{name: sc.Name, expected: sc.expectedResults(t)}
}

func (sc rcScenario) expectedResults(t *testing.T) []*sds.SdsResultPayload {
	t.Helper()
	out := make([]*sds.SdsResultPayload, 0, len(sc.Expected))
	for _, raw := range sc.Expected {
		out = append(out, mustSDSResult(sc.Name, raw))
	}
	return out
}

// loadRCScenarios reads the engine's RC scenarios and fails the test if they do not parse.
func loadRCScenarios(t *testing.T, engine scanEngine) []rcScenario {
	t.Helper()
	scenarios, err := parseRCScenarios(engine)
	require.NoError(t, err)
	return scenarios
}

// parseRCScenarios reads the engine's RC scenarios, giving each ID placeholder a fresh UUID so a
// reused stack never sees the same task twice.
func parseRCScenarios(engine scanEngine) ([]rcScenario, error) {
	dir := engine.rcScenarioDir
	entries, err := fixturesFS.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	scenarios := make([]rcScenario, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		raw, err := fixturesFS.ReadFile(dir + "/" + entry.Name())
		if err != nil {
			return nil, err
		}
		ids := make(map[string]string)
		raw = rcIDPlaceholder.ReplaceAllFunc(raw, func(placeholder []byte) []byte {
			key := string(placeholder)
			if _, found := ids[key]; !found {
				ids[key] = uuid.NewString()
			}
			return []byte(ids[key])
		})
		if strings.Contains(string(raw), "${") {
			return nil, fmt.Errorf("%s: unresolved ID placeholder", entry.Name())
		}
		var sc rcScenario
		if err := yaml.Unmarshal(raw, &sc); err != nil {
			return nil, fmt.Errorf("%s: %w", entry.Name(), err)
		}
		scenarios = append(scenarios, sc)
	}
	return scenarios, nil
}
