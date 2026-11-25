// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy

package sbomcollector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-agent/comp/core/config"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/internal/remote"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/sbomutil"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	sbompb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/sbom"
	sbompkg "github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
)

// ---------------------------------------------------------------------------
// fakeStore is a minimal workloadmeta.Component used by the
// workloadmetaEventFromSBOMEventSet tests below. Only GetContainer, GetImage
// and ListImages are exercised by the code under test; the embedded interface
// keeps the type assignable to workloadmeta.Component without forcing us to
// stub the ~30 other methods on the interface.
// ---------------------------------------------------------------------------

type fakeStore struct {
	workloadmeta.Component

	containers map[string]*workloadmeta.Container
	images     map[string]*workloadmeta.ContainerImageMetadata
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		containers: make(map[string]*workloadmeta.Container),
		images:     make(map[string]*workloadmeta.ContainerImageMetadata),
	}
}

func (f *fakeStore) GetContainer(id string) (*workloadmeta.Container, error) {
	if c, ok := f.containers[id]; ok {
		return c, nil
	}
	return nil, errors.New("container not found")
}

func (f *fakeStore) GetImage(id string) (*workloadmeta.ContainerImageMetadata, error) {
	if i, ok := f.images[id]; ok {
		return i, nil
	}
	return nil, errors.New("image not found")
}

func (f *fakeStore) ListImages() []*workloadmeta.ContainerImageMetadata {
	out := make([]*workloadmeta.ContainerImageMetadata, 0, len(f.images))
	for _, i := range f.images {
		out = append(out, i)
	}
	return out
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

func component(name, version string, props ...*cyclonedx_v1_4.Property) *cyclonedx_v1_4.Component {
	return &cyclonedx_v1_4.Component{
		Name:       name,
		Version:    version,
		Properties: props,
	}
}

func prop(name, value string) *cyclonedx_v1_4.Property {
	return &cyclonedx_v1_4.Property{Name: name, Value: pointer.Ptr(value)}
}

// findProp returns the value of the first property matching name (or "" if absent).
func findProp(comp *cyclonedx_v1_4.Component, name string) (string, bool) {
	for _, p := range comp.Properties {
		if p != nil && p.Name == name {
			if p.Value == nil {
				return "", true
			}
			return *p.Value, true
		}
	}
	return "", false
}

func TestWorkloadmetaEventFromSBOMEventSet_DoesNotOverridePurl(t *testing.T) {
	// End-to-end check: a system-probe SBOMMessage carrying a different Purl
	// for an already-known component must not change the Purl stored on the
	// image SBOM.
	const containerID = "container-purl"
	const imageID = "image-purl"
	const trustedPurl = "pkg:deb/openssl@1.1.1k?arch=amd64"

	store := newFakeStore()
	store.containers[containerID] = &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
		Image:    workloadmeta.ContainerImage{ID: imageID},
	}
	store.images[imageID] = seedImageSBOM(t, imageID, workloadmeta.Success,
		&cyclonedx_v1_4.Component{
			Name:    "openssl",
			Version: "1.1.1k",
			Purl:    pointer.Ptr(trustedPurl),
		},
	)

	msg := systemProbeMessage(t, containerID,
		&cyclonedx_v1_4.Component{
			Name:    "openssl",
			Version: "1.1.1k",
			Purl:    pointer.Ptr("pkg:deb/openssl@1.1.1k?malicious=true"),
			Properties: []*cyclonedx_v1_4.Property{
				prop(sbomutil.LastAccessProperty, "1700000000"),
			},
		},
	)

	event, err := workloadmetaEventFromSBOMEventSet(store, msg)
	require.NoError(t, err)

	img, ok := event.Entity.(*workloadmeta.ContainerImageMetadata)
	require.True(t, ok)
	require.NotNil(t, img.SBOM)

	decompressed, err := sbomutil.UncompressSBOM(img.SBOM)
	require.NoError(t, err)
	require.NotNil(t, decompressed.CycloneDXBOM)
	require.Len(t, decompressed.CycloneDXBOM.Components, 1)

	merged := decompressed.CycloneDXBOM.Components[0]
	require.NotNil(t, merged.Purl)
	assert.Equal(t, trustedPurl, *merged.Purl, "system-probe must not be able to overwrite Purl on the image SBOM")

	// Runtime annotation still merged in.
	v, ok := findProp(merged, sbomutil.LastAccessProperty)
	assert.True(t, ok)
	assert.Equal(t, "1700000000", v)
}

func TestWorkloadmetaEventFromSBOMEventSet_DoesNotAddPurlWhenAbsent(t *testing.T) {
	// End-to-end check: if the image SBOM has no Purl on a component,
	// system-probe must not be able to inject one.
	const containerID = "container-no-purl"
	const imageID = "image-no-purl"

	store := newFakeStore()
	store.containers[containerID] = &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
		Image:    workloadmeta.ContainerImage{ID: imageID},
	}
	store.images[imageID] = seedImageSBOM(t, imageID, workloadmeta.Success,
		&cyclonedx_v1_4.Component{
			Name:    "openssl",
			Version: "1.1.1k",
			// Purl intentionally nil.
		},
	)

	msg := systemProbeMessage(t, containerID,
		&cyclonedx_v1_4.Component{
			Name:    "openssl",
			Version: "1.1.1k",
			Purl:    pointer.Ptr("pkg:deb/openssl@1.1.1k?injected=true"),
			Properties: []*cyclonedx_v1_4.Property{
				prop(sbomutil.LastAccessProperty, "1700000000"),
			},
		},
	)

	event, err := workloadmetaEventFromSBOMEventSet(store, msg)
	require.NoError(t, err)

	img, ok := event.Entity.(*workloadmeta.ContainerImageMetadata)
	require.True(t, ok)
	require.NotNil(t, img.SBOM)

	decompressed, err := sbomutil.UncompressSBOM(img.SBOM)
	require.NoError(t, err)
	require.Len(t, decompressed.CycloneDXBOM.Components, 1)

	merged := decompressed.CycloneDXBOM.Components[0]
	assert.Nil(t, merged.Purl, "system-probe must not be able to inject a Purl on a component that had none")
}

