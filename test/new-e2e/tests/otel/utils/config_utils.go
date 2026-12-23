// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package utils contains util functions for OTel e2e tests
package utils

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"

	extensiontypes "github.com/DataDog/datadog-agent/comp/otelcol/ddflareextension/types"
	"github.com/DataDog/datadog-agent/test/fakeintake/client/flare"
)

// Payload handles the JSON unmarshalling of the metadata payload
type Payload struct {
	Hostname              string                 `json:"hostname"`
	Timestamp             int64                  `json:"timestamp"`
	OTelCollectorMetadata *OTelCollectorMetadata `json:"otel_collector"`
	UUID                  string                 `json:"uuid"`
}

// OTelCollectorMetadata represents the datadog extension metadata payload
type OTelCollectorMetadata struct {
	BuildInfo         BuildInfo `json:"build_info"`
	FullConfiguration string    `json:"full_configuration"`
}

type BuildInfo struct {
	Command     string `json:"command"`
	Description string `json:"description"`
	Version     string `json:"version"`
}

// TestOTelAgentInstalled checks that the OTel Agent is installed in the test suite
func TestOTelAgentInstalled(s OTelTestSuite) {
	agent := getAgentPod(s)
	assert.Contains(s.T(), agent.ObjectMeta.String(), "otel-agent")
}

// TestOTelGatewayInstalled checks that the OTel Gateway collector is installed in the test suite
func TestOTelGatewayInstalled(s OTelTestSuite) {
	agent := getGatewayPod(s)
	assert.Contains(s.T(), agent.ObjectMeta.String(), "otel-agent-gateway")

	services := getAgentServices(s)
	gatewayService := false
	for _, service := range services {
		if service.Name == "dda-linux-datadog-otel-agent-gateway" {
			gatewayService = true
		}
	}
	assert.True(s.T(), gatewayService)
}

var otelFlareFilesCommon = []string{
	"otel/otel-response.json",
	"otel/otel-flare/customer.cfg",
	"otel/otel-flare/env.cfg",
	"otel/otel-flare/environment.json",
	"otel/otel-flare/runtime.cfg",
	"otel/otel-flare/runtime_override.cfg",
	"otel/otel-flare/health_check/dd-autoconfigured.dat",
	"otel/otel-flare/pprof/dd-autoconfigured_debug_pprof_heap.dat",
	"otel/otel-flare/pprof/dd-autoconfigured_debug_pprof_allocs.dat",
	// "otel/otel-flare/pprof/dd-autoconfigured_debug_pprof_profile.dat",
	"otel/otel-flare/command.txt",
	"otel/otel-flare/ext.txt",
}

var otelFlareFilesZpages = []string{
	"otel/otel-flare/zpages/dd-autoconfigured_debug_tracez.dat",
	"otel/otel-flare/zpages/dd-autoconfigured_debug_pipelinez.dat",
	"otel/otel-flare/zpages/dd-autoconfigured_debug_extensionz.dat",
	"otel/otel-flare/zpages/dd-autoconfigured_debug_featurez.dat",
	"otel/otel-flare/zpages/dd-autoconfigured_debug_servicez.dat",
}

// TestOTelFlareExtensionResponse tests that the OTel Agent DD flare extension returns expected responses
func TestOTelFlareExtensionResponse(s OTelTestSuite, providedCfg string, fullCfg string, sources string) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)
	agent := getAgentPod(s)

	s.T().Log("Starting flare")
	stdout, stderr, err := s.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", agent.Name, "agent", []string{"agent", "flare", "--email", "e2e@test.com", "--send"})
	require.NoError(s.T(), err, "Failed to execute flare")
	require.Empty(s.T(), stderr)
	require.NotNil(s.T(), stdout)

	flare, err := s.Env().FakeIntake.Client().GetLatestFlare()
	require.NoError(s.T(), err)
	otelflares := fetchFromFlare(s.T(), flare)

	require.Contains(s.T(), otelflares, "otel/otel-response.json")
	var resp extensiontypes.Response
	require.NoError(s.T(), json.Unmarshal([]byte(otelflares["otel/otel-response.json"]), &resp))

	assert.Equal(s.T(), "otel-agent", resp.AgentCommand)
	assert.Equal(s.T(), "Datadog Agent OpenTelemetry Collector", resp.AgentDesc)
	assert.Equal(s.T(), "", resp.RuntimeOverrideConfig)

	validateConfigs(s.T(), providedCfg, resp.CustomerConfig)
	validateConfigs(s.T(), fullCfg, resp.RuntimeConfig)

	srcJSONStr, err := json.Marshal(resp.Sources)
	require.NoError(s.T(), err)
	assert.JSONEq(s.T(), sources, string(srcJSONStr))
}

