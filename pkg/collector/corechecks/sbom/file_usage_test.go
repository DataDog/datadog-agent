// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy || windows

package sbom

import (
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	model "github.com/DataDog/agent-payload/v5/sbom"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/sbomutil"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
)

const fileUsageSerial = "urn:uuid:5a1c3ce2-4ae5-4a4d-a7a9-1f6a1e4e9d11"

// indexedImage returns the image graceImageID, with a successful SBOM that
// lists bash and its usage index.
func indexedImage(t *testing.T) *workloadmeta.ContainerImageMetadata {
	var b usage.Builder
	b.Add(usage.Component{BOMRef: "bash", Class: usage.ClassOS}, "/usr/bin/bash")
	img := graceImage(t, workloadmeta.Success)
	img.SBOM = mustCompressSBOM(t, &workloadmeta.SBOM{
		CycloneDXBOM: &cyclonedx_v1_4.Bom{
			SerialNumber: pointer.Ptr(fileUsageSerial),
			Components: []*cyclonedx_v1_4.Component{{
				BomRef:  pointer.Ptr("bash"),
				Name:    "bash",
				Version: "5.2.15-2",
				Purl:    pointer.Ptr("pkg:deb/debian/bash@5.2.15-2?arch=amd64"),
			}},
		},
		GenerationTime: time.Unix(1700000000, 0),
		Status:         workloadmeta.Success,
		UsageIndex:     b.Build(fileUsageSerial, time.Unix(1700000000, 0), time.Unix(1700000001, 0)),
	})
	return img
}

// bashRan returns the report of a workload, keyed as kind names it, in which
// /usr/bin/bash ran as root.
func bashRan(kind usage.KeyKind, imageID string, containerIDs ...string) *usage.Report {
	return &usage.Report{
		Keys:          []uint64{usage.Key("/usr/bin/bash")},
		LastSeen:      []int64{1700000100},
		Flags:         []uint8{usage.FlagRoot},
		ObservedSince: 1700000050,
		KeyKind:       kind,
		ImageID:       imageID,
		ContainerIDs:  containerIDs,
	}
}

// languageImage returns the image graceImageID, whose SBOM lists a Python
// package alone, with an index that anchors it.
func languageImage(t *testing.T) *workloadmeta.ContainerImageMetadata {
	var b usage.Builder
	b.Add(usage.Component{BOMRef: "requests", Class: usage.ClassLanguage}, "/usr/lib/python3/site-packages/requests/__init__.py")
	img := graceImage(t, workloadmeta.Success)
	img.SBOM = mustCompressSBOM(t, &workloadmeta.SBOM{
		CycloneDXBOM: &cyclonedx_v1_4.Bom{
			SerialNumber: pointer.Ptr(fileUsageSerial),
			Components: []*cyclonedx_v1_4.Component{{
				BomRef:  pointer.Ptr("requests"),
				Name:    "requests",
				Version: "2.31.0",
				Purl:    pointer.Ptr("pkg:pypi/requests@2.31.0"),
			}},
		},
		GenerationTime: time.Unix(1700000000, 0),
		Status:         workloadmeta.Success,
		UsageIndex:     b.Build(fileUsageSerial, time.Unix(1700000000, 0), time.Unix(1700000001, 0)),
	})
	return img
}

// pythonRan returns the report of a workload, keyed as kind names it, in which
// /usr/bin/python3 ran.
func pythonRan(kind usage.KeyKind, imageID string, containerIDs ...string) *usage.Report {
	return &usage.Report{
		Keys:          []uint64{usage.Key("/usr/bin/python3")},
		LastSeen:      []int64{1700000200},
		Flags:         []uint8{0},
		ObservedSince: 1700000060,
		KeyKind:       kind,
		ImageID:       imageID,
		ContainerIDs:  containerIDs,
	}
}

// twoPackageImage returns the image graceImageID, as indexedImage does, with
// python3 beside bash.
func twoPackageImage(t *testing.T) *workloadmeta.ContainerImageMetadata {
	var b usage.Builder
	b.Add(usage.Component{BOMRef: "bash", Class: usage.ClassOS}, "/usr/bin/bash")
	b.Add(usage.Component{BOMRef: "python3", Class: usage.ClassOS}, "/usr/bin/python3")
	img := graceImage(t, workloadmeta.Success)
	img.SBOM = mustCompressSBOM(t, &workloadmeta.SBOM{
		CycloneDXBOM: &cyclonedx_v1_4.Bom{
			SerialNumber: pointer.Ptr(fileUsageSerial),
			Components: []*cyclonedx_v1_4.Component{
				{BomRef: pointer.Ptr("bash"), Name: "bash", Version: "5.2.15-2", Purl: pointer.Ptr("pkg:deb/debian/bash@5.2.15-2?arch=amd64")},
				{BomRef: pointer.Ptr("python3"), Name: "python3", Version: "3.11.2-1", Purl: pointer.Ptr("pkg:deb/debian/python3@3.11.2-1?arch=amd64")},
			},
		},
		GenerationTime: time.Unix(1700000000, 0),
		Status:         workloadmeta.Success,
		UsageIndex:     b.Build(fileUsageSerial, time.Unix(1700000000, 0), time.Unix(1700000001, 0)),
	})
	return img
}

// runtimeProperty returns the value of the property name of the component bash
// of bom, or "".
func runtimeProperty(bom *cyclonedx_v1_4.Bom, name string) string {
	return componentProperty(bom, "bash", name)
}

// componentProperty returns the value of the property name of the component
// component of bom, or "".
func componentProperty(bom *cyclonedx_v1_4.Bom, component, name string) string {
	for _, comp := range bom.GetComponents() {
		if comp.GetName() != component {
			continue
		}
		for _, prop := range comp.GetProperties() {
			if prop.GetName() == name {
				return prop.GetValue()
			}
		}
	}
	return ""
}

// bubble runs f as the subtest name of t, in a synctest bubble.
func bubble(t *testing.T, name string, f func(t *testing.T)) {
	t.Run(name, func(t *testing.T) {
		ensureBubbleGlobals(t)
		synctest.Test(t, f)
	})
}