// ---------------------------------------------------------------------------
// workloadmetaEventFromSBOMEventSet
// ---------------------------------------------------------------------------

// seedImageSBOM constructs a ContainerImageMetadata with a compressed SBOM
// holding the given components and Success status.
func seedImageSBOM(t *testing.T, imageID string, status workloadmeta.SBOMStatus, components ...*cyclonedx_v1_4.Component) *workloadmeta.ContainerImageMetadata {
	t.Helper()

	sbom := &workloadmeta.SBOM{
		CycloneDXBOM: &cyclonedx_v1_4.Bom{
			Components: components,
		},
		Status:             status,
		GenerationTime:     time.Unix(1700000000, 0).UTC(),
		GenerationDuration: 250 * time.Millisecond,
		GenerationMethod:   "tarball",
	}
	compressed, err := sbomutil.CompressSBOM(sbom)
	require.NoError(t, err)

	return &workloadmeta.ContainerImageMetadata{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindContainerImageMetadata,
			ID:   imageID,
		},
		SBOM: compressed,
	}
}

// systemProbeMessage marshals a CycloneDX BOM into the SBOMMessage shape
// produced by system-probe.
func systemProbeMessage(t *testing.T, containerID string, components ...*cyclonedx_v1_4.Component) *sbompb.SBOMMessage {
	t.Helper()
	data, err := proto.Marshal(&cyclonedx_v1_4.Bom{Components: components})
	require.NoError(t, err)
	return &sbompb.SBOMMessage{
		Kind: string(workloadmeta.KindContainer),
		ID:   containerID,
		Data: data,
	}
}

func TestWorkloadmetaEventFromSBOMEventSet_HappyPath(t *testing.T) {
	const containerID = "container-1"
	const imageID = "image-1"

	store := newFakeStore()
	store.containers[containerID] = &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
		Image:    workloadmeta.ContainerImage{ID: imageID},
	}
	existingImage := seedImageSBOM(t, imageID, workloadmeta.Success,
		component("openssl", "1.1.1k", prop("trivy.layer", "sha256:abc")),
	)
	store.images[imageID] = existingImage

	msg := systemProbeMessage(t, containerID,
		component("openssl", "1.1.1k",
			prop(sbomutil.LastAccessProperty, "1700000000"),
			prop(sbomutil.HasSetSuidBitProperty, "true"),
			prop(sbomutil.RunningAsRootProperty, "false"),
		),
	)

	event, err := workloadmetaEventFromSBOMEventSet(store, msg)
	require.NoError(t, err)
	require.Equal(t, workloadmeta.EventTypeSet, event.Type)

	img, ok := event.Entity.(*workloadmeta.ContainerImageMetadata)
	require.True(t, ok, "entity should be ContainerImageMetadata, got %T", event.Entity)
	assert.Equal(t, imageID, img.ID)
	require.NotNil(t, img.SBOM)

	// Scan metadata is preserved from the existing image SBOM.
	assert.Equal(t, existingImage.SBOM.Status, img.SBOM.Status)
	assert.Equal(t, existingImage.SBOM.GenerationTime, img.SBOM.GenerationTime)
	assert.Equal(t, existingImage.SBOM.GenerationDuration, img.SBOM.GenerationDuration)
	assert.Equal(t, existingImage.SBOM.GenerationMethod, img.SBOM.GenerationMethod)

	// Decompress and verify runtime properties were merged in.
	decompressed, err := sbomutil.UncompressSBOM(img.SBOM)
	require.NoError(t, err)
	require.NotNil(t, decompressed.CycloneDXBOM)
	require.Len(t, decompressed.CycloneDXBOM.Components, 1)
	merged := decompressed.CycloneDXBOM.Components[0]

	v, ok := findProp(merged, sbomutil.LastAccessProperty)
	assert.True(t, ok)
	assert.Equal(t, "1700000000", v)
	v, ok = findProp(merged, sbomutil.HasSetSuidBitProperty)
	assert.True(t, ok)
	assert.Equal(t, "true", v)
	v, ok = findProp(merged, sbomutil.RunningAsRootProperty)
	assert.True(t, ok)
	assert.Equal(t, "false", v)

	// Original Trivy property is preserved.
	v, ok = findProp(merged, "trivy.layer")
	assert.True(t, ok)
	assert.Equal(t, "sha256:abc", v)
}

func TestWorkloadmetaEventFromSBOMEventSet_FallsBackToRepoDigest(t *testing.T) {
	const containerID = "container-2"
	const repoDigest = "docker.io/foo@sha256:9fb3"
	const configDigest = "sha256:configdigest"

	store := newFakeStore()
	store.containers[containerID] = &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
		// Kubelet-style ID that does not match the store key.
		Image: workloadmeta.ContainerImage{ID: repoDigest},
	}

	img := seedImageSBOM(t, configDigest, workloadmeta.Success, component("bash", "5.1"))
	img.RepoDigests = []string{repoDigest}
	store.images[configDigest] = img

	msg := systemProbeMessage(t, containerID,
		component("bash", "5.1", prop(sbomutil.LastAccessProperty, "1700000000")),
	)

	event, err := workloadmetaEventFromSBOMEventSet(store, msg)
	require.NoError(t, err)
	require.Equal(t, workloadmeta.EventTypeSet, event.Type)

	got, ok := event.Entity.(*workloadmeta.ContainerImageMetadata)
	require.True(t, ok)
	// The enriched SBOM must be keyed by the resolved image entity's own
	// (config-digest) ID, not the kubelet repo digest. Keying it by the repo
	// digest would create a separate, metadata-less image entity that the SBOM
	// check cannot ship; using the config digest lands it on the same entity the
	// runtime collector populates so the two sources merge and the enriched SBOM
	// is published.
	assert.Equal(t, configDigest, got.ID)
}

