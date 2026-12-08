// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package dogtelextensionimpl

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"

	configmock "github.com/DataDog/datadog-agent/comp/core/config"
	hostnameinterfacedef "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	noopsimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl/noops"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/serializer/marshaler"
	serializermock "github.com/DataDog/datadog-agent/pkg/serializer/mocks"
)

const testHostname = "i-0123456789abcdef0-my-cluster"

type fakeHostAliasesEnv struct {
	kubernetes  bool
	pods        []*workloadmeta.KubernetesPod
	containers  map[string]*workloadmeta.Container // by ID
	aliases     []string
	instanceID  string
	ec2Hostname string
}

func newTestHostAliasesSender(t *testing.T, env *fakeHostAliasesEnv) (*hostAliasesSender, *serializermock.MetricSerializer) {
	t.Helper()
	hostname, _ := hostnameinterface.NewMock(testHostname)
	s := serializermock.NewMetricSerializer(t)
	sender := newHostAliasesSender(configmock.NewMockWithOverrides(t, nil), logmock.New(t), hostname, s, nil)
	sender.isKubernetes = func() bool { return env.kubernetes }
	sender.listPods = func() []*workloadmeta.KubernetesPod { return env.pods }
	sender.getContainer = func(id string) (*workloadmeta.Container, error) {
		if c, ok := env.containers[id]; ok {
			return c, nil
		}
		return nil, errors.New("container not found")
	}
	sender.getCloudHost = func(context.Context) cloudHostNames {
		return cloudHostNames{aliases: env.aliases, instanceID: env.instanceID, ec2Hostname: env.ec2Hostname}
	}
	return sender, s
}

// expectPayload makes the serializer mock record the JSON of each host
// metadata payload it receives.
func expectPayload(s *serializermock.MetricSerializer) *[]string {
	var payloads []string
	s.On("SendHostMetadata", mock.Anything).Run(func(args mock.Arguments) {
		b, err := args.Get(0).(marshaler.JSONMarshaler).MarshalJSON()
		if err != nil {
			panic(err)
		}
		payloads = append(payloads, string(b))
	}).Return(nil)
	return &payloads
}

func pod(name string, labels map[string]string, phase string, containers ...workloadmeta.OrchestratorContainer) *workloadmeta.KubernetesPod {
	return &workloadmeta.KubernetesPod{
		EntityMeta: workloadmeta.EntityMeta{Name: name, Namespace: "datadog", Labels: labels},
		Phase:      phase,
		Containers: containers,
	}
}

func container(id string, running bool, health workloadmeta.ContainerHealth) *workloadmeta.Container {
	return &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: id},
		State:    workloadmeta.ContainerState{Running: running, Health: health},
	}
}

// containers indexes containers by ID.
func containers(cs ...*workloadmeta.Container) map[string]*workloadmeta.Container {
	m := make(map[string]*workloadmeta.Container, len(cs))
	for _, c := range cs {
		m[c.ID] = c
	}
	return m
}

var (
	agentLabels = map[string]string{
		"agent.datadoghq.com/component": "agent",
		"app.kubernetes.io/component":   "agent",
	}
	ddotPod  = pod("ddot-abcde", map[string]string{"app.kubernetes.io/name": "opentelemetry-collector"}, "Running")
	agentPod = pod("datadog-agent-xyz12", agentLabels, "Running",
		workloadmeta.OrchestratorContainer{ID: "agent-id", Name: "agent"},
		workloadmeta.OrchestratorContainer{ID: "trace-agent-id", Name: "trace-agent"},
	)
	readyAgent      = container("agent-id", true, workloadmeta.ContainerHealthHealthy)
	readyTraceAgent = container("trace-agent-id", true, workloadmeta.ContainerHealthHealthy)
)

