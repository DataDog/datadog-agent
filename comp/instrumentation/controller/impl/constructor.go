// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package controllerimpl implements the DatadogInstrumentation controller component.
package controllerimpl

import (
	"context"
	"fmt"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"

	"github.com/DataDog/datadog-agent/comp/core/config"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/comp/instrumentation/common"
	controllerdef "github.com/DataDog/datadog-agent/comp/instrumentation/controller/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/instrumentation"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Requires defines the controller's dependencies.
type Requires struct {
	Lifecycle compdef.Lifecycle
	Config    config.Component
	Telemetry telemetry.Component
	Leader    common.LeaderChecker
	Handlers  []instrumentation.Handler `group:"instrumentation_handlers"`
}

// Provides exposes the controller component.
type Provides struct {
	Comp controllerdef.Component
}

// kubeClients are the Kubernetes clients the controller needs once the API server is reachable.
type kubeClients struct {
	// listClient checks that the DatadogInstrumentation CRD is served.
	listClient dynamic.Interface
	// statusClient writes CR status conditions.
	statusClient dynamic.Interface
	// informerFactory provides the DatadogInstrumentation informer. It may be shared with
	// other Cluster Agent controllers; the component only starts its own informer in it.
	informerFactory dynamicinformer.DynamicSharedInformerFactory
}

type component struct {
	enabled   bool
	telemetry telemetry.Component
	leader    common.LeaderChecker
	handlers  []instrumentation.Handler

	// waitForClients blocks until the Kubernetes clients are available or ctx is done.
	waitForClients func(context.Context) (kubeClients, error)
	// waitForCRD blocks until the DatadogInstrumentation CRD is served or ctx is done.
	waitForCRD func(context.Context, dynamic.Interface) error

	cancel context.CancelFunc
	done   chan struct{}
}

// NewComponent constructs the controller and registers its lifecycle hooks.
// It does not contact Kubernetes; that happens in the background after Fx starts.
func NewComponent(reqs Requires) Provides {
	c := &component{
		enabled:        isEnabled(reqs.Config),
		telemetry:      reqs.Telemetry,
		leader:         reqs.Leader,
		handlers:       common.SortHandlers(reqs.Handlers),
		waitForClients: waitForAPIClients,
		waitForCRD:     waitForInstrumentationCRD,
	}
	reqs.Lifecycle.Append(compdef.Hook{OnStart: c.start, OnStop: c.stop})
	return Provides{Comp: c}
}

func isEnabled(cfg config.Component) bool {
	if !cfg.GetBool("instrumentation_crd_controller.enabled") {
		log.Debug("DatadogInstrumentation CRD controller is disabled")
		return false
	}
	if !cfg.GetBool("admission_controller.enabled") || !cfg.GetBool("admission_controller.validation.enabled") {
		log.Info("DatadogInstrumentation controller not starting, admission controller is needed to run.")
		return false
	}
	return true
}

// start launches the controller in the background. It must not block Fx startup:
// the API client and leader engine are initialized by the start command afterwards.
func (c *component) start(_ context.Context) error {
	if !c.enabled {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	c.done = make(chan struct{})
	go func() {
		defer close(c.done)
		c.run(ctx)
	}()
	return nil
}

// stop cancels the controller and waits for it to return, bounded by the Fx stop deadline.
func (c *component) stop(ctx context.Context) error {
	if c.cancel == nil {
		return nil
	}
	c.cancel()
	select {
	case <-c.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("DatadogInstrumentation controller did not stop: %w", ctx.Err())
	}
}

// run waits for the API server and the CRD, then reconciles until ctx is cancelled.
func (c *component) run(ctx context.Context) {
	clients, err := c.waitForClients(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Errorf("DatadogInstrumentation controller will not start: %v", err)
		}
		return
	}

	if err := c.waitForCRD(ctx, clients.listClient); err != nil {
		if ctx.Err() == nil {
			log.Infof("DatadogInstrumentation controller will not start: %v", err)
		}
		return
	}

	ctrl, err := newController(clients.statusClient, clients.informerFactory, c.handlers, c.leader.IsLeader, c.telemetry)
	if err != nil {
		log.Errorf("Failed to start DatadogInstrumentation controller: %v", err)
		return
	}

	// The informer is registered by newController, so starting the factory here starts it.
	// Informers already started by other controllers keep their own stop channels.
	clients.informerFactory.Start(ctx.Done())
	ctrl.Run(ctx)
}

func waitForAPIClients(ctx context.Context) (kubeClients, error) {
	apiCl, err := apiserver.WaitForAPIClient(ctx)
	if err != nil {
		return kubeClients{}, err
	}
	return kubeClients{
		listClient:      apiCl.DynamicInformerCl,
		statusClient:    apiCl.DynamicCl,
		informerFactory: apiCl.DynamicInformerFactory,
	}, nil
}
