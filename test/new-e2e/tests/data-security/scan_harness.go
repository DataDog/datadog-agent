// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datasecurity

import (
	"io/fs"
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
