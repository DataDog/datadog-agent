// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/servicefilter"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"
)

type fakePodWmeta struct {
	ch chan workloadmeta.EventBundle
}

func newFakePodWmeta() *fakePodWmeta {
	return &fakePodWmeta{ch: make(chan workloadmeta.EventBundle, 16)}
}

func (f *fakePodWmeta) Subscribe(_ string, _ workloadmeta.SubscriberPriority, _ *workloadmeta.Filter) chan workloadmeta.EventBundle {
	return f.ch
}

func (f *fakePodWmeta) Unsubscribe(_ chan workloadmeta.EventBundle) {}

func (f *fakePodWmeta) sendSet(pods ...*workloadmeta.KubernetesPod) {
	events := make([]workloadmeta.Event, 0, len(pods))
	for _, pod := range pods {
		events = append(events, workloadmeta.Event{
			Type:   workloadmeta.EventTypeSet,
			Entity: pod,
		})
	}
	done := make(chan struct{})
	f.ch <- workloadmeta.EventBundle{
		Events: events,
		Ch:     done,
	}
	<-done
}

func (f *fakePodWmeta) sendUnset(podUIDs ...string) {
	events := make([]workloadmeta.Event, 0, len(podUIDs))
	for _, uid := range podUIDs {
		events = append(events, workloadmeta.Event{
			Type: workloadmeta.EventTypeUnset,
			Entity: &workloadmeta.KubernetesPod{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubernetesPod,
					ID:   uid,
				},
			},
		})
	}
	done := make(chan struct{})
	f.ch <- workloadmeta.EventBundle{
		Events: events,
		Ch:     done,
	}
	<-done
}

type fakeTaggerSubscription struct {
	id string
	ch chan []taggertypes.EntityEvent
}

func (s *fakeTaggerSubscription) EventsChan() chan []taggertypes.EntityEvent { return s.ch }
func (s *fakeTaggerSubscription) ID() string                                 { return s.id }
func (s *fakeTaggerSubscription) Unsubscribe()                               {}

type fakePodTagger struct {
	mu     sync.RWMutex
	tags   map[taggertypes.EntityID][]string
	sub    *fakeTaggerSubscription
	subErr error
}

func newFakePodTagger() *fakePodTagger {
	return &fakePodTagger{
		tags: make(map[taggertypes.EntityID][]string),
		sub: &fakeTaggerSubscription{
			id: podWatcherSubscriberName,
			ch: make(chan []taggertypes.EntityEvent, 16),
		},
	}
}

func (t *fakePodTagger) Tag(entityID taggertypes.EntityID, _ taggertypes.TagCardinality) ([]string, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.tags[entityID], nil
}

func (t *fakePodTagger) Subscribe(_ string, _ *taggertypes.Filter) (taggertypes.Subscription, error) {
	if t.subErr != nil {
		return nil, t.subErr
	}
	return t.sub, nil
}

func (t *fakePodTagger) setTags(entityID taggertypes.EntityID, entityTags []string, notify bool) {
	t.mu.Lock()
	t.tags[entityID] = entityTags
	t.mu.Unlock()
	if notify && t.sub != nil {
		t.sub.ch <- []taggertypes.EntityEvent{
			{
				EventType: taggertypes.EventTypeModified,
				Entity: taggertypes.Entity{
					ID:                 entityID,
					LowCardinalityTags: entityTags,
				},
			},
		}
	}
}

func makeTestPod(uid, name string, annotations, labels map[string]string, containerIDs ...string) *workloadmeta.KubernetesPod {
	containers := make([]workloadmeta.OrchestratorContainer, 0, len(containerIDs))
	for idx, cid := range containerIDs {
		containers = append(containers, workloadmeta.OrchestratorContainer{
			ID:   cid,
			Name: "ctr-" + string(rune('a'+idx)),
		})
	}
	return &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesPod,
			ID:   uid,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:        name,
			Namespace:   "default",
			Annotations: annotations,
			Labels:      labels,
		},
		Containers: containers,
	}
}

type filterUpdateRecorder struct {
	mu      sync.Mutex
	updates []*servicefilter.Filter
	ch      chan *servicefilter.Filter
}

func newFilterUpdateRecorder() *filterUpdateRecorder {
	return &filterUpdateRecorder{ch: make(chan *servicefilter.Filter, 16)}
}

func (r *filterUpdateRecorder) record(f *servicefilter.Filter) {
	r.mu.Lock()
	r.updates = append(r.updates, f)
	r.mu.Unlock()
	r.ch <- f
}

func (r *filterUpdateRecorder) waitNext(t *testing.T) *servicefilter.Filter {
	t.Helper()
	select {
	case f := <-r.ch:
		return f
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for filter update")
		return nil
	}
}

