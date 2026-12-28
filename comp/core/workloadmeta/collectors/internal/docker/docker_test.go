// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build docker

package docker

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/image"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/util/docker"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func Test_extractGPUDeviceIDs(t *testing.T) {
	tests := []struct {
		name     string
		envVars  []string
		expected []string
	}{
		{
			name:     "single GPU UUID",
			envVars:  []string{"PATH=/usr/bin", "NVIDIA_VISIBLE_DEVICES=GPU-aec058b1-c18e-236e-c14d-49d2990fda0f"},
			expected: []string{"GPU-aec058b1-c18e-236e-c14d-49d2990fda0f"},
		},
		{
			name:     "multiple GPU UUIDs",
			envVars:  []string{"NVIDIA_VISIBLE_DEVICES=GPU-aec058b1-c18e-236e-c14d-49d2990fda0f,GPU-bec058b1-d18e-336e-d14d-59d2990fda1f"},
			expected: []string{"GPU-aec058b1-c18e-236e-c14d-49d2990fda0f", "GPU-bec058b1-d18e-336e-d14d-59d2990fda1f"},
		},
		{
			name:     "all GPUs",
			envVars:  []string{"NVIDIA_VISIBLE_DEVICES=all"},
			expected: []string{"all"},
		},
		{
			name:     "none",
			envVars:  []string{"NVIDIA_VISIBLE_DEVICES=none"},
			expected: []string{"none"},
		},
		{
			name:     "void",
			envVars:  []string{"NVIDIA_VISIBLE_DEVICES=void"},
			expected: []string{"void"},
		},
		{
			name:     "empty value",
			envVars:  []string{"NVIDIA_VISIBLE_DEVICES="},
			expected: nil,
		},
		{
			name:     "no NVIDIA_VISIBLE_DEVICES",
			envVars:  []string{"PATH=/usr/bin", "HOME=/root"},
			expected: nil,
		},
		{
			name:     "empty env vars",
			envVars:  []string{},
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := extractGPUDeviceIDs(tt.envVars)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func Test_LayersFromDockerHistoryAndInspect(t *testing.T) {
	var emptySize int64
	var noDiffCmd = "ENV var=dummy"

	var nonEmptySize int64 = 1
	var cmd = "COPY dummy.sh ."

	var baseTimeUnix int64
	var baseTime = time.Unix(baseTimeUnix, 0)

	var layerID = "dummy id"

	tests := []struct {
		name     string
		history  []image.HistoryResponseItem
		inspect  image.InspectResponse
		expected []workloadmeta.ContainerImageLayer
	}{
		{
			name: "Layer with CreatedBy and positive Size is assigned a digest",
			history: []image.HistoryResponseItem{
				{
					Size:      nonEmptySize,
					CreatedBy: cmd,
					Created:   baseTimeUnix,
				},
			},
			inspect: image.InspectResponse{
				RootFS: image.RootFS{
					Layers: []string{layerID},
				},
			},
			expected: []workloadmeta.ContainerImageLayer{
				{
					DiffID:    layerID,
					SizeBytes: nonEmptySize,
					History: &v1.History{
						Created:    &baseTime,
						CreatedBy:  cmd,
						EmptyLayer: false,
					},
				},
			},
		},
		{
			name: "Inherited layer with no CreatedBy and no Size is detected and is assigned a digest",
			history: []image.HistoryResponseItem{
				{
					Size:    emptySize,
					Created: baseTimeUnix,
				},
			},
			inspect: image.InspectResponse{
				RootFS: image.RootFS{
					Layers: []string{layerID},
				},
			},
			expected: []workloadmeta.ContainerImageLayer{
				{
					DiffID:    layerID,
					SizeBytes: emptySize,
					History: &v1.History{
						Created:    &baseTime,
						EmptyLayer: true,
					},
				},
			},
		},
		{
			name: "Layer with CreatedBy and empty Size is NOT assigned a digest",
			history: []image.HistoryResponseItem{
				{
					Size:      emptySize,
					CreatedBy: noDiffCmd,
					Created:   baseTimeUnix,
				},
			},
			inspect: image.InspectResponse{
				RootFS: image.RootFS{
					Layers: []string{layerID},
				},
			},
			expected: []workloadmeta.ContainerImageLayer{
				{
					SizeBytes: emptySize,
					History: &v1.History{
						CreatedBy:  noDiffCmd,
						Created:    &baseTime,
						EmptyLayer: true,
					},
				},
			},
		},
		{
			name: "Mix of layers with and without digests are merged in the proper order",
			history: []image.HistoryResponseItem{
				{ // "2" in the expected field
					Size:      nonEmptySize,
					Created:   baseTimeUnix,
					CreatedBy: cmd,
				},
				{
					Size:      emptySize,
					Created:   baseTimeUnix,
					CreatedBy: noDiffCmd,
				},
				{ // "1" in the expected field
					Size:    emptySize,
					Created: baseTimeUnix,
				},
			},
			inspect: image.InspectResponse{
				RootFS: image.RootFS{
					Layers: []string{"1", "2"},
				},
			},
			expected: []workloadmeta.ContainerImageLayer{
				{
					DiffID:    "1",
					SizeBytes: emptySize,
					History: &v1.History{
						Created:    &baseTime,
						EmptyLayer: true,
					},
				},
				{
					SizeBytes: emptySize,
					History: &v1.History{
						Created:    &baseTime,
						CreatedBy:  noDiffCmd,
						EmptyLayer: true,
					},
				},
				{
					DiffID:    "2",
					SizeBytes: nonEmptySize,
					History: &v1.History{
						Created:    &baseTime,
						CreatedBy:  cmd,
						EmptyLayer: false,
					},
				},
			},
		},
		{
			name: "Number of assignable history layers exceeds inspect layers does not result in panic",
			history: []image.HistoryResponseItem{
				{
					Size:      nonEmptySize,
					CreatedBy: cmd,
					Created:   baseTimeUnix,
				},
				{
					Size:      nonEmptySize,
					CreatedBy: cmd,
					Created:   baseTimeUnix,
					ID:        "abc",
				},
			},
			inspect: image.InspectResponse{
				RootFS: image.RootFS{
					Layers: []string{"1"},
				},
			},
			expected: []workloadmeta.ContainerImageLayer{
				{
					DiffID:    "",
					SizeBytes: nonEmptySize,
					History: &v1.History{
						Created:    &baseTime,
						CreatedBy:  cmd,
						EmptyLayer: false,
					},
				},
				{
					DiffID:    "abc",
					SizeBytes: nonEmptySize,
					History: &v1.History{
						Created:    &baseTime,
						CreatedBy:  cmd,
						EmptyLayer: false,
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			layers := layersFromDockerHistoryAndInspect(tt.history, tt.inspect)
			assert.ElementsMatchf(t, tt.expected, layers, "Expected layers and actual layers returned do not match")
		})
	}
}

func TestTakeTags(t *testing.T) {
	c := &collector{}
	assert.Empty(t, c.takeTags("old", []string{"alpine:latest", "alpine:3"}))
	assert.Equal(t, []string{"old"}, c.takeTags("new", []string{"alpine:latest"}))
	assert.Empty(t, c.takeTags("new", []string{"alpine:latest"}))
	assert.Equal(t, []string{"old", "new"}, c.takeTags("newer", []string{"alpine:3", "alpine:latest"}))
	// An image that lost its tags, as on an untag or a delete, holds none of
	// them.
	assert.Empty(t, c.takeTags("newer", nil))
	assert.Empty(t, c.imagesByTag)
	// The images that held them, read again, hold none either.
	assert.Empty(t, c.takeTags("old", nil))
	assert.Empty(t, c.takeTags("new", nil))
	assert.Empty(t, c.tagsByImage)
}

const (
	oldImageID = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	newImageID = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// fakeImages answers for each image ID with the inspects queued for it. A
// read takes the next inspect, the last one stays, and nil is a missing
// image. A repo tag reads the image whose next inspect holds it. Like
// DockerUtil, it caches the name UpdateImageName gives each image until
// ForgetImageName drops it.
type fakeImages struct {
	mu        sync.Mutex
	summaries []image.Summary
	inspects  map[string][]*image.InspectResponse
	names     map[string]string
	// err is the error of a read of a missing image, NotFound when nil.
	err       error
	reads     int
	histories []string
	// onForget runs on each ForgetImageName.
	onForget func()
}

func (f *fakeImages) set(id string, inspects ...*image.InspectResponse) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inspects == nil {
		f.inspects = make(map[string][]*image.InspectResponse)
	}
	f.inspects[id] = inspects
}

func (f *fakeImages) Images(context.Context, bool) ([]image.Summary, error) {
	return f.summaries, nil
}

func (f *fakeImages) ImageInspect(_ context.Context, ref string) (image.InspectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	id := ref
	for imgID, queue := range f.inspects {
		if len(queue) > 0 && queue[0] != nil && slices.Contains(queue[0].RepoTags, ref) {
			id = imgID
		}
	}
	queue := f.inspects[id]
	if len(queue) == 0 {
		return image.InspectResponse{}, f.missing(ref)
	}
	if len(queue) > 1 {
		f.inspects[id] = queue[1:]
	}
	if queue[0] == nil {
		return image.InspectResponse{}, f.missing(ref)
	}
	return *queue[0], nil
}

// missing returns the error of a read of the missing image of ref.
func (f *fakeImages) missing(ref string) error {
	if f.err != nil {
		return f.err
	}
	return fmt.Errorf("no such image: %s: %w", ref, cerrdefs.ErrNotFound)
}

func (f *fakeImages) ImageHistory(_ context.Context, ref string) ([]image.HistoryResponseItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.histories = append(f.histories, ref)
	return nil, nil
}

func (f *fakeImages) UpdateImageName(imageID string, repoTags []string, repoDigests []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	name := docker.PreferredImageName(imageID, repoTags, repoDigests)
	if f.names == nil {
		f.names = make(map[string]string)
	}
	f.names[imageID] = name
	return name
}

// setErr sets the error of a read of a missing image.
func (f *fakeImages) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeImages) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func (f *fakeImages) name(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.names[id]
}

// setOnForget makes ForgetImageName run f.
func (f *fakeImages) setOnForget(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onForget = fn
}

func (f *fakeImages) readHistoryOf(ref string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.histories, ref)
}

func (f *fakeImages) ForgetImageName(imageID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.onForget != nil {
		f.onForget()
	}
	delete(f.names, imageID)
}

func (f *fakeImages) ForgetMissingImageNames() {
	f.mu.Lock()
	defer f.mu.Unlock()
	maps.DeleteFunc(f.names, func(ref, name string) bool { return ref == name })
}

// alpineImage returns the inspect of an alpine image with tags.
func alpineImage(id string, tags ...string) *image.InspectResponse {
	return &image.InspectResponse{ID: id, RepoTags: tags, RepoDigests: []string{"alpine@" + id}}
}

// inBubble runs f in a synctest bubble, with a function that moves the fake
// clock of the bubble on by d and waits for the reads due by then.
func inBubble(t *testing.T, f func(t *testing.T, advance func(time.Duration))) {
	synctest.Test(t, func(t *testing.T) {
		f(t, func(d time.Duration) {
			time.Sleep(d)
			synctest.Wait()
		})
	})
}

// afterRefreshes is past every read the collector schedules.
const afterRefreshes = 10 * time.Minute

// assertReadsAt checks that the collector reads an image again after each of
// the first n delays of imageRefreshDelays, and only then.
func assertReadsAt(t *testing.T, images *fakeImages, n int, advance func(time.Duration)) {
	t.Helper()
	for i, d := range imageRefreshDelays[:n] {
		reads := images.readCount()
		advance(d - time.Millisecond)
		assert.Equalf(t, reads, images.readCount(), "read %d came before its delay", i)
		advance(time.Millisecond)
		assert.Equalf(t, reads+1, images.readCount(), "read %d", i)
	}
	reads := images.readCount()
	advance(afterRefreshes)
	assert.Equal(t, reads, images.readCount(), "the collector keeps reading images again")
}

func newImageCollector(t *testing.T, images *fakeImages) *collector {
	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	return &collector{store: store, images: images}
}

// tagRecords returns copies of the tag records of c.
func tagRecords(c *collector) (map[string]string, map[string][]string) {
	c.handleImagesMut.Lock()
	defer c.handleImagesMut.Unlock()
	return maps.Clone(c.imagesByTag), maps.Clone(c.tagsByImage)
}

// assertImage checks the name and the repo tags of the image of id in the
// store.
func assertImage(t assert.TestingT, store workloadmeta.Component, id, name string, tags ...string) {
	if h, ok := t.(interface{ Helper() }); ok {
		h.Helper()
	}
	img, err := store.GetImage(id)
	if !assert.NoError(t, err) {
		return
	}
	assert.Equal(t, name, img.Name)
	assert.Equal(t, tags, img.RepoTags)
}

func TestHandleImageEventTagMove(t *testing.T) {
	for _, action := range []events.Action{events.ActionTag, events.ActionLoad} {
		t.Run(string(action), func(t *testing.T) {
			images := &fakeImages{}
			c := newImageCollector(t, images)
			inBubble(t, func(t *testing.T, advance func(time.Duration)) {
				images.set(oldImageID, alpineImage(oldImageID, "alpine:3"))
				images.set(newImageID, alpineImage(newImageID))
				require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: oldImageID, Action: events.ActionTag}, nil))
				assertImage(t, c.store, oldImageID, "alpine:3", "alpine:3")

				images.set(oldImageID, alpineImage(oldImageID))
				images.set(newImageID, alpineImage(newImageID, "alpine:3"))
				require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: newImageID, Action: action}, nil))
				assertImage(t, c.store, newImageID, "alpine:3", "alpine:3")
				assertImage(t, c.store, oldImageID, "alpine")
				assert.Equal(t, "alpine", images.name(oldImageID), "cached name of the image that lost the tag")
				byTag, _ := tagRecords(c)
				assert.Equal(t, map[string]string{"alpine:3": newImageID}, byTag)
				assertReadsAt(t, images, 0, advance)
			})
		})
	}
}

