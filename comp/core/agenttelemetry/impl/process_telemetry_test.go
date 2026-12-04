// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package agenttelemetryimpl

import (
	"errors"
	"testing"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	compdef "github.com/DataDog/datadog-agent/comp/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/installinfo"
	"github.com/DataDog/datadog-agent/pkg/version"
)

func setTestInstallInfo(t *testing.T, info *installinfo.InstallInfo, err error) {
	t.Helper()
	previous := installInfoGetter
	installInfoGetter = func(model.Reader) (*installinfo.InstallInfo, error) { return info, err }
	t.Cleanup(func() { installInfoGetter = previous })
}

func testAgentVersion(t *testing.T) string {
	t.Helper()
	v, err := version.Agent()
	require.NoError(t, err)
	return v.GetNumberAndPre()
}

func labelPairsMap(labels []*dto.LabelPair) map[string]string {
	return metricLabels(&dto.Metric{Label: labels})
}

func TestProcessRunningLabels(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		info          *installinfo.InstallInfo
		err           error
		method        string
		methodVersion string
	}{
		{name: "install info", info: &installinfo.InstallInfo{Tool: "helm", ToolVersion: "3.120.0"}, method: "helm", methodVersion: "3.120.0"},
		{name: "missing install info", err: errors.New("no install_info"), method: unknownTagValue, methodVersion: unknownTagValue},
		{name: "empty fields", info: &installinfo.InstallInfo{}, method: unknownTagValue, methodVersion: unknownTagValue},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			setTestInstallInfo(t, testCase.info, testCase.err)

			assert.Equal(t, map[string]string{
				"version":                testAgentVersion(t),
				"install_method":         testCase.method,
				"install_method_version": testCase.methodVersion,
			}, labelPairsMap(processRunningLabels(configmock.New(t))))
		})
	}
}

func TestNewComponentReportsProcessRunningOnlyWhenEnabled(t *testing.T) {
	setTestInstallInfo(t, &installinfo.InstallInfo{Tool: "install_script", ToolVersion: "1.40.0"}, nil)
	for _, enabled := range []bool{true, false} {
		provides := NewComponent(Requires{
			Config:    configmock.NewFromYAML(t, getCommonYAMLConfig(enabled, "")),
			Log:       makeLogMock(t),
			Telemetry: makeTelMock(t),
			Lc:        compdef.NewTestLifecycle(t),
		})

		labels := provides.Comp.(*atel).processRunningLabels
		if enabled {
			assert.Equal(t, "install_script", labelPairsMap(labels)["install_method"])
		} else {
			assert.Nil(t, labels)
		}
	}
}

// The telemetry registry is process-global: building the component twice in one process (as fx-based tests do) must
// not register the metric twice.
func TestNewComponentTwiceInSameProcess(t *testing.T) {
	tel := makeTelMock(t)
	for range 2 {
		require.NotPanics(t, func() {
			NewComponent(Requires{
				Config:    configmock.NewFromYAML(t, getCommonYAMLConfig(true, "")),
				Log:       makeLogMock(t),
				Telemetry: tel,
				Lc:        compdef.NewTestLifecycle(t),
			})
		})
	}
}

func TestDefaultProfilesExportProcessRunning(t *testing.T) {
	flavor.SetTestFlavor(t, flavor.TraceAgent)
	setTestInstallInfo(t, &installinfo.InstallInfo{Tool: "operator", ToolVersion: "1.12.0", InstallerVersion: "unused"}, nil)
	cfg := configmock.NewFromYAML(t, getCommonYAMLConfig(true, ""))

	sender := &senderMock{}
	runner := newRunnerMock()
	a := getTestAtel(t, nil, getCommonYAMLConfig(true, ""), sender, nil, runner)
	require.True(t, a.enabled)
	a.localEmitter = localEmitterName(cfg)
	a.processRunningLabels = processRunningLabels(cfg)
	require.NoError(t, a.start())
	runner.(*runnerMock).run()

	require.Len(t, sender.sentMetrics, 1)
	require.Equal(t, "runtime.process_running", sender.sentMetrics[0].name)
	require.Len(t, sender.sentMetrics[0].metrics, 1)
	metric := sender.sentMetrics[0].metrics[0]
	assert.Equal(t, 1.0, metric.GetGauge().GetValue())
	assert.Equal(t, map[string]string{
		"emitter":                "trace-agent",
		"version":                testAgentVersion(t),
		"install_method":         "operator",
		"install_method_version": "1.12.0",
	}, metricLabels(metric))
}