func TestImageSBOMStampedWithFileUsage(t *testing.T) {
	set := func(entity workloadmeta.Entity) workloadmeta.Event {
		return workloadmeta.Event{Type: workloadmeta.EventTypeSet, Entity: entity}
	}
	assertStamped := func(t *testing.T, entity *model.SBOMEntity) {
		t.Helper()
		bom := entity.GetCyclonedx()
		assert.Equal(t, "1700000100", runtimeProperty(bom, sbom.LastAccessProperty))
		assert.Equal(t, "true", runtimeProperty(bom, sbom.RunningAsRootProperty))
		assert.Equal(t, "false", runtimeProperty(bom, sbom.HasSetSuidBitProperty))
	}

	bubble(t, "the report sends the waiting SBOM", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		runGraceImage(store)

		notify(p, store, set(indexedImage(t)))
		assertNoSBOM(t, sent)

		p.usageStream.Set(bashRan(usage.KeyImage, graceImageID, "container"))
		p.processFileUsage()
		assertStamped(t, receiveSBOM(t, sent))
		assertNoSBOM(t, sent)
	})

	bubble(t, "a newer report and a rescan go out stamped with it", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		runGraceImage(store)
		p.usageStream.Set(bashRan(usage.KeyImage, graceImageID, "container"))
		p.processFileUsage()
		notify(p, store, set(indexedImage(t)))
		assertStamped(t, receiveSBOM(t, sent))

		later := bashRan(usage.KeyImage, graceImageID, "container")
		later.LastSeen = []int64{1700000300}
		p.usageStream.Set(later)
		p.processFileUsage()
		assert.Equal(t, "1700000300", runtimeProperty(receiveSBOM(t, sent).GetCyclonedx(), sbom.LastAccessProperty), "the newer report")
		notify(p, store, set(indexedImage(t)))
		assert.Equal(t, "1700000300", runtimeProperty(receiveSBOM(t, sent).GetCyclonedx(), sbom.LastAccessProperty), "the rescan")
	})

	bubble(t, "a report names the image by a repo digest before the image comes", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		runGraceImage(store)
		img := indexedImage(t)

		p.usageStream.Set(bashRan(usage.KeyImage, img.RepoDigests[0]))
		p.processFileUsage()
		assertNoSBOM(t, sent)
		require.Len(t, p.pendingFileUsage, 1, "the report waits for its image")

		notify(p, store, set(img))
		assertStamped(t, receiveSBOM(t, sent))
		assert.Empty(t, p.pendingFileUsage)
	})

	bubble(t, "a container report goes to the image of the container", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		container := runGraceImage(store)
		notify(p, store, set(indexedImage(t)))
		assertNoSBOM(t, sent)

		p.usageStream.Set(bashRan(usage.KeyContainer, "", container.ID))
		p.processFileUsage()
		assertStamped(t, receiveSBOM(t, sent))
	})

	bubble(t, "a container that goes away drops its waiting report", func(t *testing.T) {
		p, store, _ := newImageGraceProcessor(t)
		p.usageStream.Set(bashRan(usage.KeyContainer, "", "gone"))
		p.processFileUsage()
		require.Len(t, p.pendingFileUsage, 1)

		gone := &workloadmeta.Container{EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "gone"}}
		store.Set(gone)
		notify(p, store, workloadmeta.Event{Type: workloadmeta.EventTypeUnset, Entity: gone})
		assert.Empty(t, p.pendingFileUsage)
		assert.Nil(t, p.usageStream.Report(sbom.UsageKey{Kind: usage.KeyContainer, ID: "gone"}))
	})

	bubble(t, "a report of a container gone goes to its image", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		container := runGraceImage(store)
		notify(p, store, set(indexedImage(t)))
		assertNoSBOM(t, sent)

		notify(p, store, workloadmeta.Event{Type: workloadmeta.EventTypeUnset, Entity: container})
		key := sbom.UsageKey{Kind: usage.KeyContainer, ID: container.ID}
		p.usageStream.Set(bashRan(usage.KeyContainer, "", container.ID))
		p.processFileUsage()
		assertStamped(t, receiveSBOM(t, sent))
		assert.Empty(t, p.pendingFileUsage)
		assert.Nil(t, p.usageStream.Report(key), "the stream kept the report of the container gone")
	})

	bubble(t, "a waiting report of a container that goes away goes to its image", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		container := runGraceImage(store)
		p.usageStream.Set(bashRan(usage.KeyContainer, "", container.ID))
		p.processFileUsage()
		require.Len(t, p.pendingFileUsage, 1, "the report waits for the image")

		notify(p, store, workloadmeta.Event{Type: workloadmeta.EventTypeUnset, Entity: container})
		require.Len(t, p.pendingFileUsage, 1, "the report waits for the image of the container gone")
		notify(p, store, set(indexedImage(t)))
		assertStamped(t, receiveSBOM(t, sent))
		assert.Empty(t, p.pendingFileUsage)
	})

	bubble(t, "an image of language packages alone goes out at once before a report of files", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		runGraceImage(store)
		notify(p, store, set(languageImage(t)))
		receiveSBOM(t, sent)
	})

	bubble(t, "an image of language packages alone waits once files were reported", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		runGraceImage(store)
		p.usageStream.Set(bashRan(usage.KeyHost, ""))
		p.processFileUsage()
		notify(p, store, set(languageImage(t)))
		assertNoSBOM(t, sent)
	})

	bubble(t, "the usage over the bound goes, the reports waiting for their image first", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		runGraceImage(store)
		notify(p, store, set(indexedImage(t)))
		p.usageStream.Set(bashRan(usage.KeyImage, graceImageID, "container"))
		p.usageStream.Set(bashRan(usage.KeyImage, "sha256:unknown"))
		p.processFileUsage()
		receiveSBOM(t, sent)
		require.Len(t, p.pendingFileUsage, 1)

		bound := maxFileUsageKeys
		maxFileUsageKeys = 1
		t.Cleanup(func() { maxFileUsageKeys = bound })
		p.boundFileUsage()
		assert.Empty(t, p.pendingFileUsage)
		assert.NotEmpty(t, p.imageFileUsage[graceImageID], "the image in use kept its usage")
	})

	bubble(t, "reports that all wait for their image stay within the bound", func(t *testing.T) {
		p, _, _ := newImageGraceProcessor(t)
		bound := maxFileUsageKeys
		maxFileUsageKeys = 1
		t.Cleanup(func() { maxFileUsageKeys = bound })
		p.usageStream.Set(bashRan(usage.KeyImage, "sha256:unknown"))
		p.usageStream.Set(bashRan(usage.KeyImage, "sha256:other"))
		p.processFileUsage()
		assert.Len(t, p.pendingFileUsage, 1)
	})

	bubble(t, "running images keep their live reports over those of their containers gone", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		runGraceImage(store)
		notify(p, store, set(indexedImage(t)))
		p.usageStream.Set(bashRan(usage.KeyImage, graceImageID, "container"))
		p.processFileUsage()
		receiveSBOM(t, sent)
		second := "sha256:" + strings.Repeat("b", 64)
		store.Set(&workloadmeta.ContainerImageMetadata{EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: second}})
		store.Set(&workloadmeta.Container{
			EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "second"},
			Image:    workloadmeta.ContainerImage{ID: second},
			State:    workloadmeta.ContainerState{Running: true},
		})
		p.goneFileUsage[graceImageID] = usage.Merge(bashRan(usage.KeyImage, graceImageID, "gone"), pythonRan(usage.KeyImage, graceImageID, "gone"))
		p.goneFileUsage[second] = usage.Merge(bashRan(usage.KeyImage, second, "gone too"), pythonRan(usage.KeyImage, second, "gone too"))

		bound := maxFileUsageKeys
		maxFileUsageKeys = 3
		t.Cleanup(func() { maxFileUsageKeys = bound })
		p.boundFileUsage()
		var truncated int
		for _, imgID := range []string{graceImageID, second} {
			if p.truncatedImages.Contains(imgID) {
				truncated++
			}
		}
		assert.Len(t, p.goneFileUsage, 1, "the bound dropped more than it needed")
		assert.Equal(t, 1, truncated, "the image that lost the usage of its containers gone reads complete")
		assert.NotEmpty(t, p.imageFileUsage[graceImageID], "the running image kept its live report")
	})

	bubble(t, "idle images lose their usage before running images that of their containers gone", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		runGraceImage(store)
		notify(p, store, set(indexedImage(t)))
		idle := "sha256:" + strings.Repeat("b", 64)
		store.Set(&workloadmeta.ContainerImageMetadata{EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainerImageMetadata, ID: idle}})
		p.goneFileUsage[graceImageID] = pythonRan(usage.KeyImage, graceImageID, "gone")
		p.usageStream.Set(bashRan(usage.KeyImage, idle))

		bound := maxFileUsageKeys
		maxFileUsageKeys = 2
		t.Cleanup(func() { maxFileUsageKeys = bound })
		p.usageStream.Set(bashRan(usage.KeyImage, graceImageID, "container"))
		p.processFileUsage()
		receiveSBOM(t, sent)
		assert.NotContains(t, p.imageFileUsage, idle)
		assert.False(t, p.imageFileUsageOf(graceImageID).Truncated, "a running image lost usage while an idle image kept its own")
	})

	bubble(t, "a late report keeps the usage the bound dropped truncated", func(t *testing.T) {
		p, store, _ := newImageGraceProcessor(t)
		notify(p, store, set(twoPackageImage(t)))
		ctr := func(id string) *workloadmeta.Container {
			return &workloadmeta.Container{
				EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: id},
				Image:    workloadmeta.ContainerImage{ID: graceImageID},
				State:    workloadmeta.ContainerState{Running: true},
			}
		}
		a, b := ctr("a"), ctr("b")
		notify(p, store, set(a), set(b))
		p.usageStream.Set(bashRan(usage.KeyContainer, "", "a"))
		p.usageStream.Set(pythonRan(usage.KeyContainer, "", "b"))
		p.processFileUsage()
		notify(p, store, workloadmeta.Event{Type: workloadmeta.EventTypeUnset, Entity: b})
		notify(p, store, workloadmeta.Event{Type: workloadmeta.EventTypeUnset, Entity: a})

		bound := maxFileUsageKeys
		maxFileUsageKeys = 0
		p.boundFileUsage()
		maxFileUsageKeys = bound
		assert.Nil(t, p.imageFileUsageOf(graceImageID))
		final := bashRan(usage.KeyContainer, "", "a")
		final.LastSeen = []int64{1700000300}
		p.usageStream.Set(final)
		p.processFileUsage()
		assert.True(t, p.imageFileUsageOf(graceImageID).Truncated, "python3 would read as never run")
	})

	bubble(t, "a running image named by its repo digest keeps its live reports", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		img := indexedImage(t)
		store.Set(&workloadmeta.Container{
			EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "container"},
			Image:    workloadmeta.ContainerImage{ID: img.RepoDigests[0]},
			State:    workloadmeta.ContainerState{Running: true},
		})
		notify(p, store, set(img))
		p.usageStream.Set(bashRan(usage.KeyImage, graceImageID, "container"))
		p.processFileUsage()
		receiveSBOM(t, sent)

		gone := "sha256:" + strings.Repeat("c", 64)
		p.goneFileUsage[gone] = pythonRan(usage.KeyImage, gone)

		bound := maxFileUsageKeys
		maxFileUsageKeys = 0
		t.Cleanup(func() { maxFileUsageKeys = bound })
		p.boundFileUsage()
		assert.NotEmpty(t, p.imageFileUsage[graceImageID], "the bound took the running image for an idle one")
		assert.NotContains(t, p.goneFileUsage, gone)
	})

	bubble(t, "a stopped container that keeps its report leaves its image truncated", func(t *testing.T) {
		p, store, _ := newImageGraceProcessor(t)
		notify(p, store, set(twoPackageImage(t)))
		ctr := func(id string, running bool) *workloadmeta.Container {
			return &workloadmeta.Container{
				EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: id},
				Image:    workloadmeta.ContainerImage{ID: graceImageID},
				State:    workloadmeta.ContainerState{Running: running},
			}
		}
		notify(p, store, set(ctr("a", true)), set(ctr("b", true)))
		p.usageStream.Set(bashRan(usage.KeyContainer, "", "a"))
		p.usageStream.Set(pythonRan(usage.KeyContainer, "", "b"))
		p.processFileUsage()
		notify(p, store, set(ctr("a", false)), set(ctr("b", false)))

		bound := maxFileUsageKeys
		maxFileUsageKeys = 0
		p.boundFileUsage()
		maxFileUsageKeys = bound
		final := bashRan(usage.KeyContainer, "", "a")
		final.LastSeen = []int64{1700000300}
		p.usageStream.Set(final)
		p.processFileUsage()
		assert.True(t, p.imageFileUsageOf(graceImageID).Truncated, "python3 would read as never run")
	})

	bubble(t, "an image that goes away keeps its report for its return", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		runGraceImage(store)
		img := indexedImage(t)
		notify(p, store, set(img))
		p.usageStream.Set(bashRan(usage.KeyImage, graceImageID, "container"))
		p.processFileUsage()
		receiveSBOM(t, sent)

		notify(p, store, workloadmeta.Event{Type: workloadmeta.EventTypeUnset, Entity: img})
		assert.Empty(t, p.imageFileUsage)
		assert.Empty(t, p.fileUsageImages)
		require.Len(t, p.pendingFileUsage, 1, "the report waits for the image")

		notify(p, store, set(indexedImage(t)))
		assertStamped(t, receiveSBOM(t, sent))
		assert.Empty(t, p.pendingFileUsage)
	})

	bubble(t, "the last report of a container in the stream goes to its image", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		container := runGraceImage(store)
		notify(p, store, set(indexedImage(t)))
		assertNoSBOM(t, sent)

		p.usageStream.Set(bashRan(usage.KeyContainer, "", container.ID))
		notify(p, store, workloadmeta.Event{Type: workloadmeta.EventTypeUnset, Entity: container})
		assertStamped(t, receiveSBOM(t, sent))
		assert.Empty(t, p.pendingFileUsage)
	})

	bubble(t, "the reports of two workloads of an image stamp it together", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		container := runGraceImage(store)
		notify(p, store, set(twoPackageImage(t)))
		assertNoSBOM(t, sent)

		p.usageStream.Set(bashRan(usage.KeyImage, graceImageID, "container"))
		p.processFileUsage()
		receiveSBOM(t, sent)
		p.usageStream.Set(pythonRan(usage.KeyContainer, "", container.ID))
		p.processFileUsage()
		bom := receiveSBOM(t, sent).GetCyclonedx()
		assert.Equal(t, "1700000100", componentProperty(bom, "bash", sbom.LastAccessProperty), "the report of the other workload unstamped bash")
		assert.Equal(t, "1700000200", componentProperty(bom, "python3", sbom.LastAccessProperty))
	})

	bubble(t, "a container that goes away leaves its usage to its image", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		container := runGraceImage(store)
		img := indexedImage(t)
		notify(p, store, set(img))
		p.usageStream.Set(bashRan(usage.KeyContainer, "", container.ID))
		p.processFileUsage()
		assertStamped(t, receiveSBOM(t, sent))

		notify(p, store, workloadmeta.Event{Type: workloadmeta.EventTypeUnset, Entity: container})
		notify(p, store, set(img))
		assertStamped(t, receiveSBOM(t, sent))
	})

	bubble(t, "a waiting report goes out with its image once", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		img := indexedImage(t)
		p.usageStream.Set(bashRan(usage.KeyImage, img.RepoDigests[0], "container"))
		p.processFileUsage()

		notify(p, store, set(img))
		assertStamped(t, receiveSBOM(t, sent))
		assertNoSBOM(t, sent)
	})

	bubble(t, "an index without anchors goes out at once once files were reported", func(t *testing.T) {
		p, store, sent := newImageGraceProcessor(t)
		runGraceImage(store)
		p.usageStream.Set(bashRan(usage.KeyHost, ""))
		p.processFileUsage()
		img := indexedImage(t)
		var b usage.Builder
		img.SBOM.UsageIndex = b.Build(fileUsageSerial, time.Time{}, time.Time{})

		notify(p, store, set(img))
		receiveSBOM(t, sent)
	})
}

