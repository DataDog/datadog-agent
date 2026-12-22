// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package schedulergoodput

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
)

func newFakeInformerPods(pods ...corev1.Pod) *informerPods {
	p, _ := newFakeInformerPodsWithClient(pods...)
	return p
}

func newFakeInformerPodsWithClient(pods ...corev1.Pod) (*informerPods, *fake.Clientset) {
	objects := make([]runtime.Object, 0, len(pods))
	for i := range pods {
		objects = append(objects, &pods[i])
	}
	client := fake.NewSimpleClientset(objects...)
	p := newInformerPods("kai-scheduler")
	p.newClient = func() (kubernetes.Interface, error) { return client, nil }
	return p, client
}

// listWhenSynced lists the pods: the list that starts the informer waits for
// its first sync.
func listWhenSynced(t *testing.T, p *informerPods) []*corev1.Pod {
	t.Helper()
	pods, err := p.list(t.Context())
	require.NoError(t, err)
	return pods
}

func TestInformerPodsStartStopAndRestart(t *testing.T) {
	p := newFakeInformerPods(kaiPod("pg", 0, "1"))

	pods := listWhenSynced(t, p)
	require.Len(t, pods, 1)
	assert.Equal(t, "pg", pods[0].Annotations[kaiPodGroupAnnotation])

	p.stop()
	assert.Nil(t, p.stopCh, "the informer is stopped")
	assert.Len(t, listWhenSynced(t, p), 1, "the next list starts it again")

	p.close()
	_, err := p.list(t.Context())
	assert.ErrorIs(t, err, errPodSourceClosed, "a closed source does not start again")
	assert.Nil(t, p.stopCh)
}

func TestANewLeaderLosesOneIntervalOfKAI(t *testing.T) {
	c, sender, now := newTestCheck(t, func() (bool, error) { return true, nil })
	source := newFakeInformerPods(kaiPod("pg", 0, "1"))
	c.kai = newKAIGoodput(source, &fakeKAI{})
	c.apply(workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: newKAIPodGroup("pg")})
	t.Cleanup(source.close)

	// The run that starts the informer waits for its first list, so it sets
	// the baseline, and the next run counts.
	require.NoError(t, c.Run())
	*now = at(10)
	require.NoError(t, c.Run())
	sender.AssertMetric(t, "Count", fullyAdmittedMetric, 10/secondsPerHour, "", []string{"kai_pod_group:pg"})
}

func TestRunDoesNotCountUntilThePodsAreListed(t *testing.T) {
	c, sender, now := newTestCheck(t, func() (bool, error) { return true, nil })
	pods := &fakeKAI{podsErr: errPodsNotSynced}
	c.kai = newKAIGoodput(pods, pods)
	c.apply(workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: newKAIPodGroup("pg")})

	for _, seconds := range []float64{0, 10, 20} {
		*now = at(seconds)
		require.NoError(t, c.Run())
	}
	sender.AssertNumberOfCalls(t, "Count", 0)
	assert.False(t, c.kai.apiFailing, "waiting for the first list is not an API failure")
}

// blockingPods is a pod source whose list waits until the test releases it,
// so that Cancel lands while a run is listing.
type blockingPods struct {
	listing chan struct{}
	release chan struct{}

	mu      sync.Mutex
	closed  bool
	stopped bool
}

func (b *blockingPods) list(context.Context) ([]*corev1.Pod, error) {
	b.listing <- struct{}{}
	<-b.release
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, errPodSourceClosed
	}
	pod := kaiPod("pg", 0, "1")
	return []*corev1.Pod{&pod}, nil
}

func (b *blockingPods) stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopped = true
}

func (b *blockingPods) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
}

// TestCancelDuringARun cancels the check while a run lists the pods, as the
// collector may. Run it with -race.
func TestCancelDuringARun(t *testing.T) {
	c, sender, _ := newTestCheck(t, func() (bool, error) { return true, nil })
	c.ctx, c.cancel = context.WithCancel(t.Context())
	source := &blockingPods{listing: make(chan struct{}), release: make(chan struct{})}
	c.kai = newKAIGoodput(source, &fakeKAI{})
	c.apply(workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: newKAIPodGroup("pg")})

	done := make(chan error)
	go func() { done <- c.Run() }()
	<-source.listing
	c.Cancel()
	close(source.release)
	require.NoError(t, <-done)

	require.NoError(t, c.Run(), "the run after Cancel only cleans up")
	sender.AssertNumberOfCalls(t, "Count", 0)
	source.mu.Lock()
	defer source.mu.Unlock()
	assert.True(t, source.closed)
	assert.True(t, source.stopped, "the run after Cancel stops the pod source")
	assert.Nil(t, c.kai.tracker.previous)
}