// TestHandleImageEventPullMissingHolder checks that an image that lost its tag
// to a pull is read again until Docker finds it. On the containerd image store,
// Docker finds it only after the event, as a dangling image, with no tags and
// no digests.
func TestHandleImageEventPullMissingHolder(t *testing.T) {
	images := &fakeImages{}
	c := newImageCollector(t, images)
	inBubble(t, func(t *testing.T, advance func(time.Duration)) {
		images.set(oldImageID, alpineImage(oldImageID, "alpine:3"))
		require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: "alpine:3", Action: events.ActionPull}, nil))
		assertImage(t, c.store, oldImageID, "alpine:3", "alpine:3")

		images.set(oldImageID, nil, nil, nil, &image.InspectResponse{ID: oldImageID})
		images.set(newImageID, alpineImage(newImageID, "alpine:3"))
		require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: "alpine:3", Action: events.ActionPull}, nil))
		assertImage(t, c.store, newImageID, "alpine:3", "alpine:3")
		assertReadsAt(t, images, len(imageRefreshDelays), advance)
		assertImage(t, c.store, oldImageID, oldImageID)
	})
}

// TestHandleImageEventDigestReference checks the name, tags and digest
// references the collector stores for an image with digests in RepoTags.
func TestHandleImageEventDigestReference(t *testing.T) {
	ref := "busybox@" + newImageID
	pinned := "busybox:1.36.1@" + newImageID
	for _, tc := range []struct {
		name        string
		repoTags    []string
		repoDigests []string
		wantName    string
		wantTags    []string
		wantDigests []string
	}{
		{name: "digest reference", repoTags: []string{ref}, repoDigests: []string{ref}, wantName: "busybox", wantDigests: []string{ref}},
		{name: "tag and digest in one reference", repoTags: []string{pinned}, repoDigests: []string{pinned}, wantName: "busybox", wantDigests: []string{ref}},
		{name: "tag and digest in RepoTags alone", repoTags: []string{pinned}, wantName: "busybox", wantDigests: []string{ref}},
		{name: "tag", repoTags: []string{ref, "busybox:1.36.1"}, repoDigests: []string{ref}, wantName: "busybox:1.36.1", wantTags: []string{"busybox:1.36.1"}, wantDigests: []string{ref}},
		{name: "tag beside a tag and digest", repoTags: []string{"busybox:1.36.1", pinned}, repoDigests: []string{ref}, wantName: "busybox:1.36.1", wantTags: []string{"busybox:1.36.1"}, wantDigests: []string{ref}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			images := &fakeImages{}
			c := newImageCollector(t, images)
			inBubble(t, func(t *testing.T, _ func(time.Duration)) {
				images.set(newImageID, &image.InspectResponse{ID: newImageID, RepoTags: tc.repoTags, RepoDigests: tc.repoDigests})
				require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: newImageID, Action: events.ActionPull}, nil))
				img, err := c.store.GetImage(newImageID)
				require.NoError(t, err)
				assert.Equal(t, tc.wantName, img.Name)
				assert.Equal(t, tc.wantDigests, img.RepoDigests)
				byTag, _ := tagRecords(c)
				if len(tc.wantTags) == 0 {
					assert.Empty(t, img.RepoTags)
					assert.Empty(t, byTag)
					return
				}
				assert.Equal(t, tc.wantTags, img.RepoTags)
				wantByTag := make(map[string]string)
				for _, tag := range tc.wantTags {
					wantByTag[tag] = newImageID
				}
				assert.Equal(t, wantByTag, byTag)
			})
		})
	}
}