func TestWorkloadmetaEventFromSBOMEventSet_UnscannedSBOMSkipped(t *testing.T) {
	const containerID = "container-3"
	const imageID = "image-3"

	for name, status := range map[string]workloadmeta.SBOMStatus{
		"pending": workloadmeta.Pending,
		"failed":  workloadmeta.Failed,
		"unset":   "",
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeStore()
			store.containers[containerID] = &workloadmeta.Container{
				EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
				Image:    workloadmeta.ContainerImage{ID: imageID},
			}
			store.images[imageID] = seedImageSBOM(t, imageID, status, component("bash", "5.1"))

			msg := systemProbeMessage(t, containerID,
				component("bash", "5.1", prop(sbomutil.LastAccessProperty, "1700000000")),
			)
			event, err := workloadmetaEventFromSBOMEventSet(store, msg)
			assert.ErrorIs(t, err, errNotReady)
			assert.Nil(t, event.Entity)
		})
	}
}

func TestWorkloadmetaEventFromSBOMEventSet_MissingExistingSBOM(t *testing.T) {
	const containerID = "container-4"
	const imageID = "image-4"

	store := newFakeStore()
	store.containers[containerID] = &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
		Image:    workloadmeta.ContainerImage{ID: imageID},
	}
	store.images[imageID] = &workloadmeta.ContainerImageMetadata{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: imageID},
		// No SBOM.
	}

	event, err := workloadmetaEventFromSBOMEventSet(store, systemProbeMessage(t, containerID))
	assert.ErrorIs(t, err, errNotReady)
	assert.Nil(t, event.Entity)
}

func TestWorkloadmetaEventFromSBOMEventSet_UnknownImage(t *testing.T) {
	const containerID = "container-5"

	store := newFakeStore()
	store.containers[containerID] = &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
		Image:    workloadmeta.ContainerImage{ID: "unknown-image"},
	}

	event, err := workloadmetaEventFromSBOMEventSet(store, systemProbeMessage(t, containerID))
	assert.ErrorIs(t, err, errNotReady)
	assert.Nil(t, event.Entity)
}

func TestWorkloadmetaEventFromSBOMEventSet_MissingContainer(t *testing.T) {
	store := newFakeStore()

	event, err := workloadmetaEventFromSBOMEventSet(store, systemProbeMessage(t, "unknown-container"))
	assert.ErrorIs(t, err, errNotReady)
	assert.Nil(t, event.Entity)
}

func TestWorkloadmetaEventFromSBOMEventSet_ContainerWithoutImageID(t *testing.T) {
	const containerID = "container-no-image"

	store := newFakeStore()
	store.containers[containerID] = &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
		// Image.ID left empty.
	}

	event, err := workloadmetaEventFromSBOMEventSet(store, systemProbeMessage(t, containerID))
	assert.ErrorIs(t, err, errNotReady)
	assert.Nil(t, event.Entity)
}

func TestWorkloadmetaEventFromSBOMEventSet_BadInput(t *testing.T) {
	store := newFakeStore()

	t.Run("nil event", func(t *testing.T) {
		event, err := workloadmetaEventFromSBOMEventSet(store, nil)
		assert.NoError(t, err)
		assert.Nil(t, event.Entity)
	})

	t.Run("wrong kind", func(t *testing.T) {
		msg := &sbompb.SBOMMessage{Kind: "kubernetes_pod", ID: "x"}
		event, err := workloadmetaEventFromSBOMEventSet(store, msg)
		assert.Error(t, err)
		assert.Nil(t, event.Entity)
	})

	t.Run("empty ID", func(t *testing.T) {
		msg := &sbompb.SBOMMessage{Kind: string(workloadmeta.KindContainer)}
		event, err := workloadmetaEventFromSBOMEventSet(store, msg)
		assert.Error(t, err)
		assert.Nil(t, event.Entity)
	})

	t.Run("invalid protobuf data", func(t *testing.T) {
		msg := &sbompb.SBOMMessage{
			Kind: string(workloadmeta.KindContainer),
			ID:   "container-1",
			Data: []byte{0xff, 0xff, 0xff, 0xff},
		}
		event, err := workloadmetaEventFromSBOMEventSet(store, msg)
		assert.Error(t, err)
		assert.Nil(t, event.Entity)
	})

	t.Run("invalid protobuf data for the host", func(t *testing.T) {
		msg := &sbompb.SBOMMessage{
			Kind: sbompkg.HostKind,
			Data: []byte{0xff, 0xff, 0xff, 0xff},
		}
		event, err := workloadmetaEventFromSBOMEventSet(store, msg)
		assert.Error(t, err)
		assert.Nil(t, event.Entity)

		select {
		case usage := <-sbompkg.HostUsage():
			t.Errorf("host report %v handed to the sbom check", usage)
		default:
		}
	})
}

// TestWorkloadmetaEventFromSBOMEventSet_HostHandedOff checks that the report of
// the host goes to the sbom check, which merges it into the host SBOM, and
// yields an empty workloadmeta event, as the host SBOM stays out of
// workloadmeta.
func TestWorkloadmetaEventFromSBOMEventSet_HostHandedOff(t *testing.T) {
	data, err := proto.Marshal(&cyclonedx_v1_4.Bom{Components: []*cyclonedx_v1_4.Component{
		component("bash", "5.2.26-6.el10", prop(sbomutil.LastAccessProperty, "1700000000")),
	}})
	require.NoError(t, err)

	event, err := workloadmetaEventFromSBOMEventSet(newFakeStore(), &sbompb.SBOMMessage{Kind: sbompkg.HostKind, Data: data})
	require.NoError(t, err)
	assert.Nil(t, event.Entity)

	select {
	case usage := <-sbompkg.HostUsage():
		require.Len(t, usage.Components, 1)
		assert.Equal(t, "bash", usage.Components[0].Name)
		v, ok := findProp(usage.Components[0], sbomutil.LastAccessProperty)
		assert.True(t, ok)
		assert.Equal(t, "1700000000", v)
	default:
		t.Fatal("the host report was not handed to the sbom check")
	}
}