func TestHostAliasesPayload(t *testing.T) {
	sender, s := newTestHostAliasesSender(t, &fakeHostAliasesEnv{
		// The kubelet alias is the hostname itself; cloud providers can
		// repeat one another.
		aliases: []string{testHostname, "i-0123456789abcdef0", "", "i-0123456789abcdef0", "custom-alias"},
	})
	payloads := expectPayload(s)

	sender.collect(context.Background())

	require.Len(t, *payloads, 1)
	assert.JSONEq(t, `{
		"internalHostname": "`+testHostname+`",
		"meta": {
			"hostname": "`+testHostname+`",
			"host_aliases": ["custom-alias", "i-0123456789abcdef0"]
		}
	}`, (*payloads)[0])
}

func TestHostAliasesPayloadOnEC2(t *testing.T) {
	sender, s := newTestHostAliasesSender(t, &fakeHostAliasesEnv{
		aliases:     []string{"i-0123456789abcdef0"},
		instanceID:  "i-0123456789abcdef0",
		ec2Hostname: "ip-10-0-0-1.ec2.internal",
	})
	payloads := expectPayload(s)

	sender.collect(context.Background())

	require.Len(t, *payloads, 1)
	assert.JSONEq(t, `{
		"internalHostname": "`+testHostname+`",
		"meta": {
			"hostname": "`+testHostname+`",
			"host_aliases": ["i-0123456789abcdef0"],
			"instance-id": "i-0123456789abcdef0",
			"ec2-hostname": "ip-10-0-0-1.ec2.internal"
		}
	}`, (*payloads)[0])
}

// configHostname is a hostname component whose hostname comes from the
// configuration, as with DD_HOSTNAME.
type configHostname string

func (h configHostname) Get(context.Context) (string, error) { return string(h), nil }
func (h configHostname) GetSafe(context.Context) string      { return string(h) }
func (h configHostname) GetWithProvider(context.Context) (hostnameinterfacedef.Data, error) {
	return hostnameinterfacedef.Data{Hostname: string(h), Provider: hostnameinterfacedef.ConfigProvider}, nil
}

func TestHostAliasesForceConfigAsCanonical(t *testing.T) {
	const ec2Default = "ip-10-0-0-1.ec2.internal"
	env := &fakeHostAliasesEnv{aliases: []string{"i-0123456789abcdef0"}, instanceID: "i-0123456789abcdef0", ec2Hostname: ec2Default}

	t.Run("sends a configured hostname as agent-hostname", func(t *testing.T) {
		sender, s := newTestHostAliasesSender(t, env)
		sender.hostname = configHostname(ec2Default)
		sender.forceConfigHostname = true
		payloads := expectPayload(s)

		sender.collect(context.Background())

		require.Len(t, *payloads, 1)
		assert.JSONEq(t, `{
			"internalHostname": "`+ec2Default+`",
			"meta": {
				"hostname": "`+ec2Default+`",
				"host_aliases": ["i-0123456789abcdef0"],
				"instance-id": "i-0123456789abcdef0",
				"ec2-hostname": "`+ec2Default+`",
				"agent-hostname": "`+ec2Default+`"
			}
		}`, (*payloads)[0])
	})

	for name, configure := range map[string]func(*hostAliasesSender){
		"without the setting":                 func(s *hostAliasesSender) { s.hostname = configHostname(ec2Default) },
		"with a hostname not from the config": func(s *hostAliasesSender) { s.forceConfigHostname = true },
	} {
		t.Run(name, func(t *testing.T) {
			sender, s := newTestHostAliasesSender(t, env)
			configure(sender)
			payloads := expectPayload(s)

			sender.collect(context.Background())

			require.Len(t, *payloads, 1)
			assert.NotContains(t, (*payloads)[0], "agent-hostname")
		})
	}

	t.Run("reads the setting", func(t *testing.T) {
		hostname, _ := hostnameinterface.NewMock(testHostname)
		cfg := configmock.NewMockWithOverrides(t, map[string]interface{}{"hostname_force_config_as_canonical": true})
		sender := newHostAliasesSender(cfg, logmock.New(t), hostname, serializermock.NewMetricSerializer(t), nil)
		assert.True(t, sender.forceConfigHostname)
	})
}

