// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubelet

package cni

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	mocksender "github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	corechecks "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	"github.com/DataDog/datadog-agent/pkg/util/cni/provider"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func newWorkloadMetaMock(t *testing.T) workloadmetamock.Mock {
	return fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
}

// newTestCheck builds a check reporting drops for pods a-1 and c-1, on host
// node-1. Pod c-1 has low-cardinality tags, some of which, like
// kube_deployment and kube_qos, are not reported with its drops.
func newTestCheck(t *testing.T) *Check {
	store := newWorkloadMetaMock(t)
	store.Set(&workloadmeta.KubernetesPod{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "uid-c"},
		EntityMeta: workloadmeta.EntityMeta{Name: "c-1", Namespace: "demo"},
	})
	store.Set(&workloadmeta.KubernetesPod{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "uid-a"},
		EntityMeta: workloadmeta.EntityMeta{Name: "a-1", Namespace: "demo"},
	})

	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.KubernetesPodUID, "uid-c"), "foo",
		[]string{"kube_namespace:demo", "kube_deployment:c", "kube_service:c-svc", "env:prod", "kube_qos:Burstable"},
		[]string{"pod_name:c-1", "cilium_identity:35303"}, nil, nil)
	fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.KubernetesPodUID, "uid-a"), "foo",
		[]string{"kube_namespace:demo", "service:a"}, []string{"pod_name:a-1"}, nil, nil)

	return &Check{
		CheckBase:         corechecks.NewCheckBase(CheckName),
		workloadmetaStore: store,
		tagger:            fakeTagger,
		cfg:               &instanceConfig{},
		stopCh:            make(chan struct{}),
		config:            configmock.New(t),
		maxEventsPerFlush: 100,
		hostname:          "node-1",
		clock:             time.Now,
	}
}

// newTestCNIState returns the state of testCNI, read by the given provider.
func newTestCNIState(p provider.Provider) *cniState {
	s := newCNIState(testCNI, 0, time.Now)
	s.provider = p
	return s
}

// fakeProvider feeds the drops sent on its channel to its sink.
type fakeProvider struct {
	drops   chan provider.Drop
	healthy atomic.Bool
	stopped atomic.Bool
}

func newFakeProvider() *fakeProvider {
	return &fakeProvider{drops: make(chan provider.Drop, 8)}
}

func (p *fakeProvider) Run(ctx context.Context, sink provider.Sink) {
	defer p.stopped.Store(true)
	p.healthy.Store(true)
	defer p.healthy.Store(false)
	for {
		select {
		case d := <-p.drops:
			sink.Drop(d)
		case <-ctx.Done():
			return
		}
	}
}

func (p *fakeProvider) Healthy() bool {
	return p.healthy.Load()
}

// factoryOf returns a factory of testCNI whose constructor fails with each
// of errs in turn, then returns p.
func factoryOf(p provider.Provider, errs ...error) (provider.Factory, *atomic.Int32) {
	var calls atomic.Int32
	f := testCNI
	f.Constructor = func(model.Reader) (provider.Provider, error) {
		n := int(calls.Add(1)) - 1
		if n < len(errs) {
			return nil, errs[n]
		}
		return p, nil
	}
	return f, &calls
}

// runCheck runs the check until the test ends, flushing every 50ms, and
// returns the sender it reports through.
func runCheck(t *testing.T, c *Check) *mocksender.MockSender {
	senderManager := mocksender.CreateDefaultDemultiplexer(t)
	require.NoError(t, c.CommonConfigure(senderManager, nil, nil, "test", "test"))
	c.flushInterval = 50 * time.Millisecond
	s := mocksender.NewMockSenderWithSenderManager(c.ID(), senderManager)
	s.SetupAcceptAll()

	done := make(chan struct{})
	go func() {
		assert.NoError(t, c.Run())
		close(done)
	}()
	t.Cleanup(func() {
		c.Stop()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Run did not return after Stop")
		}
	})
	return s
}

func TestConfigure(t *testing.T) {
	configmock.New(t)

	t.Run("enabled", func(t *testing.T) {
		pkgconfigsetup.Datadog().SetInTest("cni.enabled", true)
		c := &Check{CheckBase: corechecks.NewCheckBase(CheckName), cfg: &instanceConfig{}, stopCh: make(chan struct{})}
		require.NoError(t, c.Configure(mocksender.CreateDefaultDemultiplexer(t), integration.FakeConfigHash, []byte{}, []byte{}, "test", "test"))
		assert.Equal(t, 15*time.Second, c.flushInterval, "the default flush interval, which events are bundled over")
		assert.Equal(t, 10000, c.maxKeys)
		assert.Equal(t, 100, c.maxEventsPerFlush)
	})

	t.Run("disabled", func(t *testing.T) {
		pkgconfigsetup.Datadog().SetInTest("cni.enabled", false)
		c := &Check{CheckBase: corechecks.NewCheckBase(CheckName), cfg: &instanceConfig{}, stopCh: make(chan struct{})}
		assert.Error(t, c.Configure(mocksender.CreateDefaultDemultiplexer(t), integration.FakeConfigHash, []byte{}, []byte{}, "test", "test"))
	})
}