// fileUsageHostReport is a host scan report with a usage index.
type fileUsageHostReport struct {
	hostReport
	index *usage.Index
}

func (r fileUsageHostReport) UsageIndex() *usage.Index { return r.index }

// newIndexedHostScan returns a scan of a host holding bash, as newHostScan
// does, with its usage index.
func newIndexedHostScan(createdAt time.Time) sbom.ScanResult {
	result := newHostScan(createdAt)
	report := result.Report.(hostReport)
	report.bom.SerialNumber = pointer.Ptr(fileUsageSerial)
	report.bom.Components[0].BomRef = pointer.Ptr("bash")
	var b usage.Builder
	b.Add(usage.Component{BOMRef: "bash", Class: usage.ClassOS}, "/usr/bin/bash")
	result.Report = fileUsageHostReport{hostReport: report, index: b.Build(fileUsageSerial, createdAt, createdAt)}
	return result
}

func TestHostSBOMStampedWithFileUsage(t *testing.T) {
	scanned := time.Unix(1700000000, 0)
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
		usageEnrichment:       true,
		usageStream:           &sbom.UsageStream{},
	}

	// The first scan waits for the usage of the host.
	p.processHostScanResult(newIndexedHostScan(scanned))
	assert.Empty(t, p.queue)

	p.usageStream.Set(bashRan(usage.KeyHost, ""))
	p.processFileUsage()
	entity := <-p.queue
	require.NotNil(t, entity.GetCyclonedx())
	assert.Equal(t, "1700000100", runtimeProperty(entity.GetCyclonedx(), sbom.LastAccessProperty))
	assert.Equal(t, "true", runtimeProperty(entity.GetCyclonedx(), sbom.RunningAsRootProperty))

	// A new report makes the SBOM the back end holds stale.
	report := bashRan(usage.KeyHost, "")
	report.LastSeen[0] = 1700000200
	p.usageStream.Set(report)
	p.processFileUsage()
	assert.Empty(t, p.queue, "a report waits for the next scan")

	p.processHostScanResult(newIndexedHostScan(scanned.Add(time.Minute)))
	entity = <-p.queue
	assert.False(t, entity.GetHeartbeat())
	assert.Equal(t, "1700000200", runtimeProperty(entity.GetCyclonedx(), sbom.LastAccessProperty))
}