// notifyStore records the events notified to it.
type notifyStore struct {
	workloadmeta.Component

	notified []workloadmeta.CollectorEvent
}

func (s *notifyStore) Notify(events []workloadmeta.CollectorEvent) {
	s.notified = append(s.notified, events...)
}

// TestHandleResyncNotifiesEvents checks that the report of the first response
// after a reconnect reaches the store, as the report of any other response does.
func TestHandleResyncNotifiesEvents(t *testing.T) {
	events := []workloadmeta.CollectorEvent{{
		Type:   workloadmeta.EventTypeSet,
		Source: workloadmeta.SourceRemoteSBOMCollector,
		Entity: &workloadmeta.ContainerImageMetadata{
			EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: "sha256:image"},
		},
	}}

	store := &notifyStore{}
	(&streamHandler{}).HandleResync(store, events)

	assert.Equal(t, events, store.notified)
}

// TestForgetRemovedImages checks that the collector unsets its image entity once
// the runtime removes the image, so that a new pull starts from a new scan.
func TestForgetRemovedImages(t *testing.T) {
	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	forgetRemovedImages(ctx, store)

	// The unset of the collector's entity marks the end of the cleanup.
	image := seedImageSBOM(t, "sha256:abc", workloadmeta.Success, component("bash", "5.1"))
	removed := store.Subscribe("test", workloadmeta.NormalPriority, workloadmeta.NewFilterBuilder().
		AddKind(workloadmeta.KindContainerImageMetadata).
		SetSource(workloadmeta.SourceRemoteSBOMCollector).
		SetEventType(workloadmeta.EventTypeUnset).
		Build())
	defer store.Unsubscribe(removed)
	unset := make(chan struct{})
	go func() {
		done := unset
		for bundle := range removed {
			bundle.Acknowledge()
			for _, ev := range bundle.Events {
				if done != nil && ev.Entity.GetID() == image.EntityID {
					close(done)
					done = nil
				}
			}
		}
	}()

	store.Notify([]workloadmeta.CollectorEvent{
		{Type: workloadmeta.EventTypeSet, Source: workloadmeta.SourceRuntime, Entity: image},
		{Type: workloadmeta.EventTypeSet, Source: workloadmeta.SourceRemoteSBOMCollector, Entity: image},
	})
	store.Notify([]workloadmeta.CollectorEvent{{
		Type:   workloadmeta.EventTypeUnset,
		Source: workloadmeta.SourceRuntime,
		Entity: &workloadmeta.ContainerImageMetadata{EntityID: image.EntityID},
	}})

	select {
	case <-unset:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the image entity of the collector outlived the image")
	}
	_, err := store.GetImage(image.ID)
	assert.Error(t, err)
}

// readyStore returns a store holding a container of an image whose SBOM is in
// status, with bash 5.1 in it.
func readyStore(t *testing.T, containerID, imageID string, status workloadmeta.SBOMStatus) *fakeStore {
	store := newFakeStore()
	store.containers[containerID] = &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
		Image:    workloadmeta.ContainerImage{ID: imageID},
	}
	store.images[imageID] = seedImageSBOM(t, imageID, status, component("bash", "5.1"))
	return store
}

func usedBash(t *testing.T, containerID string) *sbompb.SBOMMessage {
	return systemProbeMessage(t, containerID, component("bash", "5.1", prop(LastAccessProperty, "1700000000")))
}

// lastSeen returns the LastSeenRunning of bash in the image SBOM of event.
func lastSeen(t *testing.T, event workloadmeta.CollectorEvent) string {
	t.Helper()
	image, ok := event.Entity.(*workloadmeta.ContainerImageMetadata)
	require.True(t, ok)
	sbom, err := sbomutil.UncompressSBOM(image.SBOM)
	require.NoError(t, err)
	require.Len(t, sbom.CycloneDXBOM.Components, 1)
	value, _ := findProp(sbom.CycloneDXBOM.Components[0], LastAccessProperty)
	return value
}

// TestHandleResponseKeepsReportsNotReady checks that a report arriving before
// the SBOM of its image waits, and that a merged report replaces it.
func TestHandleResponseKeepsReportsNotReady(t *testing.T) {
	store := readyStore(t, "container", "image", workloadmeta.Pending)
	handler := &streamHandler{pending: newPendingReports()}

	events, err := handler.HandleResponse(store, usedBash(t, "container"))
	require.NoError(t, err)
	assert.Empty(t, events)
	assert.Len(t, handler.pending.list(), 1)

	store.images["image"] = seedImageSBOM(t, "image", workloadmeta.Success, component("bash", "5.1"))
	events, err = handler.HandleResponse(store, usedBash(t, "container"))
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Empty(t, handler.pending.list())
}

// TestPendingReportsMerge checks that a pending report merges once the SBOM of
// its image succeeds, and leaves the pending reports.
func TestPendingReportsMerge(t *testing.T) {
	store := readyStore(t, "container", "image", workloadmeta.Pending)
	pending := newPendingReports()
	pending.add(usedBash(t, "container"))

	assert.Empty(t, pending.merge(store))
	assert.Len(t, pending.list(), 1)

	store.images["image"] = seedImageSBOM(t, "image", workloadmeta.Success, component("bash", "5.1"))
	merged := pending.merge(store)
	require.Len(t, merged, 1)
	assert.Equal(t, workloadmeta.SourceRemoteSBOMCollector, merged[0].Source)
	assert.Equal(t, "1700000000", lastSeen(t, merged[0]))
	assert.Empty(t, pending.list())
}

