// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datasecurity

import (
	"embed"
	"io/fs"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/sds"
)

//go:embed fixtures/mysql/datasecurity.yaml
var mysqlDatasecurityYAML string

//go:embed fixtures/mysql/scenarios/*.yaml
var mysqlScenarioFS embed.FS

type mysqlScanScenario struct {
	name     string
	scanData []map[string]any
	expected []*sds.SdsResultPayload
}

type mysqlScenarioFile struct {
	Name     string           `yaml:"name"`
	ScanData []map[string]any `yaml:"scan_data"`
	Expected []map[string]any `yaml:"expected"`
}

var mysqlScanScenarios = loadMysqlScanScenarios()

func mysqlDatasecurityCheckYAML() string {
	scanData := make([]map[string]any, 0)
	for _, scenario := range mysqlScanScenarios {
		scanData = append(scanData, scenario.scanData...)
	}

	var doc struct {
		InitConfig map[string]any   `yaml:"init_config"`
		Instances  []map[string]any `yaml:"instances"`
	}
	if err := yaml.Unmarshal([]byte(mysqlDatasecurityYAML), &doc); err != nil {
		panic("mysql/datasecurity.yaml: " + err.Error())
	}
	if len(doc.Instances) != 1 {
		panic("mysql/datasecurity.yaml: expected one instance")
	}
	doc.Instances[0]["scan_data"] = scanData
	body, err := yaml.Marshal(&doc)
	if err != nil {
		panic("mysql/datasecurity.yaml: " + err.Error())
	}
	return string(body)
}

func loadMysqlScanScenarios() []mysqlScanScenario {
	files := mustReadMysqlScenarioFiles()
	scenarios := make([]mysqlScanScenario, 0, len(files))
	for _, file := range files {
		expected := make([]*sds.SdsResultPayload, 0, len(file.Expected))
		for _, raw := range file.Expected {
			expected = append(expected, mustSDSResult(file.Name, raw))
		}
		scenarios = append(scenarios, mysqlScanScenario{
			name:     file.Name,
			scanData: file.ScanData,
			expected: expected,
		})
	}
	return scenarios
}

func mustReadMysqlScenarioFiles() []mysqlScenarioFile {
	entries, err := fs.ReadDir(mysqlScenarioFS, "fixtures/mysql/scenarios")
	if err != nil {
		panic("fixtures/mysql/scenarios: " + err.Error())
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)

	files := make([]mysqlScenarioFile, 0, len(names))
	for _, name := range names {
		path := "fixtures/mysql/scenarios/" + name
		raw, err := mysqlScenarioFS.ReadFile(path)
		if err != nil {
			panic(path + ": " + err.Error())
		}
		var file mysqlScenarioFile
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
