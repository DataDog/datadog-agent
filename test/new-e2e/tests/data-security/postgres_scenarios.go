// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datasecurity

import (
	"embed"
	"encoding/json"
	"io/fs"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/sds"
)

//go:embed fixtures/datasecurity.yaml
var datasecurityYAML string

//go:embed fixtures/scenarios/*.yaml
var scenarioFS embed.FS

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

var postgresEngine = scanEngine{
	name:      "postgres",
	checkYAML: datasecurityYAML,
	scenarios: loadScanScenarios(scenarioFS, "fixtures/scenarios"),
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