// newBuildHostScan returns a scan, taken at createdAt, of a host holding the
// bash of purl, with its usage index and the BOM serial number serial.
func newBuildHostScan(createdAt time.Time, serial, purl string) sbom.ScanResult {
	return newHostScanOf(createdAt, serial, purl, "/usr/bin/bash")
}

// newHostScanOf returns a scan, as newBuildHostScan does, of a host whose bash
// holds the file at path.
func newHostScanOf(createdAt time.Time, serial, purl, path string) sbom.ScanResult {
	var b usage.Builder
	b.Add(usage.Component{BOMRef: "bash", Class: usage.ClassOS, PURL: purl}, path)
	return sbom.ScanResult{
		Report: fileUsageHostReport{
			hostReport: hostReport{
				id: "sha256:" + serial,
				bom: &cyclonedx_v1_4.Bom{
					SerialNumber: pointer.Ptr(serial),
					Components:   []*cyclonedx_v1_4.Component{{BomRef: pointer.Ptr("bash"), Name: "bash", Purl: pointer.Ptr(purl)}},
				},
			},
			index: b.Build(serial, createdAt, createdAt),
		},
		CreatedAt: createdAt,
		Duration:  time.Second,
	}
}

// TestHostSBOMNamesRunningReplacedBuild checks that a package replacing a host
// file that a process still runs triggers a host scan, whose SBOM names the
// replaced build on the installed one.
func TestHostSBOMNamesRunningReplacedBuild(t *testing.T) {
	const (
		oldBash = "pkg:rpm/redhat/bash@5.2.26-6.el10"
		newBash = "pkg:rpm/redhat/bash@5.2.26-7.el10"
	)
	scanned := time.Unix(1700000000, 0)
	scanner := &fakeScanner{}
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		sbomScanner:           scanner,
		hostSBOM:              true,
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
		usageEnrichment:       true,
		usageStream:           &sbom.UsageStream{},
	}

	// A scan before the install of /usr/bin/bash lists none of its builds.
	p.usageStream.Set(bashRan(usage.KeyHost, ""))
	p.processFileUsage()
	p.processHostScanResult(newHostScanOf(scanned.Add(-time.Hour), "urn:uuid:before", oldBash, "/usr/bin/sh"))
	require.NotNil(t, (<-p.queue).GetCyclonedx())
	p.processHostScanResult(newBuildHostScan(scanned, "urn:uuid:old", oldBash))
	require.NotNil(t, (<-p.queue).GetCyclonedx())

	replaced := &usage.Report{
		ObservedSince: 1700000050,
		KeyKind:       usage.KeyHost,
		Replaced: []usage.Replaced{{
			Key: usage.Key("/usr/bin/bash"), ReplacedAt: 1700000200, LastSeen: 1700000100, Flags: usage.FlagRoot, StillRunning: true,
		}},
	}
	for range 2 {
		p.usageStream.Set(replaced)
		p.processFileUsage()
	}
	assert.Len(t, scanner.requests, 1, "the replacement triggers one host scan")

	p.processHostScanResult(newBuildHostScan(scanned.Add(300*time.Second), "urn:uuid:new", newBash))
	bom := (<-p.queue).GetCyclonedx()
	require.NotNil(t, bom)
	assert.Equal(t, "0", runtimeProperty(bom, sbom.LastAccessProperty), "the installed build never ran")
	assert.Equal(t, oldBash, runtimeProperty(bom, sbomutil.RunningReplacedProperty))
}