// FlareEnvironmentCheck lists environment variables set on the otel-agent container that TestOTelFlareEnvironment
// looks for in the OTel part of the core Agent flare.
type FlareEnvironmentCheck struct {
	// Kept are the names of variables safe to share: they must be in the flare with the value they have in the
	// container.
	Kept []string
	// Dropped could hold secrets, by name with their value: neither must be in the flare.
	Dropped map[string]string
}

// TestOTelFlareEnvironment tests that the OTel part of the core Agent flare only keeps the environment variables of
// the otel-agent that are safe to share. DD_API_KEY is always checked by name, in addition to check.Dropped.
func TestOTelFlareEnvironment(s OTelTestSuite, check FlareEnvironmentCheck) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)
	agent := getAgentPod(s)

	s.T().Log("Starting flare")
	stdout, stderr, err := s.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", agent.Name, "agent", []string{"agent", "flare", "--email", "e2e@test.com", "--send"})
	require.NoError(s.T(), err, "Failed to execute flare")
	require.Empty(s.T(), stderr)
	require.NotNil(s.T(), stdout)

	flare, err := s.Env().FakeIntake.Client().GetLatestFlare()
	require.NoError(s.T(), err)
	otelflares := fetchFromFlare(s.T(), flare)

	require.Contains(s.T(), otelflares, "otel/otel-flare/environment.json")
	var environment map[string]string
	require.NoError(s.T(), json.Unmarshal([]byte(otelflares["otel/otel-flare/environment.json"]), &environment))
	assert.NotEmpty(s.T(), environment, "environment.json should not be empty")

	// otel-response.json holds the same variables, not the raw environment sent by the otel-agent. Only the names
	// are compared: the scrubber may mask a value differently in the two files.
	require.Contains(s.T(), otelflares, "otel/otel-response.json")
	var resp extensiontypes.Response
	require.NoError(s.T(), json.Unmarshal([]byte(otelflares["otel/otel-response.json"]), &resp))
	assert.Equal(s.T(), slices.Sorted(maps.Keys(environment)), slices.Sorted(maps.Keys(resp.Environment)), "otel-response.json and environment.json have different environment variables")

	// Compared with the value in the container, in case the chart sets the variable too
	for _, name := range check.Kept {
		value, _, err := s.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", agent.Name, "otel-agent", []string{"sh", "-c", `printf %s "$` + name + `"`})
		require.NoError(s.T(), err, "Failed to read %s in the otel-agent container", name)
		require.NotEmpty(s.T(), value, "%s should be set in the otel-agent container", name)
		assert.Equal(s.T(), value, environment[name], "%s should be in environment.json with its value", name)
	}

	// Without the variables in the container, the checks below would pass whatever the flare holds
	for name, value := range check.Dropped {
		inContainer, _, err := s.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", agent.Name, "otel-agent", []string{"sh", "-c", `printf %s "$` + name + `"`})
		require.NoError(s.T(), err, "Failed to read %s in the otel-agent container", name)
		require.True(s.T(), inContainer == value, "%s should be set in the otel-agent container", name)
	}

	// The chart sets DD_API_KEY on the otel-agent. Only its name is checked: the scrubber masks its value in every file
	// of the flare, with or without the filter.
	dropped := maps.Clone(check.Dropped)
	dropped["DD_API_KEY"] = ""
	for name, value := range dropped {
		_, found := environment[name]
		assert.False(s.T(), found, "%s should not be in environment.json", name)
		_, found = resp.Environment[name]
		assert.False(s.T(), found, "%s should not be in otel-response.json", name)
		if value == "" {
			continue
		}
		for file, content := range otelflares {
			// Not assert.NotContains: when it fails it prints the secret and the whole file in the log of the CI
			assert.False(s.T(), strings.Contains(content, value), "value of %s found in %s", name, file)
		}
	}
}