func TestHostAliasesNoneBesidesHostname(t *testing.T) {
	for name, tt := range map[string]struct {
		hostname string
		env      *fakeHostAliasesEnv
	}{
		"no alias": {
			hostname: testHostname,
			env:      &fakeHostAliasesEnv{aliases: []string{testHostname}},
		},
		"hostname is the instance ID": {
			hostname: "i-0123456789abcdef0",
			env:      &fakeHostAliasesEnv{aliases: []string{"i-0123456789abcdef0"}, instanceID: "i-0123456789abcdef0"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			sender, s := newTestHostAliasesSender(t, tt.env)
			sender.hostname, _ = hostnameinterface.NewMock(hostnameinterface.MockHostname(tt.hostname))

			next := sender.collect(context.Background())

			s.AssertNotCalled(t, "SendHostMetadata", mock.Anything)
			assert.Equal(t, defaultHostAliasesEarly, roundToEarly(next), "the schedule continues")
		})
	}
}

func TestHostAliasesEC2HostnameAlone(t *testing.T) {
	// e.g. when the EC2 alias couldn't be found
	sender, s := newTestHostAliasesSender(t, &fakeHostAliasesEnv{ec2Hostname: "ip-10-0-0-1.ec2.internal"})
	payloads := expectPayload(s)

	sender.collect(context.Background())

	require.Len(t, *payloads, 1)
	assert.JSONEq(t, `{
		"internalHostname": "`+testHostname+`",
		"meta": {"hostname": "`+testHostname+`", "host_aliases": [], "ec2-hostname": "ip-10-0-0-1.ec2.internal"}
	}`, (*payloads)[0])
}

func TestHostAliasesWithoutHostname(t *testing.T) {
	// As in sidecar mode, e.g. on EKS Fargate, which may not see the pods of
	// its node
	sender, s := newTestHostAliasesSender(t, &fakeHostAliasesEnv{kubernetes: true, aliases: []string{"i-0123456789abcdef0"}})
	sender.hostname, _ = hostnameinterface.NewMock("")

	next := sender.collect(context.Background())

	s.AssertNotCalled(t, "SendHostMetadata", mock.Anything)
	assert.Equal(t, defaultHostAliasesEarly, roundToEarly(next), "on the regular schedule")
	assert.Zero(t, sender.podsWaits, "doesn't wait for the pods")
}