func TestInformerPodsListAgainAfterLosingAccess(t *testing.T) {
	p := newFakeInformerPods(kaiPod("pg", 0, "1"))
	t.Cleanup(p.close)
	require.Len(t, listWhenSynced(t, p), 1)
	stopCh, synced := p.stopCh, p.synced
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("RBAC removed"))

	p.onWatchError(stopCh, synced, errors.New("connection reset"))
	assert.Len(t, listWhenSynced(t, p), 1, "the informer retries a disconnection with its cache")

	p.onWatchError(stopCh, synced, forbidden)
	_, err := p.list(t.Context())
	assert.ErrorIs(t, err, errPodsNotSynced, "the cache from before the access was lost is not counted")
	assert.Nil(t, p.stopCh, "the informer is stopped")
	assert.Len(t, listWhenSynced(t, p), 1, "the next list starts it again")

	p.onWatchError(stopCh, synced, forbidden)
	assert.Len(t, listWhenSynced(t, p), 1, "an error of the stopped informer is ignored")
}

// newStalledInformerPods returns a source whose watch never delivers anything,
// as when the API server answers lists but the watch cannot be re-established,
// and whose list fails while unreachable is set. The returned version is the
// progress of the watch the source reports.
func newStalledInformerPods(t *testing.T) (*informerPods, *fake.Clientset, *time.Time, *string, *atomic.Bool) {
	t.Helper()
	p, client := newFakeInformerPodsWithClient(kaiPod("pg", 0, "1"))
	t.Cleanup(p.close)
	now := start
	p.now = func() time.Time { return now }
	client.PrependWatchReactor("pods", func(k8stesting.Action) (bool, watch.Interface, error) {
		return true, watch.NewFake(), nil
	})
	unreachable := &atomic.Bool{}
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if unreachable.Load() {
			return true, nil, errors.New("the API server is unreachable")
		}
		return false, nil, nil
	})
	require.Len(t, listWhenSynced(t, p), 1)
	version := "1"
	p.progress = func() string { return version }
	require.Len(t, listWhenSynced(t, p), 1, "the list at start records the progress of the watch")
	return p, client, &now, &version, unreachable
}

func TestInformerPodsKeepTheCacheWhileTheWatchReceives(t *testing.T) {
	p, _, now, version, _ := newStalledInformerPods(t)
	stopCh := p.stopCh
	for i, seconds := range []float64{60, 120, 180, 240, 300} {
		*now = at(seconds)
		*version = strconv.Itoa(i + 2)
		assert.Len(t, listWhenSynced(t, p), 1)
	}
	assert.Equal(t, stopCh, p.stopCh, "a watch that receives bookmarks keeps its informer")
}

func TestInformerPodsListAgainWhenTheWatchStalls(t *testing.T) {
	p, client, now, _, _ := newStalledInformerPods(t)
	stopCh := p.stopCh
	second := kaiPod("pg", 1, "1")
	_, err := client.CoreV1().Pods(second.Namespace).Create(t.Context(), &second, metav1.CreateOptions{})
	require.NoError(t, err)

	*now = at(60)
	assert.Len(t, listWhenSynced(t, p), 1, "the watch does not deliver the new pod")
	*now = at(180)
	assert.Len(t, listWhenSynced(t, p), 1, "within watchStaleAfter of the last progress, the cache is kept")

	*now = at(181)
	assert.Len(t, listWhenSynced(t, p), 2, "a stalled watch lists the pods again, and counting goes on from that list")
	assert.NotEqual(t, stopCh, p.stopCh, "the informer was started again")
}

func TestInformerPodsStopCountingWhenTheWatchStallsAndTheListFails(t *testing.T) {
	p, _, now, _, unreachable := newStalledInformerPods(t)

	unreachable.Store(true)
	*now = at(181)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := p.list(ctx)
	assert.ErrorIs(t, err, errPodsNotSynced, "without a fresh list, the run starts a new baseline")

	unreachable.Store(false)
	assert.Eventually(t, func() bool {
		pods, err := p.list(t.Context())
		return err == nil && len(pods) == 1
	}, 10*time.Second, 50*time.Millisecond, "counting resumes once the pods are listed again")
}