// osFallbackImage marks the SBOM of img as listing the OS packages alone,
// left by a scan that failed or ran out of time.
func osFallbackImage(img *workloadmeta.ContainerImageMetadata) *workloadmeta.ContainerImageMetadata {
	img.SBOM.OSFallback = true
	return img
}

func TestWorkloadmetaEventFromSBOMEventSet_OSFallbackSkipped(t *testing.T) {
	const containerID = "container-3"
	const imageID = "image-3"

	store := newFakeStore()
	store.containers[containerID] = &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: containerID},
		Image:    workloadmeta.ContainerImage{ID: imageID},
	}
	store.images[imageID] = osFallbackImage(seedImageSBOM(t, imageID, workloadmeta.Success, component("bash", "5.1")))

	msg := systemProbeMessage(t, containerID,
		component("bash", "5.1", prop(sbomutil.LastAccessProperty, "1700000000")),
	)
	event, err := workloadmetaEventFromSBOMEventSet(store, msg)
	assert.ErrorIs(t, err, errNotReady)
	assert.Nil(t, event.Entity)
}

// TestPendingReportsWaitOutOSFallback checks that a pending report waits while
// the SBOM of its image lists the OS packages alone, and merges once the full
// SBOM replaces it.
func TestPendingReportsWaitOutOSFallback(t *testing.T) {
	store := readyStore(t, "container", "image", workloadmeta.Pending)
	pending := newPendingReports()
	pending.add(usedBash(t, "container"))

	store.images["image"] = osFallbackImage(seedImageSBOM(t, "image", workloadmeta.Success, component("bash", "5.1")))
	assert.Empty(t, pending.merge(store), "a report merged into an SBOM of the OS packages alone")
	assert.Len(t, pending.list(), 1)

	store.images["image"] = seedImageSBOM(t, "image", workloadmeta.Success, component("bash", "5.1"))
	merged := pending.merge(store)
	require.Len(t, merged, 1)
	assert.Equal(t, "1700000000", lastSeen(t, merged[0]))
	assert.Empty(t, pending.list())
}

// TestPendingReportsWaitOutFailedScan checks that a pending report waits while
// the scan of its image fails, and merges once a retry succeeds.
func TestPendingReportsWaitOutFailedScan(t *testing.T) {
	store := readyStore(t, "container", "image", workloadmeta.Pending)
	pending := newPendingReports()
	pending.add(usedBash(t, "container"))

	store.images["image"] = seedImageSBOM(t, "image", workloadmeta.Failed, component("bash", "5.1"))
	assert.Empty(t, pending.merge(store), "a report merged into the SBOM of a failed scan")
	assert.Len(t, pending.list(), 1)

	store.images["image"] = seedImageSBOM(t, "image", workloadmeta.Success, component("bash", "5.1"))
	merged := pending.merge(store)
	require.Len(t, merged, 1)
	assert.Equal(t, "1700000000", lastSeen(t, merged[0]))
	assert.Empty(t, pending.list())
}

// TestPendingReportsMergeTheNewestOfAnImage checks that a pass merges the newest
// pending report of an image alone, and drops the older ones it supersedes.
func TestPendingReportsMergeTheNewestOfAnImage(t *testing.T) {
	store := readyStore(t, "first", "image", workloadmeta.Success)
	store.containers["second"] = &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "second"},
		Image:    workloadmeta.ContainerImage{ID: "image"},
	}
	pending := newPendingReports()
	pending.add(usedBash(t, "first"))
	pending.add(systemProbeMessage(t, "second", component("bash", "5.1", prop(LastAccessProperty, "1700000600"))))

	merged := pending.merge(store)
	require.Len(t, merged, 1)
	assert.Equal(t, "1700000600", lastSeen(t, merged[0]))
	assert.Empty(t, pending.list())
}

// TestNewCollectorKeepsReportsForScannedImages checks that the collector keeps
// reports for later only when the runtime collectors scan image SBOMs.
func TestNewCollectorKeepsReportsForScannedImages(t *testing.T) {
	for _, tc := range []struct {
		name          string
		images, sboms bool
		keeps         bool
	}{
		{"image SBOMs scanned", true, true, true},
		{"images off", false, true, false},
		{"image SBOMs off", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := configmock.New(t)
			cfg.SetInTest("container_image.enabled", tc.images)
			cfg.SetInTest("sbom.container_image.enabled", tc.sboms)
			provider, err := NewCollector(nil)
			require.NoError(t, err)
			handler := provider.Collector.(*collector).StreamHandler.(*streamHandler)
			assert.Equal(t, tc.keeps, handler.pending != nil)
		})
	}
}

// TestPendingReportsDropReportsOlderThanAMerge checks that a pending report
// leaves the image alone once a newer report of another container merged into
// it, and that a removed image forgets its merges.
func TestPendingReportsDropReportsOlderThanAMerge(t *testing.T) {
	store := readyStore(t, "first", "image", workloadmeta.Success)
	handler := &streamHandler{pending: newPendingReports()}

	events, err := handler.HandleResponse(store, usedBash(t, "second"))
	require.NoError(t, err)
	assert.Empty(t, events)
	events, err = handler.HandleResponse(store, systemProbeMessage(t, "first", component("bash", "5.1", prop(LastAccessProperty, "1700000600"))))
	require.NoError(t, err)
	require.Len(t, events, 1)

	store.containers["second"] = &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "second"},
		Image:    workloadmeta.ContainerImage{ID: "image"},
	}
	assert.Empty(t, handler.pending.merge(store), "an older report merged over a newer one")
	assert.Empty(t, handler.pending.list())

	handler.pending.forget([]workloadmeta.Event{{
		Type:   workloadmeta.EventTypeUnset,
		Entity: &workloadmeta.ContainerImageMetadata{EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: "image"}},
	}})
	assert.False(t, handler.pending.stale("image", 0), "a removed image kept the order of its merges")
}

