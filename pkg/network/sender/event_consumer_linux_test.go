// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sender

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	sysprobeconfigmock "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/mock"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

func TestServiceContext(t *testing.T) {
	kernel.WithFakeProcFS(t, kernel.CreateFakeProcFS(t, []kernel.FakeProcFSEntry{
		{Pid: 1, Cmdline: "/opt/My App/bin/node\x00server.js\x00", Command: "node\n"},
		{Pid: 2, Cmdline: "/opt/My App/bin/node\x00server.js\x00", Command: "MainThread\n", Exe: "/opt/My App/bin/node"},
		{Pid: 3, Cmdline: "java -jar /srv/app/orders.jar\x00", Command: "java\n"},
	}))
	dsc := newDirectSenderConsumer(logmock.New(t), sysprobeconfigmock.NewMockWithOverrides(t, map[string]interface{}{
		"network_config.enabled":                                true, // otherwise Adjust disables process service inference
		"system_probe_config.process_service_inference.enabled": true,
	}))

	require.NoError(t, dsc.loadCurrentProcesses())

	assert.Equal(t, []string{"process_context:node"}, dsc.extractor.GetServiceContext(1))
	assert.Equal(t, []string{"process_context:node"}, dsc.extractor.GetServiceContext(2))
	assert.Equal(t, []string{"process_context:java"}, dsc.extractor.GetServiceContext(3))

	dsc.extractor.handleDeadProcess(2)
	assert.Nil(t, dsc.extractor.GetServiceContext(2))

	// a fork has the command line of its parent until its exec
	dsc.HandleEvent(&process{Pid: 2, PPid: 1, EventType: model.ForkEventType})
	assert.Equal(t, []string{"process_context:node"}, dsc.extractor.GetServiceContext(2))
	dsc.HandleEvent(&process{Pid: 5, PPid: 3, EventType: model.ForkEventType})
	assert.Equal(t, []string{"process_context:java"}, dsc.extractor.GetServiceContext(5))
	dsc.HandleEvent(&process{Pid: 5, PPid: 3, Cmdline: []string{"state=idle conns=3"}, EventType: model.ExecEventType})
	assert.Nil(t, dsc.extractor.GetServiceContext(5))
	dsc.HandleEvent(&process{Pid: 5, PPid: 3, Cmdline: []string{"./worker -p x/hunter2", "300"}, EventType: model.ExecEventType})
	assert.Equal(t, []string{"process_context:worker"}, dsc.extractor.GetServiceContext(5))
}
