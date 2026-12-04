// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test && otlp

// Package pipelineimpl implements the collector component
package pipelineimpl

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"text/template"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/flare/helpers"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	extensiontypes "github.com/DataDog/datadog-agent/comp/otelcol/ddflareextension/types"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
)

func createFakeOTelExtensionHTTPServer() (string, func()) {
	waitServerDone := &sync.WaitGroup{}
	waitServerDone.Add(1)

	testServerURL := ""
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/one" {
			io.WriteString(w, "data-source-1")
			return
		} else if r.URL.Path == "/two" {
			io.WriteString(w, "data-source-2")
			return
		} else if r.URL.Path == "/three" {
			io.WriteString(w, "data-source-3")
			return
		} else if r.URL.Path == "/four" {
			io.WriteString(w, "data-source-4")
			return
		} else if r.URL.Path == "/five/six" {
			io.WriteString(w, "data-source-5-6")
			return
		}
		http.NotFound(w, r)
	}))
	testServerURL = ts.URL
	return testServerURL, func() { ts.Close() }
}

var customerConfig = map[string]string{
	"key1": "value1",
	"key2": "value2",
	"key3": "value3",
}

var overrideConfig = map[string]string{
	"key4": "value4",
	"key5": "value5",
	"key6": "value6",
}

var cmdline = "./otel-agent a b c"

// environment is what the otel-agent sends. In the indented otel-response.json the scrubber masks the value of
// MY_DB_PASSWORD, but not value7 or value8, so only the filter keeps those out.
var environment = map[string]string{
	"DD_SITE":        "datadoghq.eu",
	"DD_API_KEY":     "value7",
	"SESSION_COOKIE": "value8",
	"MY_DB_PASSWORD": "value9",
}

// expectedEnvironment is environment once filtered: only the variables safe to put in a flare are kept
var expectedEnvironment = map[string]string{
	"DD_SITE": "datadoghq.eu",
}

func TestOTelExtFlareBuilder(t *testing.T) {
	localServerURL, shutdown := createFakeOTelExtensionHTTPServer()
	defer shutdown()

	// Override the response that the flare builder gets from the otel extension
	overrideConfigResponseTemplate := `{
	"version": "0.0.1",
	"command": {{.cmdline}},
	"provided_configuration": {{.customerconfig}},
	"environment_variable_configuration": "",
	"runtime_override_configuration": {{.overrideconfig}},
	"full_configuration": "",
	"sources": {
		"prometheus": {
			"url": [
				"{{.url}}/one"
			]
		},
		"health_check": {
			"url": [
				"{{.url}}/two"
			]
		},
		"zpages": {
			"url": [
			"{{.url}}/three"
			]
		},
		"pprof": {
			"url": [
				"{{.url}}/four",
				"{{.url}}/five/six"
			]
		}
	},
	"environment": {{.environment}}
}
`
	tmpl, err := template.New("").Parse(overrideConfigResponseTemplate)
	require.NoError(t, err)
	b := &bytes.Buffer{}
	err = tmpl.Execute(b, map[string]string{
		"url":            localServerURL,
		"customerconfig": strconv.Quote(toJSON(customerConfig)),
		"overrideconfig": strconv.Quote(toJSON(overrideConfig)),
		"cmdline":        strconv.Quote(cmdline),
		"environment":    toJSON(environment),
	})
	require.NoError(t, err)
	overrideConfigResponse = b.String()
	defer func() { overrideConfigResponse = "" }()

	cfg := config.NewMock(t)
	cfg.Set("otelcollector.enabled", true, pkgconfigmodel.SourceAgentRuntime)
	cfg.Set("otelcollector.extension_url", "https://localhost:7777", pkgconfigmodel.SourceAgentRuntime)

	reqs := Requires{
		Lc:     compdef.NewTestLifecycle(t),
		Config: cfg,
		Client: ipcmock.New(t).GetClient(),
	}
	provs, _ := NewComponent(reqs)
	col := provs.Comp.(*collectorImpl)

	// Fill the flare
	f := helpers.NewFlareBuilderMock(t, false)
	col.fillFlare(context.Background(), f)

	f.AssertFileExists("otel", "otel-response.json")

	f.AssertFileContent("data-source-1", "otel/otel-flare/prometheus_one.dat")
	f.AssertFileContent("data-source-2", "otel/otel-flare/health_check_two.dat")
	f.AssertFileContent("data-source-3", "otel/otel-flare/zpages_three.dat")
	f.AssertFileContent("data-source-4", "otel/otel-flare/pprof_four.dat")
	f.AssertFileContent("data-source-5-6", "otel/otel-flare/pprof_five_six.dat")

	f.AssertFileContent(strconv.Quote(toJSON(customerConfig)), "otel/otel-flare/customer.cfg")
	f.AssertFileContent(strconv.Quote(toJSON(overrideConfig)), "otel/otel-flare/runtime_override.cfg")
	f.AssertFileContent(toJSON(expectedEnvironment), "otel/otel-flare/environment.json")
	f.AssertFileContent(cmdline, "otel/otel-flare/command.txt")

	// otel-response.json is the whole response of the extension, with the filtered environment
	rawResponse, err := os.ReadFile(filepath.Join(f.Root, "otel", "otel-response.json"))
	require.NoError(t, err)
	var response extensiontypes.Response
	require.NoError(t, json.Unmarshal(rawResponse, &response))
	assert.Equal(t, extensiontypes.Response{
		BuildInfoResponse: extensiontypes.BuildInfoResponse{
			AgentVersion: "0.0.1",
			AgentCommand: cmdline,
		},
		ConfigResponse: extensiontypes.ConfigResponse{
			CustomerConfig:        toJSON(customerConfig),
			RuntimeOverrideConfig: toJSON(overrideConfig),
		},
		DebugSourceResponse: extensiontypes.DebugSourceResponse{
			Sources: map[string]extensiontypes.OTelFlareSource{
				"prometheus":   {URLs: []string{localServerURL + "/one"}},
				"health_check": {URLs: []string{localServerURL + "/two"}},
				"zpages":       {URLs: []string{localServerURL + "/three"}},
				"pprof":        {URLs: []string{localServerURL + "/four", localServerURL + "/five/six"}},
			},
		},
		Environment: expectedEnvironment,
	}, response)
	for _, secret := range []string{"value7", "value8"} {
		assert.NotContains(t, string(rawResponse), secret)
	}
}

