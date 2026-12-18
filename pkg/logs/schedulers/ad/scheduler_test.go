// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package ad

import (
	"slices"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	adscheduler "github.com/DataDog/datadog-agent/comp/core/autodiscovery/scheduler"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/schedulers"
	sourcesPkg "github.com/DataDog/datadog-agent/pkg/logs/sources"
)

func setup() (scheduler *Scheduler, spy *schedulers.MockSourceManager) {
	scheduler = New(nil).(*Scheduler)
	spy = &schedulers.MockSourceManager{}
	scheduler.mgr = spy
	return scheduler, spy
}

func TestScheduleConfigCreatesNewSource(t *testing.T) {
	scheduler, spy := setup()
	configSource := integration.Config{
		LogsConfig:    []byte(`[{"service":"foo","source":"bar"}]`),
		ADIdentifiers: []string{"docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b"},
		Provider:      names.Kubernetes,
		TaggerEntity:  "container_id://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ServiceID:     "docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ClusterCheck:  false,
	}

	scheduler.Schedule([]integration.Config{configSource})

	require.Equal(t, 1, len(spy.Events))
	require.True(t, spy.Events[0].Add)
	logSource := spy.Events[0].Source
	assert.Equal(t, config.DockerType, logSource.Name)
	// We use the docker socket, not sourceType here
	assert.Equal(t, sourcesPkg.SourceType(""), logSource.GetSourceType())
	assert.Equal(t, "foo", logSource.Config.Service)
	assert.Equal(t, "bar", logSource.Config.Source)
	assert.Equal(t, config.DockerType, logSource.Config.Type)
	assert.Equal(t, "a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b", logSource.Config.Identifier)
}

func TestScheduleTCPConfig(t *testing.T) {
	scheduler, spy := setup()
	configSource := integration.Config{
		LogsConfig:    []byte(`[{"service":"foo","source":"bar", "type":"tcp"}]`),
		ADIdentifiers: []string{"docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b"},
		Provider:      names.Kubernetes,
		TaggerEntity:  "container_id://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ServiceID:     "docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ClusterCheck:  false,
	}

	scheduler.Schedule([]integration.Config{configSource})

	require.Equal(t, 1, len(spy.Events))
	require.True(t, spy.Events[0].Add)
	logSource := spy.Events[0].Source
	assert.Equal(t, config.DockerType, logSource.Name)
	assert.Equal(t, sourcesPkg.SourceType(""), logSource.GetSourceType())
	assert.Equal(t, "foo", logSource.Config.Service)
	assert.Equal(t, "bar", logSource.Config.Source)
	assert.Equal(t, "tcp", logSource.Config.Type)
	assert.Equal(t, "a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b", logSource.Config.Identifier)
}

func TestScheduleUDPConfig(t *testing.T) {
	scheduler, spy := setup()
	configSource := integration.Config{
		LogsConfig:    []byte(`[{"service":"foo","source":"bar", "type":"udp"}]`),
		ADIdentifiers: []string{"docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b"},
		Provider:      names.Kubernetes,
		TaggerEntity:  "container_id://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ServiceID:     "docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ClusterCheck:  false,
	}

	scheduler.Schedule([]integration.Config{configSource})

	require.Equal(t, 1, len(spy.Events))
	require.True(t, spy.Events[0].Add)
	logSource := spy.Events[0].Source
	assert.Equal(t, config.DockerType, logSource.Name)
	assert.Equal(t, sourcesPkg.SourceType(""), logSource.GetSourceType())
	assert.Equal(t, "foo", logSource.Config.Service)
	assert.Equal(t, "bar", logSource.Config.Source)
	assert.Equal(t, "udp", logSource.Config.Type)
	assert.Equal(t, "a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b", logSource.Config.Identifier)
}