func TestHostAliasesKubernetes(t *testing.T) {
	aliases := []string{"i-0123456789abcdef0"}

	t.Run("waits for workloadmeta to list the pods of the node", func(t *testing.T) {
		env := &fakeHostAliasesEnv{kubernetes: true, aliases: aliases}
		sender, s := newTestHostAliasesSender(t, env)
		payloads := expectPayload(s)

		for range hostAliasesPodsWarnAfter + 1 {
			assert.Equal(t, hostAliasesPodsRetry, sender.collect(context.Background()))
		}
		assert.Empty(t, *payloads)
		assert.Equal(t, hostAliasesPodsWarnAfter+1, sender.podsWaits)

		env.pods = []*workloadmeta.KubernetesPod{ddotPod}
		sender.collect(context.Background())
		assert.Len(t, *payloads, 1)
		assert.Zero(t, sender.podsWaits)
	})

	t.Run("sends without a core Agent on the node", func(t *testing.T) {
		sender, s := newTestHostAliasesSender(t, &fakeHostAliasesEnv{kubernetes: true, pods: []*workloadmeta.KubernetesPod{ddotPod}, aliases: aliases})
		payloads := expectPayload(s)

		sender.collect(context.Background())
		assert.Len(t, *payloads, 1)
	})

	t.Run("leaves the host to a core Agent on the node", func(t *testing.T) {
		sender, s := newTestHostAliasesSender(t, &fakeHostAliasesEnv{
			kubernetes: true,
			pods:       []*workloadmeta.KubernetesPod{ddotPod, agentPod},
			containers: containers(readyAgent, readyTraceAgent),
			aliases:    aliases,
		})

		next := sender.collect(context.Background())

		s.AssertNotCalled(t, "SendHostMetadata", mock.Anything)
		assert.Equal(t, defaultHostAliasesEarly, roundToEarly(next), "checks again on the regular schedule")
	})

	t.Run("leaves the host to the Operator's single container Agent", func(t *testing.T) {
		single := pod("datadog-agent-xyz12", agentLabels, "Running",
			workloadmeta.OrchestratorContainer{ID: "single-agent-id", Name: "unprivileged-single-agent"},
		)
		sender, s := newTestHostAliasesSender(t, &fakeHostAliasesEnv{
			kubernetes: true,
			pods:       []*workloadmeta.KubernetesPod{ddotPod, single},
			containers: containers(container("single-agent-id", true, workloadmeta.ContainerHealthHealthy)),
			aliases:    aliases,
		})

		sender.collect(context.Background())
		s.AssertNotCalled(t, "SendHostMetadata", mock.Anything)
	})

	t.Run("only needs the agent container to be ready", func(t *testing.T) {
		sender, s := newTestHostAliasesSender(t, &fakeHostAliasesEnv{
			kubernetes: true,
			pods:       []*workloadmeta.KubernetesPod{ddotPod, agentPod},
			containers: containers(readyAgent, container("trace-agent-id", false, workloadmeta.ContainerHealthUnhealthy)),
			aliases:    aliases,
		})

		sender.collect(context.Background())
		s.AssertNotCalled(t, "SendHostMetadata", mock.Anything)
	})

	for name, tt := range map[string]struct {
		pod        *workloadmeta.KubernetesPod
		containers map[string]*workloadmeta.Container
	}{
		"ignores a core Agent pod that isn't running": {
			pod:        pod("datadog-agent-xyz12", agentLabels, "Pending", agentPod.Containers...),
			containers: containers(readyAgent, readyTraceAgent),
		},
		"ignores a core Agent whose agent container isn't ready": {
			pod:        agentPod,
			containers: containers(container("agent-id", true, workloadmeta.ContainerHealthUnhealthy), readyTraceAgent),
		},
		"ignores a core Agent whose agent container crash-loops": {
			pod:        agentPod,
			containers: containers(container("agent-id", false, workloadmeta.ContainerHealthUnhealthy), readyTraceAgent),
		},
		"ignores a core Agent whose agent container hasn't started": {
			pod: pod("datadog-agent-xyz12", agentLabels, "Running",
				workloadmeta.OrchestratorContainer{Name: "agent"},
				workloadmeta.OrchestratorContainer{ID: "trace-agent-id", Name: "trace-agent"},
			),
			containers: containers(readyTraceAgent),
		},
		"ignores a core Agent whose agent container workloadmeta doesn't know": {
			pod:        agentPod,
			containers: containers(readyTraceAgent),
		},
		"needs the Datadog label, not just the generic component one": {
			pod:        pod("other-agent", map[string]string{"app.kubernetes.io/component": "agent"}, "Running", agentPod.Containers...),
			containers: containers(readyAgent, readyTraceAgent),
		},
	} {
		t.Run(name, func(t *testing.T) {
			sender, s := newTestHostAliasesSender(t, &fakeHostAliasesEnv{
				kubernetes: true,
				pods:       []*workloadmeta.KubernetesPod{ddotPod, tt.pod},
				containers: tt.containers,
				aliases:    aliases,
			})
			payloads := expectPayload(s)

			sender.collect(context.Background())
			assert.Len(t, *payloads, 1)
		})
	}

	t.Run("sends again once the core Agent pod is gone", func(t *testing.T) {
		env := &fakeHostAliasesEnv{
			kubernetes: true,
			pods:       []*workloadmeta.KubernetesPod{ddotPod, agentPod},
			containers: containers(readyAgent, readyTraceAgent),
			aliases:    aliases,
		}
		sender, s := newTestHostAliasesSender(t, env)
		payloads := expectPayload(s)

		sender.collect(context.Background())
		assert.Empty(t, *payloads)

		env.pods = []*workloadmeta.KubernetesPod{ddotPod}
		sender.collect(context.Background())
		assert.Len(t, *payloads, 1)
	})

	t.Run("sends again once the agent container is no longer ready", func(t *testing.T) {
		env := &fakeHostAliasesEnv{
			kubernetes: true,
			pods:       []*workloadmeta.KubernetesPod{ddotPod, agentPod},
			containers: containers(readyAgent, readyTraceAgent),
			aliases:    aliases,
		}
		sender, s := newTestHostAliasesSender(t, env)
		payloads := expectPayload(s)

		sender.collect(context.Background())
		assert.Empty(t, *payloads)

		env.containers = containers(container("agent-id", false, workloadmeta.ContainerHealthUnhealthy), readyTraceAgent)
		sender.collect(context.Background())
		assert.Len(t, *payloads, 1)
	})
}