// TestHandleImageEventHolderGone checks that an image that lost a tag and that
// Docker still reports missing after the last delay leaves the store.
func TestHandleImageEventHolderGone(t *testing.T) {
	images := &fakeImages{}
	c := newImageCollector(t, images)
	inBubble(t, func(t *testing.T, advance func(time.Duration)) {
		images.set(oldImageID, alpineImage(oldImageID, "alpine:3"))
		require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: oldImageID, Action: events.ActionTag}, nil))

		var free atomic.Bool
		probe := lockProbe{mu: &c.handleImagesMut, free: &free}
		images.setErr(probe)
		images.setOnForget(probe.check)
		images.set(oldImageID, nil)
		images.set(newImageID, alpineImage(newImageID, "alpine:3"))
		require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: newImageID, Action: events.ActionTag}, nil))
		assertImage(t, c.store, newImageID, "alpine:3", "alpine:3")
		assertImage(t, c.store, oldImageID, "alpine:3", "alpine:3")
		assertReadsAt(t, images, len(imageRefreshDelays), advance)
		_, err := c.store.GetImage(oldImageID)
		assert.Error(t, err, "the image Docker reports missing is still in the store")
		assert.False(t, free.Load(), "the collector dropped the image outside handleImagesMut")
		byTag, byImage := tagRecords(c)
		assert.Equal(t, map[string]string{"alpine:3": newImageID}, byTag)
		assert.NotContains(t, byImage, oldImageID)
		assert.Empty(t, images.name(oldImageID), "cached name of the dropped image")
	})
}