func TestScheduleIntegrationConfig(t *testing.T) {
	scheduler, spy := setup()
	configSource := integration.Config{
		LogsConfig:    []byte(`[{"service":"foo","source":"bar", "type":"integration"}]`),
		ADIdentifiers: []string{"docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b"},
		Provider:      names.Kubernetes,
		TaggerEntity:  "container_id://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ServiceID:     "docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ClusterCheck:  false,
	}

	scheduler.Schedule([]integration.Config{configSource})

	require.Equal(t, 1, len(spy.Events))
	require.True(t, spy.Events[0].Add)
	logSource := spy.Events[0].Source
	assert.Equal(t, config.DockerType, logSource.Name)
	assert.Equal(t, sourcesPkg.SourceType(""), logSource.GetSourceType())
	assert.Equal(t, "foo", logSource.Config.Service)
	assert.Equal(t, "bar", logSource.Config.Source)
	assert.Equal(t, "integration", logSource.Config.Type)
	assert.Equal(t, "a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b", logSource.Config.Identifier)
}

func TestScheduleInstrumentationChecksPreservesExplicitLogType(t *testing.T) {
	scheduler, spy := setup()
	configSource := integration.Config{
		LogsConfig:    []byte(`[{"service":"foo","source":"bar","type":"tcp","port":10514}]`),
		ADIdentifiers: []string{"kube_container_name://app"},
		Provider:      names.InstrumentationChecks,
		TaggerEntity:  "container_id://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ServiceID:     "docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ClusterCheck:  false,
	}

	scheduler.Schedule([]integration.Config{configSource})

	require.Equal(t, 1, len(spy.Events))
	require.True(t, spy.Events[0].Add)
	logSource := spy.Events[0].Source
	assert.Equal(t, config.DockerType, logSource.Name)
	assert.Equal(t, "foo", logSource.Config.Service)
	assert.Equal(t, "bar", logSource.Config.Source)
	assert.Equal(t, config.TCPType, logSource.Config.Type)
	assert.Equal(t, 10514, logSource.Config.Port)
	assert.Equal(t, "a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b", logSource.Config.Identifier)
}

func TestScheduleInstrumentationChecksUsesServiceTypeByDefault(t *testing.T) {
	scheduler, spy := setup()
	configSource := integration.Config{
		LogsConfig:    []byte(`[{"service":"foo","source":"bar"}]`),
		ADIdentifiers: []string{"kube_container_name://app"},
		Provider:      names.InstrumentationChecks,
		TaggerEntity:  "container_id://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ServiceID:     "docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ClusterCheck:  false,
	}

	scheduler.Schedule([]integration.Config{configSource})

	require.Equal(t, 1, len(spy.Events))
	require.True(t, spy.Events[0].Add)
	logSource := spy.Events[0].Source
	assert.Equal(t, config.DockerType, logSource.Name)
	assert.Equal(t, "foo", logSource.Config.Service)
	assert.Equal(t, "bar", logSource.Config.Source)
	assert.Equal(t, config.DockerType, logSource.Config.Type)
	assert.Equal(t, "a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b", logSource.Config.Identifier)
}

func TestScheduleConfigCreatesNewSourceServiceFallback(t *testing.T) {
	scheduler, spy := setup()
	configSource := integration.Config{
		InitConfig:    []byte(`{"service":"foo"}`),
		LogsConfig:    []byte(`[{"source":"bar"}]`),
		ADIdentifiers: []string{"docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b"},
		Provider:      names.Kubernetes,
		TaggerEntity:  "container_id://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ServiceID:     "docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ClusterCheck:  false,
	}

	scheduler.Schedule([]integration.Config{configSource})

	require.Equal(t, 1, len(spy.Events))
	require.True(t, spy.Events[0].Add)
	logSource := spy.Events[0].Source
	assert.Equal(t, config.DockerType, logSource.Name)
	// We use the docker socket, not sourceType here
	assert.Equal(t, sourcesPkg.SourceType(""), logSource.GetSourceType())
	assert.Equal(t, "foo", logSource.Config.Service)
	assert.Equal(t, "bar", logSource.Config.Source)
	assert.Equal(t, config.DockerType, logSource.Config.Type)
	assert.Equal(t, "a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b", logSource.Config.Identifier)
}

