// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package controllerimpl

import (
	"context"
	"errors"
	"testing"
	"time"

	datadoghq "github.com/DataDog/datadog-operator/api/datadoghq/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/DataDog/datadog-agent/comp/core/config"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/instrumentation"
)

// testTimeout bounds waits on channels so a broken lifecycle fails instead of hanging.
const testTimeout = 10 * time.Second

type fakeLifecycle struct {
	hooks []compdef.Hook
}

func (l *fakeLifecycle) Append(h compdef.Hook) { l.hooks = append(l.hooks, h) }

type staticLeader bool

func (l staticLeader) IsLeader() bool { return bool(l) }

// signalHandler closes handled the first time Handle is called.
type signalHandler struct {
	mockHandler
	handled chan struct{}
}

func (h *signalHandler) Handle(ctx context.Context, eventType instrumentation.EventType, cr *datadoghq.DatadogInstrumentation) (instrumentation.HandlerStatus, error) {
	status, err := h.mockHandler.Handle(ctx, eventType, cr)
	select {
	case <-h.handled:
	default:
		close(h.handled)
	}
	return status, err
}

func enabledConfig(t *testing.T) config.Component {
	return config.NewMockWithOverrides(t, map[string]any{
		"instrumentation_crd_controller.enabled":  true,
		"admission_controller.enabled":            true,
		"admission_controller.validation.enabled": true,
	})
}

func newTestComponent(t *testing.T, cfg config.Component, handlers ...instrumentation.Handler) (*component, compdef.Hook) {
	lc := &fakeLifecycle{}
	comp := NewComponent(Requires{
		Lifecycle: lc,
		Config:    cfg,
		Telemetry: telemetrymock.New(t),
		Leader:    staticLeader(false),
		Handlers:  handlers,
	}).Comp.(*component)
	require.Len(t, lc.hooks, 1)
	return comp, lc.hooks[0]
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testTimeout):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestComponentDisabled(t *testing.T) {
	for name, overrides := range map[string]map[string]any{
		"controller disabled": {"instrumentation_crd_controller.enabled": false},
		"admission disabled": {
			"instrumentation_crd_controller.enabled": true,
			"admission_controller.enabled":           false,
		},
		"validation disabled": {
			"instrumentation_crd_controller.enabled":  true,
			"admission_controller.enabled":            true,
			"admission_controller.validation.enabled": false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			comp, hook := newTestComponent(t, config.NewMockWithOverrides(t, overrides))
			comp.waitForClients = func(context.Context) (kubeClients, error) {
				t.Error("disabled controller must not wait for the API client")
				return kubeClients{}, errors.New("unexpected")
			}

			require.NoError(t, hook.OnStart(context.Background()))
			require.NoError(t, hook.OnStop(context.Background()))
		})
	}
}

func TestComponentStopWhileWaitingForAPIClient(t *testing.T) {
	comp, hook := newTestComponent(t, enabledConfig(t))
	waiting := make(chan struct{})
	comp.waitForClients = func(ctx context.Context) (kubeClients, error) {
		close(waiting)
		<-ctx.Done()
		return kubeClients{}, ctx.Err()
	}

	require.NoError(t, hook.OnStart(context.Background()))
	waitClosed(t, waiting, "the component to wait for the API client")

	stopCtx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	require.NoError(t, hook.OnStop(stopCtx))
}

func TestComponentStopDeadline(t *testing.T) {
	comp, hook := newTestComponent(t, enabledConfig(t))
	release := make(chan struct{})
	waiting := make(chan struct{})
	comp.waitForClients = func(context.Context) (kubeClients, error) {
		close(waiting)
		<-release // ignores cancellation to simulate a stuck start
		return kubeClients{}, errors.New("released")
	}

	require.NoError(t, hook.OnStart(context.Background()))
	waitClosed(t, waiting, "the component to wait for the API client")

	stopCtx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, hook.OnStop(stopCtx), context.Canceled)

	close(release)
	waitClosed(t, comp.done, "the background goroutine to exit")
}

func TestComponentRunsControllerUntilStopped(t *testing.T) {
	scheme := fakeScheme()
	cr := newTestCR("my-cr", "default", 1, defaultChecks())
	client := dynamicfake.NewSimpleDynamicClient(scheme, cr)
	factory := dynamicinformer.NewDynamicSharedInformerFactory(client, 0)

	handler := &signalHandler{
		mockHandler: mockHandler{
			name:           "checks",
			hasSectionFunc: func(*datadoghq.DatadogInstrumentation) bool { return true },
			conditionType:  "ChecksReady",
		},
		handled: make(chan struct{}),
	}
	comp, hook := newTestComponent(t, enabledConfig(t), handler)
	comp.waitForClients = func(context.Context) (kubeClients, error) {
		return kubeClients{listClient: client, statusClient: client, informerFactory: factory}, nil
	}

	require.NoError(t, hook.OnStart(context.Background()))
	waitClosed(t, handler.handled, "the handler to receive the existing CR")

	stopCtx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	require.NoError(t, hook.OnStop(stopCtx))

	calls := handler.getCalls()
	require.NotEmpty(t, calls)
	assert.Equal(t, instrumentation.EventCreate, calls[0].eventType)
	assert.Equal(t, "my-cr", calls[0].cr.Name)
}

func TestComponentSortsHandlers(t *testing.T) {
	logs := &mockHandler{name: "logs"}
	apm := &mockHandler{name: "apm"}
	checks := &mockHandler{name: "checks"}
	comp, _ := newTestComponent(t, enabledConfig(t), logs, apm, checks)

	names := make([]string, 0, len(comp.handlers))
	for _, h := range comp.handlers {
		names = append(names, h.Name())
	}
	assert.Equal(t, []string{"apm", "checks", "logs"}, names)
}

func TestWaitForInstrumentationCRDPermanentErrors(t *testing.T) {
	for name, err := range map[string]error{
		"forbidden":    apierrors.NewForbidden(instrumentation.DatadogInstrumentationGVR.GroupResource(), "", errors.New("rbac")),
		"unauthorized": apierrors.NewUnauthorized("no token"),
	} {
		t.Run(name, func(t *testing.T) {
			client := dynamicfake.NewSimpleDynamicClient(fakeScheme())
			client.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, err
			})

			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			assert.Error(t, waitForInstrumentationCRD(ctx, client))
			assert.NoError(t, ctx.Err(), "permanent errors must not be retried until the deadline")
		})
	}
}

func TestWaitForInstrumentationCRDStopsOnCancel(t *testing.T) {
	client := dynamicfake.NewSimpleDynamicClient(fakeScheme())
	client.PrependReactor("list", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(instrumentation.DatadogInstrumentationGVR.GroupResource(), "")
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.Error(t, waitForInstrumentationCRD(ctx, client))
}