// lockProbe is a not-found error that records whether mu was free when the
// collector matched it, or when check ran.
type lockProbe struct {
	mu   *sync.Mutex
	free *atomic.Bool
}

func (p lockProbe) Error() string { return "no such image" }

func (p lockProbe) Is(target error) bool {
	p.check()
	return target == cerrdefs.ErrNotFound
}

// check records whether mu is free.
func (p lockProbe) check() {
	if p.mu.TryLock() {
		p.mu.Unlock()
		p.free.Store(true)
	}
}

// TestHandleImageEventHolderUnreadable checks that an image that lost a tag and
// that Docker fails to inspect for a reason other than its absence stays in the
// store.
func TestHandleImageEventHolderUnreadable(t *testing.T) {
	images := &fakeImages{}
	c := newImageCollector(t, images)
	inBubble(t, func(t *testing.T, advance func(time.Duration)) {
		images.set(oldImageID, alpineImage(oldImageID, "alpine:3"))
		require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: oldImageID, Action: events.ActionTag}, nil))

		images.setErr(context.DeadlineExceeded)
		images.set(oldImageID, nil)
		images.set(newImageID, alpineImage(newImageID, "alpine:3"))
		require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: newImageID, Action: events.ActionTag}, nil))
		assertReadsAt(t, images, len(imageRefreshDelays), advance)
		assertImage(t, c.store, oldImageID, "alpine:3", "alpine:3")
	})
}