// TestHostReplacedBuildTakesPreviousIndex checks that the report of a
// replacement that comes after a host scan listed the installed build takes
// the purls of the replaced build from the scan before, so that the installed
// build takes none of the usage of the replaced one in the scans that follow.
func TestHostReplacedBuildTakesPreviousIndex(t *testing.T) {
	const (
		oldBash = "pkg:rpm/redhat/bash@5.2.26-6.el10"
		newBash = "pkg:rpm/redhat/bash@5.2.26-7.el10"
	)
	scanned := time.Unix(1700000000, 0)
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		sbomScanner:           &fakeScanner{},
		hostSBOM:              true,
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
		usageEnrichment:       true,
		usageStream:           &sbom.UsageStream{},
	}

	p.processHostScanResult(newBuildHostScan(scanned, "urn:uuid:old", oldBash))
	p.usageStream.Set(bashRan(usage.KeyHost, ""))
	p.processFileUsage()
	require.NotNil(t, (<-p.queue).GetCyclonedx())

	p.processHostScanResult(newBuildHostScan(scanned.Add(300*time.Second), "urn:uuid:new", newBash))
	require.NotNil(t, (<-p.queue).GetCyclonedx())

	p.usageStream.Set(&usage.Report{
		ObservedSince: 1700000050,
		KeyKind:       usage.KeyHost,
		Replaced:      []usage.Replaced{{Key: usage.Key("/usr/bin/bash"), ReplacedAt: 1700000200, LastSeen: 1700000100, Flags: usage.FlagRoot}},
	})
	p.processFileUsage()
	p.processHostScanResult(newBuildHostScan(scanned.Add(600*time.Second), "urn:uuid:newer", newBash))
	bom := (<-p.queue).GetCyclonedx()
	require.NotNil(t, bom)
	assert.Equal(t, "0", runtimeProperty(bom, sbom.LastAccessProperty), "the installed build carries the usage of the replaced one")
	assert.Empty(t, runtimeProperty(bom, sbomutil.RunningReplacedProperty))
}

// TestHostReplacedBuildTakesLaterIndex checks that a replaced build whose
// report comes ahead of the host scan that predates the replacement takes its
// purls from that scan once it comes, so that the installed build shows its
// own runs alone and names the replaced build as running.
func TestHostReplacedBuildTakesLaterIndex(t *testing.T) {
	const (
		oldBash = "pkg:rpm/redhat/bash@5.2.26-6.el10"
		newBash = "pkg:rpm/redhat/bash@5.2.26-7.el10"
	)
	scanned := time.Unix(1700000000, 0)
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		sbomScanner:           &fakeScanner{},
		hostSBOM:              true,
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
		usageEnrichment:       true,
		usageStream:           &sbom.UsageStream{},
	}
	p.usageStream.Set(&usage.Report{
		ObservedSince: 1700000050,
		KeyKind:       usage.KeyHost,
		Replaced: []usage.Replaced{{
			Key: usage.Key("/usr/bin/bash"), ReplacedAt: 1700000200, LastSeen: 1700000100, Flags: usage.FlagRoot, StillRunning: true,
		}},
	})
	p.processFileUsage()
	p.processHostScanResult(newBuildHostScan(scanned, "urn:uuid:old", oldBash))
	require.NotNil(t, (<-p.queue).GetCyclonedx())

	p.processHostScanResult(newBuildHostScan(scanned.Add(300*time.Second), "urn:uuid:new", newBash))
	bom := (<-p.queue).GetCyclonedx()
	require.NotNil(t, bom)
	assert.Equal(t, "0", runtimeProperty(bom, sbom.LastAccessProperty), "the installed build carries the usage of the replaced one")
	assert.Equal(t, oldBash, runtimeProperty(bom, sbomutil.RunningReplacedProperty))
}

// TestHostReplacedBuildSkipsUnownedIndex checks that the latest scan before
// the replacement that lists a build of the file names the replaced build,
// past a later one whose index holds other files alone.
func TestHostReplacedBuildSkipsUnownedIndex(t *testing.T) {
	const (
		oldBash = "pkg:rpm/redhat/bash@5.2.26-6.el10"
		newBash = "pkg:rpm/redhat/bash@5.2.26-7.el10"
	)
	scanned := time.Unix(1700000000, 0)
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		sbomScanner:           &fakeScanner{},
		hostSBOM:              true,
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
		usageEnrichment:       true,
		usageStream:           &sbom.UsageStream{},
	}
	p.usageStream.Set(bashRan(usage.KeyHost, ""))
	p.processFileUsage()
	for _, scan := range []sbom.ScanResult{
		newBuildHostScan(scanned.Add(-time.Hour), "urn:uuid:old", oldBash),
		newHostScanOf(scanned, "urn:uuid:removed", oldBash, "/usr/bin/sh"),
	} {
		p.processHostScanResult(scan)
		require.NotNil(t, (<-p.queue).GetCyclonedx())
	}
	p.usageStream.Set(&usage.Report{
		ObservedSince: 1700000050,
		KeyKind:       usage.KeyHost,
		Replaced: []usage.Replaced{{
			Key: usage.Key("/usr/bin/bash"), ReplacedAt: 1700000200, LastSeen: 1700000100, Flags: usage.FlagRoot, StillRunning: true,
		}},
	})
	p.processFileUsage()
	p.processHostScanResult(newBuildHostScan(scanned.Add(300*time.Second), "urn:uuid:new", newBash))
	bom := (<-p.queue).GetCyclonedx()
	require.NotNil(t, bom)
	assert.Equal(t, "0", runtimeProperty(bom, sbom.LastAccessProperty), "the installed build carries the usage of the replaced one")
	assert.Equal(t, oldBash, runtimeProperty(bom, sbomutil.RunningReplacedProperty))
}