// TestPendingReportsAddWakesMerges checks that a report added to the pending
// reports asks for a merge pass, as the store may have changed since its check.
func TestPendingReportsAddWakesMerges(t *testing.T) {
	pending := newPendingReports()
	pending.add(usedBash(t, "container"))
	select {
	case <-pending.changed:
	default:
		t.Error("a pending report left the merges asleep")
	}
}

// TestPendingReportsForgetRemovedContainers checks that the report of a
// removed container leaves the pending reports.
func TestPendingReportsForgetRemovedContainers(t *testing.T) {
	pending := newPendingReports()
	pending.add(usedBash(t, "container"))

	pending.forget([]workloadmeta.Event{{
		Type:   workloadmeta.EventTypeUnset,
		Entity: &workloadmeta.Container{EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "container"}},
	}})
	assert.Empty(t, pending.list())
}

// TestPendingReportsKeepTheLatest checks that a container keeps its latest
// report alone, since each report is a full snapshot of its usage.
func TestPendingReportsKeepTheLatest(t *testing.T) {
	pending := newPendingReports()
	first, latest := usedBash(t, "container"), usedBash(t, "container")
	pending.add(first)
	pending.add(latest)

	reports := pending.list()
	require.Len(t, reports, 1)
	assert.Same(t, latest, reports[0].msg)

	assert.False(t, pending.remove("container", first), "a report a newer one replaced was removed")
	assert.Len(t, pending.list(), 1, "a merge of an older report dropped the latest one")
}

// TestUsageReportKeepsPendingReport checks that a report of the files that ran
// leaves the pending report of packages of its container in place.
func TestUsageReportKeepsPendingReport(t *testing.T) {
	handler := &streamHandler{pending: newPendingReports()}
	waiting := usedBash(t, "container")
	handler.pending.add(waiting)

	files := &sbompb.SBOMMessage{Kind: string(workloadmeta.KindContainer), ID: "container", Usage: &sbompb.SBOMUsage{Version: usage.Version}}
	handler.handleEvents(nil, nil, []*sbompb.SBOMMessage{files}, func(workloadmeta.Component, *sbompb.SBOMMessage) (workloadmeta.Event, error) {
		return workloadmeta.Event{}, nil
	})
	reports := handler.pending.list()
	require.Len(t, reports, 1)
	assert.Same(t, waiting, reports[0].msg)
}

// TestPendingReportsDecodeOnceReady checks that a pending report stays undecoded
// while its image is pending, and that a merge decodes it once the image is ready.
func TestPendingReportsDecodeOnceReady(t *testing.T) {
	store := readyStore(t, "container", "image", workloadmeta.Pending)
	pending := newPendingReports()
	pending.add(&sbompb.SBOMMessage{Kind: string(workloadmeta.KindContainer), ID: "container", Data: []byte{0xff}})

	assert.Empty(t, pending.merge(store))
	assert.Len(t, pending.list(), 1, "the report was decoded before its image was ready")

	store.images["image"] = seedImageSBOM(t, "image", workloadmeta.Success, component("bash", "5.1"))
	assert.Empty(t, pending.merge(store))
	assert.Empty(t, pending.list(), "the undecodable report stayed pending once its image was ready")
}

// TestMergePendingReports checks that a pending report reaches the store once
// the SBOM of its image succeeds there.
func TestMergePendingReports(t *testing.T) {
	store := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() config.Component { return config.NewMock(t) }),
		fx.Supply(context.Background()),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	store.Notify([]workloadmeta.CollectorEvent{
		{Type: workloadmeta.EventTypeSet, Source: workloadmeta.SourceRuntime, Entity: &workloadmeta.Container{
			EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "container"},
			Image:    workloadmeta.ContainerImage{ID: "image"},
		}},
		{Type: workloadmeta.EventTypeSet, Source: workloadmeta.SourceTrivy, Entity: seedImageSBOM(t, "image", workloadmeta.Pending, component("bash", "5.1"))},
	})

	pending := newPendingReports()
	pending.add(usedBash(t, "container"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mergePendingReports(ctx, store, pending)

	merged := store.Subscribe("test", workloadmeta.NormalPriority, workloadmeta.NewFilterBuilder().
		AddKind(workloadmeta.KindContainerImageMetadata).
		SetSource(workloadmeta.SourceRemoteSBOMCollector).
		SetEventType(workloadmeta.EventTypeSet).
		Build())
	defer store.Unsubscribe(merged)
	done := make(chan workloadmeta.Event, 1)
	go func() {
		for bundle := range merged {
			bundle.Acknowledge()
			for _, ev := range bundle.Events {
				select {
				case done <- ev:
				default:
				}
			}
		}
	}()

	store.Notify([]workloadmeta.CollectorEvent{{
		Type: workloadmeta.EventTypeSet, Source: workloadmeta.SourceTrivy,
		Entity: seedImageSBOM(t, "image", workloadmeta.Success, component("bash", "5.1")),
	}})

	select {
	case ev := <-done:
		assert.Equal(t, "1700000000", lastSeen(t, workloadmeta.CollectorEvent{Entity: ev.Entity}))
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the pending report never reached the store")
	}
	assert.Empty(t, pending.list())
}

// TestIsEnabled checks that the collector follows sbom.enrichment.usage.enabled
// alone on Linux, as system-probe does when it starts its usage consumer.
func TestIsEnabled(t *testing.T) {
	for _, usage := range []bool{false, true} {
		for _, sbom := range []string{"unset", "true", "false"} {
			t.Run(fmt.Sprintf("usage %v sbom %s", usage, sbom), func(t *testing.T) {
				agentConfig := configmock.New(t)
				agentConfig.Set("sbom.enrichment.usage.enabled", usage, model.SourceFile)
				systemProbeConfig := configmock.NewSystemProbe(t)
				if sbom != "unset" {
					systemProbeConfig.Set("runtime_security_config.sbom.enabled", sbom == "true", model.SourceFile)
				}

				handler := &streamHandler{agentConfig: agentConfig, systemProbeConfig: systemProbeConfig}
				assert.Equal(t, usage && runtime.GOOS == "linux", handler.IsEnabled())
			})
		}
	}
}

// TestCredentials checks that the collector uses TLS only on a TCP command socket,
// which system-probe serves with TLS and the IPC auth token.
func TestCredentials(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets are not supported on Windows")
	}

	tests := []struct {
		name        string
		socket      string
		cmdSocket   string
		expectedTLS bool
	}{
		{name: "unix socket", socket: "/opt/datadog-agent/run/runtime-security.sock"},
		{name: "vsock socket", socket: "vsock:5678"},
		{name: "tcp socket", socket: "localhost:3335", expectedTLS: true},
		{name: "tcp cmd socket", socket: "/opt/datadog-agent/run/runtime-security.sock", cmdSocket: "localhost:3336", expectedTLS: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			systemProbeConfig := configmock.NewSystemProbe(t)
			systemProbeConfig.Set("runtime_security_config.socket", tt.socket, model.SourceFile)
			systemProbeConfig.Set("runtime_security_config.cmd_socket", tt.cmdSocket, model.SourceFile)

			handler := &streamHandler{systemProbeConfig: systemProbeConfig, ipc: ipcmock.New(t)}
			protocol := handler.Credentials().Info().SecurityProtocol
			if tt.expectedTLS {
				assert.Equal(t, "tls", protocol)
			} else {
				assert.Equal(t, "insecure", protocol)
			}
		})
	}
}