// TestOTelFlareFiles tests that the OTel Agent flares contain the expected files
func TestOTelFlareFiles(s OTelTestSuite) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)
	agent := getAgentPod(s)

	s.T().Log("Starting flare")
	hasZpages := false
	otelflares := make(map[string]string)
	timeout := time.Now().Add(10 * time.Minute)
	for i := 1; time.Now().Before(timeout); i++ {
		stdout, stderr, err := s.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", agent.Name, "agent", []string{"agent", "flare", "--email", "e2e@test.com", "--send"})
		require.NoError(s.T(), err, "Failed to execute flare")
		require.Empty(s.T(), stderr)
		require.NotNil(s.T(), stdout)

		s.T().Logf("Getting latest flare, attempt %d", i)
		flare, err := s.Env().FakeIntake.Client().GetLatestFlare()
		require.NoError(s.T(), err)
		otelflaresResp := fetchFromFlare(s.T(), flare)
		for k, v := range otelflaresResp {
			s.T().Log("Got otel flare: ", k)
			otelflares[k] = v
		}

		if len(otelflares) >= len(otelFlareFilesCommon)+len(otelFlareFilesZpages) {
			hasZpages = true
			break
		}

		time.Sleep(30 * time.Second)
	}

	otelFlareFiles := otelFlareFilesCommon
	if hasZpages {
		otelFlareFiles = append(otelFlareFiles, otelFlareFilesZpages...)
	}
	for _, otelFlareFile := range otelFlareFiles {
		assert.Contains(s.T(), otelflares, otelFlareFile, "missing ", otelFlareFile)
	}

	assert.Contains(s.T(), otelflares["otel/otel-flare/health_check/dd-autoconfigured.dat"], `"status":"Server available"`)
}

// TestDatadogExtensionPayload tests that the OTel Agent DD extension returns expected responses
func TestDatadogExtensionPayload(s OTelTestSuite, fullCfg string) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)
	agent := getAgentPod(s)

	s.T().Log("Starting diagnose")
	stdout, _, err := s.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", agent.Name, "agent", []string{"curl", "http://localhost:9875/metadata"})
	require.NoError(s.T(), err, "Failed to execute diagnose")
	require.NotNil(s.T(), stdout)
	ind := strings.Index(stdout, "{")
	require.NotEqual(s.T(), ind, -1)
	rawPayload := stdout[ind:]

	var payload Payload
	err = json.Unmarshal([]byte(rawPayload), &payload)
	if err != nil {
		require.NoError(s.T(), err)
	}
	s.T().Log("Got metadata payload")

	assert.Equal(s.T(), "otel-agent", payload.OTelCollectorMetadata.BuildInfo.Command)
	assert.Equal(s.T(), "Datadog Agent OpenTelemetry Collector", payload.OTelCollectorMetadata.BuildInfo.Description)
	validateConfigs(s.T(), fullCfg, payload.OTelCollectorMetadata.FullConfiguration)
}

func getAgentPod(s OTelTestSuite) corev1.Pod {
	res, err := s.Env().KubernetesCluster.Client().CoreV1().Pods("datadog").List(context.Background(), metav1.ListOptions{
		LabelSelector: fields.OneTermEqualSelector("app", s.Env().Agent.LinuxNodeAgent.LabelSelectors["app"]).String(),
	})
	require.NoError(s.T(), err)
	require.NotEmpty(s.T(), res.Items)
	return res.Items[0]
}

