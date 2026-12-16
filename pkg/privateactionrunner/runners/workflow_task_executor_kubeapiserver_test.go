// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package runners

import (
	"net/http"
	"testing"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"

	rcmock "github.com/DataDog/datadog-agent/pkg/config/remote/client/mock"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	parconfigmock "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config/mock"
	privatebundles "github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundles"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
)

func TestWorkflowTaskExecutorRoutesAuthoredScriptOnClusterAgent(t *testing.T) {
	const (
		publicBundle = "com.datadoghq.helm"
		actionName   = "addRepo"
		executionFQN = "com.datadoghq.authoredscripts.helm.addRepo"
	)
	rcClient := rcmock.New()
	registry, err := privatebundles.NewRegistry(config.New(parconfigmock.New(nil)), privatebundles.RegistryDeps{HTTPClient: http.DefaultClient, RCClient: rcClient})
	require.NoError(t, err)
	require.Positive(t, rcClient.Subscribers(state.ProductUpdaterCatalogDD))

	helmBundle := registry.GetBundle(publicBundle)
	require.NotNil(t, helmBundle)
	require.NotNil(t, helmBundle.GetAction("rollbackRelease"))

	authoredScriptsBundle := registry.GetBundle("com.datadoghq.authoredscripts")
	require.NotNil(t, authoredScriptsBundle)
	assert.Same(t, authoredScriptsBundle, registry.GetBundle("com.datadoghq.authoredscripts.helm"))

	t.Run("routes cross-bundle authored script when public action is allowlisted", func(t *testing.T) {
		executor := &WorkflowTaskExecutor{
			registry:      registry,
			config:        newTaskConfig(t, map[string]sets.Set[string]{publicBundle: sets.New(actionName)}, 0),
			metricsClient: &statsd.NoOpClient{},
		}
		task := newWorkflowTask("task-id", publicBundle, actionName, "job-id")
		task.Data.Attributes.ExecutionFQN = executionFQN

		action, err := executor.getAllowedAction(task)
		require.NoError(t, err)
		assert.Same(t, authoredScriptsBundle.GetAction(actionName), action)
	})

	t.Run("enforces allowlist on public FQN", func(t *testing.T) {
		executor := &WorkflowTaskExecutor{
			registry:      registry,
			config:        newTaskConfig(t, map[string]sets.Set[string]{"com.datadoghq.authoredscripts.helm": sets.New(actionName)}, 0),
			metricsClient: &statsd.NoOpClient{},
		}
		task := newWorkflowTask("task-id", publicBundle, actionName, "job-id")
		task.Data.Attributes.ExecutionFQN = executionFQN

		action, err := executor.getAllowedAction(task)
		require.ErrorContains(t, err, "not allowlisted")
		assert.Nil(t, action)
	})
}