// TestHandleImageEventRefreshAfterCancel checks that a read due after the
// context of the collector ends returns before it inspects the image.
func TestHandleImageEventRefreshAfterCancel(t *testing.T) {
	images := &fakeImages{}
	c := newImageCollector(t, images)
	inBubble(t, func(t *testing.T, advance func(time.Duration)) {
		ctx, cancel := context.WithCancel(t.Context())
		images.set(oldImageID, alpineImage(oldImageID, "alpine:3"))
		require.NoError(t, c.handleImageEvent(ctx, &docker.ImageEvent{ImageID: oldImageID, Action: events.ActionTag}, nil))

		images.set(oldImageID, nil)
		images.set(newImageID, alpineImage(newImageID, "alpine:3"))
		require.NoError(t, c.handleImageEvent(ctx, &docker.ImageEvent{ImageID: newImageID, Action: events.ActionTag}, nil))
		cancel()
		reads := images.readCount()
		advance(afterRefreshes)
		assert.Equal(t, reads, images.readCount(), "the collector read an image after its context ended")
		assertImage(t, c.store, oldImageID, "alpine:3", "alpine:3")
	})
}

// TestHandleImageEventPullKeepsSBOM checks that a pull, whose event names the
// pulled reference, keeps the SBOM of the image and reads its history by ID.
func TestHandleImageEventPullKeepsSBOM(t *testing.T) {
	images := &fakeImages{}
	c := newImageCollector(t, images)
	inBubble(t, func(t *testing.T, advance func(time.Duration)) {
		images.set(oldImageID, alpineImage(oldImageID, "alpine:3"))
		require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: oldImageID, Action: imageEventActionSbom}, &workloadmeta.SBOM{Status: workloadmeta.Failed, Error: "scan failed"}))
		require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: "alpine:3", Action: events.ActionPull}, nil))

		img, err := c.store.GetImage(oldImageID)
		require.NoError(t, err)
		assert.Equal(t, workloadmeta.Failed, img.SBOM.Status)
		assert.Equal(t, "scan failed", img.SBOM.Error)
		assert.False(t, images.readHistoryOf("alpine:3"), "the collector read the history of the pulled reference")
		assertReadsAt(t, images, 0, advance)
	})
}