func getGatewayPod(s OTelTestSuite) corev1.Pod {
	res, err := s.Env().KubernetesCluster.Client().CoreV1().Pods("datadog").List(context.Background(), metav1.ListOptions{
		LabelSelector: fields.OneTermEqualSelector("app", "dda-linux-datadog-otel-agent-gateway").String(),
	})
	require.NoError(s.T(), err)
	require.NotEmpty(s.T(), res.Items)
	return res.Items[0]
}

func getAgentServices(s OTelTestSuite) []corev1.Service {
	res, err := s.Env().KubernetesCluster.Client().CoreV1().Services("datadog").List(context.Background(), metav1.ListOptions{
		LabelSelector: fields.OneTermEqualSelector("app.kubernetes.io/name", "dda-linux-datadog").String(),
	})
	require.NoError(s.T(), err)
	require.NotEmpty(s.T(), res.Items)
	return res.Items
}

func fetchFromFlare(t *testing.T, flare flare.Flare) map[string]string {
	otelflares := make(map[string]string)
	for _, filename := range flare.GetFilenames() {
		if !strings.Contains(filename, "/otel/") {
			continue
		}

		if strings.HasSuffix(filename, ".json") || strings.HasSuffix(filename, ".dat") || strings.HasSuffix(filename, ".txt") || strings.HasSuffix(filename, ".cfg") {
			cnt, err := flare.GetFileContent(filename)
			require.NoError(t, err)
			parts := strings.SplitN(filename, "/", 2)
			require.Len(t, parts, 2)
			otelflares[parts[1]] = cnt
		}
	}
	return otelflares
}

// telemetryResource returns conf's service::telemetry::resource map, or nil if it has none.
func telemetryResource(conf map[string]any) map[string]any {
	service, _ := conf["service"].(map[string]any)
	telemetry, _ := service["telemetry"].(map[string]any)
	resource, _ := telemetry["resource"].(map[string]any)
	return resource
}

func validateConfigs(t *testing.T, expectedCfg string, actualCfg string) {
	var actualConfRaw map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(actualCfg), &actualConfRaw))

	// Traces, metrics and logs endpoints are set dynamically to the fake intake address in the config
	// These endpoints vary from test to test and should be ignored in the comparison
	exps, _ := actualConfRaw["exporters"].(map[string]any)
	if ddExp, ok := exps["datadog"]; ok {
		ddExpCfg := ddExp.(map[string]any)
		tcfg := ddExpCfg["traces"].(map[string]any)
		delete(tcfg, "endpoint")
		mcfg := ddExpCfg["metrics"].(map[string]any)
		delete(mcfg, "endpoint")
		lcfg := ddExpCfg["logs"].(map[string]any)
		delete(lcfg, "endpoint")
	}

	// The hostname in the datadog extension is resolved at runtime and varies per cluster node.
	// Validate it is non-empty, then remove it from both sides so YAMLEq is not hostname-dependent.
	exts, _ := actualConfRaw["extensions"].(map[string]any)
	if ddExt, ok := exts["datadog/dd-autoconfigured"]; ok {
		ddExtMap := ddExt.(map[string]any)
		actualHostname, _ := ddExtMap["hostname"].(string)
		assert.NotEmpty(t, actualHostname, "hostname in datadog/dd-autoconfigured extension should be resolved at runtime")
		delete(ddExtMap, "hostname")
	}

	// Also remove hostname from the expected config so the structural comparison is not affected
	var expectedConfRaw map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(expectedCfg), &expectedConfRaw))
	expsExpected, _ := expectedConfRaw["extensions"].(map[string]any)
	if ddExtExpected, ok := expsExpected["datadog/dd-autoconfigured"]; ok {
		delete(ddExtExpected.(map[string]any), "hostname")
	}

	// The converter sets k8s.cluster.name in the telemetry resource from the Agent's cluster_name,
	// which is the per-run kind cluster name. Validate it is non-empty, then remove it from both sides.
	if resource := telemetryResource(actualConfRaw); resource != nil {
		if clusterName, ok := resource["k8s.cluster.name"]; ok {
			assert.NotEmpty(t, clusterName, "k8s.cluster.name in service::telemetry::resource should be set from cluster_name")
			delete(resource, "k8s.cluster.name")
		}
	}
	if resource := telemetryResource(expectedConfRaw); resource != nil {
		delete(resource, "k8s.cluster.name")
	}

	expectedCfgBytes, err := yaml.Marshal(expectedConfRaw)
	require.NoError(t, err)
	expectedCfg = string(expectedCfgBytes)

	actualCfgBytes, err := yaml.Marshal(actualConfRaw)
	require.NoError(t, err)
	actualCfg = string(actualCfgBytes)

	assert.YAMLEq(t, expectedCfg, actualCfg)
}