func TestHostAliasesSchedule(t *testing.T) {
	sender, _ := newTestHostAliasesSender(t, &fakeHostAliasesEnv{})

	var intervals []time.Duration
	for range 5 {
		intervals = append(intervals, sender.nextInterval())
	}
	// 5 min, 15 min, then capped at 30 min, each within the 20% jitter
	for i, want := range []time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
		assert.InDelta(t, want, intervals[i], float64(want)*hostAliasesJitter, "interval %d", i)
		assert.LessOrEqual(t, intervals[i], defaultHostAliasesInterval, "interval %d", i)
	}
}

func TestHostAliasesLifecycle(t *testing.T) {
	t.Run("sends at startup, then on the schedule", func(t *testing.T) {
		sender, s := newTestHostAliasesSender(t, &fakeHostAliasesEnv{aliases: []string{"i-0123456789abcdef0"}})
		payloads := expectPayload(s)

		synctest.Test(t, func(t *testing.T) {
			sender.start()
			synctest.Wait()
			assert.Len(t, *payloads, 1, "at startup")

			// The early interval is 5 minutes, with 20% jitter.
			time.Sleep(3 * time.Minute)
			synctest.Wait()
			assert.Len(t, *payloads, 1, "before the early interval")
			time.Sleep(4 * time.Minute)
			synctest.Wait()
			assert.Len(t, *payloads, 2, "after the early interval")

			sender.stop(context.Background())
		})
	})

	t.Run("stops during a collection without sending", func(t *testing.T) {
		sender, s := newTestHostAliasesSender(t, &fakeHostAliasesEnv{})
		sender.getCloudHost = func(ctx context.Context) cloudHostNames {
			<-ctx.Done()
			return cloudHostNames{aliases: []string{"i-0123456789abcdef0"}}
		}

		synctest.Test(t, func(_ *testing.T) {
			sender.start()
			synctest.Wait() // until the cloud providers' lookup blocks
			sender.stop(context.Background())
		})
		s.AssertNotCalled(t, "SendHostMetadata", mock.Anything)
	})

	t.Run("stops waiting for a payload being sent at the deadline", func(t *testing.T) {
		sender, s := newTestHostAliasesSender(t, &fakeHostAliasesEnv{aliases: []string{"i-0123456789abcdef0"}})

		synctest.Test(t, func(t *testing.T) {
			// As with the synchronous forwarder, which ignores cancellation
			submitted := make(chan struct{})
			s.On("SendHostMetadata", mock.Anything).Run(func(mock.Arguments) { <-submitted }).Return(nil).Once()
			sender.start()
			synctest.Wait() // until the payload is being sent

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			start := time.Now()
			sender.stop(ctx)
			assert.Equal(t, 5*time.Second, time.Since(start), "stop returns at the deadline")

			close(submitted)
			<-sender.done
		})
	})

	t.Run("stops waiting for a payload being sent after metadata_provider_stop_timeout", func(t *testing.T) {
		sender, s := newTestHostAliasesSender(t, &fakeHostAliasesEnv{aliases: []string{"i-0123456789abcdef0"}})

		synctest.Test(t, func(t *testing.T) {
			submitted := make(chan struct{})
			s.On("SendHostMetadata", mock.Anything).Run(func(mock.Arguments) { <-submitted }).Return(nil).Once()
			sender.start()
			synctest.Wait() // until the payload is being sent

			// Like the context the otel-agent shuts extensions down with
			start := time.Now()
			sender.stop(context.Background())
			assert.Equal(t, 30*time.Second, time.Since(start), "stop returns after the default metadata_provider_stop_timeout")

			close(submitted)
			<-sender.done
		})
	})

	t.Run("stop without start", func(t *testing.T) {
		sender, _ := newTestHostAliasesSender(t, &fakeHostAliasesEnv{})
		sender.stop(context.Background())
	})
}