// TestHandleImageEventPullRenames checks that a pull, whose event names the
// pulled reference, caches the new name of the image under its ID.
func TestHandleImageEventPullRenames(t *testing.T) {
	images := &fakeImages{}
	c := newImageCollector(t, images)
	images.set(oldImageID, alpineImage(oldImageID, "zzz:1"))
	require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: oldImageID, Action: events.ActionTag}, nil))
	images.set(oldImageID, alpineImage(oldImageID, "alpine:3", "zzz:1"))
	require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: "alpine:3", Action: events.ActionPull}, nil))
	assertImage(t, c.store, oldImageID, "alpine:3", "alpine:3", "zzz:1")
	assert.Equal(t, "alpine:3", images.name(oldImageID), "cached name of the pulled image")
}

// TestHandleImageEventForgetsMissingNames checks that a pull or a load drops
// the names cached for missing images, which a pull or a load can bring back.
func TestHandleImageEventForgetsMissingNames(t *testing.T) {
	const missingID = "sha256:9999999999999999999999999999999999999999999999999999999999999999"
	for _, action := range []events.Action{events.ActionPull, events.ActionLoad} {
		t.Run(string(action), func(t *testing.T) {
			images := &fakeImages{names: map[string]string{missingID: missingID}}
			c := newImageCollector(t, images)
			images.set(oldImageID, alpineImage(oldImageID, "alpine:3"))
			require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: oldImageID, Action: action}, nil))
			assert.Empty(t, images.name(missingID), "the name cached for the missing image")
		})
	}
}

// TestHandleImageEventDelete checks that a delete event drops the image from
// the store, with its tag records and its cached name.
func TestHandleImageEventDelete(t *testing.T) {
	images := &fakeImages{}
	c := newImageCollector(t, images)
	images.set(oldImageID, alpineImage(oldImageID, "alpine:3"))
	require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: oldImageID, Action: events.ActionTag}, nil))
	require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: oldImageID, Action: events.ActionDelete}, nil))
	_, err := c.store.GetImage(oldImageID)
	assert.Error(t, err, "the deleted image is still in the store")
	byTag, byImage := tagRecords(c)
	assert.Empty(t, byTag)
	assert.Empty(t, byImage)
	assert.Empty(t, images.name(oldImageID), "cached name of the deleted image")
}

