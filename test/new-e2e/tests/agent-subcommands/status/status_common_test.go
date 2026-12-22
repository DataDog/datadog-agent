// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package status

import (
	_ "embed"
	"fmt"
	"regexp"
	"time"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

//go:embed fixtures/custom_check.yaml
var statusCustomCheckYaml []byte

//go:embed fixtures/custom_check.py
var statusCustomCheckPython []byte

type baseStatusSuite struct {
	e2e.BaseSuite[environments.Host]
}

type section struct {
	name    string
	content string
}

// getStatusComponentContent returns the content of the `sectionName` section if it exists, or an error otherwise
func getStatusComponentContent(statusOutput string, sectionName string) (*section, error) {
	// A status section is composed of:
	// * a name (e.g. 'Forwarder')
	// * followed by lines whose first character is not a blank (e.g. '==========')
	// * and then lines starting with blank characters (which is basically the content of the section)
	linesStartingWithNonWhiteCharRegex := `([^[:blank:]]+\n)+`                              // new sections aren't indented
	linesStartingWithWhiteCharRegex := `(?P<sectionContent>(?m:^[[:blank:]]+.*\n|^\r?\n)+)` // either match starting with blank or match empty line (\r\n and \n)
	regexTemplate := fmt.Sprintf("%v\n", sectionName) + linesStartingWithNonWhiteCharRegex + linesStartingWithWhiteCharRegex

	re := regexp.MustCompile(regexTemplate)
	matches := re.FindStringSubmatch(statusOutput)

	if len(matches) == 0 {
		return nil, fmt.Errorf("regexp: no matches for %s status section", sectionName)
	}

	settingsIndex := re.SubexpIndex("sectionContent")

	return &section{
		name:    sectionName,
		content: matches[settingsIndex],
	}, nil
}

// expectedSection contains the information we want to verify about a section content
type expectedSection struct {
	name             string
	shouldBePresent  bool
	shouldContain    []string
	shouldNotContain []string
}

// verifySectionContent verifies that a specific status section behaves as expected (is correctly present or not, contains specific strings or not)
func verifySectionContent(t require.TestingT, statusOutput string, section expectedSection) {
	sectionContent, err := getStatusComponentContent(statusOutput, section.name)

	if section.shouldBePresent {
		if assert.NoError(t, err, "Section %v was expected in the status output, but was not found. \n Here is the status output %s", section.name, statusOutput) {
			for _, expectedContent := range section.shouldContain {
				assert.Contains(t, sectionContent.content, expectedContent)
			}

			for _, unexpectedContent := range section.shouldNotContain {
				assert.NotContains(t, sectionContent.content, unexpectedContent)
			}
		}
	} else {
		assert.Error(t, err, "Section %v should not be present in the status output, but was found with the following content: %v", section.name, sectionContent)
	}
}

// fetchAndCheckStatus execute the Agent status subcommand and compare it's output with the provided expectedSections via the verifySectionContent
func fetchAndCheckStatus(v *baseStatusSuite, expectedSections []expectedSection) {
	// the test will not run until the core-agent is running, but it can run before the process-agent or trace-agent are running
	require.EventuallyWithT(v.T(), func(t *assert.CollectT) {
		statusOutput := v.Env().Agent.Client.Status()

		for _, section := range expectedSections {
			verifySectionContent(t, statusOutput.Content, section)
		}
	}, 2*time.Minute, 20*time.Second)
}

// dataPlanePresent is whether a default install hands DogStatsD to the Agent Data Plane, in which
// case the core Agent shows an Agent Data Plane section instead of its own DogStatsD section.
func (v *baseStatusSuite) testDefaultInstallStatus(processAgentContain, processAgentNotContain []string, systemProbePresent, dataPlanePresent bool) {
	expectedSections := []expectedSection{
		{
			name:            "Agent Data Plane",
			shouldBePresent: dataPlanePresent,
		},
		{
			name:             `Agent \(.*\)`, // TODO: verify that the right version is output
			shouldBePresent:  true,
			shouldContain:    shouldContainsFips(v),
			shouldNotContain: []string{"FIPS proxy"},
		},
		{
			name:            "Aggregator",
			shouldBePresent: true,
		},
		{
			name:             "APM Agent",
			shouldBePresent:  true,
			shouldContain:    []string{"Status: Running"},
			shouldNotContain: []string{"Error"},
		},
		{
			name:            "Autodiscovery",
			shouldBePresent: false,
		},
		{
			name:             "Collector",
			shouldBePresent:  true,
			shouldContain:    []string{"Instance ID:", "[OK]"},
			shouldNotContain: []string{"Errors"},
		},
		{
			name:            "Compliance",
			shouldBePresent: false,
		},
		{
			name:            "Custom Metrics Server",
			shouldBePresent: false,
		},
		{
			name:            "Datadog Cluster Agent",
			shouldBePresent: false,
		},
		{
			name:            "DogStatsD",
			shouldBePresent: !dataPlanePresent,
		},
		{
			name:             "Endpoints",
			shouldBePresent:  true,
			shouldNotContain: []string{"No endpoints information. The agent may be misconfigured."},
		},
		{
			name:            "Forwarder",
			shouldBePresent: true,
		},
		{
			name:            "JMX Fetch",
			shouldBePresent: true,
			shouldContain:   []string{"no checks"},
		},
		{
			name:            "Fleet Automation",
			shouldBePresent: true,
		},
		{
			name:            "Logs Agent",
			shouldBePresent: true,
			shouldContain:   []string{"Logs Agent is not running"},
		},
		{
			name:            "Metadata Mapper",
			shouldBePresent: false,
		},
		{
			name:            "Orchestrator Explorer",
			shouldBePresent: false,
		},
		{
			name:            "OTLP",
			shouldBePresent: true,
			shouldContain:   []string{"Status: Not enabled"},
		},
		{
			name:             "Process Agent",
			shouldBePresent:  true,
			shouldContain:    processAgentContain,
			shouldNotContain: processAgentNotContain,
		},
		{
			name:            "Remote Configuration",
			shouldBePresent: true,
		},
		{
			name:            "Runtime Security",
			shouldBePresent: false,
		},
		{
			name:            "SNMP Traps",
			shouldBePresent: false,
		},
		{
			name:            "System Probe",
			shouldBePresent: systemProbePresent,
		},
		{
			// XXX: this test is expected to fail until 7.48 as a known status render errors has been fixed in #18123
			name:            "Status render errors",
			shouldBePresent: false,
		},
		{
			name:            "SSI",
			shouldBePresent: true,
		},
	}

	fetchAndCheckStatus(v, expectedSections)
}

func shouldContainsFips(v *baseStatusSuite) []string {
	if v.Env().Agent.FIPSEnabled {
		return []string{"FIPS Mode: enabled"}
	}
	return []string{"FIPS Mode: not available"}
}