func TestScheduleConfigCreatesNewSourceServiceOverride(t *testing.T) {
	scheduler, spy := setup()
	configSource := integration.Config{
		InitConfig:    []byte(`{"service":"foo"}`),
		LogsConfig:    []byte(`[{"source":"bar","service":"baz"}]`),
		ADIdentifiers: []string{"docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b"},
		Provider:      names.Kubernetes,
		TaggerEntity:  "container_id://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ServiceID:     "docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ClusterCheck:  false,
	}

	scheduler.Schedule([]integration.Config{configSource})

	require.Equal(t, 1, len(spy.Events))
	require.True(t, spy.Events[0].Add)
	logSource := spy.Events[0].Source
	assert.Equal(t, config.DockerType, logSource.Name)
	// We use the docker socket, not sourceType here
	assert.Equal(t, sourcesPkg.SourceType(""), logSource.GetSourceType())
	assert.Equal(t, "baz", logSource.Config.Service)
	assert.Equal(t, "bar", logSource.Config.Source)
	assert.Equal(t, config.DockerType, logSource.Config.Type)
	assert.Equal(t, "a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b", logSource.Config.Identifier)
}

func TestUnscheduleConfigRemovesSource(t *testing.T) {
	scheduler, spy := setup()
	configSource := integration.Config{
		LogsConfig:    []byte(`[{"service":"foo","source":"bar"}]`),
		ADIdentifiers: []string{"docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b"},
		Provider:      names.Kubernetes,
		TaggerEntity:  "container_id://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ServiceID:     "docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ClusterCheck:  false,
	}

	// We need to have a source to remove
	sources, _ := CreateSources(configSource)
	spy.Sources = sources

	scheduler.Unschedule([]integration.Config{configSource})

	require.Equal(t, 1, len(spy.Events))
	require.False(t, spy.Events[0].Add)
	logSource := spy.Events[0].Source
	assert.Equal(t, config.DockerType, logSource.Name)
	// We use the docker socket, not sourceType here
	assert.Equal(t, sourcesPkg.SourceType(""), logSource.GetSourceType())
	assert.Equal(t, "foo", logSource.Config.Service)
	assert.Equal(t, "bar", logSource.Config.Source)
	assert.Equal(t, config.DockerType, logSource.Config.Type)
	assert.Equal(t, "a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b", logSource.Config.Identifier)
}

func TestIgnoreConfigIfLogsExcluded(t *testing.T) {
	configService := integration.Config{
		LogsConfig:   []byte(`[{"service":"foo","source":"bar"}]`),
		Provider:     names.Kubernetes,
		TaggerEntity: "container_id://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ServiceID:    "docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		ClusterCheck: false,
		LogsExcluded: true,
	}

	synctest.Test(t, func(t *testing.T) {
		sch, spy := setup()
		controller := adscheduler.NewControllerAndStart()
		defer controller.Stop()
		controller.Register("logs", sch.listener, false)
		controller.ApplyChanges(integration.ConfigChanges{Schedule: []integration.Config{configService}})
		synctest.Wait()
		require.Empty(t, spy.Events)

		controller.ApplyChanges(integration.ConfigChanges{Unschedule: []integration.Config{configService}})
		synctest.Wait()
		require.Empty(t, spy.Events)
	})
}