func TestHostAliasesIntervals(t *testing.T) {
	tests := []struct {
		name      string
		providers []map[string]interface{}
		early     time.Duration
		interval  time.Duration
	}{
		{
			name:     "defaults",
			early:    defaultHostAliasesEarly,
			interval: defaultHostAliasesInterval,
		},
		{
			name:      "host entry",
			providers: []map[string]interface{}{{"name": "resources", "interval": 60}, {"name": "host", "interval": 600, "early_interval": 120}},
			early:     2 * time.Minute,
			interval:  10 * time.Minute,
		},
		{
			name:      "interval below the early default",
			providers: []map[string]interface{}{{"name": "host", "interval": 120}},
			early:     2 * time.Minute,
			interval:  2 * time.Minute,
		},
		{
			name:      "interval out of bounds",
			providers: []map[string]interface{}{{"name": "host", "interval": 30}},
			early:     defaultHostAliasesEarly,
			interval:  defaultHostAliasesInterval,
		},
		{
			name:      "early interval above the interval",
			providers: []map[string]interface{}{{"name": "host", "interval": 600, "early_interval": 900}},
			early:     defaultHostAliasesEarly,
			interval:  10 * time.Minute,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var overrides map[string]interface{}
			if tt.providers != nil {
				overrides = map[string]interface{}{"metadata_providers": tt.providers}
			}
			early, interval := hostAliasesIntervals(configmock.NewMockWithOverrides(t, overrides), logmock.New(t))
			assert.Equal(t, tt.early, early)
			assert.Equal(t, tt.interval, interval)
		})
	}
}

func TestStart_StandaloneMode_HostAliases(t *testing.T) {
	newExtension := func(t *testing.T, metadata bool) (*dogtelExtension, *serializermock.MetricSerializer) {
		hostname, _ := hostnameinterface.NewMock("test-host")
		s := serializermock.NewMetricSerializer(t)
		s.On("SendIterableSeries", mock.Anything).Return(nil)
		return &dogtelExtension{
			config: createDefaultConfig().(*Config),
			log:    logmock.New(t),
			coreConfig: configmock.NewMockWithOverrides(t, map[string]interface{}{
				"otel_standalone":            true,
				"enable_metadata_collection": metadata,
			}),
			serializer: s,
			hostname:   hostname,
			telemetry:  noopsimpl.GetCompatComponent(),
			ipc:        ipcmock.New(t),
			buildInfo:  component.BuildInfo{},
		}, s
	}

	t.Run("enabled", func(t *testing.T) {
		cloud := cloudHost
		t.Cleanup(func() { cloudHost = cloud })
		cloudHost = func(context.Context) cloudHostNames {
			return cloudHostNames{aliases: []string{"i-0123456789abcdef0"}}
		}
		ext, s := newExtension(t, true)
		sent := make(chan struct{})
		s.On("SendHostMetadata", mock.Anything).Run(func(mock.Arguments) { close(sent) }).Return(nil).Once()

		require.NoError(t, ext.Start(context.Background(), nil))
		select {
		case <-sent:
		case <-time.After(10 * time.Second):
			assert.Fail(t, "no host aliases sent at startup")
		}
		require.NoError(t, ext.Shutdown(context.Background()))
	})

	t.Run("disabled", func(t *testing.T) {
		ext, _ := newExtension(t, false)

		require.NoError(t, ext.Start(context.Background(), nil))
		assert.Nil(t, ext.hostAliases)
		require.NoError(t, ext.Shutdown(context.Background()))
	})
}

// roundToEarly maps an interval drawn from the first backoff step to the
// early interval, removing the jitter.
func roundToEarly(d time.Duration) time.Duration {
	if d >= time.Duration(float64(defaultHostAliasesEarly)*(1-hostAliasesJitter)) &&
		d <= time.Duration(float64(defaultHostAliasesEarly)*(1+hostAliasesJitter)) {
		return defaultHostAliasesEarly
	}
	return d
}