// fakeSBOMCollector serves one runtime usage report on each stream, then ends
// it.
type fakeSBOMCollector struct {
	sbompb.UnimplementedSBOMCollectorServer
}

func (fakeSBOMCollector) GetSBOMStream(_ *sbompb.SBOMStreamParams, stream sbompb.SBOMCollector_GetSBOMStreamServer) error {
	return stream.Send(&sbompb.SBOMMessage{Kind: sbompkg.HostKind})
}

// newerSBOMCollector serves one usage report on each stream, in a version
// newer than the core agent reads.
type newerSBOMCollector struct {
	sbompb.UnimplementedSBOMCollectorServer
}

func (newerSBOMCollector) GetSBOMStream(_ *sbompb.SBOMStreamParams, stream sbompb.SBOMCollector_GetSBOMStreamServer) error {
	if err := stream.Send(&sbompb.SBOMMessage{Kind: sbompkg.HostKind, Usage: &sbompb.SBOMUsage{Version: usage.Version + 1}}); err != nil {
		return err
	}
	<-stream.Context().Done()
	return nil
}

// stoppingSBOMCollector ends each stream before its first report, as
// system-probe does when it stops.
type stoppingSBOMCollector struct {
	sbompb.UnimplementedSBOMCollectorServer
}

func (stoppingSBOMCollector) GetSBOMStream(*sbompb.SBOMStreamParams, sbompb.SBOMCollector_GetSBOMStreamServer) error {
	return nil
}

// rejectingSBOMCollector rejects each stream at once with code, as the token
// check of system-probe does over TCP when the tokens of the two processes
// differ.
type rejectingSBOMCollector struct {
	sbompb.UnimplementedSBOMCollectorServer
	code codes.Code
}

func (r rejectingSBOMCollector) GetSBOMStream(*sbompb.SBOMStreamParams, sbompb.SBOMCollector_GetSBOMStreamServer) error {
	return status.Error(r.code, "rejected")
}

// quietSBOMCollector holds each stream open with no report to send, as
// system-probe does until it has scanned a workload.
type quietSBOMCollector struct {
	sbompb.UnimplementedSBOMCollectorServer
}

func (quietSBOMCollector) GetSBOMStream(_ *sbompb.SBOMStreamParams, stream sbompb.SBOMCollector_GetSBOMStreamServer) error {
	<-stream.Context().Done()
	return nil
}

// usageSocket returns the path of a unix socket in a directory of its own, short
// enough for the bound on socket paths.
func usageSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sbom-usage-")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(dir)) })
	return filepath.Join(dir, "cmd.sock")
}

// serveUsage serves gRPC on the unix socket at path, with collector as the SBOM
// collector service unless it is nil.
func serveUsage(t *testing.T, path string, collector sbompb.SBOMCollectorServer) {
	t.Helper()
	l, err := net.Listen("unix", path)
	require.NoError(t, err)
	server := grpc.NewServer()
	if collector != nil {
		sbompb.RegisterSBOMCollectorServer(server, collector)
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(l) }()
	t.Cleanup(func() {
		server.Stop()
		assert.NoError(t, <-served)
	})
}