// TestCoreAgentStatusCmd tests the core agent status command contains the OTel Agent status as expected
func TestCoreAgentStatusCmd(s OTelTestSuite) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)
	agent := getAgentPod(s)

	s.T().Log("Calling status command in core agent")
	stdout, stderr, err := s.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", agent.Name, "agent", []string{"agent", "status", "otel agent"})
	require.NoError(s.T(), err, "Failed to execute config")
	require.Empty(s.T(), stderr)
	validateStatus(s.T(), stdout)
}

// TestOTelAgentStatusCmd tests the OTel Agent status subcommand returns as expected
func TestOTelAgentStatusCmd(s OTelTestSuite) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)
	agent := getAgentPod(s)

	s.T().Log("Calling status command in otel agent")
	stdout, stderr, err := s.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", agent.Name, "otel-agent", []string{"otel-agent", "status"})
	require.NoError(s.T(), err, "Failed to execute config")
	require.Empty(s.T(), stderr)
	validateStatus(s.T(), stdout)
}

func validateStatus(t *testing.T, status string) {
	require.NotNil(t, status)
	require.Contains(t, status, "OTel Agent")
	require.Contains(t, status, "Status: Running")
	require.Contains(t, status, "Agent Version:")
	require.Contains(t, status, "Collector Version:")
	require.Contains(t, status, "Spans Accepted:")
	require.Contains(t, status, "Metric Points Accepted:")
	require.Contains(t, status, "Log Records Accepted:")
	require.Contains(t, status, "Spans Sent:")
	require.Contains(t, status, "Metric Points Sent:")
	require.Contains(t, status, "Log Records Sent:")
}

// TestOTelAgentFlareCmd tests the OTel Agent flare subcommand executes successfully and validates the flare contents
func TestOTelAgentFlareCmd(s OTelTestSuite) {
	testOTelFlareCmd(s, getAgentPod(s), "otel agent", true)
}

// TestOTelGatewayFlareCmd tests the OTel Gateway flare subcommand executes successfully and validates the flare contents.
// The gateway of the Helm chart doesn't enable the ddflare and health_check extensions (its converter features are
// zpages, pprof and datadog), so the flare can't read the running collector there and falls back to the configuration
// files. That is a known limitation, accepted here until the chart enables the extensions: the flare must still be
// created, say why it fell back, and keep the collector log and the environment.
func TestOTelGatewayFlareCmd(s OTelTestSuite) {
	testOTelFlareCmd(s, getGatewayPod(s), "otel gateway", false)
}