func (r *filterUpdateRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.updates)
}

func TestPodServiceWatcherBlockModeLifecycleAndRefCounting(t *testing.T) {
	wmeta := newFakePodWmeta()
	tagger := newFakePodTagger()
	rec := newFilterUpdateRecorder()
	base := servicefilter.Config{DefaultPolicy: servicefilter.PolicyBlock}

	w := newPodServiceWatcher(base, wmeta, tagger, rec.record)
	w.start(context.Background())
	defer w.stop()

	pod1ID := taggertypes.NewEntityID(taggertypes.KubernetesPodUID, "pod-1")
	pod2ID := taggertypes.NewEntityID(taggertypes.KubernetesPodUID, "pod-2")
	tagger.setTags(pod1ID, []string{"service:payments"}, false)
	tagger.setTags(pod2ID, []string{"service:payments"}, false)

	// First pod enables payments.
	wmeta.sendSet(makeTestPod("pod-1", "pay-1", map[string]string{
		servicefilter.PodAnnotationKey: `{"ingest": {"policy": "allow"}}`,
	}, nil, "ctr-1"))
	f := rec.waitNext(t)
	assert.True(t, f.AllowsService("payments"))
	assert.False(t, f.AllowsService("orders"))

	// Second pod for same service and status-only updates must not trigger a filter swap.
	wmeta.sendSet(makeTestPod("pod-2", "pay-2", map[string]string{
		servicefilter.PodAnnotationKey: `{"ingest": {"policy": "allow"}}`,
	}, nil, "ctr-2"))
	wmeta.sendSet(makeTestPod("pod-1", "pay-1", map[string]string{
		servicefilter.PodAnnotationKey: `{"ingest": {"policy": "allow"}}`,
	}, nil, "ctr-1"))
	// Removing first pod keeps payments active because pod-2 still references it.
	wmeta.sendUnset("pod-1")
	assert.Equal(t, 1, rec.count())

	// Removing last pod restores BlocksAll.
	wmeta.sendUnset("pod-2")
	f = rec.waitNext(t)
	require.NotNil(t, f)
	assert.True(t, f.BlocksAll())
	assert.False(t, f.AllowsService("payments"))
}

func TestPodServiceWatcherAllowModeBlockAnnotation(t *testing.T) {
	wmeta := newFakePodWmeta()
	tagger := newFakePodTagger()
	rec := newFilterUpdateRecorder()
	base := servicefilter.Config{
		DefaultPolicy:  servicefilter.PolicyAllow,
		StaticServices: []string{"noisy-static"},
	}

	w := newPodServiceWatcher(base, wmeta, tagger, rec.record)
	w.start(context.Background())
	defer w.stop()

	podID := taggertypes.NewEntityID(taggertypes.KubernetesPodUID, "pod-1")
	tagger.setTags(podID, []string{"service:debug-proxy"}, false)

	// Allow annotation is ignored in allow-by-default mode.
	wmeta.sendSet(makeTestPod("pod-1", "proxy", map[string]string{
		servicefilter.PodAnnotationKey: `{"ingest": {"policy": "allow"}}`,
	}, nil, "ctr-1"))
	assert.Equal(t, 0, rec.count())

	// Block annotation adds debug-proxy to blocklist while keeping static blocked services.
	wmeta.sendSet(makeTestPod("pod-1", "proxy", map[string]string{
		servicefilter.PodAnnotationKey: `{"ingest": {"policy": "block"}}`,
	}, nil, "ctr-1"))
	f := rec.waitNext(t)
	assert.False(t, f.AllowsService("debug-proxy"))
	assert.False(t, f.AllowsService("noisy-static"))
	assert.True(t, f.AllowsService("payments"))

	// Removing annotation restores static-only blocklist.
	wmeta.sendSet(makeTestPod("pod-1", "proxy", nil, nil, "ctr-1"))
	f = rec.waitNext(t)
	assert.True(t, f.AllowsService("debug-proxy"))
	assert.False(t, f.AllowsService("noisy-static"))
}