// TestUsageStream checks what the streams of runtime usage reports from a
// server tell of its usage service.
func TestUsageStream(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("system-probe serves usage on Linux alone")
	}
	const wait = time.Minute

	// open opens a stream from the server at path within ctx, recording in
	// usage.
	open := func(t *testing.T, ctx context.Context, path string, usage *sbompkg.UsageStream) (remote.Stream, error) {
		t.Helper()
		conn, err := grpc.NewClient("unix://"+path, grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, conn.Close()) })
		return (&streamHandler{usage: usage}).NewClient(conn).StreamEntities(ctx)
	}

	t.Run("out of reach", func(t *testing.T) {
		usage := &sbompkg.UsageStream{}
		_, err := open(t, t.Context(), usageSocket(t), usage)
		assert.Equal(t, codes.Unavailable, status.Code(err))
		now := time.Now()
		assert.True(t, usage.Available(now, wait), "usage can come for a while")
		assert.False(t, usage.Available(now.Add(wait), wait))
	})

	t.Run("usage in a newer version", func(t *testing.T) {
		path := usageSocket(t)
		serveUsage(t, path, newerSBOMCollector{})

		usage := &sbompkg.UsageStream{}
		stream, err := open(t, t.Context(), path, usage)
		require.NoError(t, err)
		msg, err := stream.Recv()
		require.NoError(t, err)
		assert.False(t, usage.Available(time.Now(), wait), "usage this Agent cannot read kept SBOMs waiting")

		_, err = workloadmetaEventFromSBOMEventSet(newFakeStore(), msg.(*sbompb.SBOMMessage))
		assert.NoError(t, err, "a report in a newer version fails its stream")
	})

	t.Run("without the usage service", func(t *testing.T) {
		path := usageSocket(t)
		serveUsage(t, path, nil)

		usage := &sbompkg.UsageStream{}
		stream, err := open(t, t.Context(), path, usage)
		require.NoError(t, err)
		_, err = stream.Recv()
		assert.ErrorIs(t, err, io.EOF, "the collector opens the next stream quietly")
		assert.False(t, usage.Available(time.Now(), wait))
	})

	t.Run("stopped before its first report", func(t *testing.T) {
		path := usageSocket(t)
		serveUsage(t, path, stoppingSBOMCollector{})

		usage := &sbompkg.UsageStream{}
		stream, err := open(t, t.Context(), path, usage)
		require.NoError(t, err)
		_, err = stream.Recv()
		assert.ErrorIs(t, err, io.EOF)
		now := time.Now()
		assert.True(t, usage.Available(now, wait), "usage can come for a while")
		assert.False(t, usage.Available(now.Add(wait), wait))
	})

	t.Run("open and quiet", func(t *testing.T) {
		path := usageSocket(t)
		serveUsage(t, path, quietSBOMCollector{})

		usage := &sbompkg.UsageStream{}
		usage.Lost(time.Now().Add(-2 * wait))
		_, err := open(t, t.Context(), path, usage)
		require.NoError(t, err)
		assert.True(t, usage.Available(time.Now(), wait), "a stream waiting for its first report keeps usage coming")
	})

	for _, code := range []codes.Code{codes.Unauthenticated, codes.Canceled} {
		t.Run("rejected at once with "+code.String(), func(t *testing.T) {
			path := usageSocket(t)
			serveUsage(t, path, rejectingSBOMCollector{code: code})

			usage := &sbompkg.UsageStream{}
			usage.Lost(time.Now().Add(-wait))
			stream, err := open(t, t.Context(), path, usage)
			require.NoError(t, err, "the server answers the stream at its first Recv")
			_, err = stream.Recv()
			assert.Equal(t, code, status.Code(err))
			assert.False(t, usage.Available(time.Now(), wait), "a stream rejected at once keeps system-probe out of reach")
		})
	}

	t.Run("canceled by the collector", func(t *testing.T) {
		path := usageSocket(t)
		serveUsage(t, path, quietSBOMCollector{})

		usage := &sbompkg.UsageStream{}
		ctx, cancel := context.WithCancel(t.Context())
		stream, err := open(t, ctx, path, usage)
		require.NoError(t, err)
		cancel()
		_, err = stream.Recv()
		assert.Equal(t, codes.Canceled, status.Code(err))
		assert.True(t, usage.Available(time.Now().Add(wait), wait), "a cancel of the collector tells nothing of system-probe")
	})

	t.Run("with the usage service", func(t *testing.T) {
		path := usageSocket(t)
		serveUsage(t, path, fakeSBOMCollector{})

		usage := &sbompkg.UsageStream{}
		usage.Unserved()
		stream, err := open(t, t.Context(), path, usage)
		require.NoError(t, err)
		_, err = stream.Recv()
		require.NoError(t, err)
		assert.True(t, usage.Available(time.Now(), wait), "a report brings usage back")

		_, err = stream.Recv()
		assert.ErrorIs(t, err, io.EOF)
		now := time.Now()
		assert.True(t, usage.Available(now, wait), "usage can come for a while")
		assert.False(t, usage.Available(now.Add(wait), wait), "a served stream that ends puts system-probe out of reach")
	})
}

// TestWorkloadmetaEventFromSBOMEventSet_FileUsage checks that a report of the
// files that ran goes to the usage stream for the sbom check, and leaves
// workloadmeta as it is.
func TestWorkloadmetaEventFromSBOMEventSet_FileUsage(t *testing.T) {
	report := &usage.Report{
		Keys:         []uint64{1, 2},
		LastSeen:     []int64{10, 20},
		Flags:        []uint8{0, usage.FlagRoot},
		KeyKind:      usage.KeyImage,
		ImageID:      "sha256:file-usage",
		ContainerIDs: []string{"container-file-usage"},
	}
	key := sbompkg.UsageKeyOf(report)
	t.Cleanup(func() { sbompkg.Usage().Forget(key) })

	event, err := workloadmetaEventFromSBOMEventSet(newFakeStore(), &sbompb.SBOMMessage{
		Kind:  string(workloadmeta.KindContainer),
		ID:    "container-file-usage",
		Usage: sbompkg.UsageToProto(report),
	})
	require.NoError(t, err)
	assert.Nil(t, event.Entity)
	assert.Equal(t, report, sbompkg.Usage().Report(key))

	invalid := sbompkg.UsageToProto(report)
	invalid.LastSeen = invalid.LastSeen[:1]
	_, err = workloadmetaEventFromSBOMEventSet(newFakeStore(), &sbompb.SBOMMessage{Kind: string(workloadmeta.KindContainer), ID: "container-file-usage", Usage: invalid})
	assert.Error(t, err)
}