// testOTelFlareCmd is the common implementation for testing the flare command on any OTel pod.
// collectorDataExpected tells whether the collector of the pod has the ddflare extension the flare reads.
func testOTelFlareCmd(s OTelTestSuite, pod corev1.Pod, podType string, collectorDataExpected bool) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)

	s.T().Logf("Calling flare command in %s", podType)
	// Note: We're not uploading the flare, just creating it locally
	// The command will create a zip file and decline upload with "n"
	stdout, stderr, err := s.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pod.Name, "otel-agent", []string{"sh", "-c", "echo n | otel-agent flare --email test@example.com 2>&1"})

	s.T().Logf("Flare command stdout: %s", stdout)
	s.T().Logf("Flare command stderr: %s", stderr)

	// The command should succeed (or gracefully handle the declined upload)
	// We expect either success or the "Aborting" message when declining the upload
	if err != nil {
		// If there's an error, it should be a graceful abort, not a crash
		require.Contains(s.T(), stdout, "Aborting", "Expected graceful abort message in output")
	}

	// Validate the flare was created and extract the file path
	validateOTelFlareOutput(s.T(), stdout)

	// Extract flare file path from output
	flarePath := extractFlarePathFromOutput(stdout)
	require.NotEmpty(s.T(), flarePath, "Could not extract the flare path from the output: %s", stdout)

	s.T().Logf("Flare file created at: %s", flarePath)

	// Read and validate the flare file contents
	validateOTelFlareContents(s, pod, flarePath, podType, collectorDataExpected)
}

func validateOTelFlareOutput(t *testing.T, output string) {
	require.NotEmpty(t, output)

	// Check that the flare collection process started
	require.Contains(t, output, "Collecting", "Expected flare collection message")

	// Check for diagnostic data collection messages
	// The output should contain messages about collecting configuration data
	anyValidMessage :=
		strings.Contains(output, "Collecting diagnostic data") ||
			strings.Contains(output, "Collecting OTel configuration data") ||
			strings.Contains(output, "Flare archive created") ||
			strings.Contains(output, "otel-agent-flare_")
	require.True(t, anyValidMessage, "Expected to find flare collection messages in output")
}

// flarePathRegexp matches the path of the flare archive, wherever the temporary directory of the pod is
var flarePathRegexp = regexp.MustCompile(`/\S*otel-agent-flare_[^\s/]*\.zip`)

// extractFlarePathFromOutput extracts the flare file path from the command output
func extractFlarePathFromOutput(output string) string {
	// Look for lines like "Flare archive created: /tmp/123/otel-agent-flare_2025-12-22_15-04-05.zip"
	// or "/tmp/123/otel-agent-flare_2025-12-22_15-04-05.zip is going to be uploaded to Datadog"
	return flarePathRegexp.FindString(output)
}

// readFlareArchive returns the content of every file of a flare archive
func readFlareArchive(t *testing.T, archive []byte) map[string][]byte {
	zipReader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	require.NoError(t, err, "Flare archive should be a valid zip")

	files := make(map[string][]byte, len(zipReader.File))
	for _, f := range zipReader.File {
		rc, err := f.Open()
		require.NoError(t, err)
		content, err := io.ReadAll(rc)
		rc.Close()
		require.NoError(t, err)
		files[f.Name] = content
	}
	return files
}