func TestPodServiceWatcherTaggerRaceAndContainerRestart(t *testing.T) {
	wmeta := newFakePodWmeta()
	tagger := newFakePodTagger()
	rec := newFilterUpdateRecorder()
	base := servicefilter.Config{DefaultPolicy: servicefilter.PolicyBlock}

	w := newPodServiceWatcher(base, wmeta, tagger, rec.record)
	w.start(context.Background())
	defer w.stop()

	// Pod arrives before tagger indexes container DD_SERVICE.
	wmeta.sendSet(makeTestPod("pod-1", "checkout", map[string]string{
		servicefilter.PodAnnotationKey: `{"ingest": {"policy": "allow"}}`,
	}, nil, "ctr-old"))
	assert.Equal(t, 0, rec.count())

	// Tagger emits container tag event.
	tagger.setTags(taggertypes.NewEntityID(taggertypes.ContainerID, "ctr-old"), []string{"service:checkout"}, true)
	f := rec.waitNext(t)
	assert.True(t, f.AllowsService("checkout"))

	// Container restarts with new container ID; tagger updates new container.
	wmeta.sendSet(makeTestPod("pod-1", "checkout", map[string]string{
		servicefilter.PodAnnotationKey: `{"ingest": {"policy": "allow"}}`,
	}, nil, "ctr-new"))
	f = rec.waitNext(t)
	assert.True(t, f.BlocksAll())

	tagger.setTags(taggertypes.NewEntityID(taggertypes.ContainerID, "ctr-new"), []string{"service:checkout-v2"}, true)
	f = rec.waitNext(t)
	assert.True(t, f.AllowsService("checkout-v2"))
	assert.False(t, f.AllowsService("checkout"))
}

func TestPodServiceWatcherExplicitServicesAndStaticOverlap(t *testing.T) {
	wmeta := newFakePodWmeta()
	tagger := newFakePodTagger()
	rec := newFilterUpdateRecorder()
	base := servicefilter.Config{
		DefaultPolicy:  servicefilter.PolicyBlock,
		StaticServices: []string{"auth"},
	}

	w := newPodServiceWatcher(base, wmeta, tagger, rec.record)
	w.start(context.Background())
	defer w.stop()

	// Pod matching only a static service must not trigger a cache-resetting filter swap.
	tagger.setTags(taggertypes.NewEntityID(taggertypes.KubernetesPodUID, "pod-static"), []string{"service:auth"}, false)
	wmeta.sendSet(makeTestPod("pod-static", "auth-pod", map[string]string{
		servicefilter.PodAnnotationKey: `{"ingest": {"policy": "allow"}}`,
	}, nil))
	assert.Equal(t, 0, rec.count())

	// Non-UST pod with explicit services overrides tagger and ignores later tagger updates.
	tagger.setTags(taggertypes.NewEntityID(taggertypes.KubernetesPodUID, "pod-explicit"), []string{"service:wrong"}, false)
	wmeta.sendSet(makeTestPod("pod-explicit", "worker", map[string]string{
		servicefilter.PodAnnotationKey: `{"ingest": {"policy": "allow", "services": ["worker-a", "worker-b"]}}`,
	}, nil, "ctr-exp"))
	f := rec.waitNext(t)
	assert.True(t, f.AllowsService("auth"))
	assert.True(t, f.AllowsService("worker-a"))
	assert.True(t, f.AllowsService("worker-b"))
	assert.False(t, f.AllowsService("wrong"))

	tagger.setTags(taggertypes.NewEntityID(taggertypes.ContainerID, "ctr-exp"), []string{"service:ignored"}, true)
	wmeta.sendUnset("pod-static")
	assert.Equal(t, 1, rec.count())
}

func TestPodServiceWatcherInvalidAnnotationWarningDeduplication(t *testing.T) {
	var logBuf bytes.Buffer
	logger, err := pkglog.LoggerFromWriterWithMinLevelAndMsgFormat(&logBuf, pkglog.WarnLvl)
	require.NoError(t, err)
	pkglog.SetupLogger(logger, "warn")
	t.Cleanup(func() {
		pkglog.SetupLogger(pkglog.Default(), "off")
	})

	wmeta := newFakePodWmeta()
	rec := newFilterUpdateRecorder()
	base := servicefilter.Config{DefaultPolicy: servicefilter.PolicyBlock}

	w := newPodServiceWatcher(base, wmeta, nil, rec.record)
	w.start(context.Background())
	defer w.stop()

	// Valid pod with nil tagger falls back to pod UST label.
	wmeta.sendSet(makeTestPod("pod-valid", "valid", map[string]string{
		servicefilter.PodAnnotationKey: `{"ingest": {"policy": "allow"}}`,
	}, map[string]string{
		podServiceLabelKey: "billing",
	}))
	f := rec.waitNext(t)
	assert.True(t, f.AllowsService("billing"))

	// Repeated invalid annotation on another pod logs once and does not drop billing.
	badPod := makeTestPod("pod-bad", "bad", map[string]string{
		servicefilter.PodAnnotationKey: `{bad-json`,
	}, nil)
	wmeta.sendSet(badPod)
	wmeta.sendSet(badPod)

	// Synchronize with watcher loop via a harmless pod event.
	wmeta.sendSet(makeTestPod("pod-other", "other", nil, nil))
	assert.Equal(t, 1, rec.count())
	assert.Equal(t, 1, bytes.Count(logBuf.Bytes(), []byte("has invalid")))
}
