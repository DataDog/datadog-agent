// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datasecurity

import (
	"encoding/json"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/sds"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
)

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

func datasecurityCheckYAML() string {
	scanData := make([]map[string]any, 0)
	for _, scenario := range postgresScanScenarios {
		scanData = append(scanData, scenario.scanData...)
	}

	var doc struct {
		InitConfig map[string]any   `yaml:"init_config"`
		Instances  []map[string]any `yaml:"instances"`
	}
	if err := yaml.Unmarshal([]byte(datasecurityYAML), &doc); err != nil {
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

func loadPostgresScanScenarios() []scanScenario {
	files := mustReadScenarioFiles()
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

func mustReadScenarioFiles() []scenarioFile {
	entries, err := fs.ReadDir(scenarioFS, "fixtures/scenarios")
	if err != nil {
		panic("fixtures/scenarios: " + err.Error())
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
		path := "fixtures/scenarios/" + name
		raw, err := scenarioFS.ReadFile(path)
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
	ApplyState string            `yaml:"apply_state"`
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

func (sc rcScenario) expectedResults(t *testing.T) []*sds.SdsResultPayload {
	t.Helper()
	out := make([]*sds.SdsResultPayload, 0, len(sc.Expected))
	for _, raw := range sc.Expected {
		out = append(out, mustSDSResult(sc.Name, raw))
	}
	return out
}