// TestHostReplacedBuildTakesLatestIndex checks that of two kept scans before
// the replacement, the later one names the replaced build.
func TestHostReplacedBuildTakesLatestIndex(t *testing.T) {
	const (
		olderBash = "pkg:rpm/redhat/bash@5.2.26-5.el10"
		oldBash   = "pkg:rpm/redhat/bash@5.2.26-6.el10"
		newBash   = "pkg:rpm/redhat/bash@5.2.26-7.el10"
	)
	scanned := time.Unix(1700000000, 0)
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		sbomScanner:           &fakeScanner{},
		hostSBOM:              true,
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
		usageEnrichment:       true,
		usageStream:           &sbom.UsageStream{},
	}
	p.usageStream.Set(bashRan(usage.KeyHost, ""))
	p.processFileUsage()
	for _, scan := range []sbom.ScanResult{
		newBuildHostScan(scanned.Add(-time.Hour), "urn:uuid:older", olderBash),
		newBuildHostScan(scanned, "urn:uuid:old", oldBash),
	} {
		p.processHostScanResult(scan)
		require.NotNil(t, (<-p.queue).GetCyclonedx())
	}
	p.usageStream.Set(&usage.Report{
		ObservedSince: 1700000050,
		KeyKind:       usage.KeyHost,
		Replaced: []usage.Replaced{{
			Key: usage.Key("/usr/bin/bash"), ReplacedAt: 1700000200, LastSeen: 1700000100, Flags: usage.FlagRoot, StillRunning: true,
		}},
	})
	p.processFileUsage()
	p.processHostScanResult(newBuildHostScan(scanned.Add(300*time.Second), "urn:uuid:new", newBash))
	bom := (<-p.queue).GetCyclonedx()
	require.NotNil(t, bom)
	assert.Equal(t, oldBash, runtimeProperty(bom, sbomutil.RunningReplacedProperty))
}

// TestHostReplacedBuildKeepsPurls checks that a replaced build whose
// replacement moves to a later build, which no kept host index predates, keeps
// the purls of the build it named, so that the installed build takes none of
// its usage.
func TestHostReplacedBuildKeepsPurls(t *testing.T) {
	const (
		oldBash = "pkg:rpm/redhat/bash@5.2.26-6.el10"
		midBash = "pkg:rpm/redhat/bash@5.2.26-7.el10"
		newBash = "pkg:rpm/redhat/bash@5.2.26-8.el10"
	)
	scanned := time.Unix(1700000000, 0)
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		sbomScanner:           &fakeScanner{},
		hostSBOM:              true,
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
		usageEnrichment:       true,
		usageStream:           &sbom.UsageStream{},
	}
	p.usageStream.Set(bashRan(usage.KeyHost, ""))
	p.processFileUsage()
	p.processHostScanResult(newBuildHostScan(scanned, "urn:uuid:old", oldBash))
	require.NotNil(t, (<-p.queue).GetCyclonedx())

	replacedAt := func(at int64) *usage.Report {
		return &usage.Report{
			ObservedSince: 1700000050,
			KeyKind:       usage.KeyHost,
			Replaced: []usage.Replaced{{
				Key: usage.Key("/usr/bin/bash"), ReplacedAt: at, LastSeen: 1700000100, Flags: usage.FlagRoot, StillRunning: true,
			}},
		}
	}
	p.usageStream.Set(replacedAt(1700000200))
	p.processFileUsage()
	for i, scan := range []sbom.ScanResult{
		newBuildHostScan(scanned.Add(300*time.Second), "urn:uuid:mid", midBash),
		newBuildHostScan(scanned.Add(500*time.Second), "urn:uuid:new", newBash),
		newBuildHostScan(scanned.Add(600*time.Second), "urn:uuid:newer", newBash),
	} {
		p.processHostScanResult(scan)
		require.NotNil(t, (<-p.queue).GetCyclonedx(), "scan %d", i)
	}

	// The process that ran the first build stops, and one that runs the
	// second, which a package replaced after the scans kept, stays.
	p.usageStream.Set(replacedAt(1700000400))
	p.processFileUsage()
	p.processHostScanResult(newBuildHostScan(scanned.Add(700*time.Second), "urn:uuid:newest", newBash))
	bom := (<-p.queue).GetCyclonedx()
	require.NotNil(t, bom)
	assert.Equal(t, "0", runtimeProperty(bom, sbom.LastAccessProperty), "the installed build never ran")
	assert.Equal(t, oldBash, runtimeProperty(bom, sbomutil.RunningReplacedProperty))
}

// TestHostReplacedBuildOfHeldScan checks that a replaced build that the first
// report names takes its purls from the host scan that waited for the report.
func TestHostReplacedBuildOfHeldScan(t *testing.T) {
	const (
		oldBash = "pkg:rpm/redhat/bash@5.2.26-6.el10"
		newBash = "pkg:rpm/redhat/bash@5.2.26-7.el10"
	)
	scanned := time.Unix(1700000000, 0)
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		sbomScanner:           &fakeScanner{},
		hostSBOM:              true,
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
		usageEnrichment:       true,
		usageStream:           &sbom.UsageStream{},
	}
	p.processHostScanResult(newBuildHostScan(scanned, "urn:uuid:old", oldBash))
	assert.Empty(t, p.queue, "the first scan waits for the usage of the host")

	p.usageStream.Set(&usage.Report{
		ObservedSince: 1700000050,
		KeyKind:       usage.KeyHost,
		Replaced: []usage.Replaced{{
			Key: usage.Key("/usr/bin/bash"), ReplacedAt: 1700000200, LastSeen: 1700000100, Flags: usage.FlagRoot, StillRunning: true,
		}},
	})
	p.processFileUsage()
	bom := (<-p.queue).GetCyclonedx()
	require.NotNil(t, bom)
	assert.Equal(t, "1700000100", runtimeProperty(bom, sbom.LastAccessProperty), "the scan lists the replaced build")

	p.processHostScanResult(newBuildHostScan(scanned.Add(300*time.Second), "urn:uuid:new", newBash))
	bom = (<-p.queue).GetCyclonedx()
	require.NotNil(t, bom)
	assert.Equal(t, "0", runtimeProperty(bom, sbom.LastAccessProperty), "the installed build never ran")
	assert.Equal(t, oldBash, runtimeProperty(bom, sbomutil.RunningReplacedProperty))
}