// validateOTelFlareContents validates the contents of the otel flare archive.
// collectorDataExpected tells whether the flare must have the data of the running collector. Where it is false,
// a flare that fell back to the configuration files is accepted if it says why and keeps the collector log.
func validateOTelFlareContents(s OTelTestSuite, pod corev1.Pod, flarePath string, podType string, collectorDataExpected bool) {
	// The image has no unzip, so the archive is read here
	s.T().Log("Reading the flare archive")
	archive, stderr, err := s.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pod.Name, "otel-agent", []string{"cat", flarePath})
	require.NoError(s.T(), err, "Failed to read the flare archive, stderr: %s", stderr)
	files := readFlareArchive(s.T(), []byte(archive))
	for name := range files {
		s.T().Log("Flare archive file: ", name)
	}

	// When the flare could not get the data of the running collector, it says why
	reason, fellBack := files["otel-agent.log"]
	if fellBack {
		s.T().Logf("The flare fell back to the configuration files: %s", reason)
		assert.Contains(s.T(), string(reason), "did not get otel-agent configuration")
	}
	// Where the collector has no ddflare extension the fallback is expected, anywhere else it is a failure
	if collectorDataExpected {
		assert.False(s.T(), fellBack, "The flare should have the data of the running collector: %s", reason)
	}
	collectorData := collectorDataExpected || !fellBack

	// Validate expected files are in the archive
	// These files should be created by the otel-agent flare command
	expectedFiles := []string{
		"otel-response.json",
		"build-info.txt",
		"config/customer-config.yaml",
		"config/env-config.yaml",
		"config/runtime-config.yaml",
		"environment.json",
	}
	if collectorData {
		expectedFiles = append(expectedFiles,
			"otel-flare/health_check/dd-autoconfigured.dat",
			"otel-flare/pprof/dd-autoconfigured_debug_pprof_heap.dat",
			"otel-flare/pprof/dd-autoconfigured_debug_pprof_allocs.dat",
		)
	}
	if !collectorDataExpected {
		// The log directory of the gateway is a volume of its pod, where the collector writes its log
		expectedFiles = append(expectedFiles, "logs/otel-agent.log")
	}

	for _, expectedFile := range expectedFiles {
		assert.Contains(s.T(), files, expectedFile, "Flare should contain "+expectedFile)
	}

	// Parse and validate the otel-response.json content
	s.T().Log("Validating otel-response.json")
	var resp extensiontypes.Response
	err = json.Unmarshal(files["otel-response.json"], &resp)
	require.NoError(s.T(), err, "Should be able to parse otel-response.json")

	// Validate response structure (similar to TestOTelFlareExtensionResponse)
	assert.Equal(s.T(), "otel-agent", resp.AgentCommand)
	if collectorData {
		// The description of the running collector, not the one of the flare command
		assert.Equal(s.T(), "Datadog Agent OpenTelemetry Collector", resp.AgentDesc)
	}
	assert.Equal(s.T(), "", resp.RuntimeOverrideConfig)
	assert.NotEmpty(s.T(), resp.AgentVersion, "Agent version should not be empty")

	// Validate that configs are not empty
	assert.NotEmpty(s.T(), resp.CustomerConfig, "Customer config should not be empty")
	assert.NotEmpty(s.T(), resp.RuntimeConfig, "Runtime config should not be empty")

	// Only the environment variables that are safe to share are kept, never the API key
	assert.NotEmpty(s.T(), resp.Environment, "Environment should not be empty")
	// Not assert.NotContains: when it fails it prints the whole environment, API key included, in the log of the CI
	_, hasAPIKey := resp.Environment["DD_API_KEY"]
	assert.False(s.T(), hasAPIKey, "DD_API_KEY is in the environment of the flare")

	// The API key of the collector must not be in any file of the flare
	apiKey, _, err := s.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pod.Name, "otel-agent", []string{"sh", "-c", `printf %s "$DD_API_KEY"`})
	require.NoError(s.T(), err, "Failed to read the API key of the collector")
	if apiKey != "" {
		for name, content := range files {
			// Not assert.NotContains: when it fails it prints the API key and the whole file in the log of the CI
			assert.False(s.T(), bytes.Contains(content, []byte(apiKey)), "API key found in %s", name)
		}
	}

	s.T().Logf("OTel %s flare validation completed successfully", podType)
}

// TestCoreAgentConfigCmd tests the output of core agent's config command contains the embedded collector's config
func TestCoreAgentConfigCmd(s OTelTestSuite, expectedCfg string) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)
	agent := getAgentPod(s)

	s.T().Log("Calling 'config otel-agent' command in core agent")
	stdout, stderr, err := s.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", agent.Name, "agent", []string{"agent", "config", "otel-agent"})
	require.NoError(s.T(), err, "Failed to execute config")
	require.Empty(s.T(), stderr)
	require.NotNil(s.T(), stdout)
	s.T().Log("Full output of 'config otel-agent' command in core agent\n", stdout)
	assert.Contains(s.T(), stdout, expectedCfg)
}