// TestHandleImageEventTagMovesBetweenReads checks that the collector reads an
// image once more when a tag it saw on that image moves to an image it reads
// after.
func TestHandleImageEventTagMovesBetweenReads(t *testing.T) {
	const thirdImageID = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	images := &fakeImages{}
	c := newImageCollector(t, images)
	inBubble(t, func(t *testing.T, advance func(time.Duration)) {
		images.set(oldImageID, alpineImage(oldImageID, "alpine:3"))
		images.set(thirdImageID, alpineImage(thirdImageID, "alpine:edge"))
		require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: oldImageID, Action: events.ActionTag}, nil))
		require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: thirdImageID, Action: events.ActionTag}, nil))

		// alpine:3 moves to new, and alpine:edge moves to old and back while the
		// collector reads old, then third.
		images.set(newImageID, alpineImage(newImageID, "alpine:3"))
		images.set(oldImageID, alpineImage(oldImageID, "alpine:edge"), alpineImage(oldImageID))
		require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: newImageID, Action: events.ActionTag}, nil))
		assertImage(t, c.store, newImageID, "alpine:3", "alpine:3")
		assertImage(t, c.store, thirdImageID, "alpine:edge", "alpine:edge")
		assertReadsAt(t, images, 1, advance)
		assertImage(t, c.store, oldImageID, "alpine")
	})
}

// TestHandleImageEventSameTagTwice checks that the collector stops reading
// images again when Docker reports one tag on two images.
func TestHandleImageEventSameTagTwice(t *testing.T) {
	images := &fakeImages{}
	c := newImageCollector(t, images)
	inBubble(t, func(t *testing.T, advance func(time.Duration)) {
		images.set(oldImageID, alpineImage(oldImageID, "alpine:3"))
		images.set(newImageID, alpineImage(newImageID, "alpine:3"))
		require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: oldImageID, Action: events.ActionTag}, nil))
		require.NoError(t, c.handleImageEvent(t.Context(), &docker.ImageEvent{ImageID: newImageID, Action: events.ActionTag}, nil))
		advance(afterRefreshes)
		reads := images.readCount()
		advance(afterRefreshes)
		assert.Equal(t, reads, images.readCount(), "the collector keeps reading images again")
		assertImage(t, c.store, oldImageID, "alpine:3", "alpine:3")
		assertImage(t, c.store, newImageID, "alpine:3", "alpine:3")
	})
}

// TestGenerateEventsFromImageListTagMove checks the initial listing of an
// image read before its tag moved to an image read after.
func TestGenerateEventsFromImageListTagMove(t *testing.T) {
	images := &fakeImages{summaries: []image.Summary{{ID: newImageID}, {ID: oldImageID}}}
	c := newImageCollector(t, images)
	inBubble(t, func(t *testing.T, advance func(time.Duration)) {
		images.set(oldImageID, alpineImage(oldImageID, "alpine:3"), alpineImage(oldImageID))
		images.set(newImageID, alpineImage(newImageID, "alpine:3"))
		require.NoError(t, c.generateEventsFromImageList(t.Context()))
		assertImage(t, c.store, newImageID, "alpine:3", "alpine:3")
		assertImage(t, c.store, oldImageID, "alpine")
		byTag, _ := tagRecords(c)
		assert.Equal(t, map[string]string{"alpine:3": newImageID}, byTag)
		assertReadsAt(t, images, 0, advance)
	})
}

// TestGenerateEventsFromImageListLateMove checks that the initial listing reads
// an image once more when a tag it saw on that image moves to an image it
// reads after.
func TestGenerateEventsFromImageListLateMove(t *testing.T) {
	const thirdImageID = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	images := &fakeImages{summaries: []image.Summary{{ID: oldImageID}, {ID: thirdImageID}, {ID: newImageID}}}
	c := newImageCollector(t, images)
	inBubble(t, func(t *testing.T, advance func(time.Duration)) {
		images.set(oldImageID, alpineImage(oldImageID, "alpine:3"), alpineImage(oldImageID, "alpine:edge"), alpineImage(oldImageID))
		images.set(thirdImageID, alpineImage(thirdImageID, "alpine:edge"))
		images.set(newImageID, alpineImage(newImageID, "alpine:3"))
		require.NoError(t, c.generateEventsFromImageList(t.Context()))
		assertReadsAt(t, images, 1, advance)
		assertImage(t, c.store, oldImageID, "alpine")
		assertImage(t, c.store, thirdImageID, "alpine:edge", "alpine:edge")
	})
}