// TestHostReplacedBuildScans checks which replaced builds trigger a host scan:
// a replaced build of a package file new to the check, as the host SBOM went
// out without it, even when replaced before the scan, one that a process
// starts or stops running, and a running one that a report leaves out, at most
// every hostTriggerInterval.
func TestHostReplacedBuildScans(t *testing.T) {
	scanned := time.Unix(1700000000, 0)
	now := scanned.Add(time.Minute)
	scanner := &fakeScanner{}
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		sbomScanner:           scanner,
		hostSBOM:              true,
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
		usageEnrichment:       true,
		usageStream:           &sbom.UsageStream{},
		clock:                 func() time.Time { return now },
	}
	p.usageStream.Set(bashRan(usage.KeyHost, ""))
	p.processFileUsage()
	p.processHostScanResult(newBuildHostScan(scanned, "urn:uuid:old", "pkg:rpm/redhat/bash@5.2.26-6.el10"))
	require.NotNil(t, (<-p.queue).GetCyclonedx())

	replaced := func(path string, replacedAt int64, running bool) *usage.Report {
		return &usage.Report{
			ObservedSince: 1700000050,
			KeyKind:       usage.KeyHost,
			Replaced: []usage.Replaced{{
				Key: usage.Key(path), ReplacedAt: replacedAt, LastSeen: 1700000100, Flags: usage.FlagRoot, StillRunning: running,
			}},
		}
	}
	for _, step := range []struct {
		name   string
		report *usage.Report
		scans  int
	}{
		{"a file of no package", replaced("/usr/local/bin/tool", 1700000200, false), 0},
		{"a package file replaced before the scan, reported after it", replaced("/usr/bin/bash", 1699999000, false), 1},
		{"a package file replaced since the scan, within the interval", replaced("/usr/bin/bash", 1700000200, false), 1},
		{"a process running the replaced build, within the interval", replaced("/usr/bin/bash", 1700000200, true), 1},
	} {
		p.usageStream.Set(step.report)
		p.processFileUsage()
		assert.Len(t, scanner.requests, step.scans, step.name)
	}

	now = now.Add(hostTriggerInterval)
	p.releaseExpiredHolds(now)
	assert.Len(t, scanner.requests, 2, "the scan waited for the interval")

	p.usageStream.Set(replaced("/usr/bin/bash", 1700000200, true))
	p.processFileUsage()
	now = now.Add(hostTriggerInterval)
	p.releaseExpiredHolds(now)
	assert.Len(t, scanner.requests, 2, "a replaced build the check knows wants no scan")

	p.usageStream.Set(&usage.Report{ObservedSince: 1700000050, KeyKind: usage.KeyHost})
	p.processFileUsage()
	assert.Len(t, scanner.requests, 3, "the report left out a running replaced build")
}

// TestHostReplacedBuildStopScans checks that a replaced build of a package
// file that a process stops running wants a host scan, so that the host SBOM
// drops its RunningReplaced.
func TestHostReplacedBuildStopScans(t *testing.T) {
	scanned := time.Unix(1700000000, 0)
	now := scanned.Add(time.Minute)
	scanner := &fakeScanner{}
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		sbomScanner:           scanner,
		hostSBOM:              true,
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
		usageEnrichment:       true,
		usageStream:           &sbom.UsageStream{},
		clock:                 func() time.Time { return now },
	}
	p.usageStream.Set(bashRan(usage.KeyHost, ""))
	p.processFileUsage()
	p.processHostScanResult(newBuildHostScan(scanned, "urn:uuid:old", "pkg:rpm/redhat/bash@5.2.26-6.el10"))
	require.NotNil(t, (<-p.queue).GetCyclonedx())
	for _, running := range []bool{true, false} {
		p.usageStream.Set(&usage.Report{
			ObservedSince: 1700000050,
			KeyKind:       usage.KeyHost,
			Replaced: []usage.Replaced{{
				Key: usage.Key("/usr/bin/bash"), ReplacedAt: 1700000200, LastSeen: 1700000100, Flags: usage.FlagRoot, StillRunning: running,
			}},
		})
		p.processFileUsage()
		now = now.Add(hostTriggerInterval)
	}
	assert.Len(t, scanner.requests, 2, "a replaced build that stopped running wanted no scan")
}

// TestHostReplacedBuildIndexOfScanAgain checks that a host scan whose index
// comes again, as a new index of the same BOM, keeps the index of the scan
// before it, which names the replaced build.
func TestHostReplacedBuildIndexOfScanAgain(t *testing.T) {
	const (
		oldBash = "pkg:rpm/redhat/bash@5.2.26-6.el10"
		newBash = "pkg:rpm/redhat/bash@5.2.26-7.el10"
	)
	scanned := time.Unix(1700000000, 0)
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		sbomScanner:           &fakeScanner{},
		hostSBOM:              true,
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
		usageEnrichment:       true,
		usageStream:           &sbom.UsageStream{},
	}
	p.usageStream.Set(bashRan(usage.KeyHost, ""))
	p.processFileUsage()
	for _, scan := range []sbom.ScanResult{
		newBuildHostScan(scanned, "urn:uuid:old", oldBash),
		newBuildHostScan(scanned.Add(300*time.Second), "urn:uuid:new", newBash),
		newBuildHostScan(scanned.Add(300*time.Second), "urn:uuid:new", newBash),
	} {
		p.processHostScanResult(scan)
		<-p.queue
	}
	p.usageStream.Set(&usage.Report{
		ObservedSince: 1700000050,
		KeyKind:       usage.KeyHost,
		Replaced: []usage.Replaced{{
			Key: usage.Key("/usr/bin/bash"), ReplacedAt: 1700000200, LastSeen: 1700000100, Flags: usage.FlagRoot, StillRunning: true,
		}},
	})
	p.processFileUsage()
	p.processHostScanResult(newBuildHostScan(scanned.Add(600*time.Second), "urn:uuid:newer", newBash))
	bom := (<-p.queue).GetCyclonedx()
	require.NotNil(t, bom)
	assert.Equal(t, oldBash, runtimeProperty(bom, sbomutil.RunningReplacedProperty))
}

// TestHostReplacedBuildLeftOutWantsNoScan checks that a report that leaves out
// a replaced build wants no host scan when no process ran the build at the
// report before, or when its file is of no package.
func TestHostReplacedBuildLeftOutWantsNoScan(t *testing.T) {
	for _, tc := range []struct {
		path    string
		running bool
		scans   int
	}{
		{"/usr/bin/bash", false, 1},
		{"/usr/local/bin/tool", true, 0},
	} {
		scanned := time.Unix(1700000000, 0)
		now := scanned.Add(time.Minute)
		scanner := &fakeScanner{}
		p := &processor{
			queue:                 make(chan *model.SBOMEntity, 4),
			sbomScanner:           scanner,
			hostSBOM:              true,
			hostname:              "host",
			hostHeartbeatValidity: time.Hour,
			usageEnrichment:       true,
			usageStream:           &sbom.UsageStream{},
			clock:                 func() time.Time { return now },
		}
		p.usageStream.Set(bashRan(usage.KeyHost, ""))
		p.processFileUsage()
		p.processHostScanResult(newBuildHostScan(scanned, "urn:uuid:old", "pkg:rpm/redhat/bash@5.2.26-6.el10"))
		<-p.queue
		for _, replaced := range [][]usage.Replaced{{{Key: usage.Key(tc.path), ReplacedAt: 1700000200, LastSeen: 1700000100, StillRunning: tc.running}}, nil} {
			p.usageStream.Set(&usage.Report{ObservedSince: 1700000050, KeyKind: usage.KeyHost, Replaced: replaced})
			p.processFileUsage()
			now = now.Add(hostTriggerInterval)
		}
		assert.Len(t, scanner.requests, tc.scans, "%s left out, running %t", tc.path, tc.running)
	}
}