func TestProcessLogPriorityOverManualConfig(t *testing.T) {
	scheduler, spy := setup()

	// First, add a manually configured log file using YAML format
	manualConfig := integration.Config{
		LogsConfig: []byte(`logs:
  - type: file
    path: /var/log/app.log
    service: manual-service`),
		Provider: names.File,
		Name:     "manual-config",
	}

	// Add the manual config first
	scheduler.Schedule([]integration.Config{manualConfig})
	require.Equal(t, 1, len(spy.Events))
	require.True(t, spy.Events[0].Add)

	// Add the source to the mock's Sources slice so GetSources() returns it
	spy.Sources = append(spy.Sources, spy.Events[0].Source)

	// Now try to add a process_log config for the same file
	processLogConfig := integration.Config{
		LogsConfig: []byte(`[{"type":"file","path":"/var/log/app.log","service":"process-service"}]`),
		Provider:   names.ProcessLog,
		Name:       "process-config",
		ServiceID:  names.ProcessLog + ":///var/log/app.log",
	}

	// Clear events for the next test
	spy.Events = nil

	// Schedule the process_log config
	scheduler.Schedule([]integration.Config{processLogConfig})

	// The process_log config should be filtered out due to existing manual config
	require.Equal(t, 0, len(spy.Events), "process_log config should be filtered out when manual config exists")
}

func TestProcessLogConfigAllowedWhenNoConflict(t *testing.T) {
	scheduler, spy := setup()

	// Add a process_log config for a file that doesn't have a manual config
	processLogConfig := integration.Config{
		LogsConfig: []byte(`[{"type":"file","path":"/var/log/process.log","service":"process-service"}]`),
		Provider:   names.ProcessLog,
		Name:       "process-config",
		ServiceID:  names.ProcessLog + ":///var/log/process.log",
	}

	// Schedule the process_log config
	scheduler.Schedule([]integration.Config{processLogConfig})

	// The process_log config should be added since there's no conflict
	require.Equal(t, 1, len(spy.Events))
	require.True(t, spy.Events[0].Add)
	logSource := spy.Events[0].Source
	assert.Equal(t, "process-config", logSource.Name)
	assert.Equal(t, "process-service", logSource.Config.Service)
	assert.Equal(t, "/var/log/process.log", logSource.Config.Path)
	assert.True(t, logSource.Config.NoFollow)
}

func TestNonFileTypeProcessLogConfigAllowed(t *testing.T) {
	scheduler, spy := setup()

	// Add a process_log config for a non-file type (should not be filtered)
	processLogConfig := integration.Config{
		LogsConfig: []byte(`[{"type":"tcp","service":"process-service"}]`),
		Provider:   names.ProcessLog,
		Name:       "process-config",
		ServiceID:  names.ProcessLog + "://test-service",
	}

	// Schedule the process_log config
	scheduler.Schedule([]integration.Config{processLogConfig})

	// The process_log config should be added since it's not a file type
	require.Equal(t, 1, len(spy.Events))
	require.True(t, spy.Events[0].Add)
	logSource := spy.Events[0].Source
	assert.Equal(t, "process-config", logSource.Name)
	assert.Equal(t, "process-service", logSource.Config.Service)
	assert.Equal(t, "tcp", logSource.Config.Type)
	assert.False(t, logSource.Config.NoFollow)
}

func TestScheduleWithNilLogConfigurations(t *testing.T) {
	testCases := []struct {
		name             string
		logsConfig       []byte
		expectedEvents   int
		expectedServices []string
	}{
		{
			name:             "mixed nil and valid configurations",
			logsConfig:       []byte(`[null, {"service":"foo","source":"bar"}, null, {"service":"blah","source":"gah"}]`),
			expectedEvents:   2,
			expectedServices: []string{"foo", "blah"},
		},
		{
			name:             "all nil configurations",
			logsConfig:       []byte(`[null, null, null]`),
			expectedEvents:   0,
			expectedServices: []string{},
		},
		{
			name:             "single nil configuration",
			logsConfig:       []byte(`[null]`),
			expectedEvents:   0,
			expectedServices: []string{},
		},
	}

	for _, c := range testCases {
		t.Run(c.name, func(t *testing.T) {
			scheduler, spy := setup()
			configSource := integration.Config{
				LogsConfig:    c.logsConfig,
				ADIdentifiers: []string{"docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b"},
				Provider:      names.Kubernetes,
				TaggerEntity:  "container_id://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
				ServiceID:     "docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
				ClusterCheck:  false,
			}

			scheduler.Schedule([]integration.Config{configSource})

			require.Equal(t, c.expectedEvents, len(spy.Events))
			for i, expectedService := range c.expectedServices {
				require.True(t, spy.Events[i].Add)
				assert.Equal(t, expectedService, spy.Events[i].Source.Config.Service)
			}
		})
	}
}