// TestOTelExtFlareResponseKeepsFieldsAfterAScrubbedLine checks that otel-response.json, written from the filtered
// response, keeps the format of the ddflare extension: the scrubber masks some keys up to the end of the line, so
// on a single line it would mask every field after the first match. The masked line itself still breaks the JSON,
// as it does with the response of the extension.
func TestOTelExtFlareResponseKeepsFieldsAfterAScrubbedLine(t *testing.T) {
	collectorConfig := "receivers:\n  postgresql:\n    password: hunter2\n"
	response := extensiontypes.Response{
		BuildInfoResponse: extensiontypes.BuildInfoResponse{AgentCommand: "otel-agent"},
		ConfigResponse: extensiontypes.ConfigResponse{
			CustomerConfig: collectorConfig,
			RuntimeConfig:  collectorConfig,
		},
		Environment: environment,
	}
	// Same format as the ddflare extension
	responseBytes, err := json.MarshalIndent(response, "", "  ")
	require.NoError(t, err)
	overrideConfigResponse = string(responseBytes)
	defer func() { overrideConfigResponse = "" }()

	cfg := config.NewMock(t)
	cfg.Set("otelcollector.enabled", true, pkgconfigmodel.SourceAgentRuntime)
	cfg.Set("otelcollector.extension_url", "https://localhost:7777", pkgconfigmodel.SourceAgentRuntime)
	provs, _ := NewComponent(Requires{
		Lc:     compdef.NewTestLifecycle(t),
		Config: cfg,
		Client: ipcmock.New(t).GetClient(),
	})
	col := provs.Comp.(*collectorImpl)

	f := helpers.NewFlareBuilderMock(t, false)
	require.NoError(t, col.fillFlare(context.Background(), f))

	content, err := os.ReadFile(filepath.Join(f.Root, "otel", "otel-response.json"))
	require.NoError(t, err)
	assert.NotContains(t, string(content), "hunter2")
	// The environment comes after the configurations, and only the filtered one is there
	assert.Contains(t, string(content), `"DD_SITE": "datadoghq.eu"`)
	for _, secret := range []string{"value7", "value8"} {
		assert.NotContains(t, string(content), secret)
	}
}

// TestOTelExtFlareInvalidResponse checks that a response the Agent can't parse, which holds the whole environment
// of the otel-agent, is neither copied into the flare nor echoed in the error.
func TestOTelExtFlareInvalidResponse(t *testing.T) {
	// Valid JSON that can't be read into the response: "version" is a string
	overrideConfigResponse = `{
  "version": 1,
  "environment": {
    "SESSION_COOKIE": "value8"
  }
}`
	defer func() { overrideConfigResponse = "" }()

	cfg := config.NewMock(t)
	cfg.Set("otelcollector.enabled", true, pkgconfigmodel.SourceAgentRuntime)
	cfg.Set("otelcollector.extension_url", "https://localhost:7777", pkgconfigmodel.SourceAgentRuntime)
	provs, _ := NewComponent(Requires{
		Lc:     compdef.NewTestLifecycle(t),
		Config: cfg,
		Client: ipcmock.New(t).GetClient(),
	})
	col := provs.Comp.(*collectorImpl)

	f := helpers.NewFlareBuilderMock(t, false)
	require.NoError(t, col.fillFlare(context.Background(), f))

	f.AssertNoFileExists("otel", "otel-response.json")
	f.AssertNoFileExists("otel", "otel-flare", "environment.json")
	content, err := os.ReadFile(filepath.Join(f.Root, "otel", "otel-agent.log"))
	require.NoError(t, err)
	assert.Contains(t, string(content), "could not read sources from otel-agent response")
	assert.NotContains(t, string(content), "value8")
}