// TestHostReplacedBuildOwnedByPreviousIndex checks that a replaced build of a
// file that the scan before the latest lists alone wants a host scan.
func TestHostReplacedBuildOwnedByPreviousIndex(t *testing.T) {
	const oldBash = "pkg:rpm/redhat/bash@5.2.26-6.el10"
	scanned := time.Unix(1700000000, 0)
	scanner := &fakeScanner{}
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		sbomScanner:           scanner,
		hostSBOM:              true,
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
		usageEnrichment:       true,
		usageStream:           &sbom.UsageStream{},
		clock:                 func() time.Time { return scanned.Add(time.Minute) },
	}
	p.usageStream.Set(bashRan(usage.KeyHost, ""))
	p.processFileUsage()
	for _, scan := range []sbom.ScanResult{
		newBuildHostScan(scanned.Add(-time.Hour), "urn:uuid:old", oldBash),
		newHostScanOf(scanned, "urn:uuid:moved", oldBash, "/usr/bin/sh"),
	} {
		p.processHostScanResult(scan)
		<-p.queue
	}
	p.usageStream.Set(&usage.Report{ObservedSince: 1700000050, KeyKind: usage.KeyHost, Replaced: []usage.Replaced{{Key: usage.Key("/usr/bin/bash"), ReplacedAt: 1700000200, LastSeen: 1700000100, StillRunning: true}}})
	p.processFileUsage()
	assert.Len(t, scanner.requests, 1, "a replaced build of a file the scan before the latest lists wanted no scan")
}

// TestHostReplacedBuildMovesToLaterBuild checks that a replaced build whose
// replacement moves to a later build, which a kept host index scanned before,
// takes the purls that index gives, so that the installed build names the
// build that still runs.
func TestHostReplacedBuildMovesToLaterBuild(t *testing.T) {
	const (
		oldBash = "pkg:rpm/redhat/bash@5.2.26-6.el10"
		midBash = "pkg:rpm/redhat/bash@5.2.26-7.el10"
		newBash = "pkg:rpm/redhat/bash@5.2.26-8.el10"
	)
	scanned := time.Unix(1700000000, 0)
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		sbomScanner:           &fakeScanner{},
		hostSBOM:              true,
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
		usageEnrichment:       true,
		usageStream:           &sbom.UsageStream{},
	}
	p.usageStream.Set(bashRan(usage.KeyHost, ""))
	p.processFileUsage()
	for _, scan := range []sbom.ScanResult{
		newBuildHostScan(scanned, "urn:uuid:old", oldBash),
		newBuildHostScan(scanned.Add(300*time.Second), "urn:uuid:mid", midBash),
	} {
		p.processHostScanResult(scan)
		require.NotNil(t, (<-p.queue).GetCyclonedx())
	}
	replacedAt := func(at int64) *usage.Report {
		return &usage.Report{ObservedSince: 1700000050, KeyKind: usage.KeyHost, Replaced: []usage.Replaced{{
			Key: usage.Key("/usr/bin/bash"), ReplacedAt: at, LastSeen: 1700000100, Flags: usage.FlagRoot, StillRunning: true,
		}}}
	}
	// The process that ran the first build stops, and one that runs the
	// second, which a package replaced after the scan of mid, stays.
	for _, at := range []int64{1700000200, 1700000400} {
		p.usageStream.Set(replacedAt(at))
		p.processFileUsage()
	}
	p.processHostScanResult(newBuildHostScan(scanned.Add(500*time.Second), "urn:uuid:new", newBash))
	bom := (<-p.queue).GetCyclonedx()
	require.NotNil(t, bom)
	assert.Equal(t, midBash, runtimeProperty(bom, sbomutil.RunningReplacedProperty))
}

// TestHostReplacedBuildOfNoPackageWantsNoScan checks that a replaced build of
// a file that the kept indexes leave out triggers zero host scans as processes
// start and stop running it.
func TestHostReplacedBuildOfNoPackageWantsNoScan(t *testing.T) {
	scanned := time.Unix(1700000000, 0)
	now := scanned.Add(time.Minute)
	scanner := &fakeScanner{}
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		sbomScanner:           scanner,
		hostSBOM:              true,
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
		usageEnrichment:       true,
		usageStream:           &sbom.UsageStream{},
		clock:                 func() time.Time { return now },
	}
	p.usageStream.Set(bashRan(usage.KeyHost, ""))
	p.processFileUsage()
	p.processHostScanResult(newBuildHostScan(scanned, "urn:uuid:old", "pkg:rpm/redhat/bash@5.2.26-6.el10"))
	<-p.queue
	for _, running := range []bool{false, true, false} {
		p.usageStream.Set(&usage.Report{ObservedSince: 1700000050, KeyKind: usage.KeyHost, Replaced: []usage.Replaced{{
			Key: usage.Key("/usr/local/bin/tool"), ReplacedAt: 1700000200, LastSeen: 1700000100, StillRunning: running,
		}}})
		p.processFileUsage()
		now = now.Add(hostTriggerInterval)
	}
	assert.Empty(t, scanner.requests)
}

// TestHostReplacedBuildSkipsIndexOfFailedScan checks that a host scan that
// failed, whose report the host collector keeps with the error, as for a
// timeout, leaves the kept indexes as they were, so that the replaced build
// takes its purls from the scan before its replacement.
func TestHostReplacedBuildSkipsIndexOfFailedScan(t *testing.T) {
	const (
		oldBash = "pkg:rpm/redhat/bash@5.2.26-6.el10"
		newBash = "pkg:rpm/redhat/bash@5.2.26-7.el10"
	)
	scanned := time.Unix(1700000000, 0)
	p := &processor{
		queue:                 make(chan *model.SBOMEntity, 4),
		sbomScanner:           &fakeScanner{},
		hostSBOM:              true,
		hostname:              "host",
		hostHeartbeatValidity: time.Hour,
		usageEnrichment:       true,
		usageStream:           &sbom.UsageStream{},
	}
	p.usageStream.Set(bashRan(usage.KeyHost, ""))
	p.processFileUsage()
	failed := newBuildHostScan(scanned.Add(400*time.Second), "urn:uuid:failed", newBash)
	failed.Error = errors.New("scan timed out")
	for _, scan := range []sbom.ScanResult{
		newBuildHostScan(scanned, "urn:uuid:old", oldBash),
		newBuildHostScan(scanned.Add(300*time.Second), "urn:uuid:new", newBash),
		failed,
	} {
		p.processHostScanResult(scan)
		<-p.queue
	}
	p.usageStream.Set(&usage.Report{
		ObservedSince: 1700000050,
		KeyKind:       usage.KeyHost,
		Replaced: []usage.Replaced{{
			Key: usage.Key("/usr/bin/bash"), ReplacedAt: 1700000200, LastSeen: 1700000100, Flags: usage.FlagRoot, StillRunning: true,
		}},
	})
	p.processFileUsage()
	p.processHostScanResult(newBuildHostScan(scanned.Add(600*time.Second), "urn:uuid:newer", newBash))
	bom := (<-p.queue).GetCyclonedx()
	require.NotNil(t, bom)
	assert.Equal(t, oldBash, runtimeProperty(bom, sbomutil.RunningReplacedProperty))
}