func TestCreateSourcesWithNilConfigurations(t *testing.T) {
	testCases := []struct {
		name            string
		config          integration.Config
		expectedSources int
		expectedService string
	}{
		{
			name: "JSON mixed configurations",
			config: integration.Config{
				LogsConfig: []byte(`[null, {"service":"foo","source":"bar","type":"file","path":"/test/path"}, null]`),
				Provider:   names.Kubernetes,
				ServiceID:  "docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
			},
			expectedSources: 1,
			expectedService: "foo",
		},
		{
			name: "JSON all nil configurations",
			config: integration.Config{
				LogsConfig: []byte(`[null, null]`),
				Provider:   names.Kubernetes,
				ServiceID:  "docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
			},
			expectedSources: 0,
		},
		{
			name: "YAML mixed configurations",
			config: integration.Config{
				LogsConfig: []byte(`logs:
  - null
  - service: "yaml-service"
    source: "yaml-source"
    type: "file"
    path: "/yaml/path"
  - null`),
				Provider:  names.File,
				ServiceID: "docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
			},
			expectedSources: 1,
			expectedService: "yaml-service",
		},
	}

	for _, c := range testCases {
		t.Run(c.name, func(t *testing.T) {
			sources, err := CreateSources(c.config)

			require.NoError(t, err)
			require.Equal(t, c.expectedSources, len(sources))

			if c.expectedSources > 0 {
				assert.Equal(t, c.expectedService, sources[0].Config.Service)
			}
		})
	}
}

// TestUnscheduleDetectsAnotherConfigForSameContainer replays a container that
// has two logs configs scheduled at once, differing only by name (autodiscovery
// names the logs config of a pod after its first check, and the order of a
// multi-check annotation is not deterministic). Unscheduling one of them still
// removes every source of the container, and reports the other config.
func TestUnscheduleDetectsAnotherConfigForSameContainer(t *testing.T) {
	scheduler, spy := setup()
	const containerID = "d264ffd438fe2d18f58cc863dda72ed11fec66822f00b2abd531158a28d70f48"
	logsConfig := func(name string) integration.Config {
		return integration.Config{
			Name:          name,
			LogsConfig:    []byte(`[{"service":"vault","source":"vault"}]`),
			ADIdentifiers: []string{"vault"},
			Provider:      names.KubeContainer,
			TaggerEntity:  "container_id://" + containerID,
			ServiceID:     "containerd://" + containerID,
		}
	}

	scheduler.Schedule([]integration.Config{logsConfig("vault"), logsConfig("openmetrics")})
	require.Len(t, spy.Events, 2)
	vaultSource, openmetricsSource := spy.Events[0].Source, spy.Events[1].Source

	// The container launcher derives a file source from one of them.
	fileSource := sourcesPkg.NewLogSource("infra-vault-uk1/infra-vault-2/vault", &config.LogsConfig{
		Type:       config.FileType,
		Identifier: containerID,
		Path:       "/var/log/pods/infra-vault-uk1_infra-vault-2_654ddc7b/vault/*.log",
	})
	fileSource.ParentSource = vaultSource
	otherSource := sourcesPkg.NewLogSource("other", &config.LogsConfig{Type: config.ContainerdType, Identifier: "other"})
	spy.Sources = []*sourcesPkg.LogSource{vaultSource, openmetricsSource, fileSource, otherSource}
	spy.Events = nil

	// Unscheduling openmetrics reports vault, still scheduled for the container.
	assert.Equal(t, []string{"vault"}, scheduler.removeSourcesFor(containerID, "openmetrics"))

	// Every source of the container is removed, as before.
	var removed []*sourcesPkg.LogSource
	for _, event := range spy.Events {
		require.False(t, event.Add)
		removed = append(removed, event.Source)
	}
	assert.ElementsMatch(t, []*sourcesPkg.LogSource{vaultSource, openmetricsSource, fileSource}, removed)

	// With a single config for the container, nothing is reported.
	spy.Sources = []*sourcesPkg.LogSource{vaultSource, fileSource}
	assert.Empty(t, scheduler.removeSourcesFor(containerID, "vault"))
}