// TestUp verifies that the service check reports each provider's health per
// node, tagged with its CNI.
func TestUp(t *testing.T) {
	c := newTestCheck(t)
	p := newFakeProvider()
	cnis := []*cniState{newTestCNIState(p)}

	// AssertServiceCheck also asserts no other status was sent: one sender
	// per status.
	down := mocksender.NewMockSender(t, "cni-down")
	down.SetupAcceptAll()
	c.report(down, cnis)
	down.AssertServiceCheck(t, "kubernetes.cni.up", servicecheck.ServiceCheckCritical, "node-1", []string{"cni:cilium"}, "cannot read the drops of Cilium")

	p.healthy.Store(true)
	up := mocksender.NewMockSender(t, "cni-up")
	up.SetupAcceptAll()
	c.report(up, cnis)
	up.AssertServiceCheck(t, "kubernetes.cni.up", servicecheck.ServiceCheckOK, "node-1", []string{"cni:cilium"}, "")
}

// TestRunReportsDetectedCNI drives the full check loop with a provider
// detected at once.
func TestRunReportsDetectedCNI(t *testing.T) {
	c := newTestCheck(t)
	p := newFakeProvider()
	f, _ := factoryOf(p)
	c.factories = []provider.Factory{f}
	s := runCheck(t, c)

	p.drops <- testDrop(provider.DirectionIngress)

	assert.Eventually(t, func() bool { return len(callsOf(s, "Event")) == 1 }, 10*time.Second, 20*time.Millisecond)
	assert.Eventually(t, func() bool {
		for _, args := range callsOf(s, "Count") {
			if args.String(0) == "kubernetes.cni.packet_drops" {
				return true
			}
		}
		return false
	}, 10*time.Second, 20*time.Millisecond)
	assert.Eventually(t, func() bool { return len(callsOf(s, "ServiceCheck")) > 0 }, 10*time.Second, 20*time.Millisecond)

	c.Stop()
	assert.Eventually(t, p.stopped.Load, 10*time.Second, 20*time.Millisecond, "the provider is stopped with the check")
}

// TestRunRetriesDetection verifies that a CNI not detected yet is looked for
// again at every flush, and reported nothing about until it is.
func TestRunRetriesDetection(t *testing.T) {
	c := newTestCheck(t)
	p := newFakeProvider()
	notYet := errors.New("no socket")
	f, calls := factoryOf(p, notYet, notYet)
	c.factories = []provider.Factory{f}
	s := runCheck(t, c)

	assert.Eventually(t, func() bool { return calls.Load() == 3 }, 10*time.Second, 20*time.Millisecond, "detected at the third try")
	assert.Eventually(t, p.healthy.Load, 10*time.Second, 20*time.Millisecond, "its provider runs once detected")
	assert.Eventually(t, func() bool { return len(callsOf(s, "ServiceCheck")) >= 3 }, 10*time.Second, 20*time.Millisecond, "flushes go on once it is detected")
	assert.Equal(t, int32(3), calls.Load(), "a detected CNI is not looked for again")
}

// TestRunForgetsPermanentlyAbsentCNI verifies that a CNI that will never run
// on the node is not looked for again, nor reported.
func TestRunForgetsPermanentlyAbsentCNI(t *testing.T) {
	c := newTestCheck(t)
	f, calls := factoryOf(newFakeProvider(), provider.ErrPermaFail)
	c.factories = []provider.Factory{f}
	s := runCheck(t, c)

	assert.Eventually(t, func() bool { return len(callsOf(s, "Commit")) >= 3 }, 10*time.Second, 20*time.Millisecond, "flushes go on")
	assert.Equal(t, int32(1), calls.Load())
	assert.Empty(t, callsOf(s, "ServiceCheck"), "nothing is reported about a CNI not on the node")
	assert.Empty(t, callsOf(s, "Count"))
}

// TestCancel verifies that the check can be stopped more than once, and that
// Cancel, the collector's unschedule path, stops a running check.
func TestCancel(t *testing.T) {
	c := newTestCheck(t)
	assert.NotPanics(t, func() {
		c.Stop()
		c.Stop()
		c.Cancel()
	})

	c = newTestCheck(t)
	c.flushInterval = time.Hour
	done := make(chan struct{})
	go func() {
		assert.NoError(t, c.Run())
		close(done)
	}()
	c.Cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after Cancel")
	}
}