type trackingSourceManager struct {
	schedulers.MockSourceManager
}

func (sm *trackingSourceManager) AddSource(source *sourcesPkg.LogSource) {
	sm.MockSourceManager.AddSource(source)
	sm.Sources = append(sm.Sources, source)
}

func (sm *trackingSourceManager) RemoveSource(source *sourcesPkg.LogSource) {
	sm.MockSourceManager.RemoveSource(source)
	sm.Sources = slices.DeleteFunc(sm.Sources, func(s *sourcesPkg.LogSource) bool { return s == source })
}

func TestLogsExclusionChangeThroughController(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sch := New(nil).(*Scheduler)
		mgr := &trackingSourceManager{}
		sch.mgr = mgr

		controller := adscheduler.NewControllerAndStart()
		defer controller.Stop()
		controller.Register("logs", sch.listener, false)

		included := integration.Config{
			Name:       "foo",
			LogsConfig: []byte(`[{"service":"foo","source":"bar"}]`),
			Provider:   names.Kubernetes,
			ServiceID:  "docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b",
		}
		excluded := included
		excluded.LogsExcluded = true

		controller.ApplyChanges(integration.ConfigChanges{Schedule: []integration.Config{included}})
		synctest.Wait()
		require.Len(t, mgr.Sources, 1)

		controller.ApplyChanges(integration.ConfigChanges{
			Unschedule: []integration.Config{included},
			Schedule:   []integration.Config{excluded},
		})
		synctest.Wait()
		assert.Empty(t, mgr.Sources)

		controller.ApplyChanges(integration.ConfigChanges{
			Unschedule: []integration.Config{excluded},
			Schedule:   []integration.Config{included},
		})
		synctest.Wait()
		require.Len(t, mgr.Sources, 1)

		controller.ApplyChanges(integration.ConfigChanges{Unschedule: []integration.Config{included}})
		synctest.Wait()
		assert.Empty(t, mgr.Sources)
	})
}

func TestLogsExclusionChangeWithTwoConfigsForOneContainer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sch := New(nil).(*Scheduler)
		mgr := &trackingSourceManager{}
		sch.mgr = mgr

		controller := adscheduler.NewControllerAndStart()
		defer controller.Stop()
		controller.Register("logs", sch.listener, false)

		serviceID := "docker://a1887023ed72a2b0d083ef465e8edfe4932a25731d4bda2f39f288f70af3405b"
		annotated := integration.Config{
			Name:       "redis",
			LogsConfig: []byte(`[{"service":"redis","source":"redis"}]`),
			Provider:   names.Kubernetes,
			ServiceID:  serviceID,
		}
		collectAll := integration.Config{
			Name:       "container_collect_all",
			LogsConfig: []byte(`[{}]`),
			Provider:   names.Container,
			ServiceID:  serviceID,
		}
		excluded := func(c integration.Config) integration.Config {
			c.LogsExcluded = true
			return c
		}

		controller.ApplyChanges(integration.ConfigChanges{Schedule: []integration.Config{annotated, collectAll}})
		synctest.Wait()
		require.Len(t, mgr.Sources, 2)

		controller.ApplyChanges(integration.ConfigChanges{
			Unschedule: []integration.Config{annotated, collectAll},
			Schedule:   []integration.Config{excluded(annotated), excluded(collectAll)},
		})
		synctest.Wait()
		assert.Empty(t, mgr.Sources)

		controller.ApplyChanges(integration.ConfigChanges{
			Unschedule: []integration.Config{excluded(annotated), excluded(collectAll)},
			Schedule:   []integration.Config{annotated, collectAll},
		})
		synctest.Wait()
		assert.Len(t, mgr.Sources, 2)
	})
}
